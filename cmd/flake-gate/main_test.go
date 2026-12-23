package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/phycoforce/flake-gate/internal/cachetest"
	"github.com/phycoforce/flake-gate/internal/gate"
	"github.com/phycoforce/flake-gate/internal/nixplan"
	"github.com/phycoforce/flake-gate/internal/policy"
	"github.com/phycoforce/flake-gate/internal/probe"
)

func TestParseCheckArgs_DashDashPassthrough(t *testing.T) {
	// The check-tip task's exact shape: -- --override-input nixpkgs
	// github:NixOS/nixpkgs/<rev>.
	a, err := parseCheckArgs([]string{
		"--cold", "--policy", "/p.json", "--repo", "/r",
		"--", "--override-input", "nixpkgs", "github:NixOS/nixpkgs/abc123",
	}, io.Discard)
	if err != nil {
		t.Fatalf("parseCheckArgs: %v", err)
	}
	if !a.Cold || a.PolicyPath != "/p.json" || a.Repo != "/r" {
		t.Fatalf("got %+v", a)
	}
	want := []string{"--override-input", "nixpkgs", "github:NixOS/nixpkgs/abc123"}
	if len(a.Extra) != len(want) {
		t.Fatalf("Extra = %v, want %v", a.Extra, want)
	}
	for i := range want {
		if a.Extra[i] != want[i] {
			t.Fatalf("Extra = %v, want %v", a.Extra, want)
		}
	}
}

func TestParseCheckArgs_NoExtraArgs(t *testing.T) {
	a, err := parseCheckArgs([]string{"--write-baseline"}, io.Discard)
	if err != nil {
		t.Fatalf("parseCheckArgs: %v", err)
	}
	if !a.WriteBaseline || len(a.Extra) != 0 {
		t.Fatalf("got %+v", a)
	}
}

func TestParseCheckArgs_Defaults(t *testing.T) {
	a, err := parseCheckArgs(nil, io.Discard)
	if err != nil {
		t.Fatalf("parseCheckArgs: %v", err)
	}
	if a.Repo != "." || a.Cold || a.WriteBaseline || a.PolicyPath != "" || a.JSONPath != "" {
		t.Fatalf("got %+v, want zero-value defaults with Repo=\".\"", a)
	}
}

func TestParseCheckArgs_RefusesQuiet(t *testing.T) {
	var said strings.Builder
	if _, err := parseCheckArgs([]string{"--cold", "--", "--quiet"}, &said); err == nil || !strings.Contains(said.String(), "remove --quiet") {
		t.Errorf("err %v, said %q", err, said.String())
	}
}

func TestParseCheckArgs_UnknownFlagErrors(t *testing.T) {
	if _, err := parseCheckArgs([]string{"--not-a-real-flag"}, io.Discard); err == nil {
		t.Fatalf("expected an error for an unknown flag")
	}
}

// A stub nix on PATH: only executeGate decides what the policy hands to nix
// and to the Hydra client.
func TestExecuteGate_PolicyReachesNixAndHydra(t *testing.T) {
	const drv = "00000000000000000000000000000000-some-pkg-1.0"
	dir := t.TempDir()
	argv := filepath.Join(dir, "argv")
	stub := `#!/bin/sh
echo "$@" >>"` + argv + `"
` + saysConfig + `
case "$1" in
build) printf 'this derivation will be built:\n  /nix/store/` + drv + `.drv\n' >&2 ;;
*) echo '{"version":4,"derivations":{"` + drv + `.drv":{"system":"x86_64-linux","outputs":{"out":{"path":"` + drv + `"}}}}}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cachetest.Answer(w, r, cachetest.Nothing)
	}))
	defer cache.Close()

	for _, trust := range []bool{false, true} {
		if err := os.WriteFile(argv, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		pol, err := policy.Policy{
			Toplevel: ".#x", Substituters: []string{cache.URL}, AcceptFlakeConfig: trust,
			Hydra:    policy.HydraConfig{URL: "http://127.0.0.1:1"},
			Commands: policy.Commands{HydraCheck: "task hydra-check"},
		}.Compile()
		if err != nil {
			t.Fatal(err)
		}
		code, res := executeGate(context.Background(), executeOptions{Repo: dir, Policy: pol})
		if code != 1 || len(res.Violations) != 1 {
			t.Fatalf("trust=%v: code %d, violations %+v, want one violation", trust, code, res.Violations)
		}
		if got := res.Violations[0].HydraDetail; !strings.HasSuffix(got, "check: task hydra-check some-pkg") {
			t.Errorf("HydraDetail = %q, want the policy's hydra-check command", got)
		}
		calls, err := os.ReadFile(argv)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(calls), "accept-flake-config"); got != trust {
			t.Errorf("trust=%v, but nix was called with:\n%s", trust, calls)
		}
	}
}

// The first thing a new user may run into, after nix run with the features on its
// command line. No wait helps, and the flake is not to blame.
func TestCheck_AFeatureIsOff(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\n" + saysConfig + "echo \"error: experimental Nix feature 'nix-command' is disabled; add '--extra-experimental-features nix-command' to enable it\" >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	pol, err := policy.Policy{Toplevel: ".#x", Substituters: []string{"http://127.0.0.1:1"}}.Compile()
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []executeOptions{{}, {Cold: true}, {Cold: true, WriteBaseline: true}} {
		o.Repo, o.Policy = dir, pol
		p := quick(50)
		code, res := p.judge(context.Background(), o)
		if code != 2 || res.Verdict != gate.CannotJudge || !res.Permanent || res.Eval != nil || p.left != 50*time.Millisecond {
			t.Errorf("code %d, %v left, got %+v", code, p.left, res)
		}
		if said := strings.Join(res.Stderr, "\n"); !strings.HasSuffix(said, "nix's experimental feature 'nix-command' is switched off\n   nothing was judged; add this line at the end of your nix.conf, usually ~/.config/nix/nix.conf: extra-experimental-features = nix-command flakes") {
			t.Errorf("said:\n%s", said)
		}
	}
}

func TestWriteBaselineFile_HeaderNamesThePolicyCommand(t *testing.T) {
	pol, err := policy.Policy{
		Toplevel: ".#x", Substituters: []string{"https://a"}, Commands: policy.Commands{WriteBaseline: "task gate-baseline"},
	}.Compile()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "baseline.txt")
	if err := writeBaselineFile(p, "", []string{"foo"}, pol, "abc"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "Regenerate with: task gate-baseline\n") || !strings.HasSuffix(string(data), "\nfoo\n") {
		t.Fatalf("got:\n%s", data)
	}
}

// The fields a caller of --json decides on.
func TestWriteJSONResult(t *testing.T) {
	write := func(code int, r gate.Result) map[string]any {
		t.Helper()
		p := filepath.Join(t.TempDir(), "out.json")
		if err := writeJSONResult(p, code, r); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	m := write(1, gate.Result{
		Verdict: gate.Violation, Reason: "evaluation failed: unfree",
		Eval: &nixplan.EvalCause{Class: "unfree", Detail: "foo-1.0 has an unfree license", Option: "o", Next: "n"},
	})
	eval, _ := m["eval"].(map[string]any)
	if eval["class"] != "unfree" || eval["detail"] != "foo-1.0 has an unfree license" || eval["option"] != "o" || eval["next"] != "n" {
		t.Errorf("eval = %v", m["eval"])
	}

	m = write(2, gate.Result{
		Verdict: gate.CannotJudge, Reason: "r", Permanent: true,
		Health: []probe.Health{{Sub: "https://a", Up: false, Code: "502"}},
	})
	if v, ok := m["eval"]; !ok || v != nil {
		t.Errorf("eval = %v (present %v), want an explicit null", v, ok)
	}
	health := m["health"].([]any)[0].(map[string]any)
	if m["verdict"] != "cannot-judge" || m["reason"] != "r" || m["permanent"] != true || health["url"] != "https://a" || health["up"] != false || health["status"] != "502" {
		t.Errorf("got %v", m)
	}

	m = write(1, gate.Result{
		Verdict: gate.Violation, I686OverCap: true,
		Violations: []gate.ViolationRow{{Pname: "p", Kind: "new", HydraClass: "hydra-pending"}},
	})
	v := m["violations"].([]any)[0].(map[string]any)
	if v["pname"] != "p" || v["kind"] != "new" || v["hydraClass"] != "hydra-pending" || m["i686OverCap"] != true {
		t.Errorf("got %v", m)
	}
}

func TestVerdictString(t *testing.T) {
	cases := map[gate.Verdict]string{gate.Pass: "pass", gate.Violation: "fail", gate.CannotJudge: "cannot-judge"}
	for code, want := range cases {
		if got := verdictString(code); got != want {
			t.Errorf("verdictString(%d) = %q, want %q", code, got, want)
		}
	}
}
