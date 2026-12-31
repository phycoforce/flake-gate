// Package nixexec is the one place that shells out to `nix` (never a
// pinned build - the daemon protocol must match the host, so callers must
// resolve "nix" from PATH).
package nixexec

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/phycoforce/flake-gate/internal/nixconf"
	"github.com/phycoforce/flake-gate/internal/nixplan"
)

// DryRunOptions builds this exact argv shape:
// <toplevel> --dry-run [--accept-flake-config]
// --no-write-lock-file --option narinfo-cache-positive-ttl 3600
// --option narinfo-cache-negative-ttl <seconds this has been running>
// [--store X] [--option accept-flake-config false
// --option substituters "<space-joined>"] [extra args]
// [--option sandbox-fallback false, with --store]
// --option eval-cache false --log-format raw, stdin=/dev/null.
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
	expr      string // instead of the flake
}

// stopTime is how long nix gets to stop by itself, and signalTime how long the
// signal that stopped it may take to end the context as well.
var stopTime, signalTime = 5 * time.Second, time.Second

// slowPause is how often a nix that still runs is mentioned.
var slowPause = 10 * time.Minute

// ErrStopped is a nix that something stopped, so its exit code means nothing.
var ErrStopped = errors.New("nix was stopped")

// Trouble is why nix does not work here, whatever the flake is.
type Trouble struct {
	Why       string
	Next      string // what to do about it
	Permanent bool   // no re-run will clear it
}

func (t Trouble) Error() string { return t.Why }

// featureOff is about an experimental feature nix needs for all of this. The line to
// add comes last, so that it can be pasted.
func featureOff(name string) Trouble {
	file := "your nix.conf, usually ~/.config/nix/nix.conf"
	if strings.Contains(os.Getenv("NIX_CONFIG"), "experimental-features") {
		file = "$NIX_CONFIG, which wins over nix.conf" // and later lines win over earlier ones
	}
	next := "add this line at the end of " + file + ": extra-experimental-features = nix-command flakes"
	if name == "flakes" { // nix reads the flake's own settings before it asks for this one
		next = "if the flake's nixConfig sets experimental-features, rename that to extra-experimental-features. Otherwise " + next
	}
	return Trouble{Why: "nix's experimental feature '" + name + "' is switched off", Next: next, Permanent: true}
}

// misconfigured is about a nix that does not even show its configuration. It asks
// nobody for that, so it will fail again, unless it was only short of processes.
func misconfigured(why string, failed *exec.ExitError, args []string) Trouble {
	if nixplan.NotStarted(string(failed.Stderr)) {
		return Trouble{Why: why, Next: "re-run it. If that does not help, there may be too many processes, or not enough memory."}
	}
	next := "correct what nix complains about, in a nix.conf or in $NIX_CONFIG. To see the line: nix config show"
	if len(args) > 0 {
		next = "correct what nix complains about, in a nix.conf, in $NIX_CONFIG or in the arguments after --."
	}
	return Trouble{Why: why, Next: next, Permanent: true}
}

// ErrUnreadable is an answer in a form this program does not know.
var ErrUnreadable = errors.New("its answer is not in a known form")

var (
	// At the start of a line, unlike in a trace or in the log of a builder.
	reError = regexp.MustCompile(`(?m)^\s*(?:shutting down\x1b\[K)?error: (.*)$`)
	// How nix says that it was stopped, with the exit code of a broken flake.
	reStopped = regexp.MustCompile(`^(interrupted by (the )?user|interrupted daemon connection|\w+ of '[^']*' was interrupted)$`)
	// Any other feature is one that only this flake wants.
	reFeatureOff = regexp.MustCompile(`^experimental \w+ feature '(nix-command|flakes)' is disabled\b`)
	// A mistake in the address of the store, in its options, or in where it is.
	reBadStore = regexp.MustCompile(`^(?:don't know how to open Nix store|Cannot parse Nix store|the path .* is a symlink; this is not allowed|(?:store directory path .* is )?not an absolute path|experimental \w+ feature '[^']*' is disabled|(?:Boolean )?setting '[^']*' (?:has invalid value|is a path and)|invalid (?:URI|SSH) |current Nix store schema is version |.*(?:: Not a directory|' is not a directory)$)`)
	// The store, or a cache like ssh://, is not there, refuses, or goes away meanwhile.
	reNoStore = regexp.MustCompile(`^(?:cannot connect to socket at |could not connect to any lix socket |cannot open connection to remote store |failed to start SSH connection to |cannot connect to '|Nix daemon disconnected unexpectedly|(?:async )?stream ended|(?:reading from file|writing to file|(?:read|write) of [0-9]+ bytes|(?:read|write) failed): (?:Connection reset by peer|Broken pipe)$)`)
)

// command is a nix that is asked to stop when the context ends, so that it
// deletes what it was building. A git or ssh it started may hold its output for
// longer, and is not waited for.
func command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "nix", args...)
	cmd.Dir = dir
	cmd.Cancel = func() error {
		started := startedBy(cmd.Process.Pid) // before nix ends, or nobody knows any more
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			return err
		}
		for _, pid := range started {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
		return nil
	}
	cmd.WaitDelay = stopTime
	// Nix stops even at a signal that is ignored, as with nohup, so it must not get one.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: signal.Ignored(syscall.SIGHUP) || signal.Ignored(syscall.SIGINT)}
	return cmd
}

// stillRuns says now and then that nix is not done, until the returned function is called.
// Nix can wait for a server for ever, but also build for hours, so it is not stopped.
func stillRuns(cmd *exec.Cmd) func() {
	name, why := cmd.Args[1], "a server or the nix daemon may not be answering"
	switch {
	case name == "build" && cmd.Args[2] != "--expr":
		why = "it may be building a package that the flake imports from, or waiting for a server that does not answer"
	case name != "build" && name != "eval": // never what comes after that: it may have a password
		name += " " + cmd.Args[2]
	}
	start, over, every, log := time.Now(), make(chan struct{}), time.NewTicker(slowPause), os.Stderr
	go func() {
		for {
			select {
			case <-over:
				return
			case <-every.C:
				fmt.Fprintf(log, "?? flake-gate: nix %s has been running for %s - %s. Stopping it changes nothing.\n", name, time.Since(start).Round(time.Second), why)
			}
		}
	}()
	return func() { close(over) }
}

// startedBy lists what a process has started, and what that has. Nix stops its
// git, but not the ssh of that, which would wait for as long as the server does.
func startedBy(pid int) (all []int) {
	threads, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/children", pid))
	for _, thread := range threads {
		children, _ := os.ReadFile(thread)
		for _, child := range strings.Fields(string(children)) {
			if pid, err := strconv.Atoi(child); err == nil {
				all = append(append(all, pid), startedBy(pid)...)
			}
		}
	}
	return all
}

// readable is a command whose output is parsed. Some versions use colour even
// into a pipe if FORCE_COLOR is set, all put a log level before each line if
// IN_SYSTEMD is, and Lix has a setting for the format. Git speaks many languages.
func readable(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := command(ctx, dir, append(slices.Clone(args), "--log-format", "raw")...)
	cmd.Env = append(os.Environ(), "NO_COLOR=1", "IN_SYSTEMD=", "LC_ALL=C")
	return cmd
}

// outcome is what the error of a finished nix means. said is its stderr.
func outcome(ctx context.Context, err error, said string) error {
	exitErr, ran := err.(*exec.ExitError)
	last := lastError(said)
	switch off := reFeatureOff.FindStringSubmatch(last); {
	case errors.Is(err, exec.ErrWaitDelay): // only something it started still has its stderr
		return nil
	case !ran:
		return err
	case !exitErr.Exited():
		err = fmt.Errorf("%w (%w)", ErrStopped, err)
	case reStopped.MatchString(last):
		err = ErrStopped
	case off != nil:
		return featureOff(off[1])
	case reNoStore.MatchString(last): // it may be restarting
		return Trouble{Why: "nix cannot reach its store or a cache: " + last, Next: "re-run it. If that does not help, the nix daemon or that cache may not be running, or may not let this user in."}
	default:
		return err
	}
	select { // Ctrl-C reaches nix as well, and it may be faster
	case <-ctx.Done():
	case <-time.After(signalTime):
	}
	return err
}

// lastError is what nix ended with, "" if it does not say.
func lastError(said string) string {
	errs := reError.FindAllStringSubmatch(said, -1)
	if len(errs) == 0 {
		return ""
	}
	return nixconf.WithoutPasswords(errs[len(errs)-1][1])
}

// Crashed tells a nix that broke down from one that was stopped from outside. The
// first will do it again.
func Crashed(err error) bool {
	var ended *exec.ExitError
	if !errors.As(err, &ended) || ended.Exited() {
		return false
	}
	by := ended.Sys().(syscall.WaitStatus).Signal()
	return !slices.Contains([]syscall.Signal{syscall.SIGKILL, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP}, by)
}

// output is outcome for a nix whose stdout matters.
func output(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	defer stillRuns(cmd)()
	out, err := cmd.Output()
	var failed *exec.ExitError
	if errors.As(err, &failed) {
		return out, outcome(ctx, err, string(failed.Stderr))
	}
	return out, outcome(ctx, err, "")
}

// DryRunPlan runs the dry-run build and returns its stderr (the plan text),
// nix's exit code, and a Go error if nix did not start or was stopped. What it
// said until then is returned even so.
// Stdin is left nil, which Go connects to the null device - load-bearing in
// --write-baseline mode, where nix would otherwise prompt y/N on a tty for
// nixConfig settings and a stray newline could re-admit an excluded cache.
func DryRunPlan(ctx context.Context, opts DryRunOptions) (stderr string, exitCode int, err error) {
	cmd := readable(ctx, opts.Dir, dryRunArgs(opts)...)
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
	defer stillRuns(cmd)()
	err = cmd.Run()
	err = outcome(ctx, err, errBuf.String())
	if exitErr, ok := err.(*exec.ExitError); ok {
		return errBuf.String(), exitErr.ExitCode(), nil
	}
	if err != nil {
		return errBuf.String(), -1, err
	}
	return errBuf.String(), 0, nil
}

// Evaluate plans again, so verbosely that nix names every derivation. The two
// settings are Nix's and Lix's own way to name imports; each only warns about
// the other's.
func Evaluate(ctx context.Context, opts DryRunOptions) (said string, exitCode int, err error) {
	opts.ExtraArgs = append(slices.Clone(opts.ExtraArgs), "-vvv",
		"--option", "trace-import-from-derivation", "true", "--option", "warn-import-from-derivation", "true")
	return DryRunPlan(ctx, opts)
}

// Works finds out whether nix can do anything at all here. If not, a flake that failed
// is not to blame.
func Works(ctx context.Context, opts DryRunOptions) error {
	args := settingsIn(opts.ExtraArgs)
	for i, arg := range opts.ExtraArgs[:max(0, len(opts.ExtraArgs)-1)] {
		if arg == "--store" {
			args = append(args, opts.ExtraArgs[i:i+2]...)
		}
	}
	settings := withCommand(args...)
	// Its name is new each time, or nix would not have to write anything.
	opts.expr = fmt.Sprintf(`derivation { name = "flake-gate-%d"; system = "x86_64-linux"; builder = "/bin/sh"; }`, time.Now().UnixNano())
	opts.ExtraArgs = append(slices.Clone(settings), "--option", "substitute", "false") // no cache has a say in this
	opts.AcceptFlakeConfig = false                                                     // it would need another feature
	said, rc, err := DryRunPlan(ctx, opts)
	if err != nil || rc == 0 {
		return err
	}
	why := "nix fails without this flake too: " + cmp.Or(lastError(said), fmt.Sprintf("exit status %d", rc))
	var failed *exec.ExitError
	_, err = output(ctx, readable(ctx, opts.Dir, append([]string{"config", "show"}, settings...)...))
	if errors.As(err, &failed) && !errors.Is(err, ErrStopped) {
		return misconfigured(why, failed, args)
	}
	if reBadStore.MatchString(lastError(said)) {
		return Trouble{Why: why, Next: "correct what nix complains about. The store is set in $FLAKE_GATE_STORE, in $NIX_REMOTE or in nix.conf.", Permanent: true}
	}
	return Trouble{Why: why, Next: "re-run it. If that does not help, correct what nix complains about, or start the nix daemon."}
}

var started = time.Now()

func dryRunArgs(opts DryRunOptions) []string {
	args := []string{"build", opts.Toplevel, "--dry-run"}
	if opts.expr != "" {
		args = []string{"build", "--expr", opts.expr, "--dry-run"}
	}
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
	args = append(args, opts.ExtraArgs...)
	if opts.Store != "" {
		// Without a sandbox, a build would write to the real /nix/store, and fail.
		args = append(args, "--option", "sandbox-fallback", "false")
	}
	// Last, so that nothing wins over it: a cached evaluation hides what it once
	// built.
	return append(args, "--option", "eval-cache", "false")
}

// saying adds what nix said last to its exit code.
func saying(err error) error {
	var failed *exec.ExitError
	if errors.As(err, &failed) {
		if last := lastError(string(failed.Stderr)); last != "" {
			return fmt.Errorf("%w, %s", err, last)
		}
	}
	return err
}

// ConfigSources asks nix, and the flake in dir or above it, for everything
// that decides which caches and keys nix goes by. Without it, nobody would
// notice a cache nix does not use, or a key it does not trust. elsewhere: the
// toplevel is another flake than that one. args are what nix build gets besides,
// and argsCount says that they count even if the daemon does not trust this user.
func ConfigSources(ctx context.Context, dir string, elsewhere bool, args []string, argsCount bool) (s nixconf.Sources, err error) {
	args = settingsIn(args)
	unknown := func(err error) error {
		why := fmt.Errorf("cannot tell which caches nix uses: %w", saying(err))
		if failed := (*exec.ExitError)(nil); !errors.Is(err, ErrStopped) && errors.As(err, &failed) {
			return misconfigured(why.Error(), failed, args)
		}
		return why
	}
	settings := func(args []string, env ...string) (lists nixconf.Settings, requireSigs bool, err error) {
		var raw map[string]struct {
			Value any `json:"value"`
		}
		if err := nixJSON(ctx, dir, env, &raw, append([]string{"config", "show", "--json"}, args...)...); err != nil {
			return nil, false, unknown(err)
		}
		lists = nixconf.Settings{}
		for name, v := range raw {
			if w, ok := words(v.Value); ok {
				lists[name] = w
			}
		}
		requireSigs, known := raw["require-sigs"].Value.(bool)
		if _, ok := lists["substituters"]; !ok || !known {
			return nil, false, unknown(ErrUnreadable)
		}
		return lists, requireSigs, nil
	}
	if s.Client, s.RequireSigs, err = settings(args); err != nil {
		return s, err
	}

	var info struct {
		Trusted any `json:"trusted"` // true, 1, or null for unknown
	}
	err = nixJSON(ctx, dir, nil, &info, "store", "info", "--json")
	if err != nil && !errors.Is(err, ErrStopped) { // Lix still calls it ping
		err = nixJSON(ctx, dir, nil, &info, "store", "ping", "--json")
	}
	if errors.Is(err, ErrStopped) {
		return s, unknown(err)
	}
	if err != nil { // it may be restarting, or there is none
		s.NoTrust = "cannot tell whether the nix daemon trusts this user: " + saying(err).Error()
	}
	if err == nil && (info.Trusted == false || info.Trusted == 0.0) {
		s.Untrusted = true
		if !argsCount {
			args = nil
		}
		if s.Daemon, s.RequireSigs, err = settings(args, "NIX_USER_CONF_FILES=/dev/null", "NIX_CONFIG="); err != nil {
			return s, err
		}
	}
	// Nix also trusts the keys it signs with itself.
	conf := s.Client
	if s.Untrusted {
		conf = s.Daemon
	}
	for _, file := range conf["secret-key-files"] {
		key, err := publicKey(file)
		if err != nil {
			s.NoSigCheck = "a file in nix's secret-key-files cannot be read"
			continue
		}
		conf["trusted-public-keys"] = append(conf["trusted-public-keys"], key)
	}

	flake := FlakeDir(dir)
	if elsewhere || flake == "" {
		s.FlakeUnknown, s.NoSigCheck = true, "the toplevel is not the flake in this directory"
		return s, nil
	}
	// Imported, not evaluated as a flake, which would fetch its inputs.
	var asks map[string]any
	err = nixJSON(ctx, flake, nil, &asks, "eval", "--json", "--option", "pure-eval", "false", "--option", "restrict-eval", "false", "--file", "flake.nix", "nixConfig")
	var failed *exec.ExitError
	switch {
	case err == nil:
		s.Flake = nixconf.Settings{}
		for name, v := range asks {
			if w, ok := words(v); ok {
				s.Flake[name] = w
			}
		}
	case errors.As(err, &failed) && strings.Contains(string(failed.Stderr), "attribute 'nixConfig'"):
		// It has none.
	case errors.Is(err, ErrStopped):
		return s, unknown(err)
	default:
		s.FlakeUnknown, s.NoSigCheck = true, "the flake's nixConfig cannot be read"
	}
	return s, nil
}

// NetrcFile is where nix looks for passwords, "" if it does not say.
func NetrcFile(ctx context.Context, dir string, args []string) string {
	for range 3 { // the answer is kept, so it must not be missing because nix was stopped
		out, err := output(ctx, readable(ctx, dir, withCommand(append([]string{"config", "show", "netrc-file"}, settingsIn(args)...)...)...))
		if err == nil {
			return strings.TrimSpace(string(out))
		}
		if !errors.Is(err, ErrStopped) || ctx.Err() != nil {
			break
		}
	}
	return ""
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

// FlakeDir finds the flake.nix nix would use from dir, "" if there is none. Like
// nix, it does not leave a git repository or a file system.
func FlakeDir(dir string) string {
	dir = cmp.Or(dir, ".")
	device := func(info os.FileInfo) uint64 { return uint64(info.Sys().(*syscall.Stat_t).Dev) }
	var start os.FileInfo
	for up := dir; ; up += "/.." { // not Join: the parent of a symlink is not the one in its path
		here, err := os.Stat(up)
		above, err2 := os.Stat(up + "/..")
		if err != nil || err2 != nil || up != dir && os.SameFile(here, above) { // nix leaves / out
			return ""
		}
		if _, err := os.Lstat(up + "/flake.nix"); err == nil {
			real, _ := filepath.EvalSymlinks(up)
			return real
		}
		if up == dir {
			start = here
		}
		if _, err := os.Lstat(up + "/.git"); err == nil || device(here) != device(start) {
			return ""
		}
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

// withCommand switches the command on. Maybe only this user has, or only for nix
// build.
func withCommand(args ...string) []string {
	return append(args, "--extra-experimental-features", "nix-command")
}

func nixJSON(ctx context.Context, dir string, env []string, v any, args ...string) error {
	cmd := readable(ctx, dir, withCommand(args...)...)
	cmd.Env = append(cmd.Env, env...)
	out, err := output(ctx, cmd)
	if err != nil {
		return err
	}
	if json.Unmarshal(out, v) != nil {
		return ErrUnreadable
	}
	return nil
}

// FlakeUpdate moves inputs of dir's flake.lock to their tips, copying nix's
// output to log once it is done, and returning it. toplevel is what the lock is
// for.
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
	cmd := readable(ctx, dir, args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	done := stillRuns(cmd)
	err := cmd.Run()
	done()
	_, _ = io.WriteString(log, nixconf.WithoutPasswords(out.String())) // not meanwhile: a log that blocks or fails is not nix's fault
	return out.String(), outcome(ctx, err, out.String())
}

// FlakeMetadata reports whether nix can read the flake of toplevel at all. The error is
// a Trouble if nix cannot read any.
func FlakeMetadata(ctx context.Context, dir, toplevel string, acceptFlakeConfig bool) error {
	ref, _, _ := strings.Cut(toplevel, "#")
	if ref == "" {
		ref = "."
	}
	args := []string{"flake", "metadata", ref, "--no-write-lock-file"}
	if acceptFlakeConfig {
		args = append(args, "--accept-flake-config")
	}
	cmd := readable(ctx, dir, args...)
	done := stillRuns(cmd)
	out, err := cmd.CombinedOutput()
	done()
	if err = outcome(ctx, err, string(out)); err == nil {
		return nil
	}
	if trouble := (Trouble{}); !errors.Is(err, ErrStopped) && !errors.As(err, &trouble) {
		if err := Works(ctx, DryRunOptions{Dir: dir, AcceptFlakeConfig: acceptFlakeConfig}); err != nil {
			return err
		}
	}
	return fmt.Errorf("nix %s: %w\n%s", strings.Join(args, " "), err, nixconf.WithoutPasswords(strings.TrimSpace(string(out))))
}

// BuildToplevel really builds the system, without leaving a result link.
func BuildToplevel(ctx context.Context, dir, toplevel string, acceptFlakeConfig bool) error {
	args := []string{"build", toplevel, "--print-build-logs", "--keep-going", "--no-link"}
	if acceptFlakeConfig {
		args = append(args, "--accept-flake-config")
	}
	cmd := command(ctx, dir, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	err := cmd.Run()
	return outcome(ctx, err, "")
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
		out, err := output(ctx, readable(ctx, dir, withCommand(args...)...))
		if err != nil {
			return nil, err
		}
		docs = append(docs, out)
	}
	return docs, nil
}
