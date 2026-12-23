package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/phycoforce/flake-gate/internal/gate"
	"github.com/phycoforce/flake-gate/internal/lockfile"
	"github.com/phycoforce/flake-gate/internal/nixconf"
	"github.com/phycoforce/flake-gate/internal/nixexec"
	"github.com/phycoforce/flake-gate/internal/policy"
	"github.com/phycoforce/flake-gate/internal/probe"
	"github.com/phycoforce/flake-gate/internal/update"
	"github.com/phycoforce/flake-gate/internal/workspace"
)

type updateArgs struct {
	CI         bool
	Build      bool
	PolicyPath string
	Repo       string
	Out        string
	Wait       time.Duration
	Inputs     []string
}

func parseUpdateArgs(args []string, errOut io.Writer) (updateArgs, error) {
	fset := flag.NewFlagSet("update", flag.ContinueOnError)
	fset.SetOutput(errOut)
	fset.Usage = func() {
		fmt.Fprintln(errOut, "usage: flake-gate update [flags] [input ...]   (default: every input)")
		fset.PrintDefaults()
	}
	var a updateArgs
	fset.BoolVar(&a.CI, "ci", false, "also run the policy's ciOnly checks, and write flake-update-summary.md, commit-message.txt and $GITHUB_OUTPUT")
	fset.BoolVar(&a.Build, "build", false, "really build the system before accepting the new lock")
	fset.StringVar(&a.PolicyPath, "policy", "", "policy JSON path (default: $FLAKE_GATE_POLICY)")
	fset.StringVar(&a.Repo, "repo", ".", "directory of the flake, or one below it, inside a git repository")
	fset.StringVar(&a.Out, "out", os.Getenv("RUNNER_TEMP"), "directory for the --ci files (default: $RUNNER_TEMP)")
	fset.DurationVar(&a.Wait, "wait", -1, "how long to wait in total for outages to pass before exiting 2 (default: 15m with --ci, otherwise 0)")
	if err := fset.Parse(args); err != nil {
		return updateArgs{}, err
	}
	if a.Wait < 0 {
		a.Wait = 0
		if a.CI {
			a.Wait = 15 * time.Minute
		}
	}
	a.Inputs = fset.Args()
	if a.CI && a.Out == "" {
		return updateArgs{}, errors.New("--ci needs --out DIR or $RUNNER_TEMP")
	}
	return a, nil
}

// runUpdate exits 0 when done (holds included), 1 when the run broke, and 2
// when nothing could be judged. The repository only changes on 0, unless
// reporting that change is what broke.
func runUpdate(args []string) int {
	a, err := parseUpdateArgs(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "flake-gate:", err)
		return 1
	}
	pol, err := loadPolicy(a.PolicyPath, a.Repo)
	if err != nil {
		fmt.Fprintln(os.Stderr, "flake-gate:", err)
		return 1
	}
	ctx, stop := untilStopped()
	defer stop()
	code, err := executeUpdate(ctx, a, pol)
	if s := (stopped{}); err != nil && errors.As(context.Cause(ctx), &s) {
		if !errors.Is(err, context.Canceled) {
			fmt.Fprintf(os.Stderr, "!! flake-update: %v\n", err)
		}
		return s.die()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "!! flake-update: %v\n", err)
		return 1
	}
	return code
}

func executeUpdate(ctx context.Context, a updateArgs, pol policy.Compiled) (int, error) {
	if !isHere(pol.Toplevel) {
		return 1, fmt.Errorf("the toplevel %q is not the flake in the current directory, so update would judge that one instead of its copy - write it as .#attribute or .?submodules=1#attribute", pol.Toplevel)
	}
	flake := nixexec.FlakeDir(a.Repo)
	if flake == "" {
		return 1, fmt.Errorf("there is no flake.nix in %s, or above it in the same git repository", cmp.Or(a.Repo, "."))
	}
	a.Repo = flake
	// A git hook exports these, and they would point every git and nix call
	// made in the scratch copy back at the real repository.
	for _, name := range []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
	} {
		os.Unsetenv(name)
	}
	// Children run in the scratch copy, where a relative TMPDIR is elsewhere.
	if tmp := os.Getenv("TMPDIR"); tmp != "" {
		if abs, err := filepath.Abs(tmp); err == nil {
			os.Setenv("TMPDIR", abs)
		}
	}
	if !a.CI {
		borrowGitHubToken(ctx)
	} else if err := checkWritable(a.Out, os.Getenv("GITHUB_OUTPUT")); err != nil {
		return 1, err
	}
	// The real file, tracked or not: the scratch copy only has tracked ones.
	if !filepath.IsAbs(pol.Baseline) {
		repo, err := realPath(a.Repo)
		if err != nil {
			return 1, err
		}
		pol.Baseline = filepath.Join(repo, pol.Baseline)
	}
	scratch, err := workspace.New(ctx, a.Repo)
	if err != nil {
		return 1, err
	}
	defer scratch.Close()
	c := &candidate{Scratch: scratch, pol: pol, ci: a.CI, patience: newPatience(a.Wait), probe: newProbe(ctx, scratch.Dir, nil), built: evalBuilds{}}
	pins, err := c.Pins()
	if errors.Is(err, fs.ErrNotExist) {
		return 1, fmt.Errorf("flake.lock is missing or not tracked by git - run: %snix flake lock && git add flake.lock", goTo(a.Repo))
	}
	if err != nil {
		return 1, err
	}
	if len(scratch.Absent) > 0 {
		if err := c.readableOnceChanged(ctx, a.Repo); err != nil {
			return 1, err
		}
	}
	targets, err := selectInputs(pins, a.Inputs)
	if err != nil {
		return 1, err
	}

	res, err := update.Run(ctx, c, targets, func(format string, args ...any) { fmt.Printf(format+"\n", args...) })
	if err != nil {
		return 1, err
	}
	if j := res.CannotJudge; j != nil {
		fmt.Fprintf(os.Stderr, "?? flake-update: cannot judge - %s\n", j.Explain())
		if a.CI {
			fmt.Printf("::error title=flake-update cannot judge::%s\n", j.Explain())
			return 2, os.WriteFile(filepath.Join(a.Out, "flake-update-summary.md"), []byte(j.CannotJudgeSummary()), 0o644)
		}
		return 2, nil
	}

	if err := scratch.Restore(); err != nil {
		return 1, err
	}
	before, err := scratch.Original("flake.lock")
	if err != nil {
		return 1, err
	}
	after, err := os.ReadFile(filepath.Join(scratch.Dir, "flake.lock"))
	if err != nil {
		return 1, err
	}
	// Not "was anything kept": a tip can move back to where it started.
	changed := !bytes.Equal(before, after)
	var diff, written []string
	if changed {
		if a.Build {
			fmt.Println(">> flake-update: real build (requested with --build)")
			if err := nixexec.BuildToplevel(ctx, scratch.Dir, pol.Toplevel, pol.AcceptFlakeConfig); err != nil {
				if ctx.Err() != nil {
					return 1, ctx.Err()
				}
				if errors.Is(err, nixexec.ErrStopped) {
					return 1, fmt.Errorf("%w while it built the system, so the new lock was not kept - run it again", err)
				}
				return 1, fmt.Errorf("the system was not built, so the new lock was not kept: %w", err)
			}
		}
		if diff, err = lockfile.Diff(before, after); err != nil {
			return 1, err
		}
		if written, err = scratch.WriteBack(); err != nil {
			return 1, err
		}
	}

	state := "unchanged"
	if changed {
		state = "changed"
	}
	fmt.Printf("\n>> flake-update result (lock %s):\n%s", state, res.Table())
	if res.CurrentFails != "" {
		fmt.Printf("\n?? flake-update: the current lock fails the same check, so these holds may not be the inputs' fault: %s\n", res.CurrentFails)
	}
	if others := slices.DeleteFunc(written, func(f string) bool { return filepath.Base(f) == "flake.lock" }); len(others) > 0 {
		fmt.Printf("\n>> also written by your checks, commit it with the lock: %s\n", strings.Join(others, ", "))
	}
	if changed {
		fmt.Print("\n>> gated: everything non-trivial in the new lock is substitutable.\n")
		if !a.Build {
			fmt.Println(">> NOT built locally - tolerated derivations (see gate output) compile at switch time.")
		}
	}
	if a.CI {
		return 0, writeCIFiles(a.Out, os.Getenv("GITHUB_OUTPUT"), res, changed, diff, pol.Update.CommitSubject)
	}
	return 0, nil
}

// checkWritable finds a bad --out before the work, not after it.
func checkWritable(dir, githubOutput string) error {
	f, err := os.CreateTemp(dir, ".flake-update-*")
	if err != nil {
		return err
	}
	f.Close()
	os.Remove(f.Name())
	if githubOutput == "" {
		return nil
	}
	f, err = os.OpenFile(githubOutput, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return f.Close()
}

func writeCIFiles(dir, githubOutput string, res update.Result, changed bool, diff []string, subject string) error {
	if err := os.WriteFile(filepath.Join(dir, "flake-update-summary.md"), []byte(res.Summary(diff)), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "commit-message.txt"), []byte(res.CommitMessage(subject)), 0o644); err != nil {
		return err
	}
	if githubOutput == "" {
		return nil
	}
	f, err := os.OpenFile(githubOutput, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "changed=%t\nheld=%d\n", changed, len(res.Held()))
	return err
}

var inputName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

// selectInputs checks requested names against the lock: nix only warns about
// an unknown input, and a name from a CI form must never pass for a flag.
func selectInputs(pins map[string]string, requested []string) ([]string, error) {
	if len(requested) == 0 {
		return slices.Sorted(maps.Keys(pins)), nil
	}
	var out []string
	for _, name := range requested {
		if !inputName.MatchString(name) {
			return nil, fmt.Errorf("invalid input name: %q", name)
		}
		if _, ok := pins[name]; !ok {
			fmt.Fprintf(os.Stderr, "flake-update: %q is not a root input with a lock entry of its own - skipping.\n", name)
		} else if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no valid inputs requested")
	}
	return out, nil
}

// borrowGitHubToken lends gh's token to nix. Anonymous API use is capped at 60
// requests an hour, and past it nix keeps the old rev and still exits 0.
func borrowGitHubToken(ctx context.Context) {
	out, err := exec.CommandContext(ctx, "gh", "auth", "token").Output()
	token := strings.TrimSpace(string(out))
	if err != nil || token == "" {
		return
	}
	// Added, and last: this keeps every token the user has, for github.com too.
	os.Setenv("NIX_CONFIG", os.Getenv("NIX_CONFIG")+"\nextra-access-tokens = github.com="+token)
}

// candidate is the scratch copy together with how to bump and judge it.
type candidate struct {
	*workspace.Scratch
	pol      policy.Compiled
	ci       bool
	patience *patience
	probe    *probe.Client
	built    evalBuilds
}

func (c *candidate) Pins() (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(c.Dir, "flake.lock"))
	if err != nil {
		return nil, err
	}
	return lockfile.Pins(data)
}

// readableOnceChanged finds out before any input takes the blame whether nix
// needs the submodules that are not checked out. It fetches those of a clean
// tree itself, but wants all of them there once flake.lock has changed.
func (c *candidate) readableOnceChanged(ctx context.Context, repo string) error {
	names := strings.Join(c.Absent, ", ")
	fmt.Printf(">> flake-update: not checked out: the submodule %s\n", names)
	lock, err := os.OpenFile(filepath.Join(c.Dir, "flake.lock"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = lock.WriteString("\n")
	if err := errors.Join(err, lock.Close()); err != nil {
		return err
	}
	var off nixexec.FeatureOff
	if err := nixexec.FlakeMetadata(ctx, c.Dir, c.pol.Toplevel, c.pol.AcceptFlakeConfig); errors.Is(err, nixexec.ErrStopped) {
		return err
	} else if err != nil && !errors.As(err, &off) { // the first update will say that
		return fmt.Errorf("nix cannot read this flake with a changed flake.lock while a submodule is not checked out (%s) - run: %sgit submodule update --init --recursive\n%w", names, goTo(repo), err)
	}
	return c.Restore()
}

// isHere reports whether a flake reference means the working tree of the
// current directory. Only then does it mean the scratch copy when nix runs
// there.
func isHere(toplevel string) bool {
	ref, _, _ := strings.Cut(toplevel, "#")
	ref, query, _ := strings.Cut(ref, "?")
	for _, scheme := range []string{"path:", "git+file:"} {
		if rest, ok := strings.CutPrefix(ref, scheme); ok {
			ref = cmp.Or(rest, "/") // that is what nix makes of nothing
		}
	}
	params, err := url.ParseQuery(query)
	// Any name leads away, even with a ".." after it: it may be a symlink.
	away := path.IsAbs(ref) || slices.ContainsFunc(strings.Split(ref, "/"), func(part string) bool { return part != "" && part != "." })
	return err == nil && !away && !params.Has("dir") && !params.Has("ref") && !params.Has("rev")
}

var (
	// GitHub also says 403 when it refuses for good, so the words decide.
	rateLimit = regexp.MustCompile(`(?i)rate limit|unable to download 'https://api\.github\.com/[^']*': HTTP error 429`)
	errorLine = regexp.MustCompile(`(?m)^\s*error: .*$`)
	// Nix goes on with what it fetched last time, and exits 0.
	oldCopy = regexp.MustCompile(`using cached version|could not update local clone`)
)

func (c *candidate) Bump(ctx context.Context, inputs []string) error {
	out, err := nixexec.FlakeUpdate(ctx, c.Dir, c.pol.Toplevel, inputs, c.pol.AcceptFlakeConfig, os.Stderr)
	switch {
	case rateLimit.MatchString(out):
		return update.ErrRateLimited
	case err == nil && oldCopy.MatchString(out):
		return errors.New("nix could not reach it and used an old copy")
	case err != nil:
		if said := errorLine.FindAllString(out, -1); len(said) > 0 {
			return fmt.Errorf("%w, %s", err, nixconf.WithoutPasswords(strings.TrimSpace(said[len(said)-1])))
		}
	}
	return err
}

// Readable fails if nix cannot make sense of the flake as it is, which no
// input is to blame for.
func (c *candidate) Readable(ctx context.Context) error {
	return nixexec.FlakeMetadata(ctx, c.Dir, c.pol.Toplevel, c.pol.AcceptFlakeConfig)
}

func (c *candidate) Judge(ctx context.Context, label string) (update.Judgement, error) {
	fmt.Printf(">> gate [%s]: flake-gate\n", label)
	j := c.gate(ctx, label)
	if j.Verdict != gate.Pass {
		return j, nil
	}
	judged, err := c.State()
	if err != nil {
		return j, err
	}
	for _, check := range c.pol.Update.Checks {
		if check.CIOnly && !c.ci {
			continue
		}
		fmt.Printf(">> gate [%s]: %s\n", label, check.Name)
		cmd := exec.CommandContext(ctx, "sh", "-c", check.Run)
		cmd.Dir = c.Dir
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		// Its own group, so stopping it also stops what sh started.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		if err := cmd.Run(); err != nil {
			if j.Verdict == gate.Violation || j.Killed { // what an earlier check wrote is the better reason
				j.ByAccident = true
				return j, nil
			}
			return update.Judgement{Verdict: gate.Violation, Reason: check.Name + " failed", ByAccident: true}, nil
		}
		// A check may regenerate files, or make nix lock an input again. That is
		// what gets saved, so that is what has to pass. The next check may build
		// what it imports, but may also complete it, so go on either way.
		after, err := c.State()
		if err != nil {
			return j, err
		}
		if after == judged {
			continue
		}
		judged = after
		fmt.Printf(">> gate [%s]: flake-gate again, a check changed files\n", label)
		if err := c.Staged(func() { j = c.gate(ctx, label) }); err != nil {
			return j, err
		}
	}
	return j, nil
}

// gate runs flake-gate check on the candidate.
func (c *candidate) gate(ctx context.Context, label string) update.Judgement {
	_, res := c.patience.judge(ctx, executeOptions{Repo: c.Dir, Policy: c.pol, Probe: c.probe, Built: c.built, CI: c.ci})
	j := update.Judgement{Verdict: res.Verdict}
	if res.Refused != "" && label != update.CurrentLock {
		// The other inputs may not need that cache.
		return update.Judgement{Verdict: gate.Violation, Reason: "signed with a key nix does not trust: " + res.Refused + " - see the run log"}
	}
	if res.CannotBuild && label != update.CurrentLock {
		// The other inputs may not need a build to evaluate.
		return update.Judgement{Verdict: gate.Violation, Reason: res.Reason + " - see the run log", ByAccident: !res.Permanent}
	}
	if res.Killed != "" && label != update.CurrentLock {
		// The other inputs may not need that package.
		return update.Judgement{Verdict: gate.Violation, Reason: "the build of " + res.Killed + " was killed, and nix needs it to evaluate - maybe for lack of memory; tried again next time", ByAccident: true}
	}
	switch res.Verdict {
	case gate.CannotJudge:
		j.Reason, j.Permanent, j.Log = res.Reason, res.Permanent, res.Stderr
		// Whichever of its calls that was.
		j.Killed = res.Killed != "" || res.CannotBuild || strings.Contains(res.Reason, nixexec.ErrStopped.Error())
		if res.CannotBuild && !res.Permanent {
			j.Next = res.Next
		}
		for _, h := range res.Health {
			if !h.Up {
				j.Down = append(j.Down, fmt.Sprintf("%s (%s)", nixconf.Shown(h.Sub), h.Code))
			}
		}
	case gate.Violation:
		j.Reason = update.HoldReason(res, c.pol.Policy)
	}
	return j
}
