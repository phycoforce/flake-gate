package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/phycoforce/flake-gate/internal/cachetest"
	"github.com/phycoforce/flake-gate/internal/gate"
	"github.com/phycoforce/flake-gate/internal/policy"
)

const toolDrv = "00000000000000000000000000000000-some-tool-1.0"

// importRig is a flake that imports from some-tool, which nix builds the first
// time only, and a cache that is down for its first requests. verbose is what a
// second evaluation does, show what the derivation has besides its output.
func importRig(t *testing.T, downFor int64, has func(string) bool, verbose, show string) (opts executeOptions, evaluations func() int) {
	t.Helper()
	dir := t.TempDir()
	var seen atomic.Int64
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen.Add(1) <= downFor {
			w.WriteHeader(502)
			return
		}
		cachetest.Answer(w, r, has)
	}))
	t.Cleanup(cache.Close)
	t.Setenv("STUB_CACHE", cache.URL)
	stub := "#!/bin/sh" + saysConfig + `
cd '` + dir + `'
case "$1 $*" in
build*--expr*) ;;
build*-vvv*) echo x >>verbose; ` + verbose + ` ;;
build*) [ -e built ] || echo "building '/nix/store/` + toolDrv + `.drv'..." >&2; touch built; [ ! -e stop ] || { how=$(cat stop); rm stop; eval "$how"; }; [ ! -e broken ] || { echo "error: broken" >&2; exit 1; } ;;
derivation*)
	shift 2; sep=; printf '{"version":4,"derivations":{'
	for d; do
		case $d in /*) ;; *) continue ;; esac
		d=${d##*/} o=${d%.drv}
		case $d in *some-tool*) o=` + toolDrv + ` ;; esac
		printf '%s"%s":{"system":"x86_64-linux",` + show + `"outputs":{"out":{"path":"%s"}}}' "$sep" "$d" "$o"; sep=,
	done
	printf '}}' ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	none := 0
	pol, err := policy.Policy{Toplevel: ".#x", Substituters: []string{cache.URL}, Hydra: policy.HydraConfig{URL: "http://127.0.0.1:1", MaxLookups: &none}}.Compile()
	if err != nil {
		t.Fatal(err)
	}
	return executeOptions{Repo: dir, Policy: pol}, func() int { return strings.Count(slurp(filepath.Join(dir, "verbose")), "x") }
}

const (
	instantiates = `echo "instantiated 'some-tool-1.0' -> '/nix/store/` + toolDrv + `.drv'" >&2; `
	imports      = instantiates + `echo "building of '/nix/store/` + toolDrv + `.drv^out': woken up" >&2`
)

// What nix built while the cache was down has to be judged once it is up,
// though nix does not mention it any more.
func TestPatience_RemembersWhatNixBuiltToEvaluate(t *testing.T) {
	for name, c := range map[string]struct {
		has           func(string) bool
		verbose, show string
		want          gate.Verdict
		evaluations   int
	}{
		"the cache has it after all":     {cachetest.Everything, imports, "", gate.Pass, 1},
		"it has not":                     {cachetest.Nothing, imports, "", gate.Violation, 1},
		"the second look fails at first": {cachetest.Nothing, `[ -e failed ] || { touch failed; echo "error: unable to download 'https://h/x': HTTP error 502" >&2; exit 1; }; ` + imports, "", gate.Violation, 2},
		"it is not imported any more":    {cachetest.Nothing, instantiates, "", gate.Pass, 1},
		"its .drv is another one by now": {cachetest.Nothing, strings.ReplaceAll(imports, "0000-some", "1111-some"), "", gate.Violation, 1},
	} {
		opts, evaluations := importRig(t, 2, c.has, c.verbose, c.show)
		_, res := quick(60_000).judge(context.Background(), opts)
		if res.Verdict != c.want || evaluations() != c.evaluations {
			t.Errorf("%s: Verdict = %d, want %d; %d more evaluations, want %d: %v", name, res.Verdict, c.want, evaluations(), c.evaluations, res.Stderr)
		}
	}
}

// Nix is killed after it has built the import, and does not mention that again.
func TestPatience_RemembersWhatAKilledNixBuilt(t *testing.T) {
	for _, how := range []string{"kill -KILL $$", "echo 'error: interrupted by the user' >&2; exit 1"} {
		opts, _ := importRig(t, 0, cachetest.Nothing, imports, "")
		if err := os.WriteFile(filepath.Join(opts.Repo, "stop"), []byte(how), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, res := quick(60_000).judge(context.Background(), opts); res.Verdict != gate.Violation || len(res.Violations) != 1 {
			t.Errorf("%s: Verdict = %d, want the import to count: %v", how, res.Verdict, res.Stderr)
		}
	}
}

func TestExecuteGate_WhenTheSecondLookFails(t *testing.T) {
	for name, c := range map[string]struct {
		verbose, says string
		permanent     bool
	}{
		"nix fails":           {`echo "error: HTTP error 403" >&2; exit 1`, "error: HTTP error 403", false},
		"nix fails, silently": {`exit 3`, "exit status 3", false},
		"nix names nothing":   {`:`, "update flake-gate", true},
	} {
		opts, _ := importRig(t, 0, cachetest.Nothing, c.verbose, "")
		opts.Built = evalBuilds{"/nix/store/" + toolDrv + ".drv": true}
		_, res := executeGate(context.Background(), opts)
		if joined := strings.Join(res.Stderr, "\n"); res.Verdict != gate.CannotJudge || res.Permanent != c.permanent || !strings.Contains(joined, c.says) {
			t.Errorf("%s: Verdict = %d, Permanent = %v: %s", name, res.Verdict, res.Permanent, joined)
		}
	}
}

// A lock that does not evaluate is a violation, whatever was built before. What
// it built on the way still counts for the next lock.
func TestExecuteGate_ALockThatDoesNotEvaluate(t *testing.T) {
	for name, c := range map[string]struct {
		show        string
		next        gate.Verdict
		evaluations int
	}{
		"it built a package":            {"", gate.Violation, 1},
		"what it built is always local": {`"env":{"preferLocalBuild":"1"},`, gate.Pass, 0},
	} {
		opts, evaluations := importRig(t, 0, cachetest.Nothing, imports, c.show)
		opts.Built = evalBuilds{"/nix/store/11111111111111111111111111111111-other-1.0.drv": true}
		broken := filepath.Join(opts.Repo, "broken")
		if err := os.WriteFile(broken, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, res := executeGate(context.Background(), opts); res.Verdict != gate.Violation || res.Eval == nil || evaluations() != 0 {
			t.Errorf("%s: Verdict = %d after %d more evaluations: %v", name, res.Verdict, evaluations(), res.Stderr)
		}
		if err := os.Remove(broken); err != nil {
			t.Fatal(err)
		}
		if _, res := executeGate(context.Background(), opts); res.Verdict != c.next || evaluations() != c.evaluations {
			t.Errorf("%s, the next lock: Verdict = %d after %d more evaluations: %v", name, res.Verdict, evaluations(), res.Stderr)
		}
	}
}

// Built during an outage, but a switch would fetch it, and so not need what it
// was built with.
func TestExecuteGate_ACacheHasTheImportByNow(t *testing.T) {
	const dep = "11111111111111111111111111111111-some-dep-1.0"
	for name, c := range map[string]struct {
		has  func(string) bool
		want gate.Verdict
	}{
		"it has":     {func(hash string) bool { return strings.HasPrefix(toolDrv, hash) }, gate.Pass},
		"it has not": {cachetest.Nothing, gate.Violation},
	} {
		opts, _ := importRig(t, 0, c.has, imports, `"inputs":{"drvs":{"`+dep+`.drv":{"outputs":["out"]}}},`)
		opts.Built = evalBuilds{"/nix/store/" + toolDrv + ".drv": true, "/nix/store/" + dep + ".drv": true}
		if _, res := executeGate(context.Background(), opts); res.Verdict != c.want {
			t.Errorf("%s: Verdict = %d, want %d: %v", name, res.Verdict, c.want, res.Stderr)
		}
	}
}

// Whatever is missing is built again in the new store, and nix says so.
func TestExecuteGate_ColdStartsAfresh(t *testing.T) {
	opts, evaluations := importRig(t, 0, cachetest.Nothing, imports, "")
	opts.Cold, opts.Built = true, evalBuilds{"/nix/store/" + toolDrv + ".drv": true}
	if executeGate(context.Background(), opts); evaluations() != 0 {
		t.Error("asked about what another store has")
	}
}

// Nothing is left to build but what nix built to evaluate, and before the wait.
func TestPatience_WritesABaselineAfterAnOutage(t *testing.T) {
	opts, _ := importRig(t, 2, cachetest.Nothing, imports, "")
	opts.WriteBaseline = true
	code, res := quick(60_000).judge(context.Background(), opts)
	if written := slurp(filepath.Join(opts.Repo, "flake-gate-baseline.txt")); code != 0 || !strings.Contains(written, "\nsome-tool\n") {
		t.Errorf("exit %d, baseline %q: %v", code, written, res.Stderr)
	}
}

func TestWriteJSONResult_SaysWhatEvaluationBuilt(t *testing.T) {
	opts, _ := importRig(t, 0, cachetest.Nothing, imports, "")
	code, res := executeGate(context.Background(), opts)
	file := filepath.Join(t.TempDir(), "r.json")
	if err := writeJSONResult(file, code, res); err != nil {
		t.Fatal(err)
	}
	var got jsonResult
	if err := json.Unmarshal([]byte(slurp(file)), &got); err != nil || len(got.Violations) != 1 || !got.Violations[0].DuringEval {
		t.Errorf("%v: %+v", err, got)
	}
}
