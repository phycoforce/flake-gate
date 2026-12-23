// Package nixexec is the one place that shells out to `nix` (never a
// pinned build - the daemon protocol must match the host, so callers must
// resolve "nix" from PATH).
package nixexec

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/phycoforce/flake-gate/internal/nixconf"
)

// DryRunOptions builds this exact argv shape:
// <toplevel> --dry-run [--accept-flake-config]
// --no-write-lock-file --option narinfo-cache-positive-ttl 3600
// --option narinfo-cache-negative-ttl <seconds this has been running>
// [--store X] [--option accept-flake-config false
// --option substituters "<space-joined>"] [extra args] --log-format raw
// --option eval-cache false, stdin=/dev/null.
type DryRunOptions struct {
	Dir      string
	Toplevel string
	// AcceptFlakeConfig trusts the flake's own nixConfig, substituters and
	// keys included. When false, nix.conf and the trust nix saved for this
	// user (trusted-settings.json) still apply.
	AcceptFlakeConfig bool
	// Store, if set, is passed as --store (--cold's throwaway store, or
	// $FLAKE_GATE_STORE).
	Store string
	// SubstitutersOverride, if non-empty, is --write-baseline's
	// "--option accept-flake-config false --option substituters ...":
	// nixConfig/nix.conf append AFTER a CLI override, so only a plain
	// assignment to the base setting actually excludes a cache.
	SubstitutersOverride []string
	// ExtraArgs is "--" passthrough (e.g. the check-tip task's
	// --override-input).
	ExtraArgs []string
}

// DryRunPlan runs the dry-run build and returns its stderr (the plan text),
// nix's exit code, and a Go error only for a failure to even start nix.
// Stdin is left nil, which Go connects to the null device - load-bearing in
// --write-baseline mode, where nix would otherwise prompt y/N on a tty for
// nixConfig settings and a stray newline could re-admit an excluded cache.
func DryRunPlan(ctx context.Context, opts DryRunOptions) (stderr string, exitCode int, err error) {
	cmd := exec.CommandContext(ctx, "nix", dryRunArgs(opts)...)
	cmd.Dir = opts.Dir
	// The plan is parsed, and Lix obeys FORCE_COLOR even into a pipe.
	cmd.Env = append(os.Environ(), "NO_COLOR=1")
	if len(opts.SubstitutersOverride) > 0 {
		// nix applies the trust it saved in trusted-settings.json even with
		// accept-flake-config off, re-adding the cache being excluded.
		empty, err := os.MkdirTemp("", "flake-gate-data.*")
		if err != nil {
			return "", -1, err
		}
		defer os.RemoveAll(empty)
		cmd.Env = append(cmd.Env, "NIX_DATA_HOME="+empty, "XDG_DATA_HOME="+empty)
	}
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	if runErr == nil {
		return errBuf.String(), 0, nil
	}
	if exitErr, ok := runErr.(*exec.ExitError); ok {
		return errBuf.String(), exitErr.ExitCode(), nil
	}
	return errBuf.String(), -1, runErr
}

// Evaluate plans again, so verbosely that nix names every derivation. The two
// settings are Nix's and Lix's own way to name imports; each only warns about
// the other's.
func Evaluate(ctx context.Context, opts DryRunOptions) (said string, exitCode int, err error) {
	opts.ExtraArgs = append(slices.Clone(opts.ExtraArgs), "-vvv",
		"--option", "trace-import-from-derivation", "true", "--option", "warn-import-from-derivation", "true")
	return DryRunPlan(ctx, opts)
}

var started = time.Now()

func dryRunArgs(opts DryRunOptions) []string {
	args := []string{"build", opts.Toplevel, "--dry-run"}
	if opts.AcceptFlakeConfig {
		args = append(args, "--accept-flake-config")
	}
	// Nix remembers for a month what a cache had. What it had not is only
	// good for the candidates of this run.
	args = append(args, "--no-write-lock-file",
		"--option", "narinfo-cache-positive-ttl", "3600", "--option", "narinfo-cache-negative-ttl", strconv.Itoa(int(time.Since(started).Seconds())))
	if opts.Store != "" {
		args = append(args, "--store", opts.Store)
	}
	if len(opts.SubstitutersOverride) > 0 {
		args = append(args, "--option", "accept-flake-config", "false",
			"--option", "substituters", strings.Join(opts.SubstitutersOverride, " "))
	}
	// Last, so that nothing wins over them: another format hides the plan, and a
	// cached evaluation hides what it once built.
	return append(append(args, opts.ExtraArgs...), "--log-format", "raw", "--option", "eval-cache", "false")
}

// ConfigSources asks nix, and the flake in dir or above it, for everything
// that decides which caches and keys nix goes by. ok is false when nix does
// not say. elsewhere: the toplevel is another flake than that one. args are
// what nix build gets besides.
func ConfigSources(ctx context.Context, dir string, elsewhere bool, args []string) (s nixconf.Sources, ok bool) {
	var raw map[string]struct {
		Value any `json:"value"`
	}
	show := append([]string{"config", "show", "--json"}, settingsIn(args)...)
	if err := nixJSON(ctx, dir, nil, &raw, show...); err != nil {
		return s, false
	}
	lists := func() nixconf.Settings {
		l := nixconf.Settings{}
		for name, v := range raw {
			if w, ok := words(v.Value); ok {
				l[name] = w
			}
		}
		return l
	}
	s.Client = lists()
	s.RequireSigs, _ = raw["require-sigs"].Value.(bool)

	var info struct {
		Trusted any `json:"trusted"` // true, 1, or null for unknown
	}
	err := nixJSON(ctx, dir, nil, &info, "store", "info", "--json")
	if err != nil { // Lix still calls it ping
		err = nixJSON(ctx, dir, nil, &info, "store", "ping", "--json")
	}
	if err == nil && (info.Trusted == false || info.Trusted == 0.0) {
		s.Untrusted = true
		raw = nil
		if err := nixJSON(ctx, dir, []string{"NIX_USER_CONF_FILES=/dev/null", "NIX_CONFIG="}, &raw, show...); err != nil {
			return s, false
		}
		s.Daemon = lists()
		s.RequireSigs, _ = raw["require-sigs"].Value.(bool)
	}
	// Nix also trusts the keys it signs with itself.
	for _, conf := range []nixconf.Settings{s.Client, s.Daemon} {
		for _, file := range conf["secret-key-files"] {
			key, err := publicKey(file)
			if err != nil {
				s.NoSigCheck = "a file in nix's secret-key-files cannot be read"
				continue
			}
			conf["trusted-public-keys"] = append(conf["trusted-public-keys"], key)
		}
	}

	flake := flakeDir(dir)
	if elsewhere || flake == "" {
		s.FlakeUnknown, s.NoSigCheck = true, "the toplevel is not the flake in this directory"
		return s, true
	}
	// Imported, not evaluated as a flake, which would fetch its inputs.
	var conf map[string]any
	err = nixJSON(ctx, flake, nil, &conf, "eval", "--json", "--option", "pure-eval", "false", "--option", "restrict-eval", "false", "--file", "flake.nix", "nixConfig")
	var failed *exec.ExitError
	switch {
	case err == nil:
		s.Flake = nixconf.Settings{}
		for name, v := range conf {
			if w, ok := words(v); ok {
				s.Flake[name] = w
			}
		}
	case errors.As(err, &failed) && strings.Contains(string(failed.Stderr), "attribute 'nixConfig'"):
		// It has none.
	default:
		s.FlakeUnknown, s.NoSigCheck = true, "the flake's nixConfig cannot be read"
	}
	return s, true
}

// NetrcFile is where nix looks for passwords, "" if it does not say.
func NetrcFile(ctx context.Context, dir string, args []string) string {
	cmd := exec.CommandContext(ctx, "nix", append([]string{"config", "show", "netrc-file"}, settingsIn(args)...)...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// settingsIn picks what changes caches or signatures from nix build arguments.
// The others may mean nothing to nix config.
func settingsIn(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		name := strings.TrimPrefix(strings.TrimPrefix(args[i], "--"), "extra-")
		switch {
		case args[i] == "--option" && i+2 < len(args):
			out = append(out, args[i:i+3]...)
			i += 2
		case slices.Contains([]string{"substituters", "trusted-substituters", "trusted-public-keys", "secret-key-files", "netrc-file"}, name) && i+1 < len(args):
			out = append(out, args[i:i+2]...)
			i++
		case args[i] == "--no-require-sigs" || args[i] == "--require-sigs":
			out = append(out, args[i])
		}
	}
	return out
}

// publicKey derives "<name>:<base64>" from a file nix signs with.
func publicKey(file string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	name, secret, _ := strings.Cut(strings.TrimSpace(string(data)), ":")
	raw, err := base64.StdEncoding.DecodeString(secret)
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return "", errors.New("not a secret key")
	}
	return name + ":" + base64.StdEncoding.EncodeToString(ed25519.PrivateKey(raw).Public().(ed25519.PublicKey)), nil
}

// flakeDir finds the flake.nix nix would use from dir, "" if there is none.
func flakeDir(dir string) string {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "flake.nix")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// words reads a list setting, which nix also takes as one string.
func words(v any) ([]string, bool) {
	switch v := v.(type) {
	case string:
		return strings.Fields(v), true
	case []any:
		out := []string{}
		for _, e := range v {
			s, ok := e.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

func nixJSON(ctx context.Context, dir string, env []string, v any, args ...string) error {
	cmd := exec.CommandContext(ctx, "nix", args...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	return json.Unmarshal(out, v)
}

// FlakeUpdate moves inputs of dir's flake.lock to their tips, copying nix's
// output to log and returning it. toplevel is what the lock is for.
func FlakeUpdate(ctx context.Context, dir, toplevel string, inputs []string, acceptFlakeConfig bool, log io.Writer) (string, error) {
	args := append([]string{"flake", "update"}, inputs...)
	// Locking reads the flake too, so it needs the submodules as well.
	if ref, _, _ := strings.Cut(toplevel, "#"); strings.Contains(ref, "?") {
		args = append(args, "--flake", ref)
	}
	if acceptFlakeConfig {
		args = append(args, "--accept-flake-config")
	}
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "nix", args...)
	cmd.Dir = dir
	cmd.Stdout = io.MultiWriter(log, &out)
	cmd.Stderr = cmd.Stdout
	err := cmd.Run()
	return out.String(), err
}

// FlakeMetadata reports whether nix can read the flake of toplevel at all.
func FlakeMetadata(ctx context.Context, dir, toplevel string, acceptFlakeConfig bool) error {
	ref, _, _ := strings.Cut(toplevel, "#")
	if ref == "" {
		ref = "."
	}
	args := []string{"flake", "metadata", ref, "--no-write-lock-file"}
	if acceptFlakeConfig {
		args = append(args, "--accept-flake-config")
	}
	cmd := exec.CommandContext(ctx, "nix", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("nix %s: %w\n%s", strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return nil
}

// BuildToplevel really builds the system, without leaving a result link.
func BuildToplevel(ctx context.Context, dir, toplevel string, acceptFlakeConfig bool) error {
	args := []string{"build", toplevel, "--print-build-logs", "--keep-going", "--no-link"}
	if acceptFlakeConfig {
		args = append(args, "--accept-flake-config")
	}
	cmd := exec.CommandContext(ctx, "nix", args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// DerivationShow runs `nix derivation show` over a batch of drv paths,
// returning its raw JSON stdout per invocation (xargs splits a large
// build-drvs list across several; classify.Parse merges them like `jq -rs`).
func DerivationShow(ctx context.Context, dir, store string, drvPaths []string, batchSize int) ([][]byte, error) {
	if len(drvPaths) == 0 {
		return nil, nil
	}
	if batchSize <= 0 {
		batchSize = len(drvPaths)
	}
	var docs [][]byte
	for i := 0; i < len(drvPaths); i += batchSize {
		end := min(i+batchSize, len(drvPaths))
		args := []string{"derivation", "show"}
		if store != "" {
			args = append(args, "--store", store)
		}
		args = append(args, drvPaths[i:end]...)
		cmd := exec.CommandContext(ctx, "nix", args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			return nil, err
		}
		docs = append(docs, out)
	}
	return docs, nil
}
