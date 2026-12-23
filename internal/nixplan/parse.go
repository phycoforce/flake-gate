// Package nixplan parses the stderr of `nix build --dry-run --log-format
// raw` (the only usable signal nix gives for "what would this lock build or
// fetch" - internal-json yields an empty plan) and detects substituter/
// daemon degradation that must gate interpretation of that text.
package nixplan

import (
	"bufio"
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
	// nix <= 2.35 wraps a failed tarball input; Lix spells out the curl code.
	NetErrorRe = regexp.MustCompile(`^[[:space:]]*(● )?error: (Failed to open archive \(Source threw exception: error: )?unable to download '[^']+': (HTTP error (5[0-9]{2}|408|429)|[A-Z].*\((curl error code=)?[0-9]+\))|^[[:space:]]*(● )?error: Failed to fetch git repository '(https?|ssh|git):|API rate limit exceeded`)

	re5xxEvidence   = regexp.MustCompile(`unable to download '(https?://[^/']+)[^']*': HTTP error ([0-9]{3})`)
	reNoPassword    = regexp.MustCompile(`unable to download '(https?://[^']+)/(nix-cache-info|[0-9a-z]{32}\.narinfo)[^']*': HTTP error 401`)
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
	reNotStarted = regexp.MustCompile(`^\s*(?:● )?error: (?:build of '[^']*' on '[^']*' failed: error: )?((?:unable to fork|fork failed|clone\(\) failed|setns\(\w+\)|cannot set (?:host|domain) name|set[ug]id failed|opening pseudoterminal master|unsharing (?:mount|cgroup) namespace|cannot pivot old root directory onto .*|unable to load seccomp BPF program|helper check-namespace-support failed|failed to run vfork child): .*|unable to start build process.*|vfork child unexpectedly did not produce a value|unexpected EOF reading a line|reading a line: Input/output error|Resource temporarily unavailable)$`)
	reForbidden  = regexp.MustCompile(`: (?:Operation not permitted|No such (?:file or directory|device)|.* signal 31\b.*)$`) // 31: a filter for system calls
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
		if anyLine(planText, NetErrorRe) {
			evidence := append(fiveXXEvidence(planText), matchingLines(planText, NetErrorRe)...)
			return NetworkCheckResult{CannotJudge: true, Reason: "nix failed on a network error, not on this lock", Evidence: uniqHead(evidence, 5)}
		}
		if m := reNoPassword.FindStringSubmatch(lastError(planText)); m != nil {
			return NetworkCheckResult{CannotJudge: true, NoPassword: m[1], NoPasswordFor: m[2], Reason: "nix gave up because " + m[1] + " wants a password"}
		}
		if anyLine(planText, reDaemonDied) {
			return NetworkCheckResult{CannotJudge: true, DaemonDied: true, Reason: "the nix daemon died mid-plan - infrastructure, not this lock", Evidence: uniqHead(fiveXXEvidence(planText), 5)}
		}
		if anyLine(planText, reNoNamespaces) {
			return NetworkCheckResult{
				CannotJudge: true, NoNamespaces: true, Reason: "nix has to build a package to evaluate this flake, but is not allowed the namespaces it needs",
				Incomplete: anyLine(planText, reCacheInfoDown), Evidence: uniqHead(matchingLines(planText, reCacheInfoDown), 5),
			}
		}
		if lines := matchingLines(planText, reNotStarted); len(lines) > 0 {
			why := reNotStarted.FindStringSubmatch(lines[0])[1]
			return NetworkCheckResult{
				CannotJudge: true, NotStarted: why, Forbidden: reForbidden.MatchString(why), Reason: "nix could not start a process it needs to evaluate this flake: " + why,
				Incomplete: anyLine(planText, reCacheInfoDown), Evidence: uniqHead(matchingLines(planText, reCacheInfoDown), 5),
			}
		}
		if drv := killedBuild(planText); drv != "" {
			return NetworkCheckResult{CannotJudge: true, Killed: drv, Reason: "the build of " + drv + " was killed, and nix needs it to evaluate"}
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
	last := ""
	for line := range strings.Lines(planText) {
		if reErrorLine.MatchString(line) {
			last = line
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
