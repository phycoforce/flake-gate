// Package nixplan parses the stderr of `nix build --dry-run --log-format
// raw` (the only usable signal nix gives for "what would this lock build or
// fetch" - internal-json yields an empty plan) and detects substituter/
// daemon degradation that must gate interpretation of that text.
package nixplan

import (
	"bufio"
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Section is which dry-run section a store-path record belongs to.
type Section string

const (
	Build   Section = "BUILD"
	Fetch   Section = "FETCH"
	Copy    Section = "COPY"
	Unknown Section = "UNKNOWN"
)

// Record is one store-path line inside a section.
type Record struct {
	Section   Section
	StorePath string
}

var (
	// Singular/plural header variants, nix 2.34.8 wording. "don.t" is a
	// wildcard so either apostrophe glyph matches.
	headers = []struct {
		sec Section
		re  *regexp.Regexp
	}{
		{Build, regexp.MustCompile(`^(?:these ([0-9]+) derivations|this derivation) will be built:$`)},
		{Fetch, regexp.MustCompile(`^(?:these ([0-9]+) paths|this path) will be fetched \(`)},
		{Copy, regexp.MustCompile(`^(?:these ([0-9]+) paths|this path) will be copied \(`)},
		{Unknown, regexp.MustCompile(`^don.t know how to build these paths()`)},
	}
	rePlanLike = regexp.MustCompile(`^(?:these [0-9]+|this) (?:path|derivation)`)
	reRecord   = regexp.MustCompile(`^  /nix/store/[0-9a-z]{32}-`)
	reDownload = regexp.MustCompile(`\([0-9.]+ [KMGT]iB download, [0-9.]+ [KMGT]iB unpacked\)`)
	// A dry run builds only what evaluation imports from. A remote builder is
	// named after the path.
	reEvalBuild = regexp.MustCompile(`^building '(/nix/store/[0-9a-z]{32}-[^']+\.drv)'`)

	// NetErrorRe matches a transport failure,
	// not a judgment about this lock - checked only when nix exited non-zero.
	NetErrorRe = regexp.MustCompile(`^[[:space:]]*(● )?error: ` + noDownload + noAnswer + `|API rate limit exceeded`)
	// What git says of an outage. Nix 2.31 and 2.32 put it into their own line.
	reGitDown = regexp.MustCompile(gitSaid + `(?:fatal: (?:unable to (?:access '[a-z]+://|connect to |look up )|rate limited by |read error: )|error: RPC failed; (?:HTTP (?:5[0-9]{2}|408|429)|curl (?:[02-9]|1[0-79]|[2-9][0-9])) |Connection (?:closed|reset) by \S+ port |ssh: connect to host |ssh: Could not resolve hostname |kex_exchange_identification: |Connection timed out during banner exchange)`)
	// The repository or the commit is gone, or not for this user.
	reGitGone = regexp.MustCompile(gitSaid + `(?:(?i:(?:remote: |error: )*(?:the )?(?:repository|project) .*not (?:be )?found\b)|fatal: (?:repository '.*' not found|Authentication failed for |could not read (?:Username|Password) for |couldn't find remote ref |remote error: (?:upload-pack: not our ref |access denied or repository not exported)|'.*' does not appear to be a git repository|transport '.*' not allowed|unable to find remote helper for )|git: 'remote-(?:[^h]|h[^t]|ht[^t]|htt[^p])[^']*' is not a git command|error: Server does not allow request for unadvertised object |\S+: Permission denied \()`)
	// The answer did not get to its end, git does not trust who answers, or it lacks its curl
	// or ssh.
	reGitBroke  = regexp.MustCompile(gitSaid + `(?:error: RPC failed; curl 18 |fetch-pack: unexpected disconnect |fatal: (?:early EOF|protocol error: bad pack header|the remote end hung up )|git: 'remote-https?' is not a git command|fatal: unable to fork$|Host key verification failed)`)
	reGitRefuse = regexp.MustCompile(`The requested URL returned error: 4(?:[^02]|0[^8]|2[^9])`)
	// Any failure of git. The first ones can be no other mistake in the flake. After the last
	// of them, nix keeps a repository of which only half has arrived.
	reGitFailed = regexp.MustCompile(`^\s*(?:● )?error: (?:(Failed to fetch git repository |program 'git' failed due to signal |looking up .*: object not found\b)|program 'git' failed|Cannot find Git revision )`)
	reGitQuoted = regexp.MustCompile(`^\s*error: Failed to fetch git repository [^'"]`)
	// Nix gives up over a download it may only have warned about. A cache whose
	// nix-cache-info is missing was not even asked for it.
	reNoSubstitute = regexp.MustCompile(`^\s*(?:● )?error: some substitutes for the outputs of derivation '[^']*' failed`)
	reNetWarning   = regexp.MustCompile(`^\s*warning: ` + noDownload + noAnswer)
	// A server answered, but not with a package or an input, or not to its end.
	reDamaged = regexp.MustCompile(`^\s*(?:● )?error: (?:NAR info file '[^']*' is corrupt|cannot read file .*\bfrom tarball|[Ff]ailed to (?:extract|open) archive(?:: | \()(?i:truncated)|` + noDownload + `HTTP error [23][0-9]{2} .*\(curl error)`)

	re5xxEvidence = regexp.MustCompile(`unable to download '(https?://[^/']+)[^']*': HTTP error ([0-9]{3})`)
	reNoPassword  = regexp.MustCompile(`unable to download '(https?://[^']+)/(nix-cache-info|[0-9a-z]{32}\.narinfo)[^']*': HTTP error 401`)
	// What the curl of a fetcher in nixpkgs says of an outage, and of a download that breaks off.
	reCurlDown  = regexp.MustCompile(`^curl: \((?:22\) .*error: (?:5[0-9]{2}|408|429)\b|(?:[5-7]|16|28|35|52|55|56|92)\) )`)
	reCurlBroke = regexp.MustCompile(`^curl: \(18\) `)
	reRefused   = regexp.MustCompile(`^\s*error: unable to download '|^curl: \(`)
	// It may have got there in the end, and then failed over what it got.
	reGaveUp = regexp.MustCompile(`^(?:error: cannot download .* from any mirror|Unable to checkout |Failed to clone '.*' a second time)|^\s*error: unable to download '`)
	// Packages, and what a cache says about them. Anything else is from a server that only one
	// input may need.
	reFromCache = regexp.MustCompile(`unable to download '[^']*(?:/nix-cache-info|\.narinfo|/nar/[^']*|\.nar(?:\.[a-z0-9]+)?)(?:\?[^']*)?'|API rate limit exceeded`)

	reDaemonDied    = regexp.MustCompile(`Nix daemon disconnected unexpectedly|error: (async stream ended|stream ended unexpectedly)`)
	reIgnoredSubs   = regexp.MustCompile(`ignoring untrusted flake configuration setting '(extra-)?(substituters|binary-caches)'`)
	reCacheInfoDown = regexp.MustCompile(`unable to download '.*nix-cache-info'`)
	reRateLimited   = regexp.MustCompile(`API rate limit exceeded`)
	// Not in the log of a builder, whose lines start with a ">".
	reBuilderEnded = regexp.MustCompile(`^\s*(?:(?:● )?error: build(?:er for| of) .*|Reason: builder )\bfailed (due to signal [0-9]+|with exit code [0-9]+)`)
	// A machine that restricts namespaces, maybe one that builds for this one. Nix and Lix
	// each say it in several ways.
	reNoNamespaces = regexp.MustCompile(`^\s*(?:● )?error: (?:build of '[^']*' on '[^']*' failed: error: )?(?:(?:Sandboxing is enabled due to [^,]*, but )?this system does not support the kernel namespaces|cannot perform a sandboxed build because user namespaces are not )`)
	// Nix tests for no more than that beforehand. This is what it says if anything else is
	// forbidden that a sandbox needs, or if what sets one up cannot start or is killed.
	reNotStarted = regexp.MustCompile(noBuild + `((?:unable to fork|fork failed|clone\(\) failed|setns\(\w+\)|cannot set (?:host|domain) name|set[ug]id failed|opening pseudoterminal master|unsharing (?:mount|cgroup) namespace|cannot pivot old root directory onto .*|unable to load seccomp BPF program|helper [a-z-]+ failed|failed to run vfork child): .*|unable to start build process.*|vfork child unexpectedly did not produce a value|unexpected EOF reading a line|reading a line: Input/output error|Resource temporarily unavailable)$`)
	// It does not even try to in a directory that others can write to, or without build users.
	reBuildDir   = regexp.MustCompile(noBuild + `(Path .* world-writable or a symlink)\b`)
	reBuildUsers = regexp.MustCompile(noBuild + `(the group '[^']*' specified in 'build-users-group' does not exist|the build users group '[^']*' has no members|the user '[^']*' in the group '[^']*' does not exist)`)
	// Lix 2.96 draws a tree, and says at its end where the mistake is.
	reBuilders = regexp.MustCompile(`^\s*(?:error: )?(?:● )?(?:FormatError: )?(?:error: )?(bad machine specification: .*|invalid Machines TOML.*)|^\s*╰ (builders setting: .*)`)
	// No machine may build it. Nix 2.28 says so below "error:", and 2.30 and newer after "Reason:".
	reNoBuilder = regexp.MustCompile(noBuild + `(a '[^']*' with features \{[^}]*\} is required) to build |^\s*(?:(?:● )?error: (?:build of '[^']*' on '[^']*' failed: error: )?)?([Uu]nable to start any build);|^\s*Reason: (required system or feature not available|local builds are disabled|platform mismatch|missing system features)\b`)
	// A remote builder that is offline, or does not let nix in. Nix then looks for another one.
	reBuilderAway = regexp.MustCompile(`^cannot build on '[^']*': `)
	// The path tells a hook from git and hg.
	reHook  = regexp.MustCompile(noBuild + `(program ['"]/[^'"]*['"] failed .*|could not start program "/.*|failed to run /.*: error: executing .*)`)
	reVCS   = regexp.MustCompile(`/(?:git|hg)['"]`)
	reOwner = regexp.MustCompile(noBuild + `opening Git repository "(.*)": (repository path '.*' is not owned by current user)`)
	// Its own files, or the disk. A flake can only fail over other ones.
	reFiles = regexp.MustCompile(`^\s*note: build failure may have been caused by lack of free disk space|^\s*fatal: .*: No space left on device$|` + noBuild +
		`(?:cannot open SQLite database |executing SQLite |SQLite database .* is busy|creating statement '|(?:starting|committing) transaction|setting journal mode|(?:opening user lock|creating directory|opening lock file .*/nix/(?:gitv[0-9]|fetcher-locks)) ?.*: Permission denied$|opening Git repository ".*/nix/(?:gitv[0-9]|tarball-cache)[^"]*": .* is not owned |.*: (?:No space left on device|Too many open files|Read-only file system)$)`)
	reForbidden = regexp.MustCompile(`: (?:Operation not permitted|No such (?:file or directory|device)|.* signal 31\b.*)$`) // 31: a filter for system calls
)

const (
	// nix <= 2.35 wraps a failed tarball input; Lix spells out the curl code.
	noDownload = `(Failed to open archive \(Source threw exception: error: )?unable to (?:down|up)load '[^']+': ` // git-lfs asks with an upload
	noAnswer   = `(HTTP error (5[0-9]{2}|408|429)|[A-Z].*\((curl error code=)?([024-9]|[124-9][0-9]|3[0-689])\))` // 1, 3 and 37 are mistakes in the address
	gitSaid    = `^\s*(?:error: Failed to fetch git repository \S+ : )?`
	noBuild    = `^\s*(?:● )?error: (?:build of '[^']*' on '[^']*' failed: error: )?`
)

// killed are the ends of a builder that come from outside: SIGKILL or SIGTERM, or
// what a shell makes of them.
var killed = []string{"due to signal 9", "due to signal 15", "with exit code 137", "with exit code 143"}

// Plan is the parsed result of one dry-run.
type Plan struct {
	Records      []Record
	BuildCount   int
	FetchCount   int
	UnknownCount int
	HeaderCount  int // any header line present; 0 means "empty plan"
	Download     string
	// EvalBuilds are derivations nix built to evaluate the flake (import from
	// derivation). They are done by now, so no section lists them.
	EvalBuilds []string
	// Unread are the lines that show the plan was not fully understood: a path
	// outside every known section, or a header that promised another number.
	Unread []string
}

// Parse section-splits the plan: any
// line that is not a recognized header or record closes the current
// section, so interleaved warnings never corrupt the split.
func Parse(planText string) Plan {
	var p Plan
	var sec Section
	var header, above string
	var promised, listed int
	end := func() {
		if sec != "" && sec != Unknown && listed != promised {
			p.Unread = append(p.Unread, header)
		}
		sec = ""
	}
	sc := bufio.NewScanner(strings.NewReader(planText))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
scan:
	for sc.Scan() {
		line := sc.Text()
		for _, h := range headers {
			m := h.re.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			end()
			sec, header, promised, listed = h.sec, line, 1, 0
			if m[1] != "" {
				promised, _ = strconv.Atoi(m[1])
			}
			p.HeaderCount++
			continue scan
		}
		switch isRecord := reRecord.MatchString(line); {
		case isRecord && sec == "":
			// Before the plan, it may be in a trace or a warning.
			if p.HeaderCount > 0 || strings.HasSuffix(line, ".drv") || rePlanLike.MatchString(above) {
				p.Unread = append(p.Unread, line)
			}
			continue
		case !isRecord:
			above = line
			end()
			if m := reEvalBuild.FindStringSubmatch(line); m != nil {
				p.EvalBuilds = append(p.EvalBuilds, m[1])
			}
			continue
		}
		listed++
		p.Records = append(p.Records, Record{Section: sec, StorePath: strings.Fields(line)[0]})
		switch sec {
		case Build:
			p.BuildCount++
		case Fetch:
			p.FetchCount++
		case Unknown:
			p.UnknownCount++
		}
	}
	end()
	if err := sc.Err(); err != nil {
		p.Unread = append(p.Unread, err.Error())
	}
	if m := reDownload.FindString(planText); m != "" {
		p.Download = m
	}
	return p
}

// BuildDrvs returns the sorted, de-duplicated BUILD-section paths.
func (p Plan) BuildDrvs() []string { return p.paths(Build) }

// FetchPaths returns the sorted, de-duplicated paths nix plans to fetch.
func (p Plan) FetchPaths() []string { return p.paths(Fetch) }

func (p Plan) paths(sec Section) []string {
	set := map[string]struct{}{}
	for _, r := range p.Records {
		if r.Section == sec {
			set[r.StorePath] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// UnknownPaths returns UNKNOWN-section paths in plan order (never
// deduped - it's printed verbatim, one violation line per row).
func (p Plan) UnknownPaths() []string {
	var out []string
	for _, r := range p.Records {
		if r.Section == Unknown {
			out = append(out, r.StorePath)
		}
	}
	return out
}

// Verdict is the gate's 0/1/2 exit-code contract, typed so losing the
// 3rd state is a compile error, not a dropped branch.
type Verdict int

const (
	Pass        Verdict = 0
	Violation   Verdict = 1
	CannotJudge Verdict = 2
)

// NetworkCheckResult is the outcome of the degraded-network/daemon-crash
// scan that must run before any plan is interpreted.
type NetworkCheckResult struct {
	CannotJudge bool
	DaemonDied  bool
	// Incomplete: nix planned without a cache it could not reach. Its fetches
	// then show up as builds, so what is not a build is still true.
	Incomplete bool
	// NoPassword is a cache that turned nix away when it asked for
	// NoPasswordFor, so that nix gave up.
	NoPassword, NoPasswordFor string
	// NoNamespaces: nix may not build what evaluation needs, here or on another machine.
	NoNamespaces bool
	// NotStarted is why nix could not start a build, or something else evaluation needs.
	NotStarted string
	// Forbidden: that will not be different the next time.
	Forbidden bool
	// Setting is the one in nix.conf that may be the reason, or "hook" for any of them.
	Setting string
	// NotOwned is a git repository that belongs to another user, so nix does not read it.
	NotOwned string
	// Files: nix could not write to the disk, or not use its own files.
	Files bool
	// Damaged: what nix has to download did not arrive in one piece.
	Damaged bool
	// OnlySources: no cache is down, but a server that sources come from. Maybe only the new
	// version of one input needs it, and maybe it is gone for good.
	OnlySources bool
	// Killed is the derivation evaluation needed and whose build was killed.
	Killed   string
	Reason   string
	Evidence []string
}

// CheckDegradedNetwork treats a substituter 5xx, a generic transport
// error, a GitHub rate-limit message, or a daemon crash
// mid-plan as infrastructure facts, not a verdict on this lock.
func CheckDegradedNetwork(planText string, nixRC int) NetworkCheckResult {
	if nixRC != 0 {
		planText = strings.ReplaceAll(planText, "\r", "\n") // git shows its progress in one line
		last, evidence := lastError(planText), matchingLines(planText, NetErrorRe)
		gaveUp := anyLine(planText, reNoSubstitute)
		if gaveUp { // Lix 2.95 only warns about the download before that
			evidence = append(evidence, slices.DeleteFunc(matchingLines(planText, reNetWarning), reCacheInfoDown.MatchString)...)
		}
		git := reGitFailed.FindStringSubmatch(last)
		if git != nil {
			evidence = append(evidence, slices.DeleteFunc(matchingLines(planText, reGitDown), reGitRefuse.MatchString)...)
		}
		if len(evidence) > 0 {
			return NetworkCheckResult{CannotJudge: true, OnlySources: !gaveUp && !slices.ContainsFunc(evidence, reFromCache.MatchString), Reason: "nix failed on a network error, not on this lock", Evidence: uniqHead(append(fiveXXEvidence(planText), evidence...), 5)}
		}
		if m := reNoPassword.FindStringSubmatch(last); m != nil {
			return NetworkCheckResult{CannotJudge: true, NoPassword: m[1], NoPasswordFor: m[2], Reason: "nix gave up because " + m[1] + " wants a password"}
		}
		if slices.ContainsFunc(matchingLines(planText, reDaemonDied), func(line string) bool { return !reBuilderAway.MatchString(line) }) {
			return NetworkCheckResult{CannotJudge: true, DaemonDied: true, Reason: "the nix daemon died mid-plan - infrastructure, not this lock", Evidence: uniqHead(fiveXXEvidence(planText), 5)}
		}
		// Maybe nix only needs that package because a cache is down.
		besides := func(r NetworkCheckResult) NetworkCheckResult {
			r.CannotJudge, r.Incomplete, r.Evidence = true, anyLine(planText, reCacheInfoDown), uniqHead(matchingLines(planText, reCacheInfoDown), 5)
			return r
		}
		if anyLine(planText, reNoNamespaces) {
			return besides(NetworkCheckResult{NoNamespaces: true, Reason: "nix has to build a package to evaluate this flake, but is not allowed the namespaces it needs"})
		}
		for setting, re := range map[string]*regexp.Regexp{"build-dir": reBuildDir, "build-users-group": reBuildUsers, "builders": reBuilders} {
			if m := re.FindStringSubmatch(firstLine(planText, re)); m != nil {
				why := cmp.Or(m[1:]...)
				return besides(NetworkCheckResult{NotStarted: why, Forbidden: true, Setting: setting, Reason: "nix has to build a package to evaluate this flake, but refuses to: " + why})
			}
		}
		broken := buildFailed(planText) // with keep-going, that is not the only one
		if m := reNoBuilder.FindStringSubmatch(firstLine(planText, reNoBuilder)); m != nil && !broken {
			why := cmp.Or(m[1:]...)
			return besides(NetworkCheckResult{NotStarted: why, Forbidden: !anyLine(planText, reBuilderAway), Setting: "max-jobs", Reason: "nix has to build a package to evaluate this flake, but has no machine that can: " + why})
		}
		if lines := matchingLines(planText, reNotStarted); len(lines) > 0 {
			why := reNotStarted.FindStringSubmatch(lines[0])[1]
			return besides(NetworkCheckResult{NotStarted: why, Forbidden: reForbidden.MatchString(why), Reason: "nix could not start a process it needs to evaluate this flake: " + why})
		}
		if lines := slices.DeleteFunc(matchingLines(planText, reHook), reVCS.MatchString); len(lines) > 0 && !broken && !strings.Contains(planText, "the 'exec' builtin") {
			why := reHook.FindStringSubmatch(lines[0])[1]
			return besides(NetworkCheckResult{NotStarted: why, Setting: "hook", Reason: "a hook in nix.conf failed for a package that nix needs to evaluate this flake: " + why})
		}
		if anyLine(planText, reFiles) {
			return besides(NetworkCheckResult{Files: true, Reason: "nix could not write to the disk, or not use its own files, while it evaluated this flake"})
		}
		if m := reOwner.FindStringSubmatch(last); m != nil {
			return NetworkCheckResult{CannotJudge: true, NotOwned: m[1], Reason: "nix does not read a git repository of another user: " + m[2]}
		}
		if drv := killedBuild(planText); drv != "" {
			return NetworkCheckResult{CannotJudge: true, Killed: drv, Reason: "the build of " + drv + " was killed, and nix needs it to evaluate"}
		}
		// Any other broken download may come from a cache that nix could do without.
		if gaveUp || reDamaged.MatchString(last) {
			return NetworkCheckResult{CannotJudge: true, Damaged: true, Reason: "a download that nix needs to evaluate this flake is damaged or not complete"}
		}
		// Silence is no answer, but what else git says after nix's other errors may be about a
		// mistake in the flake.
		if git != nil && !anyLine(planText, reGitGone) && !anyLine(planText, reGitRefuse) && (git[1] != "" || anyLine(planText, reGitBroke)) {
			return NetworkCheckResult{CannotJudge: true, Damaged: true, Reason: "git could not fetch what nix needs to evaluate this flake"}
		}
		return NetworkCheckResult{Reason: "evaluation failed"}
	}
	if anyLine(planText, reRateLimited) {
		return NetworkCheckResult{CannotJudge: true, Reason: "the GitHub API rate limit was hit while nix planned", Evidence: uniqHead(matchingLines(planText, reRateLimited), 5)}
	}
	if anyLine(planText, reCacheInfoDown) {
		return NetworkCheckResult{Incomplete: true, Reason: "a substituter was unreachable while nix planned", Evidence: uniqHead(matchingLines(planText, reCacheInfoDown), 5)}
	}
	return NetworkCheckResult{}
}

// CheckFetchers is CheckDegradedNetwork for what builders said that may use the network, which
// only those of sources may. All of them have to have failed for want of an answer.
func CheckFetchers(logs []string) (all NetworkCheckResult) {
	for _, log := range logs {
		var r NetworkCheckResult
		tried := ""                                                            // curl does not name the address
		for line := range strings.Lines(strings.ReplaceAll(log, "\r", "\n")) { // the last address it tried counts
			line = strings.TrimRight(line, "\n")
			switch {
			case strings.HasPrefix(line, "trying "):
				tried = line + ": "
			case reGitGone.MatchString(line) || reGitRefuse.MatchString(line):
				r = NetworkCheckResult{}
			case NetErrorRe.MatchString(line) || reCurlDown.MatchString(line) || reGitDown.MatchString(line):
				r = NetworkCheckResult{CannotJudge: true, OnlySources: true, Reason: "nix failed on a network error, not on this lock", Evidence: []string{strings.TrimSpace(tried + line)}}
			case reDamaged.MatchString(line) || reCurlBroke.MatchString(line) || reGitBroke.MatchString(line):
				r = NetworkCheckResult{CannotJudge: true, Damaged: true, Reason: "a download that nix needs to evaluate this flake is damaged or not complete"}
			case reRefused.MatchString(line):
				r = NetworkCheckResult{}
			}
		}
		if !r.CannotJudge || !anyLine(log, reGaveUp) {
			return NetworkCheckResult{}
		}
		if !all.OnlySources { // worth waiting for
			all = r
		}
	}
	return all
}

// FailedBuilds maps every derivation whose builder failed to what nix shows of its log.
func FailedBuilds(planText string) map[string]string {
	logs, named := map[string]string{}, ""
	for line := range strings.Lines(planText) {
		if said, ok := strings.CutPrefix(strings.TrimLeft(line, " "), ">"); ok {
			if _, failed := logs[named]; failed {
				logs[named] += strings.TrimPrefix(said, " ")
			}
			continue
		}
		if drv := reDrv.FindString(line); drv != "" {
			named = drv // some versions give the reason in the next line
		}
		if reBuilderEnded.MatchString(line) {
			logs[named] += ""
		}
	}
	return logs
}

// buildFailed reports whether a builder failed by itself. After a failure on another machine,
// nix says that of the same derivation too.
func buildFailed(planText string) bool {
	for drv := range FailedBuilds(planText) {
		if !strings.Contains(planText, "build of '"+drv+"' on '") {
			return true
		}
	}
	return false
}

// NotStarted reports whether nix ended because it could not start a process.
func NotStarted(said string) bool { return anyLine(said, reNotStarted) }

// killedBuild is the derivation whose build was killed, "" if none was, or if
// another one failed by itself. Those that need it fail after it.
func killedBuild(planText string) string {
	named, found := "a package", ""
	wasKilled := map[string]bool{} // of all whose builder failed
	for line := range strings.Lines(planText) {
		if drv := reDrv.FindString(line); drv != "" {
			named = drv // some versions give the reason in the next line
		}
		if m := reBuilderEnded.FindStringSubmatch(line); m != nil {
			// Killed on another machine, it is reported again with an exit code.
			wasKilled[named] = wasKilled[named] || slices.Contains(killed, m[1])
			if wasKilled[named] {
				found = named
			}
		}
	}
	for _, was := range wasKilled {
		if !was {
			return ""
		}
	}
	return found
}

// TurnedAwayBy is the cache that wanted a password, if line says that.
func TurnedAwayBy(line string) string {
	if m := reNoPassword.FindStringSubmatch(line); m != nil {
		return m[1]
	}
	return ""
}

// lastError is the error nix ended with. It may go on after the others.
func lastError(planText string) string {
	last, inGit := "", false
	for line := range strings.Lines(planText) {
		if inGit = inGit && strings.HasPrefix(line, "       "); inGit {
			continue // git has errors of its own
		}
		if reErrorLine.MatchString(strings.Replace(line, "● ", "", 1)) {
			last, inGit = line, reGitQuoted.MatchString(line)
		}
	}
	return last
}

// IgnoredFlakeSubstituters reports whether nix refused the caches the flake
// itself names. nix.conf may still list the same ones.
func IgnoredFlakeSubstituters(planText string) bool {
	return reIgnoredSubs.MatchString(planText)
}

// fiveXXEvidence collapses repeated 5xx lines per host, with a count each.
func fiveXXEvidence(planText string) []string {
	counts := map[string]int{}
	var order []string
	for _, line := range strings.Split(planText, "\n") {
		m := re5xxEvidence.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		key := fmt.Sprintf("%s answered HTTP %s", m[1], m[2])
		if _, ok := counts[key]; !ok {
			order = append(order, key)
		}
		counts[key]++
	}
	sort.Strings(order)
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, fmt.Sprintf("%s (x%d)", k, counts[k]))
	}
	return out
}

// anyLine is grep -q: the patterns are ^-anchored per line and RE2 has no
// implicit multiline mode.
func anyLine(text string, re *regexp.Regexp) bool {
	for _, line := range strings.Split(text, "\n") {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

// firstLine is the first line that matches, "" if none does.
func firstLine(text string, re *regexp.Regexp) string {
	for line := range strings.Lines(text) {
		if re.MatchString(line) {
			return line
		}
	}
	return ""
}

func matchingLines(text string, re *regexp.Regexp) []string {
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		if re.MatchString(line) && !seen[line] {
			seen[line] = true
			out = append(out, line)
		}
	}
	sort.Strings(out)
	return out
}

func uniqHead(lines []string, n int) []string {
	if len(lines) > n {
		return lines[:n]
	}
	return lines
}
