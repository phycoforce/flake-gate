// Package nixexec is the one place that shells out to `nix` (never a
// pinned build - the daemon protocol must match the host, so callers must
// resolve "nix" from PATH).
package nixexec

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// DryRunOptions builds this exact argv shape:
// <toplevel> --dry-run [--accept-flake-config] --log-format raw
// --no-write-lock-file [--store X] [--option accept-flake-config false
// --option substituters "<space-joined>"] [extra args], stdin=/dev/null.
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

func dryRunArgs(opts DryRunOptions) []string {
	args := []string{"build", opts.Toplevel, "--dry-run"}
	if opts.AcceptFlakeConfig {
		args = append(args, "--accept-flake-config")
	}
	args = append(args, "--log-format", "raw", "--no-write-lock-file")
	if opts.Store != "" {
		args = append(args, "--store", opts.Store)
	}
	if len(opts.SubstitutersOverride) > 0 {
		args = append(args, "--option", "accept-flake-config", "false",
			"--option", "substituters", strings.Join(opts.SubstitutersOverride, " "))
	}
	return append(args, opts.ExtraArgs...)
}

// Substituters returns the substituters nix uses on its own, without any a
// flake asks for. nil when nix does not say.
func Substituters(ctx context.Context, dir string) []string {
	cmd := exec.CommandContext(ctx, "nix", "config", "show", "substituters")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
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
