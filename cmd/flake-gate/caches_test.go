package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/phycoforce/flake-gate/internal/cachetest"
	"github.com/phycoforce/flake-gate/internal/gate"
	"github.com/phycoforce/flake-gate/internal/policy"
)

// Everything around the gate that decides which caches count, with a stub nix.
func TestExecuteGate_WhichCachesCount(t *testing.T) {
	const (
		build = "00000000000000000000000000000000-some-pkg-1.0"
		fetch = "11111111111111111111111111111111-other-pkg-1.0"
	)
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cachetest.Answer(w, r, cachetest.Everything) }))
	defer cache.Close()
	toBuild := "this derivation will be built:\n  /nix/store/" + build + ".drv\n"
	toFetch := "this path will be fetched (1.0 MiB download, 2.0 MiB unpacked):\n  /nix/store/" + fetch + "\n"
	conf := func(sigs string, subs ...string) string {
		return `{"substituters":{"value":["` + strings.Join(subs, `","`) + `"]},"trusted-public-keys":{"value":["k-1:x"]},"require-sigs":{"value":` + sigs + `}}`
	}
	asks := `{"extra-substituters":["` + cache.URL + `"]}`

	for name, c := range map[string]struct {
		plan, config, flake, store, ci string
		opts                           executeOptions
		toplevel                       string
		want                           gate.Verdict
		says                           string
	}{
		"nix uses the cache":                    {plan: toBuild, config: conf("true", cache.URL), want: gate.Pass},
		"nix does not":                          {plan: toBuild, config: conf("true", "https://a"), want: gate.CannotJudge, says: "nix does not use"},
		"nix does not, in CI":                   {plan: toBuild, config: conf("true", "https://a"), ci: "true", want: gate.Pass},
		"nix does not, and CI says false":       {plan: toBuild, config: conf("true", "https://a"), ci: "false", want: gate.CannotJudge, says: "nix does not use"},
		"nix does not, update --ci":             {plan: toBuild, config: conf("true", "https://a"), opts: executeOptions{CI: true}, want: gate.Pass},
		"the flake asks for it":                 {plan: toBuild, config: conf("true", "https://a"), flake: asks, want: gate.Pass},
		"the flake asks, the daemon refuses":    {plan: toBuild, config: conf("true", "https://a"), flake: asks, store: `{"trusted":false}`, want: gate.CannotJudge, says: "nix does not use"},
		"nobody signed":                         {plan: toFetch, config: conf("true", cache.URL), want: gate.CannotJudge, says: "nix trusts no key"},
		"nobody signed, in CI":                  {plan: toFetch, config: conf("true", cache.URL), ci: "1", want: gate.CannotJudge, says: "nix trusts no key"},
		"nobody signed, --cold":                 {plan: toFetch, config: conf("true", cache.URL), opts: executeOptions{Cold: true}, want: gate.CannotJudge, says: "nix trusts no key"},
		"nobody has to sign":                    {plan: toFetch, config: conf("false", cache.URL), want: gate.Pass},
		"the toplevel is another flake":         {plan: toFetch, config: conf("true", cache.URL), toplevel: "github:me/flake#x", want: gate.Pass},
		"--cold, through a daemon that refuses": {plan: toFetch, config: conf("true", "https://a"), flake: asks, store: `{"trusted":false}`, opts: executeOptions{Cold: true}, want: gate.CannotJudge, says: "the nix daemon does not let this user add caches"},
		"nix does not say":                      {plan: toBuild + toFetch, want: gate.CannotJudge, says: "cannot tell which caches nix uses"},
		"nix does not say, in CI":               {plan: toBuild + toFetch, ci: "true", opts: executeOptions{CI: true}, want: gate.CannotJudge, says: "cannot tell which caches nix uses"},
	} {
		dir := t.TempDir()
		for file, data := range map[string]string{
			"plan": c.plan, "config": c.config, "flake": c.flake, "store": c.store, "flake.nix": "",
			"nix": `#!/bin/sh
here='` + dir + `'
case "$1 $2" in
"build "*) cat "$here/plan" >&2 ;;
"config show") cat "$here/config" ;;
"eval "*) [ -s "$here/flake" ] || { echo "error: attribute 'nixConfig' in selection path 'nixConfig' not found" >&2; exit 1; }; cat "$here/flake" ;;
"store info") cat "$here/store" ;;
*) echo '{"version":4,"derivations":{"` + build + `.drv":{"system":"x86_64-linux","outputs":{"out":{"path":"` + build + `"}}}}}' ;;
esac
`} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("CI", c.ci)
		if c.toplevel == "" {
			c.toplevel = ".#x"
		}
		pol, err := policy.Policy{Toplevel: c.toplevel, Substituters: []string{cache.URL}, Hydra: policy.HydraConfig{URL: "http://127.0.0.1:1"}}.Compile()
		if err != nil {
			t.Fatal(err)
		}
		c.opts.Repo, c.opts.Policy = dir, pol
		code, res := executeGate(context.Background(), c.opts)
		if res.Verdict != c.want || code != int(c.want) || !strings.Contains(strings.Join(res.Stderr, "\n"), c.says) {
			t.Errorf("%s: exit %d, want %d: %v", name, code, c.want, res.Stderr)
		}
	}
}

// The daemon of this machine ignores what an untrusted user asks for after --. A
// store of one's own does not go through it, but a switch does.
func TestNixConfig_WhenArgumentsCount(t *testing.T) {
	dir := t.TempDir()
	stub := `#!/bin/sh
case "$1 $*" in
"store "*) echo '{"trusted":false}' ;;
"config "*k-1:x*) echo '{"substituters":{"value":[]},"require-sigs":{"value":true},"trusted-public-keys":{"value":["k-1:x"]}}' ;;
*) echo '{"substituters":{"value":[]},"require-sigs":{"value":true}}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	key := []string{"--option", "extra-trusted-public-keys", "k-1:x"}
	for name, c := range map[string]struct {
		ci   string
		opts executeOptions
		want bool
	}{
		"this machine":       {"", executeOptions{ExtraArgs: key}, false},
		"CI":                 {"1", executeOptions{ExtraArgs: key}, true},
		"update --ci":        {"", executeOptions{ExtraArgs: key, CI: true}, true},
		"a store of its own": {"", executeOptions{ExtraArgs: append([]string{"--store", "/s"}, key...)}, false},
	} {
		t.Setenv("CI", c.ci)
		c.opts.Repo = dir
		s, err := nixConfig(context.Background(), c.opts)
		if got := len(s.Effective("").Keys) == 1; err != nil || got != c.want {
			t.Errorf("%s: the key counts: %v, %v", name, got, err)
		}
	}
}

// Every package is looked up, however few lookups the policy allows, unless
// it allows none.
func TestExecuteGate_WriteBaselineAsksAboutEverything(t *testing.T) {
	var names, drvs, plan []string
	for _, n := range []string{"aa", "bb", "cc"} {
		key := strings.Repeat(n[:1], 32) + "-" + n + "-1.0"
		names = append(names, n)
		plan = append(plan, "  /nix/store/"+key+".drv")
		drvs = append(drvs, `"`+key+`.drv":{"system":"x86_64-linux","outputs":{"out":{"path":"`+key+`"}}}`)
	}
	var asked []string
	hydraSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Query().Get("job"))
		if r.Method == http.MethodHead {
			w.WriteHeader(404)
			return
		}
		w.Write([]byte("[]"))
	}))
	defer hydraSrv.Close()
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cachetest.Answer(w, r, cachetest.Everything) }))
	defer own.Close()
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cachetest.Answer(w, r, cachetest.Nothing) }))
	defer public.Close()

	for _, max := range []int{0, 1, 10} {
		dir := t.TempDir()
		stub := "#!/bin/sh\n" + saysConfig + "case $1 in build) printf '%s\\n' 'these 3 derivations will be built:' '" + strings.Join(plan, "' '") + "' >&2 ;; derivation) echo '{\"version\":4,\"derivations\":{" + strings.Join(drvs, ",") + "}}' ;; *) exit 1 ;; esac\n"
		if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		// The own cache has everything, and is left out however it is written.
		pol, err := policy.Policy{
			Toplevel: ".#x", Substituters: []string{public.URL, own.URL + "/?priority=50"}, OwnCache: own.URL,
			Hydra: policy.HydraConfig{URL: hydraSrv.URL, MaxLookups: &max},
		}.Compile()
		if err != nil {
			t.Fatal(err)
		}
		asked = nil
		code, _ := executeGate(context.Background(), executeOptions{Repo: dir, Policy: pol, WriteBaseline: true})
		written := slurp(filepath.Join(dir, "flake-gate-baseline.txt"))
		for _, n := range names {
			if code != 0 || !strings.Contains(written, "\n"+n+"\n") {
				t.Errorf("maxLookups %d: exit %d, %s was not recorded:\n%s", max, code, n, written)
			}
			if got := strings.Contains(strings.Join(asked, " "), "nixpkgs."+n+"."); got != (max > 0) {
				t.Errorf("maxLookups %d: asked about %s: %v", max, n, got)
			}
		}
	}
}

// Nix still uses a cache that no policy can name usefully, and a baseline
// measured without it would tolerate all it has.
func TestExecuteGate_WriteBaselineKeepsCachesOnlyNixCanAsk(t *testing.T) {
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cachetest.Answer(w, r, cachetest.Everything) }))
	defer cache.Close()
	dir := t.TempDir()
	stub := `#!/bin/sh
echo "$*" >>'` + dir + `/log'
case "$1 $2" in
"config show") echo '{"substituters":{"value":["https://public.example","s3://mine","s3://own"]},"require-sigs":{"value":true}}' ;;
"eval "*) echo '{"extra-substituters":["s3://flake"]}' ;;
"store info") echo '{}' ;;
*) exit 1 ;;
esac
`
	for name, data := range map[string]string{"nix": stub, "flake.nix": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for accept, want := range map[bool]string{false: cache.URL + " s3://mine", true: cache.URL + " s3://mine s3://flake"} {
		pol, err := policy.Policy{Toplevel: ".#x", Substituters: []string{cache.URL}, OwnCache: "s3://own", AcceptFlakeConfig: accept}.Compile()
		if err != nil {
			t.Fatal(err)
		}
		os.Remove(filepath.Join(dir, "log"))
		executeGate(context.Background(), executeOptions{Repo: dir, Policy: pol, WriteBaseline: true})
		if log := slurp(filepath.Join(dir, "log")); !strings.Contains(log, "--option substituters "+want+" --option eval-cache") {
			t.Errorf("accept %v: want %q in\n%s", accept, want, log)
		}
	}
}
