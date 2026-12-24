// Package gate orchestrates the gate's decision: parse the dry-run
// plan, classify every BUILD derivation, probe the survivors, and apply
// policy (BLOCK / config-artifact / kmod / trivial / i686 / baseline) to
// whatever is left unserved. Run is a pure function of already-captured
// nix output, so it is table-driven-testable without a nix daemon.
package gate

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/phycoforce/flake-gate/internal/baseline"
	"github.com/phycoforce/flake-gate/internal/classify"
	"github.com/phycoforce/flake-gate/internal/hydra"
	"github.com/phycoforce/flake-gate/internal/nixconf"
	"github.com/phycoforce/flake-gate/internal/nixplan"
	"github.com/phycoforce/flake-gate/internal/policy"
	"github.com/phycoforce/flake-gate/internal/probe"
)

// Verdict is the gate's 0/1/2 exit-code contract.
type Verdict = nixplan.Verdict

const (
	Pass        = nixplan.Pass
	Violation   = nixplan.Violation
	CannotJudge = nixplan.CannotJudge
)

// ViolationRow is one row that failed policy, or couldn't be judged at all
// (Kind "unprobeable").
type ViolationRow struct {
	Pname       string
	Drv         string
	Out         string
	System      string
	Kind        string // "blocked" | "new" | "unprobeable"
	Hint        string // set when Kind == "blocked"
	HydraClass  string // set when Kind is "blocked" or "new"
	HydraDetail string
	DuringEval  bool // nix built it to evaluate, so its plan does not list it
}

// Counts mirrors the summary line's tallies, kept structured for --json.
type Counts struct {
	Fetched         int
	Build           int
	LocalPolicy     int
	FOD             int
	Served          int
	ConfigArtifacts int
	Trivial         int
	I686Tolerated   int
	Tolerated       int
	Violations      int
}

// Result is everything a caller needs to print the gate's stdout/
// stderr, set its exit code, and fill --json.
type Result struct {
	Verdict     Verdict
	Reason      string             // headline cannot-judge/violation reason, "" on a clean pass
	Eval        *nixplan.EvalCause // set only when evaluation itself failed
	Permanent   bool               // a cannot-judge that no re-run will clear
	Refused     string             // set if the reason is packages signed with a key nix does not trust
	Killed      string             // set if the reason is a package that was killed while evaluation built it
	CannotBuild bool               // set if the reason is that nix cannot build or read what evaluation needs, here or now
	NoSource    bool               // set if the reason is an outage, but not of a cache
	Next        string             // what to do about that
	Summary     string             // the one ">> flake-gate: ..." line (empty on early exits)
	Stderr      []string
	Violations  []ViolationRow
	Health      []probe.Health
	Counts      Counts
	I686OverCap bool
	Trivial     []string
	I686Names   []string
	Tolerated   []string
	// MeasuredUnserved is every non-i686, non-block, non-trivial unserved
	// pname - the --write-baseline input,
	// always populated so a caller can write a baseline regardless of mode.
	MeasuredUnserved []string
	// NotMeasured are unserved rows --write-baseline leaves out: Hydra failed
	// to build them or is not done, so waiting fixes them.
	NotMeasured []ViolationRow
	// Settled are builds of evaluation that no later lock of this run has to be
	// judged for again.
	Settled []string
}

// Input bundles everything the gate reads from its environment, nix, and
// disk.
type Input struct {
	PlanText           string
	NixRC              int
	DerivationShowDocs [][]byte
	// LoadDerivations, when set, replaces DerivationShowDocs and runs only once the
	// plan passed the cheap guards (the max-builds cap must fail fast offline).
	LoadDerivations func(drvs []string) ([][]byte, error)
	// NixConfig returns what decides which caches and keys nix goes by. ok is
	// false when nix does not say. The checks that need it are skipped then, so
	// the caller must not go by the verdict.
	NixConfig func() (nixconf.Sources, bool)
	// Elsewhere: the system is for another machine, so the caches nix uses on
	// this one say little about it.
	Elsewhere bool
	Baseline  baseline.Baseline
	Policy    policy.Compiled // env overrides already applied
	// BuiltEarlier are derivations this lock needs that nix built while it
	// evaluated another one in this run. It does not say so again.
	BuiltEarlier   []string
	NixpkgsAgeDays *int // optional, only for the empty-plan message
	WriteBaseline  bool
	Cold           bool // planned against an empty store
	NoBaselineFile bool
}

// Run executes the gate against already-captured nix output.
func Run(ctx context.Context, probeClient *probe.Client, hydraClient *hydra.Client, in Input) Result {
	maxBuilds := in.Policy.MaxBuilds
	maxI686 := *in.Policy.MaxI686

	in.PlanText = nixconf.WithoutPasswords(in.PlanText) // much of it is printed
	nixConfig := sync.OnceValues(func() (nixconf.Sources, bool) {
		if in.WriteBaseline || in.NixConfig == nil { // a baseline run hands nix its substituters explicitly
			return nixconf.Sources{}, false
		}
		return in.NixConfig()
	})
	logins := logins{client: probeClient, sources: nixConfig, cold: in.Cold}

	// Probed once, before any verdict.
	health := probeClient.CheckHealth(ctx, in.Policy.Substituters)

	turnedAway := func(address string) string { return logins.fix(ctx, address, "nix-cache-info") }
	net := nixplan.CheckDegradedNetwork(in.PlanText, in.NixRC)
	if in.NixRC != 0 {
		if net.NoPassword != "" {
			if fix := logins.fix(ctx, net.NoPassword, net.NoPasswordFor); fix != "" {
				return cannotEverJudge(net.Reason, fix, health)
			}
			return cannotJudge(net.Reason, nil, health)
		}
		if !net.CannotJudge {
			net = in.failedDownload(net)
		}
		if net.NotOwned != "" {
			if real, err := filepath.EvalSymlinks(net.NotOwned); err == nil {
				net.NotOwned = real // git goes by nothing else
			}
			res := cannotEverJudge(net.Reason, "if you trust it, run: git config --global --add safe.directory "+Quote(net.NotOwned), health)
			res.CannotBuild = true
			return res
		}
		if net.NoNamespaces || net.NotStarted != "" || net.Files || net.Damaged {
			// Maybe nix only has to build it because of an outage.
			o := outageOf(net, health, turnedAway)
			down := o.any && !o.lasts
			conf := "nix.conf"
			if in.Policy.AcceptFlakeConfig {
				conf = "nix.conf or the flake's nixConfig"
			}
			advice := "allow user namespaces where nix builds. On Ubuntu: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0"
			switch {
			case down:
				advice = o.advice
			case net.Damaged:
				advice = "re-run it. If that does not help, look at what nix says about the download, or delete ~/.cache/nix, where it may have kept half of it."
			case net.Files && in.Cold:
				advice = "make sure that the disk has room, and that nix can write to its own files, such as ~/.cache/nix. To put the empty store on another disk, set TMPDIR."
			case net.Files:
				advice = "make sure that the disk has room, and that nix can write to its own files, such as ~/.cache/nix."
			case net.Setting == "build-dir" && in.Cold:
				advice = "set TMPDIR to a directory that is not inside one others can write to, such as /root. If build-dir is set in nix.conf, the same goes for that."
			case net.Setting == "build-dir":
				advice = "set build-dir in the nix.conf there to a directory that is not inside one others can write to, or leave it out."
			case net.Setting == "max-jobs" && net.Forbidden:
				advice = "let a machine build it: set max-jobs to 1 or more in " + conf + ", or add a machine to builders that has the system and the features nix asks for."
			case net.Setting == "max-jobs":
				advice = "re-run it once the remote builder answers. Above, nix says why it did not."
			case net.Setting == "hook":
				advice = "re-run it. If that does not help, correct that hook, or take it out of " + conf + "."
			case net.Setting == "builders":
				advice = "correct builders in " + conf + ", or the file it names."
			case net.Setting != "":
				advice = "correct " + net.Setting + " in the nix.conf there, or add these users."
			case net.Forbidden:
				advice = "allow all that nix's sandbox needs where nix builds. In a systemd service, ProtectHostname=, PrivateDevices=, RestrictNamespaces= and SystemCallFilter= may forbid some of it."
			case net.NotStarted != "":
				advice = "re-run it. If that does not help, there may be too many processes, not enough memory, or a limit on namespaces, such as sysctl user.max_net_namespaces. In a systemd service, RestrictNamespaces= and SystemCallFilter= may be the reason."
			case !in.Cold: // the daemon has them, except in a container
				advice = "allow namespaces where nix builds, or set sandbox-fallback = true in the nix.conf there."
			}
			if in.Cold && !in.WriteBaseline && !net.Damaged { // a baseline needs the empty store
				advice = "run this without --cold, or " + advice
			}
			res := appendCannotJudge(Result{Stderr: splitLines(in.PlanText)}, net.Reason, net.Evidence, health, advice)
			res.Permanent, res.CannotBuild, res.Next = !down && (net.NoNamespaces || net.Forbidden), !down, advice
			return res
		}
		if net.Killed != "" {
			res := appendCannotJudge(Result{Stderr: splitLines(in.PlanText)}, net.Reason, nil, health, MaybeNoMemory)
			res.Killed = pathNames([]string{net.Killed})
			return res
		}
		if net.CannotJudge {
			res := cannotJudge(net.Reason, net.Evidence, health)
			res.NoSource = net.OnlySources && !slices.ContainsFunc(health, func(h probe.Health) bool { return !h.Up && h.Fix == "" })
			return res
		}
		cause := nixplan.ClassifyEvalFailure(in.PlanText)
		stderr := append(splitLines(in.PlanText), "!! flake-gate: evaluation failed (see above).")
		return Result{
			Verdict: Violation,
			Reason:  "evaluation failed: " + cause.Class,
			Eval:    &cause,
			Stderr:  append(stderr, cause.Lines()...),
			Health:  health,
		}
	}
	if net.CannotJudge {
		return cannotJudge(net.Reason, net.Evidence, health)
	}
	// An unreachable cache only matters if something is missing that it may
	// have. Everything else in the plan was found without it.
	outage := outageOf(net, health, turnedAway)

	plan := nixplan.Parse(in.PlanText)

	if plan.HeaderCount == 0 && in.Cold {
		return cannotEverJudge("nix printed no plan this gate recognizes", UnreadableNix, health)
	}
	if len(plan.Unread) > 0 {
		res := cannotEverJudge("nix printed a plan this gate cannot fully read", UnreadableNix, health)
		res.Stderr = append(plan.Unread[:min(len(plan.Unread), 15)], res.Stderr...)
		return res
	}
	evalBuilds := policy.SortedPnames(slices.Concat(plan.EvalBuilds, in.BuiltEarlier))
	if plan.HeaderCount == 0 && len(evalBuilds) == 0 {
		// Both lines belong on stdout (Summary), never Stderr.
		detail := "   (this is NOT substituter health"
		if in.NixpkgsAgeDays != nil {
			detail += fmt.Sprintf("; lock is %dd old - probe a candidate with: %s)", *in.NixpkgsAgeDays, in.Policy.Commands.CheckTip)
		} else {
			detail += ")"
		}
		msg := ">> flake-gate: plan is empty - closure already realized locally; nothing to prove."
		return Result{Verdict: Pass, Summary: msg + "\n" + detail, Health: health}
	}

	sources, configKnown := nixConfig()
	config := sources.Effective(in.PlanText)
	var unused []string
	if configKnown && nixplan.IgnoredFlakeSubstituters(in.PlanText) {
		unused = nixconf.Without(in.Policy.Substituters, config.Substituters)
	}

	hasUnknown := plan.UnknownCount > 0
	if plan.HeaderCount > 0 && plan.BuildCount == 0 && plan.FetchCount == 0 && !hasUnknown {
		res := cannotEverJudge("plan headers present but no records were recognized", UnreadableNix, health)
		res.Stderr = append(planExcerpt(in.PlanText, 15), res.Stderr...)
		return res
	}
	if hasUnknown && outage.any {
		return outage.cannotJudge(Result{}, "nix cannot build or fetch some paths, but a cache was unreachable", net.Evidence, health)
	}
	if hasUnknown {
		lines := []string{"!! flake-gate: nix does not know how to build these paths (no deriver, no substituter) - and --dry-run still exits 0 on this:"}
		for _, p := range plan.UnknownPaths() {
			lines = append(lines, "   "+p)
		}
		return Result{Verdict: Violation, Reason: "nix does not know how to build these paths", Stderr: lines, Health: health}
	}

	// What evaluation built is as local as what a switch still has to build.
	buildDrvs := policy.SortedPnames(slices.Concat(plan.BuildDrvs(), evalBuilds))
	bootstrap := slices.ContainsFunc(buildDrvs, func(drv string) bool {
		return strings.Contains(drv, "stage0-posix") || strings.Contains(drv, "bootstrap-tools")
	})
	if len(buildDrvs) > maxBuilds || bootstrap {
		if len(unused) > 0 {
			return ignoredSubstituters(fmt.Sprintf("%d derivations to build", len(buildDrvs)), unused, sources, health)
		}
		if !outage.any {
			outage.advice = "check that nix uses these caches. If you expect that many builds, raise maxBuilds in the policy."
		}
		return outage.cannotJudge(Result{}, fmt.Sprintf(
			"%d derivations to build (cap %d) or bootstrap seeds present - what 'no substituter reachable' looks like, not what 'upstream broke' looks like",
			len(buildDrvs), maxBuilds), nil, health)
	}

	docs := in.DerivationShowDocs
	if in.LoadDerivations != nil {
		// A failed show is infrastructure: cannot judge, never a blamed input.
		loaded, err := in.LoadDerivations(buildDrvs)
		if err != nil {
			return cannotJudge("nix derivation show failed: "+err.Error(), nil, health)
		}
		docs = loaded
	}
	derivs, err := classify.Parse(docs...)
	if err != nil {
		return cannotEverJudge("nix derivation show output did not decode: "+err.Error(), UnreadableNix, health)
	}
	// Which output evaluation wanted of a build is not known.
	rows := classify.Classify(derivs, evalBuilds...)
	if len(rows) != len(buildDrvs) {
		return cannotEverJudge(fmt.Sprintf(
			"classified %d of %d build derivations - nix derivation show schema drift? Cannot judge an unexamined plan.",
			len(rows), len(buildDrvs)), UnreadableNix, health)
	}

	var localCount, fodCount int
	var unprobeable []classify.Row
	var toProbe []probe.Candidate
	during := map[string]bool{}
	for _, drv := range evalBuilds {
		during[path.Base(drv)] = true
	}
	trivialSet := map[string]bool{}
	for _, r := range rows {
		switch r.Kind {
		case classify.Local:
			localCount++
		case classify.FOD:
			fodCount++
		case classify.Check:
			if len(r.Outs) == 0 {
				unprobeable = append(unprobeable, r)
			} else {
				toProbe = append(toProbe, probe.Candidate{Drv: r.Drv, Outs: r.Outs, System: r.System})
			}
		}
		if r.Trivial {
			trivialSet[r.Drv] = true
		}
	}

	violations := 0
	var stderrLines []string
	var unprobeableViolations []ViolationRow
	if len(unprobeable) > 0 {
		stderrLines = append(stderrLines, "!! flake-gate: build derivations with no computable output path - cannot probe, refusing to pass:")
		for _, r := range unprobeable {
			stderrLines = append(stderrLines, "   "+r.Drv)
			unprobeableViolations = append(unprobeableViolations, ViolationRow{Drv: r.Drv, Kind: "unprobeable"})
		}
		violations += len(unprobeable)
	}

	var up []string
	for _, h := range health {
		if h.Up {
			up = append(up, h.Sub)
		}
	}
	results := probeClient.Probe(ctx, toProbe, up)
	if len(results) != len(toProbe) {
		return cannotJudge(fmt.Sprintf(
			"probed %d of %d candidates - the probe itself failed; cannot judge.",
			len(results), len(toProbe)), nil, health)
	}

	kindOf := func(r probe.Result) (kind, pname, hint string) {
		base := strings.TrimSuffix(path.Base(r.Drv), ".drv")
		fullname := stripHashPrefix(base)
		pname = policy.PnameOf(base)
		hint, blocked := policy.MatchBlock(in.Policy.Block, fullname)
		switch {
		case in.Policy.KmodClosureRE.MatchString(fullname) || in.Policy.ConfigArtifactRE.MatchString(pname):
			return "artifact", pname, ""
		case blocked:
			return "blocked", pname, hint
		case trivialSet[r.Drv]:
			return "trivial", pname, ""
		case r.System == "i686-linux":
			return "i686", pname, ""
		case in.Baseline.Tolerates(pname):
			return "tolerated", pname, ""
		}
		return "new", pname, ""
	}

	// No answer is not a no, where the answer matters.
	for _, r := range results {
		if kind, _, _ := kindOf(r); kind == "artifact" || kind == "trivial" || kind == "tolerated" && !in.WriteBaseline {
			continue
		}
		for _, silent := range r.Unanswered {
			for i := range health {
				if health[i].Sub == silent.Sub && health[i].Up {
					health[i] = silent
				}
			}
		}
	}
	outage = outageOf(net, health, turnedAway)

	// Nix would have fetched what a cache it uses has. So it does not use this
	// one, or the path has only just arrived there.
	outs := map[string][]string{}
	for _, c := range toProbe {
		outs[c.Drv] = c.Outs
	}
	servedCount := 0
	served := map[string]bool{}
	var unserved []probe.Result
	var unusable, unusableSubs, shutOut, shutOutSubs []string
	for _, r := range results {
		if !r.Served {
			unserved = append(unserved, r)
			continue
		}
		servedCount++
		served[r.Drv] = true
		if subs := nixconf.Without(r.Subs, config.Substituters); configKnown && !sources.FlakeUnknown && len(subs) > 0 {
			unusable = append(unusable, policy.PnameOf(strings.TrimSuffix(path.Base(r.Drv), ".drv")))
			unusableSubs = append(unusableSubs, subs...)
		}
		if sources.Untrusted && !in.Elsewhere {
			for _, sub := range r.Subs {
				hidden := func(out string) bool { return probeClient.OnlyWithLogin(ctx, sub, probe.NarinfoOf(out)) }
				// One package is enough to know about a cache.
				if slices.Contains(shutOutSubs, nixconf.Shown(sub)) || slices.ContainsFunc(outs[r.Drv], hidden) {
					shutOut = append(shutOut, r.Out)
					shutOutSubs = append(shutOutSubs, nixconf.Shown(sub))
				}
			}
		}
	}
	sort.Slice(unserved, func(i, j int) bool { return unserved[i].Drv < unserved[j].Drv })

	if len(unusable) > 0 {
		names, subs := few(policy.SortedPnames(unusable)), shown(policy.SortedPnames(unusableSubs))
		switch {
		case len(unused) > 0:
			return ignoredSubstituters(fmt.Sprintf("%d build(s) a cache serves would still compile locally", len(unusable)), unused, sources, health)
		case !in.Elsewhere:
			advice := "add those substituters and their public keys to " + nixConfOf(sources) + ": a cache in the policy is only asked, nix does not learn of it."
			switch {
			case sources.Untrusted && !sources.Allows(unusableSubs): // needed in any case
			case config.FlakesSubstituters:
				advice = "add those substituters to substituters in the flake's nixConfig, or set only extra-substituters there: substituters replaces every other list."
			case sources.Untrusted:
				advice = "add those substituters to extra-substituters in this user's nix.conf, spelled as in /etc/nix/nix.conf: the nix daemon allows them, but was not asked for them."
			}
			return cannotEverJudge(
				fmt.Sprintf("nix does not use %s on this machine, and would compile what only comes from there: %s", strings.Join(subs, ", "), names),
				advice+" If this judges for another machine, set CI=1.", health)
		}
		stderrLines = append(stderrLines, fmt.Sprintf("-- flake-gate: nix does not use %s on this machine. Counted as cached because the policy lists it: %s", strings.Join(subs, ", "), names))
	}

	if len(shutOut) > 0 {
		reason := fmt.Sprintf("the nix daemon would compile what only comes from %s: %s", strings.Join(policy.SortedPnames(shutOutSubs), ", "), pathNames(shutOut))
		if logins.daemonFile() == probeClient.NetrcPath() {
			return appendCannotJudge(Result{}, reason, nil, health, "re-run it later: the daemon remembers for up to an hour that a cache did not have something.")
		}
		return cannotEverJudge(reason, fmt.Sprintf("make sure that %s has the password: the daemon ignores this user's netrc-file. If it has, wait: the daemon remembers for up to an hour that a cache did not have something.", logins.daemonFile()), health)
	}

	// The plan says "will be fetched" whether or not nix accepts the signature.
	switch {
	case !configKnown || !config.CheckSigs:
	case sources.NoSigCheck != "":
		stderrLines = append(stderrLines, "-- flake-gate: signatures were not checked, because "+sources.NoSigCheck+".")
	default:
		// Built although a cache has it: that may be why.
		var built []string
		for _, c := range toProbe {
			if during[c.Drv] && served[c.Drv] {
				for _, o := range c.Outs {
					built = append(built, "/nix/store/"+o)
				}
			}
		}
		fetched := probeClient.CheckFetched(ctx, slices.Concat(plan.FetchPaths(), built), config.Substituters, config.Keys)
		if len(fetched.Refused) > 0 {
			return judgeRefused(fetched.Refused, sources, config.FlakesKeys, health)
		}
		missing := slices.DeleteFunc(fetched.Unconfirmed, func(p string) bool { return slices.Contains(built, p) })
		if len(missing) > 0 {
			if in.Cold && sources.Untrusted {
				// A store of its own does not go through the daemon. A switch does.
				if denied := onlyFrom(ctx, probeClient, missing, up); len(denied) > 0 {
					return cannotEverJudge("the nix daemon does not let this user add caches, and would compile what only comes from those: "+pathNames(denied),
						"add the caches and their public keys to /etc/nix/nix.conf, or this user to trusted-users.", health)
				}
			}
			stderrLines = append(stderrLines, fmt.Sprintf("-- flake-gate: could not confirm %d path(s) nix plans to fetch. Their cache may need a password, be busy, or have dropped them: %s", len(missing), pathNames(missing)))
		}
	}

	if file := logins.daemonFile(); in.Cold && !in.Elsewhere && file != "" && file != probeClient.NetrcPath() {
		// A store of its own does not go through the daemon. A switch does.
		for _, sub := range config.Substituters {
			if probeClient.WantsLogin(ctx, sub, plan.FetchPaths()) {
				stderrLines = append(stderrLines, fmt.Sprintf("-- flake-gate: a switch goes through the nix daemon, which ignores this user's netrc-file. Make sure that %s has the password for %s too.", file, nixconf.Shown(sub)))
			}
		}
	}

	configArtifacts := 0
	var toleratedNames, trivialNames, i686Names, measuredUnserved []string
	var pendingViolations, notMeasured []ViolationRow
	for _, u := range unserved {
		kind, pname, hint := kindOf(u)
		switch kind {
		case "artifact":
			configArtifacts++
			continue
		case "blocked":
			violations++
			pendingViolations = append(pendingViolations, ViolationRow{Pname: pname, Drv: u.Drv, Out: u.Out, System: u.System, Kind: kind, Hint: hint})
			continue
		case "trivial":
			trivialNames = append(trivialNames, pname)
			continue
		case "i686":
			i686Names = append(i686Names, pname)
			continue
		}
		if in.WriteBaseline { // measurement only - neither tolerated nor a violation
			if kind != "tolerated" && !outage.any { // an outage is refused below
				v := hydraClient.Verdict(ctx, pname, u.Drv, u.Out, u.System)
				if v.Unreachable {
					// Recorded now, a package that only failed for today would
					// be tolerated for good.
					return appendCannotJudge(Result{Stderr: stderrLines}, "not writing a baseline: Hydra does not answer, so what failed there cannot be told from what it never builds", nil, health,
						"re-run once "+in.Policy.Hydra.URL+" answers, or set hydra.maxLookups to 0 to record without asking.")
				}
				if v.Class == hydra.FailedUpstream || v.Class == hydra.Pending {
					notMeasured = append(notMeasured, ViolationRow{
						Pname: pname, Drv: u.Drv, Out: u.Out, System: u.System, Kind: "new", HydraClass: string(v.Class), HydraDetail: v.Detail,
					})
					continue
				}
			}
			measuredUnserved = append(measuredUnserved, pname)
			continue
		}
		measuredUnserved = append(measuredUnserved, pname)
		if kind == "tolerated" {
			toleratedNames = append(toleratedNames, pname)
			continue
		}
		violations++
		pendingViolations = append(pendingViolations, ViolationRow{Pname: pname, Drv: u.Drv, Out: u.Out, System: u.System, Kind: "new"})
	}

	// Deterministic order (sort by pname, then drv): it also decides which
	// rows spend the Hydra lookup budget.
	sort.Slice(pendingViolations, func(i, j int) bool {
		if pendingViolations[i].Pname != pendingViolations[j].Pname {
			return pendingViolations[i].Pname < pendingViolations[j].Pname
		}
		return pendingViolations[i].Drv < pendingViolations[j].Drv
	})
	baselineNote := "not in " + path.Base(in.Policy.Baseline)
	if in.NoBaselineFile {
		baselineNote = "there is no " + path.Base(in.Policy.Baseline)
	}
	for i := range pendingViolations {
		v := &pendingViolations[i]
		v.DuringEval = during[v.Drv]
		verdict := hydraClient.Verdict(ctx, v.Pname, v.Drv, v.Out, v.System)
		v.HydraClass, v.HydraDetail = string(verdict.Class), verdict.Detail
		if v.Kind == "blocked" {
			stderrLines = append(stderrLines, blockedLines(*v)...)
		} else {
			stderrLines = append(stderrLines, newViolationLines(*v, baselineNote)...)
			stderrLines = append(stderrLines, nextHint(verdict.Class, in.Policy.Hydra.Jobset, in.Policy.Commands.WriteBaseline))
		}
	}
	allViolations := append(unprobeableViolations, pendingViolations...)
	sort.Slice(allViolations, func(i, j int) bool {
		if allViolations[i].Pname != allViolations[j].Pname {
			return allViolations[i].Pname < allViolations[j].Pname
		}
		return allViolations[i].Drv < allViolations[j].Drv
	})

	// The cap counts RAW unserved i686 rows (one per row, never deduped);
	// only the printed/JSON list is
	// deduped+sorted. Skipped entirely in --write-baseline mode.
	i686Unique := policy.SortedPnames(i686Names)
	i686OverCap := !in.WriteBaseline && len(i686Names) > maxI686
	if i686OverCap {
		stderrLines = append(stderrLines, fmt.Sprintf(
			"!! flake-gate: %d unserved 32-bit builds (cap %d) - an i686 mass rebuild no cache will absorb, not the usual leaf set. Holding.",
			len(i686Names), maxI686))
	}

	// --write-baseline refuses to measure during an outage: everything a
	// dead cache would have served would otherwise probe unserved and, via
	// merge semantics, stay tolerated forever.
	if in.WriteBaseline && outage.any {
		lines := append([]string{}, stderrLines...)
		return outage.cannotJudge(Result{Stderr: lines, Health: health, MeasuredUnserved: policy.SortedPnames(measuredUnserved)},
			"not writing a baseline measured while substituters were unreachable", net.Evidence, health)
	}

	unsettled := map[string]bool{}
	for _, v := range allViolations {
		unsettled[v.Drv] = true
	}
	for _, u := range unserved {
		if u.System == "i686-linux" { // counts towards the cap
			unsettled[u.Drv] = true
		}
	}
	settled := slices.DeleteFunc(evalBuilds, func(drv string) bool { return unsettled[path.Base(drv)] })

	trivialUnique := policy.SortedPnames(trivialNames)
	toleratedUnique := policy.SortedPnames(toleratedNames)
	summary := formatSummary(plan.FetchCount, plan.Download, len(buildDrvs), localCount, fodCount,
		servedCount, configArtifacts, trivialNames, i686Names, toleratedNames, violations)

	if outage.any {
		if violations > 0 || len(i686Unique) > 0 {
			// The summary line prints UNCONDITIONALLY before this check:
			// it still exits 2, but stdout already has the counts.
			res := outage.cannotJudge(Result{Stderr: stderrLines, Health: health}, "violations/i686-tolerated above may be phantoms of the unreachable cache", net.Evidence, health)
			res.Summary = summary
			return res
		}
		stderrLines = append(stderrLines, "?? flake-gate: passing with substituters down - no unserved row depended on them:")
		for _, h := range health {
			stderrLines = append(stderrLines, healthLine(h))
		}
	}

	verdict := Pass
	reason := ""
	if violations > 0 || i686OverCap {
		verdict = Violation
		reason = fmt.Sprintf("%d violation(s)", violations)
		if i686OverCap {
			reason = strings.TrimSpace(reason + " i686 cap exceeded")
		}
	}
	return Result{
		Verdict:     verdict,
		Reason:      reason,
		Summary:     summary,
		Stderr:      stderrLines,
		Violations:  allViolations,
		Health:      health,
		I686OverCap: i686OverCap,
		Trivial:     trivialUnique,
		I686Names:   i686Unique,
		Tolerated:   toleratedUnique,
		Counts: Counts{
			Fetched: plan.FetchCount, Build: len(buildDrvs), LocalPolicy: localCount, FOD: fodCount,
			Served: servedCount, ConfigArtifacts: configArtifacts, Trivial: len(trivialNames),
			I686Tolerated: len(i686Names), Tolerated: len(toleratedNames), Violations: violations,
		},
		MeasuredUnserved: policy.SortedPnames(measuredUnserved),
		NotMeasured:      notMeasured,
		Settled:          settled,
	}
}

// failedDownload is what net becomes if nix only failed because sources could not be
// downloaded. The log of any other builder proves nothing: it has no network.
func (in Input) failedDownload(net nixplan.NetworkCheckResult) nixplan.NetworkCheckResult {
	failed := nixplan.FailedBuilds(in.PlanText)
	why := nixplan.CheckFetchers(slices.Collect(maps.Values(failed)))
	if !why.CannotJudge || in.LoadDerivations == nil {
		return net
	}
	docs, err := in.LoadDerivations(slices.Sorted(maps.Keys(failed)))
	if err != nil {
		return net
	}
	derivs, err := classify.Parse(docs...)
	rows := classify.Classify(derivs)
	if err != nil || len(rows) != len(failed) || slices.ContainsFunc(rows, func(r classify.Row) bool { return r.Kind != classify.FOD }) {
		return net
	}
	return why
}

var plainWord = regexp.MustCompile(`^[a-zA-Z0-9_./:=@%+,#-]+$`)

// Quote makes a word safe to paste into a shell.
func Quote(word string) string {
	if plainWord.MatchString(word) {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// UnreadableNix is the advice when no re-run can help.
const UnreadableNix = "this gate cannot read this nix's output - update flake-gate, or run it with an older nix."

// MaybeNoMemory is the advice when something was killed, here or on a machine
// that builds for this one.
const MaybeNoMemory = "re-run it. If that does not help, there may not be enough memory."

// outage is what the caches that gave no answer mean for the verdict.
type outage struct {
	any    bool
	lasts  bool // waiting will not end it
	advice string
}

// outageOf also asks fix about the caches that turned nix itself away.
func outageOf(net nixplan.NetworkCheckResult, health []probe.Health, fix func(address string) string) outage {
	var fixes []string
	o := outage{any: net.Incomplete, lasts: true}
	cause := func(fix string) {
		o.any = true
		if fix == "" {
			o.lasts = false
		} else {
			fixes = append(fixes, fix)
		}
	}
	for _, h := range health {
		if !h.Up {
			cause(h.Fix)
		}
	}
	for _, line := range net.Evidence {
		address := nixplan.TurnedAwayBy(line)
		switch known := func(h probe.Health) bool { return !h.Up && nixconf.SameCache(h.Sub, address) }; {
		case address == "":
			cause("")
		case !slices.ContainsFunc(health, known):
			cause(fix(address))
		}
	}
	if !o.lasts {
		retry := retryAdvice(health)
		if len(fixes) > 0 {
			retry = "Then " + retry
		}
		fixes = append(fixes, retry) // last, so that the address can be pasted
	}
	o.advice = strings.Join(fixes, " ")
	o.lasts = o.any && o.lasts
	return o
}

func (o outage) cannotJudge(base Result, reason string, evidence []string, health []probe.Health) Result {
	res := appendCannotJudge(base, reason, evidence, health, o.advice)
	res.Permanent = o.lasts
	return res
}

func retryAdvice(health []probe.Health) string {
	for _, h := range health {
		if !h.Up && h.Fix == "" {
			asked := cmp.Or(h.Asked, "nix-cache-info")
			address := nixconf.Shown(h.Sub) + "/" + asked
			if u, err := url.Parse(h.Sub); err == nil {
				u.User, u.RawQuery = nil, ""
				address = u.JoinPath(asked).String()
			}
			return "re-run once every cache answers. To see for yourself: curl -I " + address
		}
	}
	return "re-run it."
}

func shown(subs []string) []string {
	out := make([]string, len(subs))
	for i, s := range subs {
		out[i] = nixconf.Shown(s)
	}
	return out
}

func cannotJudge(reason string, evidence []string, health []probe.Health) Result {
	return appendCannotJudge(Result{}, reason, evidence, health, retryAdvice(health))
}

// cannotEverJudge is a cannot-judge no re-run will clear; advice names what
// will.
func cannotEverJudge(reason, advice string, health []probe.Health) Result {
	res := appendCannotJudge(Result{}, reason, nil, health, advice)
	res.Permanent = true
	return res
}

// ignoredSubstituters is the verdict when the policy counts on caches nix will
// not use: probing them says nothing about what a switch would fetch.
func ignoredSubstituters(effect string, unused []string, sources nixconf.Sources, health []probe.Health) Result {
	advice := "add those substituters and their public keys to " + nixConfOf(sources) + "."
	if !sources.Untrusted || sources.Allows(unused) {
		advice = "set acceptFlakeConfig in the policy to trust this flake's nixConfig, or " + advice
	}
	return cannotEverJudge(
		fmt.Sprintf("nix will not use %s (not in nix.conf, and this flake's nixConfig is not trusted) - %s", strings.Join(shown(unused), ", "), effect),
		advice, health)
}

// judgeRefused is the verdict on packages nix plans to fetch and will refuse.
func judgeRefused(refused []probe.Refused, sources nixconf.Sources, flakesKeys bool, health []probe.Health) Result {
	var from []string
	unsure := true
	for _, r := range refused {
		from = append(from, fmt.Sprintf("%s (signed by %s)", nixconf.Shown(r.Sub), r.Signers))
		unsure = unsure && r.Unsure
	}
	reason := fmt.Sprintf("nix trusts no key of %s, and compiles the %d path(s) it could fetch from there: %s",
		strings.Join(policy.SortedPnames(from), ", "), len(refused), refusedNames(refused))
	if unsure {
		return cannotJudge(reason+". Another cache did not answer", nil, health)
	}
	where := nixConfOf(sources) + ", or to the flake's nixConfig and set acceptFlakeConfig"
	switch {
	case sources.Untrusted:
		where = nixConfOf(sources)
	case flakesKeys:
		where = "the flake's nixConfig, or set only extra-trusted-public-keys there: trusted-public-keys replaces every other list"
	}
	res := cannotEverJudge(reason, "add the cache's public key to trusted-public-keys in "+where+". "+
		"If a key of that name is there already, the cache has changed it: ask its owner, then replace the old one, because nix only uses the first of a name.", health)
	res.Refused = refusedNames(refused)
	return res
}

// nixConfOf names the nix.conf that counts for this user.
func nixConfOf(s nixconf.Sources) string {
	if s.Untrusted {
		return "/etc/nix/nix.conf (the nix daemon ignores this user's own)"
	}
	return "nix.conf"
}

func refusedNames(refused []probe.Refused) string {
	var paths []string
	for _, r := range refused {
		paths = append(paths, r.Path)
	}
	return pathNames(paths)
}

func pathNames(paths []string) string {
	var out []string
	for _, p := range paths {
		out = append(out, policy.PnameOf(path.Base(p)))
	}
	return few(policy.SortedPnames(out))
}

// few joins names, and stops after ten.
func few(names []string) string {
	if len(names) > 10 {
		names = append(slices.Clone(names[:10]), fmt.Sprintf("and %d more", len(names)-10))
	}
	return strings.Join(names, " ")
}

// appendCannotJudge appends the cannot-judge block to any stderr lines
// already gathered (used by the write-baseline-during-outage and
// phantom-violation paths, which must keep what was already printed).
func appendCannotJudge(base Result, reason string, evidence []string, health []probe.Health, advice string) Result {
	lines := append(base.Stderr, fmt.Sprintf("?? flake-gate: %s - cannot judge this plan.", reason))
	if len(evidence) > 0 {
		lines = append(lines, "   nix reported:")
		for _, e := range evidence {
			lines = append(lines, "     "+e)
		}
	}
	lines = append(lines, "   substituters (probed now):")
	for _, h := range health {
		lines = append(lines, healthLine(h))
	}
	lines = append(lines, "   nothing was judged; "+advice)
	base.Verdict, base.Reason, base.Stderr, base.Health = CannotJudge, reason, lines, health
	return base
}

// planExcerpt returns the plan's first n lines.
func planExcerpt(planText string, n int) []string {
	lines := splitLines(planText)
	if len(lines) > n {
		lines = lines[:n]
	}
	return lines
}

// splitLines splits a text blob into lines: no
// synthetic trailing blank line from the file's own final newline, and no
// line at all for empty input.
func splitLines(text string) []string {
	trimmed := strings.TrimRight(text, "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func healthLine(h probe.Health) string {
	if h.Up {
		return fmt.Sprintf("     up    %s", nixconf.Shown(h.Sub))
	}
	return fmt.Sprintf("     DOWN  %s (%s)", nixconf.Shown(h.Sub), h.Code)
}

// stripHashPrefix drops the leading "<hash>-" from a store basename.
func stripHashPrefix(base string) string {
	if idx := strings.IndexByte(base, '-'); idx >= 0 {
		return base[idx+1:]
	}
	return base
}

func blockedLines(v ViolationRow) []string {
	sysSuffix := ""
	if v.System != "" {
		sysSuffix = ", " + v.System
	}
	lines := []string{fmt.Sprintf("!! VIOLATION: %s would compile locally (%s%s)", v.Pname, v.Drv, sysSuffix)}
	if v.Hint != "" {
		lines = append(lines, "   expected from: "+v.Hint)
	}
	lines = append(lines, evalLine(v)...)
	return append(lines, "   output: "+v.Out, fmt.Sprintf("   hydra: %s - %s", v.HydraClass, v.HydraDetail))
}

func newViolationLines(v ViolationRow, baselineNote string) []string {
	sysSuffix := ""
	if v.System != "" {
		sysSuffix = "; " + v.System
	}
	lines := append([]string{
		fmt.Sprintf("!! VIOLATION: %s is a NEW unserved local build (%s%s)", v.Pname, baselineNote, sysSuffix),
		"   no configured substituter serves it.",
	}, evalLine(v)...)
	return append(lines, "   output: "+v.Out, fmt.Sprintf("   hydra: %s - %s", v.HydraClass, v.HydraDetail))
}

// evalLine explains a build that is not in nix's own plan.
func evalLine(v ViolationRow) []string {
	if !v.DuringEval {
		return nil
	}
	return []string{"   nix built it already, to evaluate your configuration, so its plan does not list it."}
}

// nextHint is only printed after a NEW violation - the baseline is for
// packages no one ever serves, so an upstream failure or a pending build
// would otherwise be tolerated there forever.
func nextHint(class hydra.Class, jobset, writeBaseline string) string {
	switch class {
	case hydra.FailedUpstream:
		jobsetDash := strings.Replace(jobset, "/", "-", 1)
		return fmt.Sprintf("   next: hold - it is unlikely to build here either; self-heals once %s ships a fixed eval. Never re-baseline it.", jobsetDash)
	case hydra.Pending:
		return "   next: hold - self-heals once Hydra finishes and the cache catches up. Never re-baseline it."
	default:
		return "   next: if Hydra never builds it and it is cheap (wrapper, repack, unfree blob), re-measure with: " + writeBaseline + "; otherwise hold."
	}
}

// Counts are RAW row counts; only the printed lists are deduped.
func formatSummary(fetchCount int, download string, buildCount, localCount, fodCount, servedCount, configArtifacts int,
	trivialNames, i686Names, toleratedNames []string, violations int) string {
	downloadSuffix := ""
	if download != "" {
		downloadSuffix = download + " "
	}
	lines := []string{fmt.Sprintf(
		">> flake-gate: %d fetched %s| %d to build: %d local-by-policy, %d source-fetches, %d cache-served, %d config-artifacts, %d trivial-builders, %d i686-tolerated, %d tolerated, %d violations.",
		fetchCount, downloadSuffix, buildCount, localCount, fodCount, servedCount, configArtifacts,
		len(trivialNames), len(i686Names), len(toleratedNames), violations)}
	if len(trivialNames) > 0 {
		lines = append(lines, "   trivial-builders (inline buildCommand or .nupkg repack, no compiler; builds at switch in seconds): "+JoinTrailingSpace(policy.SortedPnames(trivialNames)))
	}
	if len(i686Names) > 0 {
		lines = append(lines, "   i686-tolerated (32-bit, unserved by policy; compiles at switch): "+JoinTrailingSpace(policy.SortedPnames(i686Names)))
	}
	if len(toleratedNames) > 0 {
		lines = append(lines, "   tolerated (expected-local; compiles at switch): "+JoinTrailingSpace(policy.SortedPnames(toleratedNames)))
	}
	return strings.Join(lines, "\n")
}

// JoinTrailingSpace space-joins names with a TRAILING space after the last
// name - kept so the printed lines stay byte-stable, not a bug. Exported: main
// reuses it for --write-baseline's "newly tolerated" line.
func JoinTrailingSpace(names []string) string {
	return strings.Join(names, " ") + " "
}

// onlyFrom lists those of paths that one of subs has.
func onlyFrom(ctx context.Context, c *probe.Client, paths, subs []string) []string {
	var candidates []probe.Candidate
	for _, p := range paths {
		candidates = append(candidates, probe.Candidate{Outs: []string{p}})
	}
	var out []string
	for i, r := range c.Probe(ctx, candidates, subs) {
		if r.Served {
			out = append(out, paths[i])
		}
	}
	return out
}
