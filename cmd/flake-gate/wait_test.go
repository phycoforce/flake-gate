package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/phycoforce/flake-gate/internal/cachetest"
	"github.com/phycoforce/flake-gate/internal/gate"
	"github.com/phycoforce/flake-gate/internal/nixexec"
	"github.com/phycoforce/flake-gate/internal/policy"
	"github.com/phycoforce/flake-gate/internal/probe"
)

// outage is a stub nix that plans one package and fails like a real one while
// the cache is down, and a cache that is down for its first requests.
type outage struct {
	opts  executeOptions
	calls func() int // how often nix planned
}

func newOutage(t *testing.T, downFor int64, schema string) outage {
	t.Helper()
	dir := t.TempDir()
	log, up := filepath.Join(dir, "log"), filepath.Join(dir, "up")
	var seen atomic.Int64
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen.Add(1) <= downFor {
			w.WriteHeader(502)
			return
		}
		if err := os.WriteFile(up, nil, 0o644); err != nil {
			t.Error(err)
		}
		cachetest.Answer(w, r, cachetest.Everything)
	}))
	t.Cleanup(cache.Close)
	if downFor == 0 {
		if err := os.WriteFile(up, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const drv = "00000000000000000000000000000000-some-pkg-1.0"
	t.Setenv("STUB_CACHE", cache.URL)
	stub := `#!/bin/sh
` + saysConfig + `
case "$1" in
build)
	echo plan >>"` + log + `"
	if ! [ -e "` + up + `" ]; then
		echo "error: unable to download '` + cache.URL + `/x': HTTP error 502" >&2; exit 1
	fi
	printf 'this derivation will be built:\n  /nix/store/` + drv + `.drv\n' >&2 ;;
*) echo '{"version":` + schema + `,"derivations":{"` + drv + `.drv":{"system":"x86_64-linux","outputs":{"out":{"path":"` + drv + `"}}}}}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	pol, err := policy.Policy{Toplevel: ".#x", Substituters: []string{cache.URL}}.Compile()
	if err != nil {
		t.Fatal(err)
	}
	return outage{executeOptions{Repo: dir, Policy: pol}, func() int { return strings.Count(slurp(log), "plan") }}
}

func quick(total int) *patience {
	return &patience{left: time.Duration(total) * time.Millisecond, pause: time.Millisecond}
}

func TestPatience(t *testing.T) {
	const forever = 1 << 40
	for name, c := range map[string]struct {
		downFor int64
		schema  string
		wait    int
		want    gate.Verdict
		plans   int // 0: more than one
	}{
		"no outage":                    {0, "4", 50, gate.Pass, 1},
		"an outage that passes":        {6, "4", 30_000, gate.Pass, 0},
		"without patience":             {6, "4", 0, gate.CannotJudge, 1},
		"an outage that lasts":         {forever, "4", 20, gate.CannotJudge, 1},
		"nothing that waiting can fix": {0, "99", 50, gate.CannotJudge, 1},
	} {
		o := newOutage(t, c.downFor, c.schema)
		p := quick(c.wait)
		_, res := p.judge(context.Background(), o.opts)
		if res.Verdict != c.want {
			t.Errorf("%s: Verdict = %d, want %d: %s", name, res.Verdict, c.want, res.Reason)
		}
		if n := o.calls(); c.plans == 1 && n != 1 || c.plans == 0 && n < 2 {
			t.Errorf("%s: nix planned %d times", name, n)
		}
		if name == "an outage that lasts" && p.left >= p.pause {
			t.Errorf("%s: %v of the patience left", name, p.left)
		}
	}
}

func TestPatience_InterruptEndsTheWait(t *testing.T) {
	o := newOutage(t, 1<<40, "4")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	(&patience{left: time.Hour, pause: time.Minute}).judge(ctx, o.opts)
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %v", took)
	}
}

func TestNewPatience(t *testing.T) {
	for total, pause := range map[time.Duration]time.Duration{
		15 * time.Minute: time.Minute, 30 * time.Second: 30 * time.Second, 0: time.Second,
	} {
		if p := newPatience(total); p.pause != pause || p.left != total {
			t.Errorf("%v: %+v, want a pause of %v", total, p, pause)
		}
	}
}

// A cache that wants a password stays that way, so only the other one counts.
func TestPatience_DoesNotWaitForAPassword(t *testing.T) {
	o := newOutage(t, 6, "4")
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }))
	defer private.Close()
	o.opts.Policy.Substituters = append(o.opts.Policy.Substituters, private.URL)
	p := quick(60_000)
	if _, res := p.judge(context.Background(), o.opts); res.Verdict != gate.Pass || p.left < 30*time.Second {
		t.Errorf("Verdict = %d with %v left: %v", res.Verdict, p.left, res.Stderr)
	}
}

// The cache is up at once, and slow to say that it does not know.
func TestPatience_LookingAgainIsWaitingToo(t *testing.T) {
	const drv = "00000000000000000000000000000000-some-pkg-1.0"
	dir := t.TempDir()
	stub := "#!/bin/sh\n" + saysConfig + "case $1 in build) sleep 0.1; printf 'this derivation will be built:\n  /nix/store/" + drv + ".drv\n' >&2 ;; derivation) echo '{\"version\":4,\"derivations\":{\"" + drv + ".drv\":{\"system\":\"x86_64-linux\",\"outputs\":{\"out\":{\"path\":\"" + drv + "\"}}}}}' ;; *) exit 1 ;; esac\necho x >>'" + dir + "/log'\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".narinfo") {
			w.WriteHeader(503)
			return
		}
		cachetest.Answer(w, r, cachetest.Nothing)
	}))
	defer cache.Close()
	pol, err := policy.Policy{Toplevel: ".#x", Substituters: []string{cache.URL}, Hydra: policy.HydraConfig{URL: "http://127.0.0.1:1"}}.Compile()
	if err != nil {
		t.Fatal(err)
	}
	if _, res := quick(300).judge(context.Background(), executeOptions{Repo: dir, Policy: pol}); res.Verdict != gate.CannotJudge {
		t.Errorf("Verdict = %d: %v", res.Verdict, res.Stderr)
	}
	if n := strings.Count(slurp(filepath.Join(dir, "log")), "x") / 2; n > 5 { // build and derivation show
		t.Errorf("looked %d times in 0.3 s of waiting, at 0.1 s each", n)
	}
}

// Nix may be slow to say that its daemon is away.
func TestPatience_CallingNixAgainIsWaitingToo(t *testing.T) {
	calls, away := 0, error(nixexec.Trouble{Why: "away"})
	start := time.Now()
	err := quick(100).retry(context.Background(), &probe.Client{}, func() error { calls++; time.Sleep(20 * time.Millisecond); return away })
	if err != away || calls < 2 || time.Since(start) > time.Second {
		t.Errorf("err %v after %d calls in %v", err, calls, time.Since(start))
	}
	calls = 0
	if quick(100).retry(context.Background(), &probe.Client{}, func() error { calls++; return nixexec.Trouble{Permanent: true} }); calls != 1 {
		t.Errorf("called %d times, though nothing will change", calls)
	}
}
