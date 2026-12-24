package gate

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/phycoforce/flake-gate/internal/baseline"
	"github.com/phycoforce/flake-gate/internal/cachetest"
	"github.com/phycoforce/flake-gate/internal/hydra"
	"github.com/phycoforce/flake-gate/internal/nixconf"
	"github.com/phycoforce/flake-gate/internal/policy"
	"github.com/phycoforce/flake-gate/internal/probe"
)

var realBlock = []policy.BlockEntry{
	{Prefix: "linux-cachyos", Hint: "kernel-cache.example"},
	{Prefix: "nvidia-x11", Hint: "kernel-cache.example or own.example"},
	{Prefix: "mesa", Hint: "cache.nixos.org"},
	{Prefix: "niri", Hint: "cache.nixos.org (Hydra, not in 'tested'; probe: task hydra-check niri)"},
}

func testPolicy(t *testing.T, substituters []string, maxBuilds, maxI686 int) policy.Compiled {
	t.Helper()
	if substituters == nil {
		// A harmless placeholder for tests that never reach the probe
		// stage (early cannot-judge/violation returns) - policy.Compile
		// requires a non-empty list.
		substituters = []string{"http://127.0.0.1:1"}
	}
	p := policy.Policy{
		Toplevel: ".#x", Baseline: "baseline.txt", Substituters: substituters, OwnCache: "https://own.example",
		MaxBuilds: maxBuilds, MaxI686: &maxI686,
		Hydra:    policy.HydraConfig{URL: "http://127.0.0.1:1", Jobset: "nixos/unstable"},
		Block:    realBlock,
		Commands: policy.Commands{CheckTip: "task check-tip", WriteBaseline: "task gate-baseline"},
	}
	c, err := p.Compile()
	if err != nil {
		t.Fatalf("policy.Compile: %v", err)
	}
	return c
}

// stubHydraClient points at a closed port: every Verdict call fails fast
// with "connection refused" (Inconclusive/"Hydra unreachable"), so tests
// that don't care about hydra content stay quick and deterministic.
func stubHydraClient() *hydra.Client {
	return &hydra.Client{BaseURL: "http://127.0.0.1:1", Jobset: "nixos/unstable", MaxLookups: 10}
}

func noopProbeClient() *probe.Client {
	return &probe.Client{HealthTimeout: time.Second, ProbeTimeout: time.Second}
}

func hash32(seed string) string {
	var clean []byte
	for _, c := range strings.ToLower(seed) {
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') {
			clean = append(clean, byte(c))
		}
	}
	if len(clean) == 0 {
		clean = []byte("x")
	}
	out := make([]byte, 0, 32)
	for len(out) < 32 {
		out = append(out, clean...)
	}
	return string(out[:32])
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func buildPlan(names ...string) string {
	var b strings.Builder
	if len(names) == 1 {
		b.WriteString("this derivation will be built:\n")
	} else {
		b.WriteString("these " + itoa(len(names)) + " derivations will be built:\n")
	}
	for i, n := range names {
		b.WriteString("  /nix/store/" + hash32("p"+itoa(i)+n) + "-" + n + "\n")
	}
	return b.String()
}

// drvJSON builds a minimal schema-v4 `nix derivation show` document, keyed
// by basename (no leading /nix/store/, matching nix's own schema-v4 keys).
func drvJSON(basename, extraEnv, extraStructured, system, outPath string) string {
	env := "{}"
	if extraEnv != "" {
		env = extraEnv
	}
	if system == "" {
		system = "x86_64-linux"
	}
	outputs := `{"out":{"path":"` + outPath + `"}}`
	if outPath == "" {
		outputs = `{"out":{"hash":"deadbeef","method":"flat"}}`
	}
	structured := ""
	if extraStructured != "" {
		structured = `,"structuredAttrs":` + extraStructured
	}
	return `{"derivations":{"` + basename + `":{"env":` + env + `,"system":"` + system + `"` + structured + `,"outputs":` + outputs + `}}}`
}

func allUpServer(t *testing.T, narinfoStatus int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if narinfoStatus == 200 || strings.HasSuffix(r.URL.Path, "nix-cache-info") {
			cachetest.Answer(w, r, cachetest.Everything)
			return
		}
		w.WriteHeader(narinfoStatus)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func downServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(502)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// firstKey extracts the "<hash>-<name>" schema-v4 key from a plan built by
// buildPlan with exactly one BUILD record.
func firstKey(plan string) string {
	for _, line := range strings.Split(plan, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "/nix/store/") {
			return strings.TrimPrefix(line, "/nix/store/")
		}
	}
	return ""
}

func TestRun_EmptyPlanPasses(t *testing.T) {
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: "warning: Git tree is dirty\n", NixRC: 0, Policy: testPolicy(t, nil, 2000, 25),
	})
	if res.Verdict != Pass {
		t.Fatalf("Verdict = %d, want Pass", res.Verdict)
	}
	if !strings.Contains(res.Summary, "plan is empty") {
		t.Fatalf("Summary = %q", res.Summary)
	}
}

func TestRun_EmptyPlanBothLinesGoToStdoutNotStderr(t *testing.T) {
	age := 5
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: "warning: dirty\n", NixRC: 0, Policy: testPolicy(t, nil, 2000, 25), NixpkgsAgeDays: &age,
	})
	if len(res.Stderr) != 0 {
		t.Fatalf("Stderr = %v, want empty (both lines belong on stdout)", res.Stderr)
	}
	want := ">> flake-gate: plan is empty - closure already realized locally; nothing to prove.\n" +
		"   (this is NOT substituter health; lock is 5d old - probe a candidate with: task check-tip)"
	if res.Summary != want {
		t.Fatalf("Summary:\n got:  %q\n want: %q", res.Summary, want)
	}
}

func TestRun_NetworkErrorIsCannotJudge(t *testing.T) {
	plan := "error: unable to download 'https://cache.xinux.uz/x.narinfo': HTTP error 502\n"
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: plan, NixRC: 1, Policy: testPolicy(t, nil, 2000, 25)})
	if res.Verdict != CannotJudge {
		t.Fatalf("Verdict = %d, want CannotJudge", res.Verdict)
	}
}

func TestRun_DaemonCrashIsCannotJudge(t *testing.T) {
	plan := "error: Nix daemon disconnected unexpectedly (maybe it crashed?)\n"
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: plan, NixRC: 1, Policy: testPolicy(t, nil, 2000, 25)})
	if res.Verdict != CannotJudge {
		t.Fatalf("Verdict = %d, want CannotJudge", res.Verdict)
	}
}

func TestRun_AKilledBuildIsCannotJudge(t *testing.T) {
	in := Input{PlanText: "error: builder for '/nix/store/n74d4i153bzfbsix6n771vgb1y8k82gn-test-slow-1.0.drv' failed due to signal 9 (Killed)\n", NixRC: 1, Policy: testPolicy(t, nil, 2000, 25)}
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), in)
	if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != CannotJudge || res.Permanent || res.Killed != "test-slow" || res.Eval != nil || res.Stderr[0]+"\n" != in.PlanText || last != "   nothing was judged; "+MaybeNoMemory {
		t.Errorf("got %+v", res)
	}
}

// The machine is to blame, and no re-run changes that, unless a cache is down that
// may have the package. A baseline would miss what is built already without --cold.
func TestRun_NoNamespacesIsCannotJudge(t *testing.T) {
	const said = "error: this system does not support the kernel namespaces that are required for sandboxing\n"
	const allow = "allow user namespaces where nix builds. On Ubuntu: sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0"
	const missed = "warning: unable to download 'https://dead.example/nix-cache-info': HTTP error 503\n"
	up, down := allUpServer(t, 200).URL, downServer(t).URL
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }))
	defer private.Close()
	for name, c := range map[string]struct {
		before              string
		cold, writeBaseline bool
		caches              []string
		advice              string
		permanent           bool
	}{
		"cold":                        {"", true, false, []string{up}, "run this without --cold, or " + allow, true},
		"a cold baseline":             {"", true, true, []string{up}, allow, true},
		"not cold":                    {"", false, false, []string{up}, "allow namespaces where nix builds, or set sandbox-fallback = true in the nix.conf there.", true},
		"a cache is down":             {"", true, false, []string{up, down}, "run this without --cold, or re-run once every cache answers. To see for yourself: curl -I " + down + "/nix-cache-info", false},
		"nix missed a cache":          {missed, true, false, []string{up}, "run this without --cold, or re-run it.", false},
		"a cache asks for a password": {"", true, false, []string{private.URL}, "run this without --cold, or " + allow, true},
	} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: c.before + said, NixRC: 1, Cold: c.cold, WriteBaseline: c.writeBaseline, Policy: testPolicy(t, c.caches, 2000, 25)})
		if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != CannotJudge || res.Permanent != c.permanent || res.CannotBuild != c.permanent || res.Eval != nil || res.Summary != "" || !strings.HasPrefix(strings.Join(res.Stderr, "\n"), c.before+said) || last != "   nothing was judged; "+c.advice {
			t.Errorf("%s: got %+v", name, res)
		}
	}
}

// Something else a sandbox needs is forbidden, or there are too many processes. Only the
// first is so for good.
func TestRun_NotStartedIsCannotJudge(t *testing.T) {
	const forbidden, busy = "error: cannot set host name: Operation not permitted\n", "error: unable to fork: Resource temporarily unavailable\n"
	const allow = "allow all that nix's sandbox needs where nix builds. In a systemd service, ProtectHostname=, PrivateDevices=, RestrictNamespaces= and SystemCallFilter= may forbid some of it."
	const retry = "re-run it. If that does not help, there may be too many processes, not enough memory, or a limit on namespaces, such as sysctl user.max_net_namespaces. In a systemd service, RestrictNamespaces= and SystemCallFilter= may be the reason."
	up, down := allUpServer(t, 200).URL, downServer(t).URL
	for name, c := range map[string]struct {
		said                string
		cold, writeBaseline bool
		caches              []string
		advice              string
		permanent, cannot   bool
	}{
		"forbidden":                {forbidden, true, false, []string{up}, "run this without --cold, or " + allow, true, true},
		"forbidden for a baseline": {forbidden, true, true, []string{up}, allow, true, true},
		"forbidden to the daemon":  {forbidden, false, false, []string{up}, allow, true, true},
		"busy":                     {busy, true, false, []string{up}, "run this without --cold, or " + retry, false, true},
		"busy, not cold":           {busy, false, false, []string{up}, retry, false, true},
		"a cache is down":          {forbidden, true, false, []string{up, down}, "run this without --cold, or re-run once every cache answers. To see for yourself: curl -I " + down + "/nix-cache-info", false, false},
	} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: c.said, NixRC: 1, Cold: c.cold, WriteBaseline: c.writeBaseline, Policy: testPolicy(t, c.caches, 2000, 25)})
		if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != CannotJudge || res.Permanent != c.permanent || res.CannotBuild != c.cannot || res.Eval != nil || res.Summary != "" || !strings.HasPrefix(strings.Join(res.Stderr, "\n"), c.said) || last != "   nothing was judged; "+c.advice {
			t.Errorf("%s: got %+v", name, res)
		}
	}
}

// As root, nix is particular about where it builds, and as whom.
func TestRun_NixRefusesToBuild(t *testing.T) {
	const place, users = "error: Path \"/tmp\" is world-writable or a symlink. That's not allowed for security.\n", "error: the group 'nixbld' specified in 'build-users-group' does not exist\n"
	up := []string{allUpServer(t, 200).URL}
	for name, c := range map[string]struct {
		said   string
		cold   bool
		advice string
	}{
		"cold":              {place, true, "run this without --cold, or set TMPDIR to a directory that is not inside one others can write to, such as /root. If build-dir is set in nix.conf, the same goes for that."},
		"through a daemon":  {place, false, "set build-dir in the nix.conf there to a directory that is not inside one others can write to, or leave it out."},
		"without the users": {users, false, "correct build-users-group in the nix.conf there, or add these users."},
	} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: c.said, NixRC: 1, Cold: c.cold, Policy: testPolicy(t, up, 2000, 25)})
		if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != CannotJudge || !res.Permanent || !res.CannotBuild || res.Eval != nil || last != "   nothing was judged; "+c.advice {
			t.Errorf("%s: got %+v", name, res)
		}
	}
}

// Nothing here may build it, or not now.
func TestRun_NoMachineToBuild(t *testing.T) {
	const none, away = "error: unable to start any build; either set '--max-jobs'\n", "cannot build on 'ssh://h': error: failed to start SSH connection to 'h'\n"
	const setup = "let a machine build it: set max-jobs to 1 or more in nix.conf, or add a machine to builders that has the system and the features nix asks for."
	up, down := allUpServer(t, 200).URL, downServer(t).URL
	for name, c := range map[string]struct {
		said              string
		cold              bool
		caches            []string
		advice            string
		permanent, cannot bool
	}{
		"cold":                 {none, true, []string{up}, "run this without --cold, or " + setup, true, true},
		"not cold":             {none, false, []string{up}, setup, true, true},
		"a builder is offline": {away + none, false, []string{up}, "re-run it once the remote builder answers. Above, nix says why it did not.", false, true},
		"a mistake in it":      {"error: bad machine specification: x\n", false, []string{up}, "correct builders in nix.conf, or the file it names.", true, true},
		"a cache is down":      {none, false, []string{up, down}, "re-run once every cache answers. To see for yourself: curl -I " + down + "/nix-cache-info", false, false},
		"a hook":               {"error: program '/hook' failed with exit code 1\n", false, []string{up}, "re-run it. If that does not help, correct that hook, or take it out of nix.conf.", false, true},
		"not its repository":   {"error: opening Git repository \"/it's\": repository path '/it's/.git' is not owned by current user\n", true, []string{up}, `if you trust it, run: git config --global --add safe.directory '/it'\''s'`, true, true},
	} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: c.said, NixRC: 1, Cold: c.cold, Policy: testPolicy(t, c.caches, 2000, 25)})
		if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != CannotJudge || res.Permanent != c.permanent || res.CannotBuild != c.cannot || res.Eval != nil || last != "   nothing was judged; "+c.advice {
			t.Errorf("%s: got %+v", name, res)
		}
	}
}

// With the flake's own settings, the mistake may be in there. And git does not follow symlinks.
func TestRun_WhereToCorrectIt(t *testing.T) {
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(real, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for said, advice := range map[string]string{
		"error: bad machine specification: x\n": "correct builders in nix.conf or the flake's nixConfig, or the file it names.",
		"error: opening Git repository \"" + link + "\": repository path '" + real + "' is not owned by current user\n": "if you trust it, run: git config --global --add safe.directory " + real,
	} {
		in := Input{PlanText: said, NixRC: 1, Policy: testPolicy(t, []string{allUpServer(t, 200).URL}, 2000, 25)}
		in.Policy.AcceptFlakeConfig = true
		if res := Run(context.Background(), noopProbeClient(), stubHydraClient(), in); res.Stderr[len(res.Stderr)-1] != "   nothing was judged; "+advice {
			t.Errorf("%s got %q", said, res.Stderr)
		}
	}
}

// Only what is there to download may use the network. Any other builder that asks for it is
// broken, whatever it says.
func TestRun_AnOutageInABuilder(t *testing.T) {
	const name = "n74d4i153bzfbsix6n771vgb1y8k82gn-x.nix.drv"
	said := func(why string) string {
		return "error: builder for '/nix/store/" + name + "' failed with exit code 1;\n       last 1 log lines:\n       > curl: (" + why + "\n       > error: cannot download x.nix from any mirror\n"
	}
	const refused, broken, gone = "7) Failed to connect to h", "18) end of response with 9 bytes missing", "22) The requested URL returned error: 404"
	const fetches, builds = "", "x" // the path of its output, if that is known
	up, down := allUpServer(t, 200).URL, downServer(t).URL
	for what, c := range map[string]struct {
		why, output              string
		cache                    string
		verdict                  Verdict
		noSource, cannot, silent bool
	}{
		"an outage":                    {refused, fetches, up, CannotJudge, true, false, false},
		"and a cache is down":          {refused, fetches, down, CannotJudge, false, false, false},
		"it breaks off":                {broken, fetches, up, CannotJudge, false, true, false},
		"the file is gone":             {gone, fetches, up, Violation, false, false, false},
		"a package asks for it":        {refused, builds, up, Violation, false, false, false},
		"nix does not say what it was": {refused, fetches, up, Violation, false, false, true},
		"nix shows another one":        {refused, "another", up, Violation, false, false, false},
	} {
		in := Input{PlanText: said(c.why), NixRC: 1, Policy: testPolicy(t, []string{c.cache}, 2000, 25), LoadDerivations: func(drvs []string) ([][]byte, error) {
			if c.silent || !slices.Equal(drvs, []string{"/nix/store/" + name}) {
				return nil, errors.New("no such path")
			}
			if c.output == "another" {
				return [][]byte{[]byte("{}")}, nil
			}
			return [][]byte{[]byte(drvJSON(name, "", "", "", c.output))}, nil
		}}
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), in)
		if res.Verdict != c.verdict || res.Permanent || res.NoSource != c.noSource || res.CannotBuild != c.cannot {
			t.Errorf("%s: got %+v", what, res)
		}
	}
}

// What one input needs from a server is not what all need from a cache.
func TestRun_AnOutageOfAServer(t *testing.T) {
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }))
	defer private.Close()
	up, down := allUpServer(t, 200).URL, downServer(t).URL
	for _, c := range []struct {
		address, cache string
		noSource       bool
	}{
		{"https://h/x.tar.gz", up, true},
		{"https://h/0.narinfo", up, false},
		{"https://h/x.tar.gz", down, false},
		{"https://h/x.tar.gz", private.URL, true}, // it will be like that every night
	} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: "error: unable to download '" + c.address + "': HTTP error 503\n", NixRC: 1, Policy: testPolicy(t, []string{c.cache}, 2000, 25)})
		if res.Verdict != CannotJudge || res.Permanent || res.CannotBuild || res.NoSource != c.noSource {
			t.Errorf("%+v: got %+v", c, res)
		}
	}
}

// A cache answers with something damaged. Only one input may need that, but if a cache
// is down as well, waiting is better.
func TestRun_ADamagedDownloadIsCannotJudge(t *testing.T) {
	// A full disk is as little a verdict.
	for cold, advice := range map[bool]string{
		true:  "run this without --cold, or make sure that the disk has room, and that nix can write to its own files, such as ~/.cache/nix. To put the empty store on another disk, set TMPDIR.",
		false: "make sure that the disk has room, and that nix can write to its own files, such as ~/.cache/nix.",
	} {
		in := Input{PlanText: "error: writing to file: No space left on device\n", NixRC: 1, Cold: cold, Policy: testPolicy(t, []string{allUpServer(t, 200).URL}, 2000, 25)}
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), in)
		if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != CannotJudge || res.Permanent || !res.CannotBuild || last != "   nothing was judged; "+advice {
			t.Errorf("a full disk, cold %v: got %+v", cold, res)
		}
	}
	const said = "error: some substitutes for the outputs of derivation '/nix/store/ypzfm54ak0fg66apid1p5b5rsm9qcx6i-x.drv' failed (usually happens due to networking issues)\n"
	up, down := allUpServer(t, 200).URL, downServer(t).URL
	for _, c := range []struct {
		caches []string
		cannot bool
		advice string
	}{
		{[]string{up}, true, "re-run it. If that does not help, look at what nix says about the download, or delete ~/.cache/nix, where it may have kept half of it."},
		{[]string{up, down}, false, "re-run once every cache answers. To see for yourself: curl -I " + down + "/nix-cache-info"},
	} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: said, NixRC: 1, Cold: true, Policy: testPolicy(t, c.caches, 2000, 25)})
		if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != CannotJudge || res.Permanent || res.CannotBuild != c.cannot || res.Eval != nil || res.Stderr[0]+"\n" != said || last != "   nothing was judged; "+c.advice {
			t.Errorf("%v: got %+v", c.caches, res)
		}
	}
}

func TestRun_GenericEvalFailureIsViolation(t *testing.T) {
	plan := "error: attribute 'doesNotExist' missing\n"
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: plan, NixRC: 1, Policy: testPolicy(t, nil, 2000, 25)})
	if res.Verdict != Violation {
		t.Fatalf("Verdict = %d, want Violation", res.Verdict)
	}
}

func TestRun_EvalFailureStderrHasNoSpuriousBlankLine(t *testing.T) {
	// The plan is dumped verbatim, no extra blank line before the next
	// line - a naive Fprintln on the whole (newline-terminated) blob as
	// one element would add one.
	plan := "error: foo\nerror: bar\n"
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: plan, NixRC: 1, Policy: testPolicy(t, nil, 2000, 25)})
	want := []string{
		"error: foo", "error: bar", "!! flake-gate: evaluation failed (see above).",
		"   eval: other - bar",
		"   next: read the trace above - a removed or renamed nixpkgs attribute or option needs a repo change and never self-heals.",
	}
	if !equalStrings(res.Stderr, want) {
		t.Fatalf("Stderr = %#v, want %#v", res.Stderr, want)
	}
}

func TestRun_RealUnfreeEvalFailureNamesCause(t *testing.T) {
	data, err := os.ReadFile("../../testdata/real-eval-unfree.txt")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: string(data), NixRC: 1, Policy: testPolicy(t, nil, 2000, 25)})
	if res.Verdict != Violation || res.Reason != "evaluation failed: unfree" {
		t.Fatalf("Verdict/Reason = %d/%q, want Violation/%q", res.Verdict, res.Reason, "evaluation failed: unfree")
	}
	if res.Eval == nil || res.Eval.Class != "unfree" || !strings.HasPrefix(res.Eval.Detail, "lsfg-vk-2.0.0 ") {
		t.Fatalf("Eval = %+v, want the unfree cause", res.Eval)
	}
	want := []string{
		"!! flake-gate: evaluation failed (see above).",
		"   eval: unfree - lsfg-vk-2.0.0 has an unfree license (‘cc-by-nc-nd-40’), via faugus-launcher",
		"   option: home-manager.users.demo.home.activation.installPackages.data",
		`   next: needs a repo change - allowlist "lsfg-vk" as unfree (Hydra never builds it, so baseline it too), or drop the package that pulls it in. Never self-heals.`,
	}
	if got := res.Stderr[len(res.Stderr)-len(want):]; !equalStrings(got, want) {
		t.Fatalf("eval block:\n got:  %#v\n want: %#v", got, want)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A cache some machines cannot reach must not stop what never needed it.
func TestRun_UnreachableCacheOnlyMattersIfSomethingIsMissing(t *testing.T) {
	const warning = "warning: unable to download 'https://dead.example/nix-cache-info': Timeout was reached (28)\n"
	plan := buildPlan("some-pkg-1.0")
	docs := [][]byte{[]byte(drvJSON(firstKey(plan), "", "", "", hash32("outun")+"-some-pkg-1.0"))}
	up, down := allUpServer(t, 200), downServer(t)
	missing := allUpServer(t, 404)
	unknown := "don't know how to build these paths:\n  /nix/store/00000000000000000000000000000000-gone\n"
	for name, c := range map[string]struct {
		subs []string
		plan string
		base string
		wb   bool
		want Verdict
	}{
		"another cache has it":            {[]string{up.URL, down.URL}, warning + plan, "", false, Pass},
		"it is in the baseline":           {[]string{missing.URL, down.URL}, warning + plan, "some-pkg\n", false, Pass},
		"only fetches":                    {[]string{up.URL, down.URL}, warning + "this path will be fetched (1.0 MiB download, 2.0 MiB unpacked):\n  /nix/store/00000000000000000000000000000000-x\n", "", false, Pass},
		"nobody else has it":              {[]string{missing.URL, down.URL}, warning + plan, "", false, CannotJudge},
		"missing, and the cache was back": {[]string{missing.URL}, warning + plan, "", false, CannotJudge},
		"a path nix knows nothing about":  {[]string{up.URL, down.URL}, warning + unknown, "", false, CannotJudge},
		"the same without an outage":      {[]string{up.URL}, unknown, "", false, Violation},
		"measuring a baseline":            {[]string{missing.URL}, warning + plan, "", true, CannotJudge},
	} {
		docs := docs
		if !strings.Contains(c.plan, "will be built") {
			docs = nil
		}
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
			PlanText: c.plan, DerivationShowDocs: docs, Baseline: baseline.Load(c.base), WriteBaseline: c.wb, Policy: testPolicy(t, c.subs, 2000, 25),
		})
		if res.Verdict != c.want || res.Permanent {
			t.Errorf("%s: Verdict = %d, want %d: %v", name, res.Verdict, c.want, res.Stderr)
		}
		if c.want == Pass && !strings.Contains(strings.Join(res.Stderr, "\n"), "passing with substituters down") {
			t.Errorf("%s: passed without mentioning the outage: %v", name, res.Stderr)
		}
	}
}

func TestRun_UnknownSectionIsViolation(t *testing.T) {
	plan := "don't know how to build these paths:\n  /nix/store/" + hash32("u") + "-foo\n"
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: plan, NixRC: 0, Policy: testPolicy(t, []string{allUpServer(t, 404).URL}, 2000, 25)})
	if res.Verdict != Violation {
		t.Fatalf("Verdict = %d, want Violation", res.Verdict)
	}
}

func TestRun_UnrecognizedPlanIsNeverAPass(t *testing.T) {
	const (
		name  = "00000000000000000000000000000000-x"
		drv   = "  /nix/store/" + name + ".drv\n"
		out   = "  /nix/store/" + name + "\n"
		fetch = "this path will be fetched (1.0 MiB download, 2.0 MiB unpacked):\n" + out
		build = "this derivation will be built:\n" + drv
	)
	for what, c := range map[string]struct {
		plan string
		cold bool
		pass bool
	}{
		"complete":                        {plan: build + fetch, pass: true},
		"complete, after a trace":         {plan: "trace: these files are used:\n" + out + build, pass: true},
		"header without records":          {plan: "these 2 derivations will be built:\n  not-a-store-path\n"},
		"reworded header":                 {plan: "going to build 1 derivation:\n" + drv},
		"nothing at all, cold":            {plan: "warning: dirty\n", cold: true},
		"the build header reworded":       {plan: "going to build 1 derivation:\n" + drv + fetch},
		"the fetch header reworded":       {plan: build + "going to fetch 1 path:\n" + out},
		"a header much like ours":         {plan: "this path will be downloaded:\n" + out + build},
		"a shortened list":                {plan: "these 3 derivations will be built:\n" + drv + "  ... and 2 more\n"},
		"a short list, then another":      {plan: "these 2 derivations will be built:\n" + drv + fetch},
		"a short list at the end":         {plan: fetch + "these 2 derivations will be built:\n" + drv},
		"a warning in the list":           {plan: "these 2 derivations will be built:\n" + drv + "warning: busy\n" + drv},
		"a line longer than any plan has": {plan: build + strings.Repeat("x", 17<<20)},
	} {
		// The baseline tolerates x, so only the plan itself can stand in the way.
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
			PlanText: c.plan, Cold: c.cold, Policy: testPolicy(t, []string{allUpServer(t, 404).URL}, 2000, 25),
			DerivationShowDocs: [][]byte{[]byte(drvJSON(name+".drv", "", "", "", name))}, Baseline: baseline.Load("x\n"),
		})
		if passed := res.Verdict == Pass; passed != c.pass || !passed && !(res.Verdict == CannotJudge && res.Permanent) {
			t.Errorf("%s: Verdict = %d, Permanent = %v: %.300v", what, res.Verdict, res.Permanent, res.Stderr)
		}
	}
}

func TestRun_BootstrapSeedsAreCannotJudge(t *testing.T) {
	plan := buildPlan("stage0-posix-bootstrap-tools")
	docs := []byte(drvJSON(firstKey(plan), "", "", "", "x-out"))
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs}, Policy: testPolicy(t, nil, 2000, 25),
	})
	if res.Verdict != CannotJudge {
		t.Fatalf("Verdict = %d, want CannotJudge (bootstrap seeds present)", res.Verdict)
	}
}

func TestRun_MaxBuildsExceededIsCannotJudge(t *testing.T) {
	names := make([]string, 5)
	for i := range names {
		names[i] = "pkg" + itoa(i)
	}
	plan := buildPlan(names...)
	loaded := false
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, Policy: testPolicy(t, nil, 2, 25),
		LoadDerivations: func([]string) ([][]byte, error) { loaded = true; return nil, nil },
	})
	if res.Verdict != CannotJudge {
		t.Fatalf("Verdict = %d, want CannotJudge (build count %d > cap 2)", res.Verdict, len(names))
	}
	if loaded {
		t.Fatal("derivations were loaded past the max-builds cap; the cap must fail fast")
	}
}

func TestRun_DerivationLoadFailureIsCannotJudge(t *testing.T) {
	plan := buildPlan("pkg")
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, Policy: testPolicy(t, nil, 2000, 25),
		LoadDerivations: func([]string) ([][]byte, error) { return nil, errors.New("daemon gone") },
	})
	if res.Verdict != CannotJudge || res.Permanent {
		t.Fatalf("Verdict = %d, want CannotJudge for a failed nix derivation show", res.Verdict)
	}
}

func TestRun_ClassifyMismatchIsCannotJudge(t *testing.T) {
	plan := buildPlan("foo", "bar")
	key := firstKey(buildPlan("foo"))
	docs := []byte(drvJSON(key, "", "", "", "x-out"))
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs}, Policy: testPolicy(t, nil, 2000, 25),
	})
	if res.Verdict != CannotJudge {
		t.Fatalf("Verdict = %d, want CannotJudge (classified count must equal candidate count)", res.Verdict)
	}
}

func TestRun_BlockedViolation(t *testing.T) {
	plan := buildPlan("niri-25.08")
	key := firstKey(plan)
	docs := []byte(drvJSON(key, `{"name":"niri-25.08"}`, "", "", hash32("out")+"-niri-25.08"))
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{srv.URL}, 2000, 25),
	})
	if res.Verdict != Violation {
		t.Fatalf("Verdict = %d, want Violation", res.Verdict)
	}
	if len(res.Violations) != 1 || res.Violations[0].Kind != "blocked" {
		t.Fatalf("Violations = %+v, want one blocked violation", res.Violations)
	}
	if !strings.Contains(res.Violations[0].Hint, "hydra-check niri") {
		t.Fatalf("Hint = %q, missing expected BLOCK hint", res.Violations[0].Hint)
	}
	if !strings.Contains(res.Violations[0].HydraDetail, "Hydra unreachable") {
		t.Fatalf("HydraDetail = %q, want a hydra verdict to have run for a BLOCK violation", res.Violations[0].HydraDetail)
	}
	foundNext := false
	for _, l := range res.Stderr {
		if strings.HasPrefix(l, "   next:") {
			foundNext = true
		}
	}
	if foundNext {
		t.Fatalf("a \"next:\" hint must only follow a NEW violation, never a BLOCK one: %v", res.Stderr)
	}
}

func TestRun_NewUnservedNotInBaselineIsViolation(t *testing.T) {
	plan := buildPlan("some-random-pkg-1.0")
	key := firstKey(plan)
	docs := []byte(drvJSON(key, "", "", "", hash32("out2")+"-some-random-pkg-1.0"))
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{srv.URL}, 2000, 25),
	})
	if res.Verdict != Violation {
		t.Fatalf("Verdict = %d, want Violation", res.Verdict)
	}
	if res.Violations[0].Kind != "new" || res.Violations[0].Pname != "some-random-pkg" {
		t.Fatalf("Violations[0] = %+v", res.Violations[0])
	}
	joined := strings.Join(res.Stderr, "\n")
	if !strings.Contains(joined, "not in baseline.txt") {
		t.Fatalf("stderr must name the baseline file's actual basename, got: %s", joined)
	}
	if !strings.Contains(joined, "next:") {
		t.Fatalf("a NEW violation must be followed by a \"next:\" hint, got: %s", joined)
	}
}

func TestRun_BaselineTolerated(t *testing.T) {
	plan := buildPlan("xivlauncher-core-1.0")
	key := firstKey(plan)
	docs := []byte(drvJSON(key, "", "", "", hash32("out3")+"-xivlauncher-core-1.0"))
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{srv.URL}, 2000, 25), Baseline: baseline.Load("xivlauncher-core\n"),
	})
	if res.Verdict != Pass {
		t.Fatalf("Verdict = %d, want Pass (baselined pname)", res.Verdict)
	}
	if !strings.Contains(res.Summary, "1 tolerated") {
		t.Fatalf("Summary = %q, want it to count the tolerated row", res.Summary)
	}
}

func TestRun_KmodClosureCarveOutAvoidsBlock(t *testing.T) {
	plan := buildPlan("linux-cachyos-6.1.2-modules-shrunk")
	key := firstKey(plan)
	docs := []byte(drvJSON(key, "", "", "", hash32("out4")+"-linux-cachyos-6.1.2-modules-shrunk"))
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{srv.URL}, 2000, 25),
	})
	if res.Verdict != Pass {
		t.Fatalf("Verdict = %d, want Pass (kmod closure must be a config-artifact, not BLOCK): stderr=%v", res.Verdict, res.Stderr)
	}
	if !strings.Contains(res.Summary, "1 config-artifacts") {
		t.Fatalf("Summary = %q, want 1 config-artifacts", res.Summary)
	}
}

func TestRun_TrivialBuilderUnservedIsNotAViolation(t *testing.T) {
	plan := buildPlan("some-nupkg-repack")
	key := firstKey(plan)
	env := `{"stdenv":"/nix/store/` + hash32("sd") + `-stdenv-linux-no-cc","src":"` + hash32("sr") + `-Foo.1.2.3.nupkg"}`
	docs := []byte(drvJSON(key, env, "", "", hash32("out5")+"-some-nupkg-repack"))
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{srv.URL}, 2000, 25),
	})
	if res.Verdict != Pass {
		t.Fatalf("Verdict = %d, want Pass (trivial nupkg repack, unserved but cheap): stderr=%v", res.Verdict, res.Stderr)
	}
	if !strings.Contains(res.Summary, "1 trivial-builders") {
		t.Fatalf("Summary = %q, want 1 trivial-builders", res.Summary)
	}
}

func TestRun_SummaryCountsRawRowsListsDeduped(t *testing.T) {
	plan := buildPlan("repack-1.0", "repack-2.0")
	var keys []string
	for _, line := range strings.Split(plan, "\n") {
		if l := strings.TrimSpace(line); strings.HasPrefix(l, "/nix/store/") {
			keys = append(keys, strings.TrimPrefix(l, "/nix/store/"))
		}
	}
	env := `{"stdenv":"/nix/store/` + hash32("sd") + `-stdenv-linux-no-cc","src":"` + hash32("sr") + `-Foo.1.2.3.nupkg"}`
	docs := [][]byte{
		[]byte(drvJSON(keys[0], env, "", "", "/nix/store/"+hash32("outa")+"-repack-1.0")),
		[]byte(drvJSON(keys[1], env, "", "", "/nix/store/"+hash32("outb")+"-repack-2.0")),
	}
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: docs,
		Policy: testPolicy(t, []string{srv.URL}, 2000, 25),
	})
	lines := strings.Split(res.Summary, "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], " 2 trivial-builders,") || !strings.HasSuffix(lines[1], "seconds): repack ") {
		t.Fatalf("Summary = %q, want a raw count of 2 over a deduped list", res.Summary)
	}
	if res.Counts.Trivial != 2 {
		t.Fatalf("Counts.Trivial = %d, want 2 (raw rows, like bash)", res.Counts.Trivial)
	}
}

func TestRun_I686UnderCapIsTolerated(t *testing.T) {
	plan := buildPlan("some-i686-leaf")
	key := firstKey(plan)
	docs := []byte(drvJSON(key, "", "", "i686-linux", hash32("out6")+"-some-i686-leaf"))
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{srv.URL}, 2000, 25),
	})
	if res.Verdict != Pass {
		t.Fatalf("Verdict = %d, want Pass (1 i686 leaf is under the cap): stderr=%v", res.Verdict, res.Stderr)
	}
	if !strings.Contains(res.Summary, "1 i686-tolerated") {
		t.Fatalf("Summary = %q", res.Summary)
	}
}

func i686Plan(t *testing.T, n int) (string, [][]byte) {
	t.Helper()
	names := make([]string, n)
	for i := range names {
		names[i] = "i686-leaf-" + itoa(i)
	}
	plan := buildPlan(names...)
	var rows []string
	for i, name := range names {
		full := hash32("p"+itoa(i)+name) + "-" + name
		rows = append(rows, `"`+full+`":{"env":{},"system":"i686-linux","outputs":{"out":{"path":"`+hash32("o"+itoa(i))+`-`+name+`"}}}`)
	}
	return plan, [][]byte{[]byte(`{"derivations":{` + strings.Join(rows, ",") + `}}`)}
}

func TestRun_I686OverCapIsViolation(t *testing.T) {
	plan, docs := i686Plan(t, 3)
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: docs,
		Policy: testPolicy(t, []string{srv.URL}, 2000, 2),
	})
	if res.Verdict != Violation || !res.I686OverCap {
		t.Fatalf("Verdict = %d I686OverCap=%v, want Violation+true (3 i686 leaves > cap 2): stderr=%v", res.Verdict, res.I686OverCap, res.Stderr)
	}
}

func TestRun_I686CapSkippedInWriteBaselineMode(t *testing.T) {
	plan, docs := i686Plan(t, 3)
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: docs,
		Policy: testPolicy(t, []string{srv.URL}, 2000, 2), WriteBaseline: true,
	})
	if res.Verdict != Pass || res.I686OverCap {
		t.Fatalf("Verdict = %d I686OverCap=%v, want Pass+false (the i686 cap is skipped entirely in --write-baseline mode): stderr=%v", res.Verdict, res.I686OverCap, res.Stderr)
	}
}

func TestRun_UnreachableSubstituterWithNoFalloutPasses(t *testing.T) {
	plan := buildPlan("ordinary-pkg")
	key := firstKey(plan)
	docs := []byte(drvJSON(key, `{"preferLocalBuild":"1"}`, "", "", "x-out"))
	down := downServer(t)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{down.URL}, 2000, 25),
	})
	if res.Verdict != Pass {
		t.Fatalf("Verdict = %d, want Pass (local-by-policy row, substituter down but irrelevant): stderr=%v", res.Verdict, res.Stderr)
	}
	found := false
	for _, l := range res.Stderr {
		if strings.Contains(l, "passing with substituters down") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected the \"passing with substituters down\" warning, got stderr=%v", res.Stderr)
	}
}

func TestRun_UnreachableSubstituterWithViolationIsCannotJudge(t *testing.T) {
	plan := buildPlan("niri-25.08")
	key := firstKey(plan)
	docs := []byte(drvJSON(key, "", "", "", hash32("out7")+"-niri-25.08"))
	down := downServer(t)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{down.URL}, 2000, 25),
	})
	if res.Verdict != CannotJudge || res.Permanent {
		t.Fatalf("Verdict = %d, Permanent = %v, want a retryable CannotJudge (a violation when a substituter was down must be treated as a possible phantom): stderr=%v", res.Verdict, res.Permanent, res.Stderr)
	}
	// The summary line prints UNCONDITIONALLY before this check - stdout
	// must still carry the counts even though the run exits 2.
	if !strings.Contains(res.Summary, "1 violations") {
		t.Fatalf("Summary = %q, want the normal counts line even on this cannot-judge exit", res.Summary)
	}
}

// nix's own words, then Lix's, then an old alias.
var refusalWarnings = []string{
	"warning: ignoring untrusted flake configuration setting 'extra-substituters'.\nPass '--accept-flake-config' to trust it\n",
	"warning: ignoring untrusted flake configuration setting 'substituters', pass '--accept-flake-config' to trust it (may allow the flake to gain root, see the nix.conf manual page)\n",
	"warning: ignoring untrusted flake configuration setting 'extra-binary-caches'.\n",
}

func TestRun_PolicyCacheNixWillNotUse(t *testing.T) {
	plan := buildPlan("served-pkg-1.0", "tolerated-pkg-1.0")
	keys := strings.Fields(plan[strings.Index(plan, "\n"):])
	served, tolerated := hash32("outserved"), hash32("outtolerated")
	docs := [][]byte{
		[]byte(drvJSON(path.Base(keys[0]), "", "", "", served+"-served-pkg-1.0")),
		[]byte(drvJSON(path.Base(keys[1]), "", "", "", tolerated+"-tolerated-pkg-1.0")),
	}
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cachetest.Answer(w, r, func(h string) bool { return h == served })
	}))
	defer cache.Close()
	run := func(warning string, maxBuilds int, nixHas []string, writeBaseline bool) Result {
		return Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
			PlanText: warning + plan, DerivationShowDocs: docs, WriteBaseline: writeBaseline,
			Baseline: baseline.Load("tolerated-pkg\n"), Policy: testPolicy(t, []string{cache.URL}, maxBuilds, 25),
			NixConfig: func() (nixconf.Sources, bool) {
				return nixconf.Sources{Client: nixconf.Settings{"substituters": nixHas}}, true
			},
		})
	}

	for _, warning := range refusalWarnings {
		for _, maxBuilds := range []int{2000, 1} {
			res := run(warning, maxBuilds, []string{"https://cache.nixos.org/"}, false)
			joined := strings.Join(res.Stderr, "\n")
			if res.Verdict != CannotJudge || !res.Permanent || !strings.Contains(joined, "set acceptFlakeConfig") || !strings.Contains(res.Reason, cache.URL) {
				t.Errorf("maxBuilds %d: Verdict = %d, Permanent = %v, want a permanent CannotJudge naming the cache: %s", maxBuilds, res.Verdict, res.Permanent, joined)
			}
			if strings.Contains(joined, "re-run once") {
				t.Errorf("must not suggest that a re-run helps: %s", joined)
			}
		}
		if res := run(warning, 2000, []string{cache.URL + "/?priority=3"}, false); res.Verdict != Pass {
			t.Errorf("nix.conf has the cache too: Verdict = %d, want Pass: %v", res.Verdict, res.Stderr)
		}
		if res := run(warning, 2000, nil, true); res.Verdict != Pass {
			t.Errorf("write-baseline hands nix its substituters: Verdict = %d, want Pass: %v", res.Verdict, res.Stderr)
		}
	}
	// Nix says nothing about a cache it never heard of, or was not allowed to use.
	for _, warning := range []string{"", "warning: ignoring untrusted substituter '" + cache.URL + "', you are not a trusted user.\n"} {
		res := run(warning, 2000, []string{"https://cache.nixos.org/"}, false)
		if joined := strings.Join(res.Stderr, "\n"); res.Verdict != CannotJudge || !res.Permanent || !strings.Contains(joined, "nix does not use "+cache.URL) || !strings.Contains(joined, "served-pkg") {
			t.Errorf("%q: Verdict = %d, Permanent = %v: %s", warning, res.Verdict, res.Permanent, joined)
		}
	}
	if res := run("", 2000, []string{cache.URL}, false); res.Verdict != Pass || len(res.Stderr) != 0 {
		t.Errorf("nix uses the cache: Verdict = %d, want a silent Pass: %v", res.Verdict, res.Stderr)
	}
	if res := run("", 1, nil, false); res.Verdict != CannotJudge || res.Permanent {
		t.Errorf("over the cap without a refusal must stay retryable: %d %v", res.Verdict, res.Permanent)
	}
}

// The cases around a cache nix does not have in nix.conf.
func TestRun_WhoUsesTheCache(t *testing.T) {
	const name = "served-pkg-1.0"
	plan := buildPlan(name)
	docs := [][]byte{[]byte(drvJSON(path.Base(strings.Fields(plan[strings.Index(plan, "\n"):])[0]), "", "", "", hash32("out")+"-"+name))}
	cache := allUpServer(t, 200)
	asks := nixconf.Settings{"extra-substituters": {cache.URL}}
	for what, c := range map[string]struct {
		warning   string
		elsewhere bool
		config    nixconf.Sources
		unknown   bool
		want      Verdict
		says      string
	}{
		"nix.conf has it, with options":             {config: nixconf.Sources{Client: nixconf.Settings{"substituters": {cache.URL + "/?priority=3"}}}, want: Pass},
		"the flake asks for it, and may":            {config: nixconf.Sources{Flake: asks}, want: Pass},
		"the flake asks for it, unheard":            {warning: refusalWarnings[0], config: nixconf.Sources{Flake: asks}, want: CannotJudge, says: "set acceptFlakeConfig"},
		"the daemon does not trust us":              {config: nixconf.Sources{Flake: asks, Untrusted: true}, want: CannotJudge, says: "add those substituters and their public keys to /etc/nix/nix.conf (the nix daemon ignores this user's own): "},
		"the flake only adds another":               {config: nixconf.Sources{Flake: nixconf.Settings{"extra-substituters": {"https://a"}}}, want: CannotJudge, says: "nothing was judged; add those substituters and their public keys to nix.conf: "},
		"the flake has a list of its own":           {config: nixconf.Sources{Client: nixconf.Settings{"substituters": {cache.URL}}, Flake: nixconf.Settings{"substituters": {"https://a"}, "extra-substituters": {cache.URL}}}, want: CannotJudge, says: "nothing was judged; add those substituters to substituters in the flake's nixConfig, or set only extra-substituters there"},
		"the same, and the daemon would":            {config: nixconf.Sources{Untrusted: true, Daemon: nixconf.Settings{"substituters": {cache.URL}}, Flake: nixconf.Settings{"substituters": {"https://a"}}}, want: CannotJudge, says: "nothing was judged; add those substituters to substituters in the flake's nixConfig"},
		"the same, and the daemon would not":        {config: nixconf.Sources{Untrusted: true, Flake: nixconf.Settings{"substituters": {"https://a"}}}, want: CannotJudge, says: "nothing was judged; add those substituters and their public keys to /etc/nix/nix.conf"},
		"the daemon would, if we asked":             {config: nixconf.Sources{Untrusted: true, Daemon: nixconf.Settings{"trusted-substituters": {cache.URL + "/"}}}, want: CannotJudge, says: "add those substituters to extra-substituters in this user's nix.conf, spelled as in /etc/nix/nix.conf"},
		"unheard, and the daemon does not trust us": {warning: refusalWarnings[0], config: nixconf.Sources{Flake: asks, Untrusted: true}, want: CannotJudge, says: "nothing was judged; add those substituters and their public keys to /etc/nix/nix.conf (the nix daemon ignores this user's own)."},
		"unheard, but the daemon would":             {warning: refusalWarnings[0], config: nixconf.Sources{Flake: asks, Untrusted: true, Daemon: nixconf.Settings{"trusted-substituters": {cache.URL}}}, want: CannotJudge, says: "nothing was judged; set acceptFlakeConfig in the policy"},
		"allowed, but nobody asks for it":           {config: nixconf.Sources{Client: nixconf.Settings{"trusted-substituters": {cache.URL}}}, want: CannotJudge, says: "nix does not use"},
		"the system is for another machine":         {elsewhere: true, want: Pass, says: "-- flake-gate: nix does not use " + cache.URL + " on this machine. Counted as cached because the policy lists it: served-pkg"},
		"nix does not say what it uses":             {unknown: true, want: Pass},
		"the toplevel is another flake":             {config: nixconf.Sources{FlakeUnknown: true}, want: Pass},
	} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
			PlanText: c.warning + plan, DerivationShowDocs: docs, Policy: testPolicy(t, []string{cache.URL}, 2000, 25), Elsewhere: c.elsewhere,
			NixConfig: func() (nixconf.Sources, bool) { return c.config, !c.unknown },
		})
		joined := strings.Join(res.Stderr, "\n")
		if res.Verdict != c.want || !strings.Contains(joined, c.says) || c.says == "" && joined != "" {
			t.Errorf("%s: Verdict = %d, want %d: %s", what, res.Verdict, c.want, joined)
		}
	}
}

// The plan counts what a cache has or had, whoever signed it.
func TestRun_WhatIsWrongWithTheFetchList(t *testing.T) {
	plan := "this path will be fetched (1.0 MiB download, 2.0 MiB unpacked):\n  /nix/store/" + hash32("fetched") + "-big-browser-1.0\n"
	has, empty := allUpServer(t, 200).URL, allUpServer(t, 404).URL
	uses := func(subs ...string) nixconf.Sources {
		return nixconf.Sources{RequireSigs: true, Client: nixconf.Settings{"substituters": subs, "trusted-public-keys": {"k:x"}}}
	}
	with := func(s nixconf.Sources, f func(*nixconf.Sources)) nixconf.Sources { f(&s); return s }
	for what, c := range map[string]struct {
		config        nixconf.Sources
		writeBaseline bool
		want          Verdict
		permanent     bool
		says          string
		policy        string
	}{
		"nobody signed it":                               {config: uses(has), want: CannotJudge, permanent: true, says: "nix trusts no key of " + has + " (signed by nobody), and compiles the 1 path(s) it could fetch from there: big-browser"},
		"not a cache of the policy":                      {config: uses(empty, has), want: CannotJudge, permanent: true, says: "nix trusts no key of " + has},
		"the cache dropped it":                           {config: uses(empty), want: Pass, says: "-- flake-gate: could not confirm 1 path(s) nix plans to fetch"},
		"the daemon ignores us":                          {config: with(uses(has), func(s *nixconf.Sources) { s.Untrusted, s.Daemon = true, nixconf.Settings{"substituters": {empty}} }), want: CannotJudge, permanent: true, says: "the nix daemon does not let this user add caches", policy: has},
		"the daemon ignores us, but it may be somewhere": {config: with(uses(has), func(s *nixconf.Sources) { s.Untrusted, s.Daemon = true, nixconf.Settings{"substituters": {empty}} }), want: Pass, says: "could not confirm 1 path(s)"},
		"the flake has keys of its own":                  {config: with(uses(has), func(s *nixconf.Sources) { s.Flake = nixconf.Settings{"trusted-public-keys": {"k:x"}} }), want: CannotJudge, permanent: true, says: "add the cache's public key to trusted-public-keys in the flake's nixConfig, or set only extra-trusted-public-keys there: trusted-public-keys replaces every other list. If a key"},
		"the daemon ignores our key":                     {config: with(uses(has), func(s *nixconf.Sources) { s.Untrusted, s.Daemon = true, nixconf.Settings{"substituters": {has}} }), want: CannotJudge, permanent: true, says: "add the cache's public key to trusted-public-keys in /etc/nix/nix.conf (the nix daemon ignores this user's own). If a key"},
		"a cache does not answer":                        {config: uses("http://127.0.0.1:1"), want: Pass, says: "could not confirm 1 path(s)"},
		"refused, and another is down":                   {config: uses(has, "http://127.0.0.1:1"), want: CannotJudge, says: "Another cache did not answer"},
		"a cache not on the web":                         {config: uses("s3://x"), want: Pass, says: "could not confirm 1 path(s)"},
		"the toplevel is elsewhere":                      {config: with(uses(has), func(s *nixconf.Sources) { s.NoSigCheck = "of this" }), want: Pass, says: "-- flake-gate: signatures were not checked, because of this."},
		"signatures are not needed":                      {config: with(uses(has), func(s *nixconf.Sources) { s.RequireSigs = false }), want: Pass},
		"measuring":                                      {config: uses(has), writeBaseline: true, want: Pass},
	} {
		res := Run(context.Background(), &probe.Client{RetryPause: 1}, stubHydraClient(), Input{
			PlanText: plan, Policy: testPolicy(t, []string{cmp.Or(c.policy, empty)}, 2000, 25), WriteBaseline: c.writeBaseline, Elsewhere: true, Cold: true,
			NixConfig: func() (nixconf.Sources, bool) { return c.config, true },
		})
		joined := strings.Join(res.Stderr, "\n")
		if res.Verdict != c.want || res.Permanent != c.permanent || !strings.Contains(joined, c.says) || c.says == "" && joined != "" {
			t.Errorf("%s: Verdict = %d, Permanent = %v: %s", what, res.Verdict, res.Permanent, joined)
		}
	}
}

// One output in a cache is no use to a build that needs another.
func TestRun_CacheWithSomeOutputsOnly(t *testing.T) {
	plan := buildPlan("split-1.0")
	key := path.Base(strings.Fields(plan[strings.Index(plan, "\n"):])[0])
	out, dev := hash32("splitout"), hash32("splitdev")
	doc := `{"version":4,"derivations":{"` + key + `":{"system":"x86_64-linux","outputs":{"dev":{"path":"` + dev + `-split-1.0-dev"},"out":{"path":"` + out + `-split-1.0"}}}}}`
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cachetest.Answer(w, r, func(h string) bool { return h == out })
	}))
	defer cache.Close()
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, DerivationShowDocs: [][]byte{[]byte(doc)}, Policy: testPolicy(t, []string{cache.URL}, 2000, 25),
	})
	if res.Verdict != Violation || len(res.Violations) != 1 || res.Violations[0].Out != dev+"-split-1.0-dev" {
		t.Errorf("Verdict = %d, violations %+v, want the missing dev output", res.Verdict, res.Violations)
	}
}

// What Hydra was not asked about, or did not answer, may have failed for now.
func TestRun_WriteBaselineTakesAnAnswerFromHydra(t *testing.T) {
	plan := buildPlan("unfree-1.0")
	docs := [][]byte{[]byte(drvJSON(path.Base(strings.Fields(plan[strings.Index(plan, "\n"):])[0]), "", "", "", hash32("o")+"-unfree-1.0"))}
	run := func(maxLookups int) Result {
		return Run(context.Background(), noopProbeClient(), &hydra.Client{BaseURL: "http://127.0.0.1:1", Jobset: "nixos/unstable", MaxLookups: maxLookups}, Input{
			PlanText: plan, DerivationShowDocs: docs, WriteBaseline: true, Policy: testPolicy(t, []string{allUpServer(t, 404).URL}, 2000, 25),
		})
	}
	res := run(10)
	if joined := strings.Join(res.Stderr, "\n"); res.Verdict != CannotJudge || res.Permanent || res.Summary != "" || !strings.Contains(joined, "Hydra does not answer") || !strings.Contains(joined, "set hydra.maxLookups to 0") {
		t.Errorf("Verdict = %d, Permanent = %v, Summary %q: %s", res.Verdict, res.Permanent, res.Summary, joined)
	}
	if res := run(0); res.Verdict != Pass || !slices.Equal(res.MeasuredUnserved, []string{"unfree"}) {
		t.Errorf("told not to ask: Verdict = %d, measured %v", res.Verdict, res.MeasuredUnserved)
	}
}

func TestRun_BlockRuleWithoutAHintStillBlocks(t *testing.T) {
	plan := buildPlan("plain-1.0")
	docs := []byte(drvJSON(firstKey(plan), "", "", "", hash32("outbh")+"-plain-1.0"))
	srv := allUpServer(t, 404)
	pol := testPolicy(t, []string{srv.URL}, 2000, 25)
	pol.Block = []policy.BlockEntry{{Prefix: "plain"}}
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, DerivationShowDocs: [][]byte{docs}, Baseline: baseline.Load("plain\n"), Policy: pol,
	})
	if res.Verdict != Violation || res.Violations[0].Kind != "blocked" || strings.Contains(strings.Join(res.Stderr, "\n"), "expected from") {
		t.Fatalf("Verdict = %d, want a blocked violation although it is in the baseline: %v", res.Verdict, res.Stderr)
	}
}

func TestRun_SaysWhenThereIsNoBaseline(t *testing.T) {
	plan := buildPlan("plain-1.0")
	docs := []byte(drvJSON(firstKey(plan), "", "", "", hash32("outnb")+"-plain-1.0"))
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, DerivationShowDocs: [][]byte{docs}, Policy: testPolicy(t, []string{srv.URL}, 2000, 25), NoBaselineFile: true,
	})
	if joined := strings.Join(res.Stderr, "\n"); !strings.Contains(joined, "(there is no baseline.txt; ") {
		t.Fatalf("stderr = %s", joined)
	}
}

// What a wait fixes must not be tolerated forever.
func TestRun_WriteBaselineLeavesOutWhatHydraFailedToBuild(t *testing.T) {
	plan := buildPlan("broken-1.0", "wrapper-1.0", "known-1.0")
	var docs [][]byte
	hash := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(plan), "\n")[1:] {
		key := path.Base(strings.TrimSpace(l))
		name := key[33:]
		hash[name] = hash32("out" + name)
		docs = append(docs, []byte(drvJSON(key, "", "", "", hash[name]+"-"+name)))
	}
	hydraSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		job := r.URL.Query().Get("job")
		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(404)
		case strings.HasPrefix(r.URL.Path, "/build/"):
			w.Write([]byte(`{"buildoutputs":{"out":{"path":"/nix/store/` + hash["broken-1.0"] + `-broken-1.0"}}}`))
		case strings.Contains(job, "broken"):
			w.Write([]byte(`[{"id":1,"buildstatus":1,"finished":1}]`))
		case strings.Contains(job, "known"):
			t.Error("a package already in the baseline needs no lookup")
			fallthrough
		default:
			w.Write([]byte(`[]`))
		}
	}))
	defer hydraSrv.Close()
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), &hydra.Client{BaseURL: hydraSrv.URL, Jobset: "nixos/unstable", MaxLookups: 10}, Input{
		PlanText: plan, DerivationShowDocs: docs, Policy: testPolicy(t, []string{srv.URL}, 2000, 25),
		Baseline: baseline.Load("known\n"), WriteBaseline: true,
	})
	if got := strings.Join(res.MeasuredUnserved, ","); got != "known,wrapper" {
		t.Errorf("measured %s, want known,wrapper", got)
	}
	if len(res.NotMeasured) != 1 || res.NotMeasured[0].Pname != "broken" || res.NotMeasured[0].HydraClass != "failed-upstream" {
		t.Errorf("NotMeasured = %+v, want broken", res.NotMeasured)
	}
}

func TestRun_UnreadableNixOutputIsPermanent(t *testing.T) {
	plan := buildPlan("some-pkg-1.0")
	srv := allUpServer(t, 200)
	for _, doc := range []string{`{"version":5,"derivations":{}}`, `{"version":4,"derivations":{}}`} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
			PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{[]byte(doc)},
			Policy: testPolicy(t, []string{srv.URL}, 2000, 25),
		})
		if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != CannotJudge || !res.Permanent || !strings.Contains(last, "update flake-gate") {
			t.Errorf("%s: Verdict = %d, Permanent = %v, last line %q", doc, res.Verdict, res.Permanent, last)
		}
	}
}

func TestRun_WriteBaselineMode_MeasuresWithoutTolerateOrViolation(t *testing.T) {
	plan := buildPlan("freshly-unserved-pkg-1.0")
	key := firstKey(plan)
	docs := []byte(drvJSON(key, "", "", "", hash32("outwb")+"-freshly-unserved-pkg-1.0"))
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), &hydra.Client{}, Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{srv.URL}, 2000, 25), WriteBaseline: true,
	})
	if res.Verdict != Pass {
		t.Fatalf("Verdict = %d, want Pass (write-baseline mode: ordinary unserved rows are measurement only): stderr=%v", res.Verdict, res.Stderr)
	}
	if len(res.Tolerated) != 0 || res.Counts.Violations != 0 {
		t.Fatalf("got Tolerated=%v Violations=%d, want neither tolerated nor violated", res.Tolerated, res.Counts.Violations)
	}
	if !containsString(res.MeasuredUnserved, "freshly-unserved-pkg") {
		t.Fatalf("MeasuredUnserved = %v, want freshly-unserved-pkg", res.MeasuredUnserved)
	}
}

func TestRun_WriteBaselineMode_BlockStillViolates(t *testing.T) {
	plan := buildPlan("niri-25.08")
	key := firstKey(plan)
	docs := []byte(drvJSON(key, "", "", "", hash32("outwb2")+"-niri-25.08"))
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{srv.URL}, 2000, 25), WriteBaseline: true,
	})
	if res.Verdict != Violation {
		t.Fatalf("Verdict = %d, want Violation (BLOCK fires even in --write-baseline mode): stderr=%v", res.Verdict, res.Stderr)
	}
	if len(res.Violations) != 1 || res.Violations[0].Kind != "blocked" {
		t.Fatalf("Violations = %+v", res.Violations)
	}
}

func TestRun_WriteBaselineMode_RefusesDuringOutage(t *testing.T) {
	plan := buildPlan("ordinary-pkg-1.0")
	key := firstKey(plan)
	docs := []byte(drvJSON(key, "", "", "", hash32("outwb3")+"-ordinary-pkg-1.0"))
	down := downServer(t)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{down.URL}, 2000, 25), WriteBaseline: true,
	})
	if res.Verdict != CannotJudge {
		t.Fatalf("Verdict = %d, want CannotJudge (never write a baseline measured during an outage): stderr=%v", res.Verdict, res.Stderr)
	}
	joined := strings.Join(res.Stderr, "\n")
	if !strings.Contains(joined, "not writing a baseline measured while substituters were unreachable") {
		t.Fatalf("stderr = %s, missing the refusal reason", joined)
	}
}

// hydraSequenceServer records, in call order, the pname each
// /api/latestbuilds lookup was made for (parsed from the "job" query
// param), and returns an empty build list (no-hydra-job) for everything.
func hydraSequenceServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seq []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead { // the log of the build
			w.WriteHeader(404)
			return
		}
		job := r.URL.Query().Get("job") // "nixpkgs.<pname>.<system>"
		mu.Lock()
		seq = append(seq, job)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string{}, seq...) }
}

func TestRun_ViolationsAndHydraBudgetAreInDeterministicPnameOrder(t *testing.T) {
	// Three BLOCK/NEW-worthy pnames, deliberately built in reverse-sorted
	// plan order, with a Hydra budget of 2: output follows a SORTED
	// (pname, drv) order, and that sort also decides which rows spend the
	// lookup budget.
	names := []string{"zzz-pkg-1.0", "mesa-1.0", "aaa-pkg-1.0"} // mesa hits BLOCK
	plan := buildPlan(names...)
	var rows []string
	for i, n := range names {
		full := hash32("p"+itoa(i)+n) + "-" + n
		rows = append(rows, `"`+full+`":{"env":{},"system":"x86_64-linux","outputs":{"out":{"path":"`+hash32("o"+itoa(i)+n)+`-`+n+`"}}}`)
	}
	docs := []byte(`{"derivations":{` + strings.Join(rows, ",") + `}}`)

	hydraSrv, seqFn := hydraSequenceServer(t)
	narinfoSrv := allUpServer(t, 404)
	hc := &hydra.Client{BaseURL: hydraSrv.URL, Jobset: "nixos/unstable", MaxLookups: 2}

	res := Run(context.Background(), noopProbeClient(), hc, Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{narinfoSrv.URL}, 2000, 25),
	})
	if res.Verdict != Violation {
		t.Fatalf("Verdict = %d, want Violation: stderr=%v", res.Verdict, res.Stderr)
	}
	if len(res.Violations) != 3 {
		t.Fatalf("got %d violations, want 3: %+v", len(res.Violations), res.Violations)
	}
	wantPnameOrder := []string{"aaa-pkg", "mesa", "zzz-pkg"}
	for i, v := range res.Violations {
		if v.Pname != wantPnameOrder[i] {
			t.Fatalf("Violations[%d].Pname = %q, want %q (sorted by pname): %+v", i, v.Pname, wantPnameOrder[i], res.Violations)
		}
	}
	// Budget is 2: only the first two in sorted order (aaa-pkg, mesa)
	// actually reach the network; zzz-pkg's lookup must be skipped.
	var seq []string // the packages, each asked for under several names
	for _, job := range seqFn() {
		if p := strings.Split(job, "."); len(p) == 3 && !strings.Contains(p[1], "_") {
			seq = append(seq, p[1])
		}
	}
	if len(seq) != 2 {
		t.Fatalf("got %d packages looked up, want exactly 2 (budget): %v", len(seq), seq)
	}
	if !strings.Contains(seq[0], "aaa-pkg") || !strings.Contains(seq[1], "mesa") {
		t.Fatalf("Hydra call order = %v, want aaa-pkg then mesa", seq)
	}
	for _, v := range res.Violations {
		if v.Pname == "zzz-pkg" && !strings.Contains(v.HydraDetail, "budget") {
			t.Fatalf("zzz-pkg's HydraDetail = %q, want a budget-skipped message", v.HydraDetail)
		}
	}
}

func TestRun_NextHintMentionsFailedUpstreamJobsetDash(t *testing.T) {
	plan := buildPlan("some-new-pkg-1.0")
	key := firstKey(plan)
	hash := hash32("outnh")
	docs := []byte(drvJSON(key, "", "", "", hash+"-some-new-pkg-1.0"))
	srv := allUpServer(t, 404)

	status1 := 1
	hydraSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/latestbuilds"):
			w.Write([]byte(`[{"id":1,"buildstatus":` + itoa(status1) + `,"finished":1}]`))
		case strings.HasPrefix(r.URL.Path, "/build/1"):
			w.Write([]byte(`{"buildoutputs":{"out":{"path":"/nix/store/` + hash + `-some-new-pkg-1.0"}}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer hydraSrv.Close()
	hc := &hydra.Client{BaseURL: hydraSrv.URL, Jobset: "nixos/unstable", MaxLookups: 10}

	res := Run(context.Background(), noopProbeClient(), hc, Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{srv.URL}, 2000, 25),
	})
	if res.Verdict != Violation {
		t.Fatalf("Verdict = %d, want Violation: stderr=%v", res.Verdict, res.Stderr)
	}
	joined := strings.Join(res.Stderr, "\n")
	if !strings.Contains(joined, "next: hold - it is unlikely to build here either; self-heals once nixos-unstable ships a fixed eval") {
		t.Fatalf("stderr = %s, missing the failed-upstream next-hint with the jobset dash-joined", joined)
	}
}

func TestRun_NextHintNamesPolicyBaselineCommand(t *testing.T) {
	plan := buildPlan("some-new-pkg-1.0")
	docs := []byte(drvJSON(firstKey(plan), "", "", "", hash32("outbc")+"-some-new-pkg-1.0"))
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: plan, NixRC: 0, DerivationShowDocs: [][]byte{docs},
		Policy: testPolicy(t, []string{srv.URL}, 2000, 25),
	})
	if joined := strings.Join(res.Stderr, "\n"); !strings.Contains(joined, "re-measure with: task gate-baseline; otherwise hold.") {
		t.Fatalf("stderr = %s, missing the policy's re-measure command", joined)
	}
}

func containsString(ss []string, v string) bool {
	for _, s := range ss {
		if s == v {
			return true
		}
	}
	return false
}

func TestRun_RealCapturedPlanMatchesBashVerdict(t *testing.T) {
	// End-to-end parity fixture: a real plan.txt + derivation-show JSON
	// captured from `nix build --dry-run` against a home-manager bump,
	// with substituters faked to reproduce the observed real-world
	// outcome (both check-classified rows were genuinely unserved).
	// The observed verdict on this exact plan+lock:
	//   >> flake-gate: 0 fetched | 10 to build: 8 local-by-policy,
	//   0 source-fetches, 0 cache-served, 2 config-artifacts,
	//   0 trivial-builders, 0 i686-tolerated, 0 tolerated, 0 violations.
	// exit 0.
	planText, err := os.ReadFile("../../testdata/real-plan.txt")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	drvsJSON, err := os.ReadFile("../../testdata/real-drvs.json")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	baselineText, err := os.ReadFile("../../testdata/real-baseline.txt")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	srv := allUpServer(t, 404)
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: string(planText), NixRC: 0, DerivationShowDocs: [][]byte{drvsJSON},
		Baseline: baseline.Load(string(baselineText)), Policy: testPolicy(t, []string{srv.URL}, 2000, 25),
	})
	if res.Verdict != Pass {
		t.Fatalf("Verdict = %d, want Pass; stderr=%v", res.Verdict, res.Stderr)
	}
	want := ">> flake-gate: 0 fetched | 10 to build: 8 local-by-policy, 0 source-fetches, 0 cache-served, 2 config-artifacts, 0 trivial-builders, 0 i686-tolerated, 0 tolerated, 0 violations."
	if res.Summary != want {
		t.Fatalf("Summary mismatch:\n got:  %q\n want: %q", res.Summary, want)
	}
}

// The lookup needs the derivation, not only the output: Hydra files the log
// under it.
func TestRun_AsksHydraForTheLogOfTheDerivation(t *testing.T) {
	const name = "odd-tool-1.0"
	plan := buildPlan(name)
	key := path.Base(strings.TrimSpace(strings.Split(strings.TrimSpace(plan), "\n")[1]))
	docs := [][]byte{[]byte(drvJSON(key, "", "", "", hash32("out"+name)+"-"+name))}
	for _, writeBaseline := range []bool{false, true} {
		var log string
		hydraSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				log = path.Base(r.URL.Path)
				return
			}
			w.Write([]byte("[]"))
		}))
		res := Run(context.Background(), noopProbeClient(), &hydra.Client{BaseURL: hydraSrv.URL, Jobset: "nixos/unstable", MaxLookups: 10}, Input{
			PlanText: plan, DerivationShowDocs: docs, WriteBaseline: writeBaseline,
			Policy: testPolicy(t, []string{allUpServer(t, 404).URL}, 2000, 25),
		})
		hydraSrv.Close()
		if want := strings.TrimSuffix(key, ".drv") + ".drv"; log != want {
			t.Errorf("writeBaseline=%v: asked for the log of %q, want %q", writeBaseline, log, want)
		}
		rows := res.Violations
		if writeBaseline {
			rows = res.NotMeasured
		}
		if len(rows) != 1 || rows[0].HydraClass != string(hydra.FailedUpstream) {
			t.Errorf("writeBaseline=%v: got %+v", writeBaseline, rows)
		}
	}
}

func TestRun_BlockPrefixMayNameAVersion(t *testing.T) {
	for name, want := range map[string]Verdict{"some-app-42.1": Violation, "some-app-41.0": Pass} {
		plan := buildPlan(name)
		pol := testPolicy(t, []string{allUpServer(t, 404).URL}, 2000, 25)
		pol.Block = []policy.BlockEntry{{Prefix: "some-app-42"}}
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
			PlanText: plan, DerivationShowDocs: [][]byte{[]byte(drvJSON(firstKey(plan), "", "", "", hash32("o")+"-"+name))},
			Policy: pol, Baseline: baseline.Load("some-app\n"),
		})
		if res.Verdict != want {
			t.Errorf("%s: Verdict = %d, want %d: %v", name, res.Verdict, want, res.Stderr)
		}
	}
}

// What nix builds to evaluate is not in its plan, and not even mentioned once
// another lock of the same run needed it.
func TestRun_BuildsOfEvaluationCount(t *testing.T) {
	key := hash32("e") + "-some-tool-1.0.drv"
	now := "building '/nix/store/" + key + "'...\n"
	for name, c := range map[string]struct {
		plan     string
		earlier  []string
		cache    int
		baseline string
		block    string
		system   string
		want     Verdict
		settled  bool
	}{
		"no cache has it":              {plan: now, cache: 404, want: Violation},
		"built for an earlier lock":    {earlier: []string{"/nix/store/" + key}, cache: 404, want: Violation},
		"both":                         {plan: now, earlier: []string{"/nix/store/" + key}, cache: 404, want: Violation},
		"a cache has it by now":        {earlier: []string{"/nix/store/" + key}, cache: 200, want: Pass, settled: true},
		"in the baseline":              {plan: now, cache: 404, baseline: "some-tool", want: Pass, settled: true},
		"in the baseline, but blocked": {plan: now, cache: 404, baseline: "some-tool", block: "some-tool", want: Violation},
		"32-bit, counts for the cap":   {plan: now, cache: 404, system: "i686-linux", want: Pass},
	} {
		pol := testPolicy(t, []string{allUpServer(t, c.cache).URL}, 2000, 25)
		if c.block != "" {
			pol.Block = []policy.BlockEntry{{Prefix: c.block}}
		}
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
			PlanText: c.plan, BuiltEarlier: c.earlier, Policy: pol,
			DerivationShowDocs: [][]byte{[]byte(drvJSON(key, "", "", c.system, hash32("o")+"-some-tool-1.0"))},
			Baseline:           baseline.Load(c.baseline),
		})
		if res.Verdict != c.want || res.Counts.Build != 1 || (len(res.Settled) == 1) != c.settled {
			t.Errorf("%s: Verdict = %d, want %d; %d built, settled %v: %v", name, res.Verdict, c.want, res.Counts.Build, res.Settled, res.Stderr)
		}
		if said := strings.Contains(strings.Join(res.Stderr, "\n"), "to evaluate your configuration"); said != (c.want == Violation) {
			t.Errorf("%s: explained = %v: %v", name, said, res.Stderr)
		}
	}
}

// Nix also builds what a cache has, if it is signed with an unknown key.
func TestRun_WhyNixBuiltWhatACacheHas(t *testing.T) {
	key := hash32("e") + "-some-tool-1.0.drv"
	has, empty := allUpServer(t, 200).URL, allUpServer(t, 404).URL
	for what, c := range map[string]struct {
		uses []string
		want Verdict
		says string
	}{
		"nobody signed it":            {uses: []string{has}, want: CannotJudge, says: "nix trusts no key of " + has},
		"nix does not use that cache": {uses: []string{empty}, want: Pass, says: "nix does not use " + has},
	} {
		res := Run(context.Background(), &probe.Client{RetryPause: 1}, stubHydraClient(), Input{
			PlanText: "building '/nix/store/" + key + "'...\n", Policy: testPolicy(t, []string{has}, 2000, 25), Elsewhere: true,
			DerivationShowDocs: [][]byte{[]byte(drvJSON(key, "", "", "", hash32("o")+"-some-tool-1.0"))},
			NixConfig: func() (nixconf.Sources, bool) {
				return nixconf.Sources{RequireSigs: true, Client: nixconf.Settings{"substituters": c.uses, "trusted-public-keys": {"k:x"}}}, true
			},
		})
		joined := strings.Join(res.Stderr, "\n")
		if res.Verdict != c.want || !strings.Contains(joined, c.says) || strings.Contains(joined, "could not confirm") {
			t.Errorf("%s: Verdict = %d, want %d: %s", what, res.Verdict, c.want, joined)
		}
	}
}

func TestRun_BootstrapBuiltToEvaluate(t *testing.T) {
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: "building '/nix/store/" + hash32("b") + "-bootstrap-tools.drv'...\n", Policy: testPolicy(t, nil, 2000, 25),
	})
	if res.Verdict != CannotJudge || !strings.Contains(res.Reason, "bootstrap seeds") {
		t.Errorf("Verdict = %d: %s", res.Verdict, res.Reason)
	}
}

// The system uses one output, which a cache has. Evaluation wanted the other.
func TestRun_EvaluationWantedAnotherOutput(t *testing.T) {
	lib, app := hash32("lib")+"-lib-1.0", hash32("app")+"-app-1.0"
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cachetest.Answer(w, r, func(h string) bool { return h == hash32("out") || h == hash32("app") })
	}))
	defer cache.Close()
	res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
		PlanText: "building '/nix/store/" + lib + ".drv'...\nthis derivation will be built:\n  /nix/store/" + app + ".drv\n",
		DerivationShowDocs: [][]byte{[]byte(`{"version":4,"derivations":{
			"` + lib + `.drv":{"system":"x86_64-linux","outputs":{"out":{"path":"` + hash32("out") + `-lib-1.0"},"dev":{"path":"` + hash32("dev") + `-lib-1.0-dev"}}},
			"` + app + `.drv":{"system":"x86_64-linux","outputs":{"out":{"path":"` + hash32("app") + `-app-1.0"}},"inputs":{"drvs":{"` + lib + `.drv":{"outputs":["out"]}}}}}}`)},
		Policy: testPolicy(t, []string{cache.URL}, 2000, 25),
	})
	if res.Verdict != Violation || len(res.Violations) != 1 || !strings.HasSuffix(res.Violations[0].Out, "-dev") {
		t.Errorf("Verdict = %d, want lib's dev output missing: %v", res.Verdict, res.Stderr)
	}
}

// The advice is about the cache that is in the way, and can be pasted.
func TestRun_SaysWhatToDoAboutACache(t *testing.T) {
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }))
	defer private.Close()
	down := downServer(t).URL
	plan := buildPlan("some-pkg-1.0")
	for name, c := range map[string]struct {
		subs      []string
		permanent bool
		says      string
	}{
		"down":                           {[]string{down + "/?priority=3"}, false, "curl -I " + down + "/nix-cache-info"},
		"wants a password":               {[]string{private.URL}, true, private.URL + " wants a password"},
		"one of each":                    {[]string{down, private.URL}, false, private.URL + " wants a password. Put it in the netrc-file of your nix.conf. Then re-run once every cache answers. To see for yourself: curl -I " + down + "/nix-cache-info"},
		"with a password in the address": {[]string{strings.Replace(down, "://", "://me:secret@", 1)}, false, "curl -I " + down + "/nix-cache-info"},
		"not on the web":                 {[]string{"s3://bucket"}, true, "Leave it out of the policy"},
	} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
			PlanText: plan, DerivationShowDocs: [][]byte{[]byte(drvJSON(firstKey(plan), "", "", "", hash32("o")+"-some-pkg-1.0"))}, Policy: testPolicy(t, c.subs, 2000, 25),
		})
		if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != CannotJudge || res.Permanent != c.permanent || !strings.Contains(last, c.says) || strings.Contains(strings.Join(res.Stderr, ""), "secret") {
			t.Errorf("%s: Verdict = %d, Permanent = %v: %s", name, res.Verdict, res.Permanent, res.Stderr)
		}
	}
	// Up again by now, but nix planned without it.
	for says, permanent := range map[string]bool{"HTTP error 401": true, "HTTP error 502": false} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
			PlanText:           "warning: unable to download 'https://a/nix-cache-info': " + says + "\n" + plan,
			DerivationShowDocs: [][]byte{[]byte(drvJSON(firstKey(plan), "", "", "", hash32("o")+"-some-pkg-1.0"))}, Policy: testPolicy(t, []string{private.URL}, 2000, 25),
		})
		if res.Verdict != CannotJudge || res.Permanent != permanent {
			t.Errorf("nix said %s: Verdict = %d, Permanent = %v: %s", says, res.Verdict, res.Permanent, res.Stderr)
		}
	}
}

// With --cold nix does not go through the daemon, so it needs the password too.
func TestRun_NixItselfHasNoPassword(t *testing.T) {
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }))
	defer private.Close()
	const narinfo = "/00000000000000000000000000000000.narinfo': HTTP error 401\n\n       response body:\n\n       no\n"
	for name, c := range map[string]struct {
		plan string
		want Verdict
		says string
	}{
		"a cache of the policy":                      {"error:\n       … while evaluating\n\n       error: unable to download '" + private.URL + narinfo, CannotJudge, private.URL + " wants a password. Put it"},
		"another cache":                              {"error: unable to download 'https://other.example" + narinfo, CannotJudge, "netrc-file"},
		"nix went on, and failed for another reason": {"error: unable to download '" + private.URL + narinfo + "error: option gone\n", Violation, "read the trace above"},
		"an input": {"error: unable to download 'https://git.example/x.tar.gz': HTTP error 401\n", Violation, "read the trace above"},
	} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: c.plan, NixRC: 1, Policy: testPolicy(t, []string{private.URL}, 2000, 25)})
		if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != c.want || res.Permanent != (c.want == CannotJudge) || !strings.Contains(last, c.says) {
			t.Errorf("%s: Verdict = %d, Permanent = %v: %s", name, res.Verdict, res.Permanent, last)
		}
	}
}

// The plan was made by a daemon that does not know this user's password.
func TestRun_TheDaemonHasNoPassword(t *testing.T) {
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); password != "token" {
			w.WriteHeader(401)
			return
		}
		cachetest.Answer(w, r, cachetest.Everything)
	}))
	defer private.Close()
	netrc := t.TempDir() + "/netrc"
	if err := os.WriteFile(netrc, []byte("default password token"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := buildPlan("some-pkg-1.0")
	fetch := "this path will be fetched (1.0 MiB download, 2.0 MiB unpacked):\n  /nix/store/" + hash32("f") + "-x\n"
	for name, c := range map[string]struct {
		plan       string
		sub        string
		daemonFile string
		trusted    bool
		elsewhere  bool
		cold       bool
		want       Verdict
		says       string
	}{
		"it would build":              {plan: plan, sub: private.URL, want: CannotJudge, says: "the nix daemon would compile what only comes from " + private.URL + ": some-pkg"},
		"it reads the same file":      {plan: plan, sub: private.URL, daemonFile: netrc, want: CannotJudge, says: "re-run it later: the daemon remembers"},
		"the same file, without it":   {plan: fetch, sub: private.URL, daemonFile: netrc, cold: true, want: Pass},
		"it takes this user's":        {plan: plan, sub: private.URL, trusted: true, want: Pass},
		"another machine will switch": {plan: plan, sub: private.URL, elsewhere: true, want: Pass},
		"a cache for everyone":        {plan: plan, sub: allUpServer(t, 200).URL, want: Pass},
		"a store without the daemon":  {plan: fetch, sub: private.URL, cold: true, want: Pass, says: "Make sure that /etc/nix/netrc has the password for " + private.URL + " too"},
	} {
		res := Run(context.Background(), &probe.Client{RetryPause: 1, NetrcFile: func() string { return netrc }}, stubHydraClient(), Input{
			PlanText: c.plan, DerivationShowDocs: [][]byte{[]byte(drvJSON(firstKey(plan), "", "", "", hash32("o")+"-some-pkg-1.0"))}[:min(1, strings.Count(c.plan, ".drv")+strings.Count(c.plan, "will be built"))],
			Policy: testPolicy(t, []string{c.sub}, 2000, 25), Elsewhere: c.elsewhere, Cold: c.cold,
			NixConfig: func() (nixconf.Sources, bool) {
				conf := nixconf.Settings{"substituters": {c.sub}}
				daemon := nixconf.Settings{"substituters": {c.sub}, "netrc-file": strings.Fields(c.daemonFile)}
				return nixconf.Sources{Client: conf, Daemon: daemon, Untrusted: !c.trusted}, true
			},
		})
		joined := strings.Join(res.Stderr, "\n")
		if res.Verdict != c.want || res.Permanent != (c.want == CannotJudge && c.daemonFile == "") || !strings.Contains(joined, c.says) || c.says == "" && joined != "" {
			t.Errorf("%s: Verdict = %d, want %d: %s", name, res.Verdict, c.want, joined)
		}
	}
}

// It says that it is up, and nothing about the package.
func TestRun_ACacheThatDoesNotAnswerAboutAPackage(t *testing.T) {
	plan := buildPlan("some-pkg-1.0")
	for status, permanent := range map[int]bool{401: true, 503: false} {
		cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, ".narinfo") {
				w.WriteHeader(status)
				return
			}
			cachetest.Answer(w, r, cachetest.Nothing)
		}))
		defer cache.Close()
		for _, writeBaseline := range []bool{false, true} {
			res := Run(context.Background(), &probe.Client{RetryPause: 1}, stubHydraClient(), Input{
				PlanText: plan, DerivationShowDocs: [][]byte{[]byte(drvJSON(firstKey(plan), "", "", "", hash32("o")+"-some-pkg-1.0"))},
				Policy: testPolicy(t, []string{cache.URL}, 2000, 25), WriteBaseline: writeBaseline,
			})
			if res.Verdict != CannotJudge || res.Permanent != permanent {
				t.Errorf("%d, baseline %v: Verdict = %d, Permanent = %v: %v", status, writeBaseline, res.Verdict, res.Permanent, res.Stderr)
			}
		}
	}
}

func TestRun_TooManyBuildsWithoutAPassword(t *testing.T) {
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }))
	defer private.Close()
	for sub, want := range map[string]string{private.URL: "wants a password", allUpServer(t, 404).URL: "raise maxBuilds"} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{PlanText: buildPlan("a-1", "b-1"), Policy: testPolicy(t, []string{sub}, 1, 25)})
		if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != CannotJudge || res.Permanent != (sub == private.URL) || !strings.Contains(last, want) {
			t.Errorf("%s: Verdict = %d, Permanent = %v: %s", want, res.Verdict, res.Permanent, last)
		}
	}
}

// Nix was turned away and flake-gate was not, or by a cache no policy names.
func TestRun_WhoLacksThePassword(t *testing.T) {
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); password != "token" {
			w.WriteHeader(401)
			return
		}
		cachetest.Answer(w, r, cachetest.Nothing)
	}))
	defer private.Close()
	netrc := t.TempDir() + "/netrc"
	plan := buildPlan("some-pkg-1.0")
	warning := "warning: unable to download '" + private.URL + "/nix-cache-info': HTTP error 401\n"
	gaveUp := "error: unable to download '" + private.URL + "/00000000000000000000000000000000.narinfo': HTTP error 401\n"
	for name, c := range map[string]struct {
		login     string
		untrusted bool
		cold      bool
		says      string // "" if nobody knows
	}{
		"this user":                     {login: "machine a password x", says: "has none for 127.0.0.1"},
		"this user, who has an old one": {login: "machine 127.0.0.1 password old", untrusted: true, says: "refuses the password"},
		"the daemon":                    {login: "machine 127.0.0.1 password token", untrusted: true, says: "put the password for " + private.URL + " in /etc/nix/netrc"},
		"nobody, nix got in by now":     {login: "machine 127.0.0.1 password token"},
		"nobody, and not the daemon":    {login: "machine 127.0.0.1 password token", untrusted: true, cold: true},
	} {
		if err := os.WriteFile(netrc, []byte(c.login), 0o600); err != nil {
			t.Fatal(err)
		}
		for rc, text := range []string{warning + plan, gaveUp} {
			res := Run(context.Background(), &probe.Client{RetryPause: 1, NetrcFile: func() string { return netrc }}, stubHydraClient(), Input{
				PlanText: text, NixRC: rc, Cold: c.cold, Policy: testPolicy(t, []string{allUpServer(t, 404).URL}, 2000, 25),
				DerivationShowDocs: [][]byte{[]byte(drvJSON(firstKey(plan), "", "", "", hash32("o")+"-some-pkg-1.0"))},
				NixConfig:          func() (nixconf.Sources, bool) { return nixconf.Sources{Untrusted: c.untrusted}, true },
			})
			if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != CannotJudge || res.Permanent != (c.says != "") || !strings.Contains(last, c.says) {
				t.Errorf("%s, exit %d: Verdict = %d, Permanent = %v: %s", name, rc, res.Verdict, res.Permanent, last)
			}
		}
	}
}

func TestRun_PrintsNoPassword(t *testing.T) {
	down := downServer(t).URL
	with := strings.Replace(down, "://", "://me:secret@", 1)
	plan := buildPlan("some-pkg-1.0")
	for rc, text := range []string{"warning: unable to download '" + with + "/nix-cache-info': HTTP error 503\n" + plan, "error: unable to download '" + with + "/x.narinfo': HTTP error 503\n", "error: cannot use '" + with + "'\n"} {
		res := Run(context.Background(), noopProbeClient(), stubHydraClient(), Input{
			PlanText: text, NixRC: rc, Policy: testPolicy(t, []string{with, "https://me:se/secret@a"}, 2000, 25),
			DerivationShowDocs: [][]byte{[]byte(drvJSON(firstKey(plan), "", "", "", hash32("o")+"-some-pkg-1.0"))},
		})
		if joined := strings.Join(res.Stderr, "\n") + res.Reason; strings.Contains(joined, "secret") || !strings.Contains(joined, "me:xxxxx@") {
			t.Errorf("exit %d: %s", rc, joined)
		}
	}
}

// Each output comes from another cache, and the daemon gets into one only. One
// package is enough to find out.
func TestRun_TheDaemonGetsIntoOneOfTwoCaches(t *testing.T) {
	var strangers atomic.Int64
	cache := func(ending string, private bool) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, _, in := r.BasicAuth(); private && !in {
				strangers.Add(1)
				w.WriteHeader(401)
				return
			}
			cachetest.Answer(w, r, func(hash string) bool { return strings.HasSuffix(hash, ending) })
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	subs := []string{cache("0", false), cache("1", true)}
	netrc := t.TempDir() + "/netrc"
	if err := os.WriteFile(netrc, []byte("default password token"), 0o600); err != nil {
		t.Fatal(err)
	}
	var names, drvs []string
	for _, n := range []string{"a", "b", "c", "d"} {
		names = append(names, "lib"+n+"-1.0")
	}
	plan := buildPlan(names...)
	for i, n := range names {
		id := strings.Repeat(string(n[3]), 31)
		drvs = append(drvs, `"`+hash32("p"+itoa(i)+n)+"-"+n+`":{"system":"x86_64-linux","outputs":{"out":{"path":"`+id+`0-`+n+`"},"dev":{"path":"`+id+`1-`+n+`-dev"}}}`)
	}
	res := Run(context.Background(), &probe.Client{RetryPause: 1, NetrcFile: func() string { return netrc }}, stubHydraClient(), Input{
		PlanText: plan, Policy: testPolicy(t, subs, 2000, 25), DerivationShowDocs: [][]byte{[]byte(`{"version":4,"derivations":{` + strings.Join(drvs, ",") + `}}`)},
		NixConfig: func() (nixconf.Sources, bool) {
			conf := nixconf.Settings{"substituters": subs}
			return nixconf.Sources{Client: conf, Daemon: conf, Untrusted: true}, true
		},
	})
	if res.Verdict != CannotJudge || !strings.Contains(res.Reason, "only comes from "+subs[1]+": liba libb libc libd") {
		t.Errorf("Verdict = %d: %s", res.Verdict, res.Reason)
	}
	if n := strangers.Load(); n != 1 {
		t.Errorf("asked %d times without the login", n)
	}
}

// The cache is busy when asked about one row. It only matters if the row does.
func TestRun_NoAnswerAboutWhatNeverCounts(t *testing.T) {
	for silentAbout, want := range map[string]Verdict{"nixos-system-x": Violation, "tolerated-1.0": Violation, "missing-1.0": CannotJudge} {
		names := []string{"nixos-system-x", "tolerated-1.0", "missing-1.0"}
		cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, hash32(silentAbout)+".narinfo") {
				w.WriteHeader(429)
				return
			}
			cachetest.Answer(w, r, cachetest.Nothing)
		}))
		defer cache.Close()
		var drvs []string
		for i, n := range names {
			drvs = append(drvs, `"`+hash32("p"+itoa(i)+n)+"-"+n+`":{"system":"x86_64-linux","outputs":{"out":{"path":"`+hash32(n)+`-`+n+`"}}}`)
		}
		res := Run(context.Background(), &probe.Client{RetryPause: 1}, stubHydraClient(), Input{
			PlanText: buildPlan(names...), Policy: testPolicy(t, []string{cache.URL}, 2000, 25), Baseline: baseline.Load("tolerated\n"),
			DerivationShowDocs: [][]byte{[]byte(`{"version":4,"derivations":{` + strings.Join(drvs, ",") + `}}`)},
		})
		if last := res.Stderr[len(res.Stderr)-1]; res.Verdict != want || want == CannotJudge && !strings.Contains(last, "curl -I "+cache.URL+"/"+hash32(silentAbout)+".narinfo") {
			t.Errorf("silent about %s: Verdict = %d, want %d: %s", silentAbout, res.Verdict, want, last)
		}
	}
}
