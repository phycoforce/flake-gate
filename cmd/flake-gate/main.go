// Command flake-gate keeps a NixOS flake.lock cheap to switch to.
//
//	flake-gate check    would anything no cache serves compile locally?
//	flake-gate update   bump inputs, holding back only what the gate refuses
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/phycoforce/flake-gate/internal/baseline"
	"github.com/phycoforce/flake-gate/internal/gate"
	"github.com/phycoforce/flake-gate/internal/hydra"
	"github.com/phycoforce/flake-gate/internal/lockfile"
	"github.com/phycoforce/flake-gate/internal/nixconf"
	"github.com/phycoforce/flake-gate/internal/nixexec"
	"github.com/phycoforce/flake-gate/internal/nixplan"
	"github.com/phycoforce/flake-gate/internal/policy"
	"github.com/phycoforce/flake-gate/internal/probe"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

const usage = `usage: flake-gate <command> [flags]

  check    would anything no cache serves compile locally?
  update   bump inputs, holding back only what the check refuses

"flake-gate <command> --help" lists its flags.
`

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 1
	}
	switch args[0] {
	case "check":
		return runCheck(args[1:])
	case "update":
		return runUpdate(args[1:])
	case "help", "-h", "-help", "--help":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "flake-gate: unknown command %q\n\n%s", args[0], usage)
		return 1
	}
}

// checkArgs is runCheck's parsed flags, split out so parseCheckArgs (the
// "--" passthrough logic in particular) is unit-testable without a nix
// daemon.
type checkArgs struct {
	Cold          bool
	WriteBaseline bool
	PolicyPath    string
	Repo          string
	JSONPath      string
	Wait          time.Duration
	Extra         []string // "--" passthrough, e.g. the check-tip task's --override-input
}

func parseCheckArgs(args []string, errOut io.Writer) (checkArgs, error) {
	fset := flag.NewFlagSet("check", flag.ContinueOnError)
	fset.SetOutput(errOut)
	var a checkArgs
	fset.BoolVar(&a.Cold, "cold", false, "plan against a throwaway store, like a fresh CI runner")
	fset.BoolVar(&a.WriteBaseline, "write-baseline", false, "re-measure the expected-local baseline")
	fset.StringVar(&a.PolicyPath, "policy", "", "policy JSON path (default: $FLAKE_GATE_POLICY)")
	fset.StringVar(&a.Repo, "repo", ".", "directory of the flake, or one below it")
	fset.StringVar(&a.JSONPath, "json", "", "write a machine-readable result to this file")
	fset.DurationVar(&a.Wait, "wait", 0, "how long to wait for an outage to pass before exiting 2, for example 15m")
	if err := fset.Parse(args); err != nil {
		return checkArgs{}, err
	}
	a.Extra = fset.Args()
	if slices.Contains(a.Extra, "--quiet") {
		err := errors.New("remove --quiet: it hides what nix builds to evaluate")
		fmt.Fprintln(errOut, "flake-gate:", err)
		return checkArgs{}, err
	}
	return a, nil
}

func runCheck(args []string) int {
	a, err := parseCheckArgs(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return 1
	}

	pol, err := loadPolicy(a.PolicyPath, a.Repo)
	if err != nil {
		fmt.Fprintln(os.Stderr, "flake-gate:", err)
		if a.JSONPath != "" {
			_ = writeJSONResult(a.JSONPath, 1, gate.Result{Verdict: gate.Violation, Reason: err.Error()})
		}
		return 1
	}

	fixTMPDIR()
	// No whole-run deadline: an expired one would mark every unprobed candidate
	// unserved. Every HTTP call carries its own timeout.
	ctx, stop := untilStopped()
	defer stop()
	code, result := newPatience(a.Wait).judge(ctx, executeOptions{
		Repo: a.Repo, Cold: a.Cold, WriteBaseline: a.WriteBaseline, Policy: pol, ExtraArgs: a.Extra,
	})
	// A reader that leaves early, like head, does not change a finished verdict.
	if s := (stopped{}); errors.As(context.Cause(ctx), &s) && (s.Signal != syscall.SIGPIPE || result.Reason == interrupted.Reason) {
		return s.die()
	}

	if a.JSONPath != "" {
		if err := writeJSONResult(a.JSONPath, code, result); err != nil {
			fmt.Fprintln(os.Stderr, "flake-gate: writing --json output:", err)
		}
	}
	return code
}

func loadPolicy(flagPath, repo string) (policy.Compiled, error) {
	path, err := policy.ResolvePath(flagPath, os.Getenv)
	if err != nil {
		return policy.Compiled{}, err
	}
	pol, err := policy.Load(path)
	if err != nil {
		return policy.Compiled{}, err
	}
	pol, err = policy.ApplyEnv(pol, os.Getenv)
	flake := besideFlake(repo, pol.Toplevel)
	if isHere(pol.Toplevel) {
		pol.Regenerate = pol.WithCommands(checkCommand(seenFrom(flake, flagPath), "."), "").Commands.WriteBaseline
	}
	return pol.WithCommands(checkCommand(flagPath, repo), lockfile.RootNixpkgsBranch(filepath.Join(flake, "flake.lock"))), err
}

// besideFlake is where the baseline and flake.lock are. From a subdirectory,
// nix uses the flake above it.
func besideFlake(repo, toplevel string) string {
	if !isHere(toplevel) {
		return repo
	}
	return cmp.Or(nixexec.FlakeDir(repo), repo)
}

type executeOptions struct {
	Repo          string
	Cold          bool
	WriteBaseline bool
	Policy        policy.Compiled
	ExtraArgs     []string
	// Probe is kept from one candidate to the next, for what it remembers.
	Probe *probe.Client
	// Built is kept for the same reason.
	Built evalBuilds
	// CI judges for the machine that switches later.
	CI bool
}

// retryPause is how long to wait before asking a server again.
var retryPause = time.Second

// nixConfig asks nix which caches and keys it goes by. For a daemon that does not
// trust this user, the arguments can only leave caches out, but CI usually judges
// for a machine with another one.
func nixConfig(ctx context.Context, opts executeOptions) (nixconf.Sources, error) {
	return nixexec.ConfigSources(ctx, opts.Repo, !isHere(opts.Policy.Toplevel), opts.ExtraArgs, opts.CI || inCI())
}

// onlyNixCanAsk lists the caches nix is configured with that no policy can name
// usefully. Without them, what they have would be recorded in the baseline.
func onlyNixCanAsk(ctx context.Context, opts executeOptions) ([]string, error) {
	sources, err := nixConfig(ctx, opts)
	if err != nil {
		return nil, err
	}
	if !opts.Policy.AcceptFlakeConfig {
		sources.Flake = nil
	}
	return slices.DeleteFunc(nixconf.Without(sources.Effective("").Substituters, append(slices.Clone(opts.Policy.Substituters), opts.Policy.OwnCache)),
		func(s string) bool { return !probe.OffWeb(s) }), nil
}

// newProbe asks caches with the passwords nix has for them.
func newProbe(ctx context.Context, repo string, args []string) *probe.Client {
	return &probe.Client{RetryPause: retryPause, NetrcFile: func() string { return nixexec.NetrcFile(ctx, repo, args) }}
}

// interrupted is the result of a check that was stopped. What it found until
// then is no verdict, because a stopped nix or probe looks like a "no".
var interrupted = gate.Result{Verdict: gate.CannotJudge, Reason: "interrupted"}

// notRun is the result when nix did not get to its end.
func notRun(reason string, err error) (int, gate.Result) {
	res := gate.Result{Verdict: gate.CannotJudge, Reason: reason + err.Error()}
	next := "re-run it."
	var trouble nixexec.Trouble
	switch {
	case errors.Is(err, nixexec.ErrStopped):
		next = gate.MaybeNoMemory
	case errors.As(err, &trouble):
		next, res.Permanent = trouble.Next, trouble.Permanent
	case errors.Is(err, nixexec.ErrUnreadable):
		next, res.Permanent = gate.UnreadableNix, true
	case errors.Is(err, exec.ErrNotFound):
		next = "nix has to be on your PATH."
	}
	if trouble.Why != "" {
		res.Next = next
	}
	res.Stderr = []string{"?? flake-gate: " + res.Reason, "   nothing was judged; " + next}
	fmt.Fprintln(os.Stderr, strings.Join(res.Stderr, "\n"))
	return 2, res
}

// fixTMPDIR makes it mean the same to nix and to checks, which run in another directory.
func fixTMPDIR() {
	tmp := os.Getenv("TMPDIR")
	if strings.Contains(tmp, "..") { // the parent of a symlink is not the one in its path
		if real, err := realPath(tmp); err == nil {
			tmp = real
		}
	}
	if abs, err := filepath.Abs(tmp); err == nil && tmp != "" {
		os.Setenv("TMPDIR", abs)
	}
}

// coldDir creates the directory for a throwaway store. Nix takes none below a symlink,
// and as root it does not build in one below /tmp, or wherever others can write.
func coldDir() (string, error) {
	if euid == 0 && os.Getenv("TMPDIR") == "" {
		for _, parent := range rootOnly {
			if real, err := realPath(parent); err == nil {
				if dir, err := os.MkdirTemp(real, "flake-gate.*"); err == nil {
					return dir, nil
				}
			}
		}
	}
	tmp, err := realPath(os.TempDir())
	if err == nil && strings.Contains(tmp, "?") { // the store would be elsewhere, and never deleted
		err = fmt.Errorf("nix takes the ? in %s for the start of options", tmp)
	}
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(tmp, "flake-gate.*")
}

var (
	euid = os.Geteuid()
	// rootOnly is where only root can write. A container may lack the first two.
	rootOnly = []string{"/var/lib", "/root", "/nix/var/nix"}
)

func inCI() bool { v := os.Getenv("CI"); return v != "" && v != "false" && v != "0" }

// executeGate wires nix/HTTP I/O around gate.Run and prints the gate's
// stdout/stderr contract. It always returns a Result (even a synthesized
// cannot-judge one for an infrastructure failure), since --json is written
// from whatever this returns.
func executeGate(ctx context.Context, opts executeOptions) (int, gate.Result) {
	if info, err := os.Stat(cmp.Or(opts.Repo, ".")); err != nil || !info.IsDir() {
		res := gate.Result{Verdict: gate.CannotJudge, Reason: opts.Repo + " is not a directory", Permanent: true}
		fmt.Fprintf(os.Stderr, "?? flake-gate: %s\n   nothing was judged; correct --repo.\n", res.Reason)
		return 2, res
	}
	// --cold: a throwaway, read-only-after-build store under a temp
	// workdir. Cleanup must never change the exit code (a failing cleanup
	// would replace the real exit status) - so
	// it runs in a defer, after the return value below is already fixed,
	// and never panics past this function.
	store := os.Getenv("FLAKE_GATE_STORE")
	if opts.Cold {
		workdir, err := coldDir()
		if err != nil {
			res := gate.Result{Verdict: gate.CannotJudge, Reason: "there is no place for the throwaway store of --cold: " + err.Error(), Permanent: true}
			fmt.Fprintf(os.Stderr, "?? flake-gate: %s\n   nothing was judged; set TMPDIR to another directory, which you can write to.\n", res.Reason)
			return 2, res
		}
		defer cleanupCold(workdir)
		if store == "" {
			store = filepath.Join(workdir, "store")
			opts.Built = nil // an empty store builds it all again
		}
	}

	substituters := opts.Policy.Substituters
	var subOverride []string
	if opts.WriteBaseline {
		// Own cache excluded: it only proves what a past run pushed, not
		// what a candidate lock will need.
		for _, s := range substituters {
			if !nixconf.SameCache(s, opts.Policy.OwnCache) {
				subOverride = append(subOverride, s)
			}
		}
		substituters = subOverride
		more, err := onlyNixCanAsk(ctx, opts)
		if ctx.Err() != nil {
			return 2, interrupted
		}
		if err != nil {
			return notRun("", err)
		}
		subOverride = append(slices.Clone(subOverride), more...)
	}

	dryRun := nixexec.DryRunOptions{
		Dir: opts.Repo, Toplevel: opts.Policy.Toplevel, Store: store,
		AcceptFlakeConfig:    opts.Policy.AcceptFlakeConfig,
		SubstitutersOverride: subOverride, ExtraArgs: opts.ExtraArgs,
	}
	stderrText, rc, err := nixexec.DryRunPlan(ctx, dryRun)
	if ctx.Err() != nil {
		return 2, interrupted
	}

	plan := nixplan.Parse(stderrText)
	if opts.Built == nil {
		opts.Built = evalBuilds{}
	}
	earlier := opts.Built.open()
	opts.Built.add(plan.EvalBuilds) // first, or a retry would not know of them
	if err != nil {
		return notRun("failed to run nix build --dry-run: ", err)
	}

	if opts.Probe == nil {
		opts.Probe = newProbe(ctx, opts.Repo, opts.ExtraArgs)
	}
	var builtEarlier []string
	if rc == 0 && earlier {
		builtEarlier, err = opts.Built.needed(ctx, dryRun, plan.BuildDrvs(), func(ask []probe.Candidate) map[string]bool {
			has := map[string]bool{}
			for _, r := range opts.Probe.Probe(ctx, ask, substituters) {
				has[r.Drv] = r.Served
			}
			return has
		})
		if err != nil {
			res := gate.Result{Verdict: gate.CannotJudge, Reason: "cannot tell whether this lock needs what nix built to evaluate the last one: " + err.Error(), Permanent: errors.Is(err, errSilent)}
			next := "re-run it."
			if res.Permanent {
				next = gate.UnreadableNix
			}
			res.Stderr = []string{"?? flake-gate: " + res.Reason, "   nothing was judged; " + next}
			fmt.Fprintln(os.Stderr, strings.Join(res.Stderr, "\n"))
			return 2, res
		}
	}

	flake := besideFlake(opts.Repo, opts.Policy.Toplevel)
	baselinePath := opts.Policy.Baseline
	if !filepath.IsAbs(baselinePath) {
		baselinePath = filepath.Join(flake, baselinePath)
	}
	baselineText := ""
	b, err := os.ReadFile(baselinePath)
	noBaseline := errors.Is(err, fs.ErrNotExist)
	if err == nil {
		baselineText = string(b)
	} else if !noBaseline {
		res := gate.Result{Verdict: gate.CannotJudge, Reason: "failed to read the baseline: " + err.Error(), Permanent: true}
		fmt.Fprintln(os.Stderr, "flake-gate:", res.Reason)
		return 2, res
	}

	lockPath := filepath.Join(flake, "flake.lock")
	var agePtr *int
	if age, ok := lockfile.RootNixpkgsAgeDays(lockPath); ok {
		agePtr = &age
	}

	var configErr error // without it, caches and keys would go unchecked
	pol := opts.Policy
	pol.Substituters = substituters // probes and health honor the own-cache exclusion too
	in := gate.Input{
		PlanText: stderrText, NixRC: rc,
		LoadDerivations: func(drvs []string) ([][]byte, error) {
			return nixexec.DerivationShow(ctx, opts.Repo, store, drvs, 300)
		},
		NixConfig: func() (nixconf.Sources, bool) {
			s, err := nixConfig(ctx, opts)
			configErr = err
			if s.NoTrust != "" {
				if store == "" && !slices.Contains(opts.ExtraArgs, "--store") && !opts.CI && !inCI() {
					configErr = errors.New(s.NoTrust)
				} else {
					fmt.Fprintf(os.Stderr, "-- flake-gate: %s. That matters if a switch goes through one.\n", s.NoTrust)
				}
			}
			if strings.Contains(store, "require-sigs=") {
				s.NoSigCheck = "FLAKE_GATE_STORE sets require-sigs"
			}
			return s, err == nil
		},
		Elsewhere: opts.CI || inCI(), BuiltEarlier: builtEarlier,
		Baseline: baseline.Load(baselineText), Policy: pol,
		NixpkgsAgeDays: agePtr, WriteBaseline: opts.WriteBaseline,
		Cold: store != "", NoBaselineFile: noBaseline,
	}
	maxLookups := *opts.Policy.Hydra.MaxLookups
	if opts.WriteBaseline && maxLookups > 0 {
		maxLookups = math.MaxInt // what is not looked up would be tolerated for good
		fmt.Fprintln(os.Stderr, "-- flake-gate: asking Hydra about every package no cache has. This can take a few minutes.")
	}
	result := gate.Run(ctx, opts.Probe, &hydra.Client{
		BaseURL: opts.Policy.Hydra.URL, Jobset: opts.Policy.Hydra.Jobset, MaxLookups: maxLookups,
		CheckCommand: opts.Policy.Commands.HydraCheck, RetryPause: retryPause,
	}, in)
	if ctx.Err() != nil {
		return 2, interrupted
	}
	if configErr != nil {
		return notRun("", configErr)
	}
	if result.Eval != nil {
		err := nixexec.Works(ctx, dryRun)
		if ctx.Err() != nil {
			return 2, interrupted
		}
		if err != nil { // it may only be a consequence of what nix said first
			said := strings.TrimRight(nixconf.WithoutPasswords(stderrText), "\n")
			fmt.Fprintln(os.Stderr, said)
			code, res := notRun("", err)
			res.Stderr = append(strings.Split(said, "\n"), res.Stderr...)
			return code, res
		}
	}

	opts.Built.settle(result.Settled)

	for _, l := range result.Stderr {
		fmt.Fprintln(os.Stderr, l)
	}

	// --write-baseline's "written"/"newly tolerated" lines print BEFORE the
	// normal summary - Result.Summary is only set once gate.Run reaches
	// that final point (never on an early cannot-judge/violation return),
	// so that's exactly the signal for "there is something to write".
	// An empty plan measured nothing, so nothing is written.
	if opts.WriteBaseline && result.Summary != "" && plan.HeaderCount == 0 && result.Counts.Build == 0 {
		result.Verdict, result.Reason, result.Permanent = gate.CannotJudge, "no baseline was written, because everything is built on this machine", true
		fmt.Fprintf(os.Stderr, "?? flake-gate: %s\n   add --cold to measure as if nothing was.\n", result.Reason)
		return 2, result
	} else if opts.WriteBaseline && result.Summary != "" {
		rev, _ := lockfile.RootNixpkgsRev12(lockPath)
		if err := writeBaselineFile(baselinePath, baselineText, result.MeasuredUnserved, opts.Policy, rev); err != nil {
			// Not 0 or 1, which a script would take for a new baseline.
			result.Verdict, result.Reason, result.Permanent = gate.CannotJudge, "the baseline was not written: "+err.Error(), true
			fmt.Fprintf(os.Stderr, "?? flake-gate: %s\n   make sure that this file can be written, or change \"baseline\" in the policy.\n", result.Reason)
			return 2, result
		}
		for _, v := range result.NotMeasured {
			fmt.Printf("   NOT recorded: %s - waiting fixes it (hydra: %s - %s)\n", v.Pname, v.HydraClass, v.HydraDetail)
		}
	}
	if result.Summary != "" {
		fmt.Println(result.Summary)
	}
	return int(result.Verdict), result
}

// cleanupCold restores u+w on directories (a --cold store is read-only after
// use) then removes the workdir, swallowing every
// error - it must never panic or otherwise affect the exit code already
// returned by executeGate.
func cleanupCold(workdir string) {
	defer func() { _ = recover() }()
	_ = filepath.WalkDir(workdir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() { // a symlink may lead out of here, and Chmod follows it
			return nil //nolint:nilerr // best-effort cleanup, never propagates
		}
		info, err := d.Info()
		if err == nil {
			_ = os.Chmod(p, info.Mode()|0o200)
		}
		return nil
	})
	_ = os.RemoveAll(workdir)
}

// writeText is replaced by tests that need a full disk.
var writeText = func(path, text string) error { return os.WriteFile(path, []byte(text), 0o644) }

// writeBaselineFile merges and writes the baseline file, then prints the
// "written"/"newly tolerated" lines (plain stdout, not stderr).
func writeBaselineFile(path, existingText string, measured []string, pol policy.Compiled, rev string) error {
	isBlocked := func(p string) bool { _, blocked := policy.MatchBlock(pol.Block, p); return blocked }
	kept, added := baseline.Merge(existingText, measured, isBlocked)
	text := baseline.Render(baseline.Header(time.Now().UTC().Format("2006-01-02"), rev, cmp.Or(pol.Regenerate, pol.Commands.WriteBaseline)), kept)
	_, missing := os.Stat(path)
	if err := writeText(path, text); err != nil {
		// Half a name could tolerate another package.
		if now, readErr := os.ReadFile(path); errors.Is(missing, fs.ErrNotExist) && readErr == nil {
			if real, err := filepath.EvalSymlinks(path); err == nil {
				_ = os.Remove(real)
			}
		} else if string(now) != existingText && writeText(path, existingText) != nil {
			err = fmt.Errorf("%w, and what is left of it is not complete", err)
		}
		return err
	}
	fmt.Printf(">> flake-gate: baseline written to %s (%d pnames, merged).\n", path, len(kept))
	if len(added) > 0 {
		fmt.Printf("   newly tolerated (REVIEW each - it will compile at switch unheld): %s\n", gate.JoinTrailingSpace(added))
	}
	return nil
}

type jsonResult struct {
	Verdict       string          `json:"verdict"`
	ExitCode      int             `json:"exitCode"`
	Reason        string          `json:"reason"`
	Permanent     bool            `json:"permanent"` // a cannot-judge no re-run will clear
	Eval          *jsonEval       `json:"eval"`      // null unless evaluation failed
	Counts        jsonCounts      `json:"counts"`
	Violations    []jsonViolation `json:"violations"`
	I686OverCap   bool            `json:"i686OverCap"`
	Trivial       []string        `json:"trivial"`
	I686Tolerated []string        `json:"i686Tolerated"`
	Tolerated     []string        `json:"tolerated"`
	Health        []jsonHealth    `json:"health"`
}

type jsonEval struct {
	Class  string `json:"class"`
	Detail string `json:"detail"`
	Option string `json:"option"`
	Next   string `json:"next"`
}

type jsonCounts struct {
	Fetched         int `json:"fetched"`
	Build           int `json:"build"`
	LocalPolicy     int `json:"localPolicy"`
	FOD             int `json:"fod"`
	Served          int `json:"served"`
	ConfigArtifacts int `json:"configArtifacts"`
	Trivial         int `json:"trivial"`
	I686Tolerated   int `json:"i686Tolerated"`
	Tolerated       int `json:"tolerated"`
	Violations      int `json:"violations"`
}

type jsonViolation struct {
	Pname       string `json:"pname"`
	Drv         string `json:"drv"`
	Out         string `json:"out"`
	System      string `json:"system"`
	Kind        string `json:"kind"`
	Hint        string `json:"hint"`
	HydraClass  string `json:"hydraClass"`
	HydraDetail string `json:"hydraDetail"`
	DuringEval  bool   `json:"duringEval"` // built to evaluate the flake, so not in nix's plan
}

type jsonHealth struct {
	URL    string `json:"url"`
	Up     bool   `json:"up"`
	Status string `json:"status"`
}

func verdictString(v gate.Verdict) string {
	switch v {
	case gate.Pass:
		return "pass"
	case gate.Violation:
		return "fail"
	default:
		return "cannot-judge"
	}
}

func writeJSONResult(path string, exitCode int, result gate.Result) error {
	out := jsonResult{
		Verdict: verdictString(result.Verdict), ExitCode: exitCode, Reason: result.Reason, Permanent: result.Permanent,
		Counts: jsonCounts{
			Fetched: result.Counts.Fetched, Build: result.Counts.Build, LocalPolicy: result.Counts.LocalPolicy,
			FOD: result.Counts.FOD, Served: result.Counts.Served, ConfigArtifacts: result.Counts.ConfigArtifacts,
			Trivial: result.Counts.Trivial, I686Tolerated: result.Counts.I686Tolerated,
			Tolerated: result.Counts.Tolerated, Violations: result.Counts.Violations,
		},
		I686OverCap: result.I686OverCap,
		// Empty slices, never null: a consumer should not have to
		// special-case "no rows" vs "field omitted".
		Violations:    []jsonViolation{},
		Trivial:       nonNil(result.Trivial),
		I686Tolerated: nonNil(result.I686Names),
		Tolerated:     nonNil(result.Tolerated),
		Health:        []jsonHealth{},
	}
	if e := result.Eval; e != nil {
		out.Eval = &jsonEval{Class: e.Class, Detail: e.Detail, Option: e.Option, Next: e.Next}
	}
	for _, v := range result.Violations {
		out.Violations = append(out.Violations, jsonViolation{
			Pname: v.Pname, Drv: v.Drv, Out: v.Out, System: v.System, Kind: v.Kind,
			Hint: v.Hint, HydraClass: v.HydraClass, HydraDetail: v.HydraDetail, DuringEval: v.DuringEval,
		})
	}
	for _, h := range result.Health {
		out.Health = append(out.Health, jsonHealth{URL: nixconf.Shown(h.Sub), Up: h.Up, Status: h.Code})
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, data)
}

func nonNil(ss []string) []string {
	if ss == nil {
		return []string{}
	}
	return ss
}

func writeFile(path string, data []byte) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(data)
	return err
}
