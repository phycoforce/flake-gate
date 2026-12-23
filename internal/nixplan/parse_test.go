package nixplan

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestParse_EmptyPlan(t *testing.T) {
	p := Parse("warning: Git tree is dirty\n")
	if p.HeaderCount != 0 || p.BuildCount != 0 || p.FetchCount != 0 {
		t.Fatalf("got %+v, want all zero", p)
	}
}

func TestParse_SingularBuild(t *testing.T) {
	text := "this derivation will be built:\n  /nix/store/abcdefghijklmnopqrstuvwxyz012345-foo.drv\n"
	p := Parse(text)
	if p.BuildCount != 1 {
		t.Fatalf("BuildCount = %d, want 1", p.BuildCount)
	}
	if p.Records[0].StorePath != "/nix/store/abcdefghijklmnopqrstuvwxyz012345-foo.drv" {
		t.Fatalf("unexpected record: %+v", p.Records[0])
	}
}

func TestParse_PluralBuild(t *testing.T) {
	text := "these 2 derivations will be built:\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012345-foo.drv\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012346-bar.drv\n"
	if p := Parse(text); p.BuildCount != 2 {
		t.Fatalf("BuildCount = %d, want 2", p.BuildCount)
	}
}

func TestParse_FetchSingularAndPlural(t *testing.T) {
	text := "this path will be fetched (1.23 MiB download, 4.56 MiB unpacked):\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012345-foo\n"
	p := Parse(text)
	if p.FetchCount != 1 {
		t.Fatalf("FetchCount = %d, want 1", p.FetchCount)
	}
	if p.Download != "(1.23 MiB download, 4.56 MiB unpacked)" {
		t.Fatalf("Download = %q", p.Download)
	}
	text2 := "these 3 paths will be fetched (10 KiB download, 20 KiB unpacked):\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012345-a\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012346-b\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012347-c\n"
	if p2 := Parse(text2); p2.FetchCount != 3 {
		t.Fatalf("FetchCount = %d, want 3", p2.FetchCount)
	}
}

func TestParse_CopySection(t *testing.T) {
	text := "these 2 paths will be copied (3.00 GiB download, 9.00 GiB unpacked):\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012345-a\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012346-b\n"
	p := Parse(text)
	if len(p.Records) != 2 || p.Records[0].Section != Copy {
		t.Fatalf("expected 2 COPY records, got %+v", p.Records)
	}
}

func TestParse_UnknownSection(t *testing.T) {
	text := "don't know how to build these paths (may be on an unsupported system):\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012345-a\n"
	p := Parse(text)
	if p.UnknownCount != 1 {
		t.Fatalf("UnknownCount = %d, want 1", p.UnknownCount)
	}
	if got := p.UnknownPaths(); len(got) != 1 || got[0] != "/nix/store/abcdefghijklmnopqrstuvwxyz012345-a" {
		t.Fatalf("UnknownPaths() = %v", got)
	}
}

func TestParse_UnknownApostropheVariant(t *testing.T) {
	// The header pattern uses "don.t" (a wildcard, not a literal
	// apostrophe) so either glyph matches.
	text := "don’t know how to build these paths:\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012345-a\n"
	if p := Parse(text); p.UnknownCount != 1 {
		t.Fatalf("UnknownCount = %d, want 1 (apostrophe-tolerant match)", p.UnknownCount)
	}
}

func TestParse_WarningsInterleaved(t *testing.T) {
	text := "these 2 derivations will be built:\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012345-a.drv\n" +
		"warning: some unrelated warning\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012346-b.drv\n" +
		"this path will be fetched (1 KiB download, 1 KiB unpacked):\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012347-c\n"
	p := Parse(text)
	if p.BuildCount != 1 {
		t.Fatalf("BuildCount = %d, want 1 (warning should close the BUILD section)", p.BuildCount)
	}
	if p.FetchCount != 1 {
		t.Fatalf("FetchCount = %d, want 1", p.FetchCount)
	}
	if want := []string{"these 2 derivations will be built:", "  /nix/store/abcdefghijklmnopqrstuvwxyz012346-b.drv"}; !slices.Equal(p.Unread, want) {
		t.Fatalf("Unread = %q, want %q", p.Unread, want)
	}
}

// Captured from nix 2.35 with a flake that imports from three packages.
func TestParse_BuildsOfEvaluation(t *testing.T) {
	p := Parse(`building '/nix/store/6j5zh7w6p4xa01g41a7rcvr9k7qmmbbh-ifd-dep-1.0.drv'...
building '/nix/store/i4dvbinccd2lkik5fh61pnjn3n5dndvs-ifd-real-1.0.drv' on 'ssh://builder'...
copying path '/nix/store/s8pga4pj15p7yhx2ksgcy12rif9xqbrc-hello-2.12.3' from 'https://cache.nixos.org'...
this derivation will be built:
  /nix/store/hkfsw7b37j5f4i1pnl1sv8zcix01847c-top.drv
`)
	want := []string{
		"/nix/store/6j5zh7w6p4xa01g41a7rcvr9k7qmmbbh-ifd-dep-1.0.drv",
		"/nix/store/i4dvbinccd2lkik5fh61pnjn3n5dndvs-ifd-real-1.0.drv",
	}
	if !slices.Equal(p.EvalBuilds, want) || p.BuildCount != 1 || len(p.Unread) != 0 {
		t.Fatalf("got %+v", p)
	}
}

func TestPlan_BuildDrvs_SortedDeduped(t *testing.T) {
	text := "these 3 derivations will be built:\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012347-c.drv\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012345-a.drv\n" +
		"  /nix/store/abcdefghijklmnopqrstuvwxyz012345-a.drv\n"
	got := Parse(text).BuildDrvs()
	want := []string{
		"/nix/store/abcdefghijklmnopqrstuvwxyz012345-a.drv",
		"/nix/store/abcdefghijklmnopqrstuvwxyz012347-c.drv",
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("BuildDrvs() = %v, want %v", got, want)
	}
}

func TestCheckDegradedNetwork_HTTP5xx(t *testing.T) {
	plan := "error: unable to download 'https://cache.xinux.uz/abc.narinfo': HTTP error 502\n" +
		"error: unable to download 'https://cache.xinux.uz/def.narinfo': HTTP error 502\n"
	r := CheckDegradedNetwork(plan, 1)
	if !r.CannotJudge {
		t.Fatalf("expected CannotJudge for a 502 on a non-zero nix exit, got %+v", r)
	}
	if !strings.Contains(strings.Join(r.Evidence, "\n"), "cache.xinux.uz answered HTTP 502 (x2)") {
		t.Fatalf("evidence missing collapsed per-host count: %v", r.Evidence)
	}
}

func TestCheckDegradedNetwork_ErrorNotOnFirstLine(t *testing.T) {
	// Real nix stderr leads with warnings; the 2026-10-03 502 storm did.
	plan := "warning: Git tree '/repo' is dirty\n" +
		"error (ignored): unable to download 'https://cache.xinux.uz/abc.narinfo': HTTP error 502\n" +
		"       error: unable to download 'https://cache.xinux.uz/def.narinfo': HTTP error 502\n"
	if r := CheckDegradedNetwork(plan, 1); !r.CannotJudge {
		t.Fatalf("a 5xx after other lines must still be cannot-judge, got %+v", r)
	}
	daemon := "warning: Git tree '/repo' is dirty\nerror: Nix daemon disconnected unexpectedly (maybe it crashed?)\n"
	if r := CheckDegradedNetwork(daemon, 1); !r.CannotJudge || !r.DaemonDied {
		t.Fatalf("a daemon crash after other lines must still be cannot-judge, got %+v", r)
	}
}

func TestCheckDegradedNetwork_408And429(t *testing.T) {
	for _, code := range []string{"408", "429"} {
		plan := "error: unable to download 'https://example.org/x.narinfo': HTTP error " + code + "\n"
		if r := CheckDegradedNetwork(plan, 1); !r.CannotJudge {
			t.Fatalf("code %s: expected CannotJudge, got %+v", code, r)
		}
	}
}

func TestCheckDegradedNetwork_GenericTransportError(t *testing.T) {
	plan := "error: unable to download 'https://example.org/x.narinfo': Couldn't connect to server (7)\n"
	if r := CheckDegradedNetwork(plan, 1); !r.CannotJudge {
		t.Fatalf("expected CannotJudge for a generic curl-style transport error, got %+v", r)
	}
}

// Captured root-error lines for an unreachable tarball input and a dropped
// daemon connection. The 404s are the lock's fault and must stay so.
func TestCheckDegradedNetwork_EveryNixWording(t *testing.T) {
	const wrap = "       error: Failed to open archive (Source threw exception: error: unable to download 'http://h.example/a.tar.gz': "
	const plain = "       error: unable to download 'http://h.example/a.tar.gz': "
	outage := map[string]string{
		"nix 2.35 refused": wrap + "Could not connect to server (7) Failed to connect to h.example:80 after 0 ms: Could not connect to server)",
		"nix 2.35 dns":     wrap + "Could not resolve hostname (6) Could not resolve host: h.example)",
		"nix 2.35 502":     wrap + "HTTP error 502)",
		"nix 2.36 refused": plain + "Could not connect to server (7) Failed to connect to h.example:80 after 0 ms: Could not connect to server",
		"nix 2.36 502":     plain + "HTTP error 502",
		"lix refused":      plain + "Failed to connect to h.example:80 after 0 ms: Could not connect to server (curl error code=7)",
		"lix dns":          plain + "Could not resolve host: h.example (curl error code=6)",
		"lix 502":          plain + "HTTP error 502 (Bad Gateway)",
		"lix fetchTarball": "● error: unable to download 'http://h.example/a.tar.gz': HTTP error 502 (Bad Gateway)",
		"lix http2 reset":  plain + "HTTP/2 stream 1 reset by server (error 0x2 INTERNAL_ERROR) (curl error code=92)",
		"nix empty reply":  plain + "Server returned nothing (no headers, no data) (52) Empty reply from server",
		"nix daemon":       "error: Nix daemon disconnected unexpectedly (maybe it crashed?)",
		"lix 2.96 daemon":  "       error: error reading daemon response: error: stream ended unexpectedly",
		"lix daemon eval":  "error: async stream ended",
	}
	for name, line := range outage {
		if r := CheckDegradedNetwork("error:\n"+line+"\n", 1); !r.CannotJudge {
			t.Errorf("%s: want CannotJudge, got %+v", name, r)
		}
	}
	for name, line := range map[string]string{
		"nix 2.35": wrap + "HTTP error 404)",
		"nix 2.36": plain + "HTTP error 404",
		"lix":      plain + "HTTP error 404 (Not Found)",
	} {
		if r := CheckDegradedNetwork("error:\n"+line+"\n", 1); r.CannotJudge {
			t.Errorf("%s 404: a missing input is not an outage, got %+v", name, r)
		}
	}
}

// An outage may pass. A download that breaks off or is damaged, although the server
// answers, may be so every night.
func TestCheckDegradedNetwork_BrokenDownload(t *testing.T) {
	const before = "error:\n       … while evaluating derivation 'x'\n\n       "
	const gaveUp = before + "error: some substitutes for the outputs of derivation '/nix/store/ypzfm54ak0fg66apid1p5b5rsm9qcx6i-x.drv' failed (usually happens due to networking issues); try '--fallback' to build derivation from source \n"
	const nar, narinfo = "unable to download 'http://h/nar/0.nar': ", "unable to download 'http://h/0.narinfo': "
	for name, said := range map[string]string{
		"nix 2.32, a git input":       before + "error: Failed to fetch git repository http://h/x.git : fatal: unable to access 'http://h/x.git/': Failed to connect to h port 80\n",
		"nix 2.28, a git input":       "fatal: unable to access 'http://h/x.git/': Failed to connect to h port 80 after 0 ms: Could not connect to server\n" + before + "error: Cannot find Git revision '0123' in ref 'refs/heads/main' of repository 'http://h/x.git'! Please make sure\n",
		"nix 2.32, through ssh":       before + "error: Failed to fetch git repository ssh://git@h/x.git : ssh: connect to host h port 22: Connection refused\n",
		"nix 2.36, a git input":       before + "error: Failed to fetch git repository 'http://h/x.git'\n",
		"nix 2.31, git says more":     before + "error: Failed to fetch git repository http://h/x.git : remote: Service is down for maintenance\n       fatal: unable to access 'http://h/x.git/': The requested URL returned error: 503\n",
		"nix 2.31, ssh says more":     before + "error: Failed to fetch git repository ssh://git@h/x.git : Warning: Permanently added 'h' (ED25519) to the list of known hosts.\n       kex_exchange_identification: read: Connection reset by peer\n",
		"lix, in the second request":  "error: RPC failed; HTTP 503 curl 22 The requested URL returned error: 503\nfatal: expected flush after ref listing\n" + before + "error: program 'git' failed with exit code 128\n",
		"lix, git://":                 "fatal: unable to connect to h:\nh[0: 192.0.2.1]: errno=Connection refused\n" + before + "error: program 'git' failed with exit code 128\n",
		"lix, git:// to no host":      "fatal: unable to look up h (port 9418) (Name or service not known)\n" + before + "error: program 'git' failed with exit code 128\n",
		"lix, a slow ssh server":      "Connection timed out during banner exchange\n" + before + "error: program 'git' failed with exit code 128\n",
		"lix, a slow git server":      "fatal: unable to access 'https://h/x.git/': The requested URL returned error: 408\n" + before + "error: program 'git' failed with exit code 128\n",
		"lix, a busy git server":      "fatal: unable to access 'https://h/x.git/': The requested URL returned error: 429\n" + before + "error: program 'git' failed with exit code 128\n",
		"lix, a git input":            "fatal: unable to access 'https://h/x.git/': The requested URL returned error: 503\n" + before + "error: program 'git' failed with exit code 128\n",
		"lix, an input through ssh":   "ssh: Could not resolve hostname h: Name or service not known\nfatal: Could not read from remote repository.\n" + before + "error: program 'git' failed with exit code 128\n",
		"lix 2.95 only warns":         "warning: " + narinfo + "Failed to connect to h port 80 after 0 ms: Could not connect to server (curl error code=7)\n" + gaveUp,
		"lix 2.95, a server error":    "warning: error: " + narinfo + "HTTP error 500 (Internal Server Error)\n       ; retrying in 402 ms (attempt 1/2)\nwarning: " + narinfo + "HTTP error 500 (Internal Server Error)\n" + gaveUp,
		"lix 2.95, for a build of it": "warning: " + narinfo + "HTTP error 503 (Service Unavailable)\n" + gaveUp + "error: 1 dependencies of derivation 'y' failed to build\n",
	} {
		if r := CheckDegradedNetwork(said, 1); !r.CannotJudge || r.Damaged || r.Reason != "nix failed on a network error, not on this lock" || len(r.Evidence) == 0 {
			t.Errorf("%s: got %+v", name, r)
		}
	}
	for name, said := range map[string]string{
		"nix, not complete":     "error: NAR for '/nix/store/x' fetched from 'http://h' is incomplete\n" + gaveUp,
		"no archive":            "error: bad archive: input doesn't look like a Nix archive\n" + gaveUp,
		"one of several":        "error:\n       ● " + strings.TrimPrefix(gaveUp, before),
		"for a build of it":     gaveUp + "error: Cannot build '/nix/store/y.drv'.\n       Reason: 1 dependency failed.\n",
		"nix, in the middle":    "error: " + nar + "HTTP error 200 (curl error: Failure when receiving data from the peer)\n" + gaveUp,
		"lix, in the middle":    "error: " + nar + "HTTP error 200 (OK) (curl error code=56: Recv failure: Connection reset by peer)\n" + gaveUp,
		"input, to a dead host": before + "error: Failed to open archive (Source threw exception: error: unable to download 'http://h/x.tar.gz': HTTP error 302 (curl error: Could not connect to server))\n",
		"another cache is dead": "warning: unable to download 'http://dead/nix-cache-info': Could not connect to server (7) Failed to connect\nerror: NAR for '/nix/store/x' fetched from 'http://h' is incomplete\n" + gaveUp,
		"a maintenance page":    before + "error: NAR info file '0.narinfo' is corrupt: expecting ':' at line 1\n",
		"input, a short one":    before + "error: Failed to open archive (truncated gzip input)\n",
		"input, nix 2.28":       before + "error: cannot read file 'src/big' from tarball\n",
		"input, nix":            before + "error: cannot read file from tarball: Truncated tar archive detected while reading data\n",
		"input, lix":            before + "error: failed to extract archive (Truncated tar archive detected while reading data)\n",
	} {
		if r := CheckDegradedNetwork(said, 1); !r.CannotJudge || !r.Damaged || r.Incomplete {
			t.Errorf("%s: got %+v", name, r)
		}
	}
	for name, said := range map[string]string{
		"a cache is down, and the flake is broken": "warning: " + narinfo + "HTTP error 503\nerror: broken\n",
		"another cache has it, and it is broken":   "error: " + nar + "HTTP error 200 (curl error: Failure when receiving data from the peer)\n" + before + "error: broken\n",
		"it is built instead, and it is broken":    "error: NAR info file '0.narinfo' is corrupt: expecting ':' at line 1\n" + before + "error: broken\n",
		"nix 2.32, the repository is gone":         before + "error: Failed to fetch git repository http://h/x.git : fatal: repository 'http://h/x.git/' not found\n",
		"nix 2.32, ssh wants a key":                before + "error: Failed to fetch git repository ssh://git@h/x.git : git@h: Permission denied (publickey).\n",
		"nix 2.32, git is refused":                 before + "error: Failed to fetch git repository http://h/x.git : fatal: unable to access 'http://h/x.git/': The requested URL returned error: 403\n",
		"nix 2.32 goes on, and it is broken":       "error: Failed to fetch git repository http://h/x.git : fatal: unable to access 'http://h/x.git/': Could not resolve host: h\nwarning: could not update local clone\n" + before + "error: broken\n",
		"git is refused later":                     "error: RPC failed; HTTP 403 curl 22 The requested URL returned error: 403\n" + before + "error: program 'git' failed with exit code 128\n",
		"git is refused":                           "fatal: unable to access 'https://h/x.git/': The requested URL returned error: 403\n" + before + "error: program 'git' failed with exit code 128\n",
		"git goes on, and it is broken":            "fatal: unable to access 'https://h/x.git/': Could not resolve host: h\nwarning: could not update local clone\n" + before + "error: broken\n",
		"in the log of a builder":                  before + "error: Cannot build 'x'.\n       Reason: builder failed with exit code 1.\n       Last 1 log lines:\n       > error: some substitutes for the outputs of derivation 'x' failed\n",
		"in a trace":                               "trace: error: some substitutes for the outputs of derivation 'x' failed\nerror: broken\n",
		"the wrong file":                           before + "error: Failed to open archive (Unrecognized archive format)\n",
		"an input that is gone, after a redirect":  before + "error: unable to download 'http://h/x.tar.gz': HTTP error 404\n",
	} {
		if r := CheckDegradedNetwork(said, 1); r.CannotJudge {
			t.Errorf("%s: got %+v, though the flake is to blame", name, r)
		}
	}
}

func TestCheckDegradedNetwork_RateLimit(t *testing.T) {
	plan := "error: API rate limit exceeded for installation ID 12345.\n"
	if r := CheckDegradedNetwork(plan, 1); !r.CannotJudge {
		t.Fatalf("expected CannotJudge for GitHub rate-limit text, got %+v", r)
	}
}

func TestCheckDegradedNetwork_DaemonDisconnected(t *testing.T) {
	plan := "error: Nix daemon disconnected unexpectedly (maybe it crashed?)\n"
	r := CheckDegradedNetwork(plan, 1)
	if !r.CannotJudge || !r.DaemonDied {
		t.Fatalf("expected CannotJudge+DaemonDied for a daemon crash, got %+v", r)
	}
}

func TestCheckDegradedNetwork_GenericEvalFailureIsNotNetwork(t *testing.T) {
	plan := "error: attribute 'doesNotExist' missing\n"
	if r := CheckDegradedNetwork(plan, 1); r.CannotJudge {
		t.Fatalf("a plain eval error must NOT be reclassified as cannot-judge, got %+v", r)
	}
}

func TestCheckDegradedNetwork_ZeroExit(t *testing.T) {
	const plan = "this derivation will be built:\n  /nix/store/abcdefghijklmnopqrstuvwxyz012345-a.drv\n"
	for warning, want := range map[string]NetworkCheckResult{
		"": {},
		"warning: unable to download 'https://dead.example/nix-cache-info': timeout\n": {Incomplete: true},
		"warning: API rate limit exceeded for 1.2.3.4\n":                               {CannotJudge: true},
	} {
		if r := CheckDegradedNetwork(warning+plan, 0); r.CannotJudge != want.CannotJudge || r.Incomplete != want.Incomplete {
			t.Errorf("%q: got %+v", warning, r)
		}
	}
}

func TestParse_RealCapturedPlan(t *testing.T) {
	data, err := os.ReadFile("../../testdata/real-plan.txt")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	p := Parse(string(data))
	if p.BuildCount != 10 || p.FetchCount != 0 || p.UnknownCount != 0 {
		t.Fatalf("real-plan.txt: got build=%d fetch=%d unknown=%d, want 10/0/0", p.BuildCount, p.FetchCount, p.UnknownCount)
	}
	if len(p.BuildDrvs()) != 10 {
		t.Fatalf("real-plan.txt: BuildDrvs() = %d, want 10", len(p.BuildDrvs()))
	}
}

// What each version says about a build of an import that was killed. The daemon
// uses its own words, whatever nix asks it.
func TestCheckDegradedNetwork_KilledBuild(t *testing.T) {
	const slow, tool = "/nix/store/n74d4i153bzfbsix6n771vgb1y8k82gn-test-slow-1.0.drv", "/nix/store/ypzfm54ak0fg66apid1p5b5rsm9qcx6i-test-tool-1.0.drv"
	before := "building '" + slow + "'...\nerror:\n       … while evaluating derivation 'x'\n\n"
	reason := func(how string) string {
		return "       error: Cannot build '" + slow + "'.\n       Reason: builder failed " + how + ".\n       Output paths:\n         /nix/store/9xq6qm4bl2s94j3a176zp4kpc7bqp1v1-test-slow-1.0\n"
	}
	for name, said := range map[string]string{
		"nix 2.28, lix":         before + "       error: builder for '" + slow + "' failed due to signal 9 (Killed)\n",
		"nix 2.30":              before + reason("due to signal 9 (Killed)"),
		"nix 2.28, by a shell":  before + "       error: builder for '" + slow + "' failed with exit code 137;\n       last 1 log lines:\n       > Killed\n",
		"nix 2.30, by a shell":  before + reason("with exit code 137"),
		"SIGTERM":               before + reason("due to signal 15 (Terminated)"),
		"SIGTERM, by a shell":   before + reason("with exit code 143"),
		"nix 2.28, needed by":   "error: builder for '" + slow + "' failed due to signal 9 (Killed)\nerror:\n       error: 1 dependencies of derivation '" + tool + "' failed to build\n",
		"nix 2.30, needed by":   strings.TrimLeft(reason("due to signal 9 (Killed)"), " ") + "error:\n       error: Cannot build '" + tool + "'.\n       Reason: 1 dependency failed.\n",
		"lix, one of several":   "error:\n       ● error: builder for '" + slow + "' failed due to signal 9 (Killed)\n",
		"on another machine":    "error: build of '" + slow + "' on 'ssh://h' failed: builder for '" + slow + "' failed due to signal 9 (Killed)\n" + before + reason("with exit code 1"),
		"its log quotes others": before + reason("due to signal 9 (Killed)") + "       Last 2 log lines:\n       > error: builder for '" + tool + "' failed with exit code 1\n       > Reason: builder failed with exit code 1.\n",
	} {
		if r := CheckDegradedNetwork(said, 1); !r.CannotJudge || r.Killed != slow || !strings.Contains(r.Reason, slow) {
			t.Errorf("%s: got %+v", name, r)
		}
	}
	if r := CheckDegradedNetwork("       Reason: builder failed due to signal 9 (Killed).\n", 1); !r.CannotJudge || r.Killed == "" {
		t.Errorf("without a name: got %+v", r)
	}
	for name, said := range map[string]string{
		"it crashes":                         before + reason("due to signal 11 (Segmentation fault)"),
		"it aborts":                          before + reason("due to signal 6 (Aborted)"),
		"it fails":                           before + reason("with exit code 1"),
		"a longer exit code":                 before + reason("with exit code 1370"),
		"in its own log":                     before + "       error: Cannot build '" + slow + "'.\n       Reason: timed out after 2 seconds.\n" + "       Last 2 log lines:\n       > error: builder for 'x' failed due to signal 9 (Killed)\n       > Reason: builder failed due to signal 9 (Killed).\n",
		"nix goes on, and another one fails": before + reason("due to signal 9 (Killed)") + "error: Cannot build '" + tool + "'.\n       Reason: builder failed with exit code 1.\n",
		"another one failed before":          "error: builder for '" + tool + "' failed with exit code 1\n" + before + reason("due to signal 9 (Killed)"),
		"lix, a git that was killed":         before + "       error: program 'git' failed due to signal 9 (Killed)\n",
		"in a trace":                         "trace: builder for '" + slow + "' failed due to signal 9 (Killed)\nerror: broken\n",
	} {
		if r := CheckDegradedNetwork(said, 1); r.CannotJudge || r.Killed != "" {
			t.Errorf("%s: got %+v, though the package is to blame", name, r)
		}
	}
	if r := CheckDegradedNetwork("error: unable to download 'https://h/x': HTTP error 502\n"+reason("due to signal 9 (Killed)"), 1); r.Killed != "" || !r.CannotJudge {
		t.Errorf("an outage is worth waiting for: got %+v", r)
	}
}

// What each version says when the machine does not let it build in a sandbox.
func TestCheckDegradedNetwork_NoNamespaces(t *testing.T) {
	const before = "error:\n       … while evaluating derivation 'x'\n\n       "
	const refused = "this system does not support the kernel namespaces that are required for sandboxing"
	for name, said := range map[string]string{
		"nix":                       before + "error: " + refused + "; use '--no-sandbox' to disable sandboxing\n",
		"nix 2.35, with a fallback": before + "error: " + refused + ", which is required for building in a diverted store\n",
		"nix, none allowed":         before + "error: cannot perform a sandboxed build because user namespaces are not enabled; check /proc/sys/user/max_user_namespaces\n",
		"lix":                       "warning: user namespaces do not work on this system: Operation not permitted\n" + before + "error: " + refused + "; use '--no-sandbox' to disable sandboxing. Pass --debug for diagnostics on what is broken.\n",
		"lix 2.95, with a fallback": before + "error: Sandboxing is enabled due to using a diverted store, but this system does not support the kernel namespaces that are required. Pass --debug for diagnostics on what is broken.\n",
		"lix, none allowed":         before + "error: cannot perform a sandboxed build because user namespaces are not available.\n       In this Lix's configuration, user namespaces are required due to either being non-root, or build-users-group being disabled without also enabling auto-allocate-uids\n",
		"lix, one of several":       "error:\n       ● error: " + refused + "; use '--no-sandbox' to disable sandboxing.\n",
		"nix goes on after it":      "error: " + refused + "; use '--no-sandbox' to disable sandboxing\nerror: 1 dependencies of derivation 'x' failed to build\n",
		"on another machine":        before + "error: build of '/nix/store/ypzfm54ak0fg66apid1p5b5rsm9qcx6i-x.drv' on 'ssh-ng://h' failed: error: " + refused + "; use '--no-sandbox' to disable sandboxing\nerror: Cannot build 'x'.\n       Reason: builder failed with exit code 1.\n",
	} {
		if r := CheckDegradedNetwork(said, 1); !r.CannotJudge || !r.NoNamespaces || r.Reason == "" {
			t.Errorf("%s: got %+v", name, r)
		}
	}
	for name, said := range map[string]string{
		"in the log of a builder": before + "error: Cannot build 'x'.\n       Reason: builder failed with exit code 1.\n       Last 2 log lines:\n       > error: " + refused + "\n       > error: cannot perform a sandboxed build because user namespaces are not enabled\n",
		"in the flake":            "error:\n       at flake.nix:4:1:\n            4|   echo 'error: " + refused + "'\n             |   ^\n\n       error: broken\n",
		"in a trace":              "trace: error: " + refused + "\nerror: broken\n",
		"in a longer trace":       "trace: it says\n" + refused + "\nerror: broken\n",
		"only a warning":          "warning: user namespaces do not work on this system: Operation not permitted\nerror: broken\n",
		"about another thing":     "error: package 'x' says: " + refused + "\n",
	} {
		if r := CheckDegradedNetwork(said, 1); r.CannotJudge || r.NoNamespaces {
			t.Errorf("%s: got %+v, though the flake is to blame", name, r)
		}
	}
}

// What each version says if the machine allows the namespaces nix tests for, but not
// all that a sandbox needs, and if it runs out of processes.
func TestCheckDegradedNetwork_NotStarted(t *testing.T) {
	const before = "error:\n       … while evaluating derivation 'x'\n\n       "
	for said, forbidden := range map[string]bool{
		before + "error: unable to fork: Operation not permitted\n":                                         true,
		before + "error: clone() failed: Operation not permitted\n":                                         true,
		before + "error: setns(userNS): Operation not permitted\n":                                          true,
		before + "error: cannot set domain name: Operation not permitted\n":                                 true,
		before + "error: opening pseudoterminal master: No such file or directory\n":                        true,
		before + "error: opening pseudoterminal master: No such device\n":                                   true,
		"error:\n       ● error: cannot set host name: Operation not permitted\n":                           true,
		before + "error: unsharing mount namespace: Operation not permitted\n":                              true,
		before + "error: helper check-namespace-support failed: child died with signal 31\n":                true,
		before + "error: failed to run vfork child: failed due to signal 31 (Bad system call)\n":            true,
		before + "error: failed to run vfork child: failed due to signal 9 (Killed)\n":                      false,
		before + "error: unsharing cgroup namespace: Operation not permitted\n":                             true,
		before + "error: cannot pivot old root directory onto '/a: b/real-root': Operation not permitted\n": true,
		before + "error: unable to load seccomp BPF program: Operation not permitted\n":                     true,
		// Lix 2.95 goes on after it.
		before + "error: cannot set host name: Operation not permitted\nbuilding '/nix/store/x.drv'...\n" + before + "error: builder for '/nix/store/x.drv' failed with exit code 1\n": true,
		"error: build of '/nix/store/x.drv' on 'ssh-ng://h' failed: error: cannot set host name: Operation not permitted\nerror: Cannot build 'x'.\n":                                  true,
		// The next time may be different, or nobody knows.
		before + "error: unable to fork: Resource temporarily unavailable\n":                   false,
		before + "error: unable to fork: Cannot allocate memory\n":                             false,
		before + "error: unable to fork: No space left on device\n":                            false,
		before + "error: fork failed: Resource temporarily unavailable\n":                      false,
		before + "error: vfork child unexpectedly did not produce a value\n":                   false,
		before + "error: unexpected EOF reading a line\n":                                      false,
		before + "error: reading a line: Input/output error\n":                                 false,
		before + "error: setgid failed: Operation not permitted\n":                             true,
		before + "error: unable to start build process\n":                                      false,
		before + "error: unable to start build process: killed by signal 9 (Killed)\n":         false,
		"GC Warning: Marker thread creation failed\nerror: Resource temporarily unavailable\n": false,
	} {
		if r := CheckDegradedNetwork(said, 1); !r.CannotJudge || r.NotStarted == "" || r.Forbidden != forbidden || !strings.HasSuffix(r.Reason, ": "+r.NotStarted) {
			t.Errorf("%s got %+v", said, r)
		}
	}
	// Nix does not even try, as root.
	for said, setting := range map[string]string{
		before + "error: Path \"/tmp\" is world-writable or a symlink. That's not allowed for security.\n":                                                                         "build-dir",
		before + "error: Path /tmp/a b/nix/var/nix/builds or a parent directory is world-writable or a symlink. That's not allowed for security.\n":                                "build-dir",
		"error: build of '/nix/store/x.drv' on 'ssh-ng://h' failed: error: Path \"/tmp\" is world-writable or a symlink. That's not\nerror: Cannot build 'x'.\n":                   "build-dir",
		before + "error: the group 'nixbld' specified in 'build-users-group' does not exist\n":                                                                                     "build-users-group",
		before + "error: the build users group 'nixbld' has no members\n":                                                                                                          "build-users-group",
		before + "error: the user 'nixbld1' in the group 'nixbld' does not exist\nerror: 1 dependencies of derivation '/nix/store/x.drv' failed to build\n":                        "build-users-group",
		"trace: error: Path \"/tmp\" is world-writable or a symlink\nerror: broken\n":                                                                                              "",
		before + "error: Cannot build 'x'.\n       Reason: builder failed with exit code 1.\n       Last 1 log lines:\n       > error: Path /tmp is world-writable or a symlink\n": "",
	} {
		if r := CheckDegradedNetwork(said, 1); r.Setting != setting || r.CannotJudge != (setting != "") || r.Forbidden != r.CannotJudge {
			t.Errorf("%s got %+v, want %q", said, r, setting)
		}
	}
	// The disk, or what nix needs besides the flake.
	for said, files := range map[string]bool{
		before + "error: writing to file: No space left on device\n":                                                                                                               true,
		before + "error: creating pipe: Too many open files\n":                                                                                                                     true,
		before + "error: creating directory \"/nix/var/nix/userpool\": Read-only file system\n":                                                                                    true,
		before + "error: creating directory '/home/me/.cache/nix/fetcher-locks': Permission denied\n":                                                                              true,
		before + "error: opening user lock '/nix/var/nix/userpool/30001': Permission denied\n":                                                                                     true,
		before + "error: cannot open SQLite database '/home/me/.cache/nix/fetcher-cache-v4.sqlite': unable to open database file\n":                                                true,
		before + "error: executing SQLite statement 'pragma\n         synchronous = off;': database or disk is full, database or disk\n":                                           true,
		"error: Cannot build '/nix/store/x.drv'.\n       Reason: builder failed with exit code 1.\nnote: build failure may have been caused by lack of free disk space\n":          true,
		before + "error: setting journal mode: database or disk is full (in '/s/db.sqlite')\n":                                                                                     true,
		before + "error: committing transaction: disk I/O error, disk I/O error (in '/s/db.sqlite')\n":                                                                             true,
		before + "error: creating statement 'select 1': file is not a database (in '/s/db.sqlite')\n":                                                                              true,
		before + "error: Cannot build 'x'.\n       Reason: builder failed with exit code 1.\n       > note: build failure may have been caused by lack of free disk space\n":       false,
		before + "error: opening file '/etc/secret': Permission denied\n":                                                                                                          false,
		before + "error: attribute 'SQLite' missing\n":                                                                                                                             false,
		before + "error: Cannot build 'x'.\n       Reason: builder failed with exit code 1.\n       Last 1 log lines:\n       > error: writing to file: No space left on device\n": false,
		"error (ignored): SQLite database '/home/me/.cache/nix/eval-cache-v6/x.sqlite' is busy\n" + before + "error: broken\n":                                                     false,
		"trace: error: writing to file: No space left on device\n" + before + "error: broken\n":                                                                                    false,
	} {
		if r := CheckDegradedNetwork(said, 1); r.Files != files || r.CannotJudge != files || r.Forbidden {
			t.Errorf("%s got %+v, want %v", said, r, files)
		}
	}
	// What keeps nix from building says more than a download that broke, or than a kill.
	const gaveUp = "error: some substitutes for the outputs of derivation '/nix/store/x.drv' failed (usually happens)\n"
	if r := CheckDegradedNetwork(gaveUp+"error: unable to fork: Resource temporarily unavailable\n", 1); r.Damaged || r.NotStarted == "" {
		t.Errorf("no process, and a broken download: got %+v", r)
	}
	if r := CheckDegradedNetwork(gaveUp+"error: writing to file: No space left on device\n", 1); r.Damaged || !r.Files {
		t.Errorf("no room, and a broken download: got %+v", r)
	}
	if r := CheckDegradedNetwork(gaveUp+"error: builder for '/nix/store/0000000000000000000000000000000k-x.drv' failed due to signal 9 (Killed)\n", 1); r.Damaged || r.Killed == "" {
		t.Errorf("a killed build, and a broken download: got %+v", r)
	}
	// Of two reasons, the one that will not pass by itself counts.
	const killed = "error: builder for '/nix/store/0000000000000000000000000000000k-x.drv' failed due to signal 9 (Killed)\n"
	if r := CheckDegradedNetwork(killed+"error: cannot set host name: Operation not permitted\n", 1); r.Killed != "" || !r.Forbidden {
		t.Errorf("another build was killed: got %+v", r)
	}
	const missed = "warning: unable to download 'https://dead.example/nix-cache-info': HTTP error 503"
	if r := CheckDegradedNetwork(missed+"\nerror: cannot set host name: Operation not permitted\n", 1); r.NotStarted == "" || !r.Incomplete || !slices.Equal(r.Evidence, []string{missed}) {
		t.Errorf("a cache was down, which may have the package: got %+v", r)
	}
	for name, said := range map[string]string{
		"in the log of a builder": before + "error: Cannot build 'x'.\n       Reason: builder failed with exit code 1.\n       Last 2 log lines:\n       > error: unable to fork: Operation not permitted\n       > error: cannot set host name: Operation not permitted\n",
		"in the flake":            "error:\n       at flake.nix:4:1:\n            4|   echo 'error: unable to fork: Operation not permitted'\n             |   ^\n\n       error: broken\n",
		"in a trace":              "trace: error: unable to fork: Operation not permitted\nerror: broken\n",
		"ignored":                 "error (ignored): Resource temporarily unavailable\nerror: broken\n",
		"about another thing":     "error: package 'x' says: unable to fork: Operation not permitted\n",
		"about a file":            "error: opening file '/x': Operation not permitted\n",
	} {
		if r := CheckDegradedNetwork(said, 1); r.CannotJudge {
			t.Errorf("%s: got %+v, though the flake is to blame", name, r)
		}
	}
}
