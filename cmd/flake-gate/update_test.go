package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/phycoforce/flake-gate/internal/cachetest"
	"github.com/phycoforce/flake-gate/internal/policy"
	"github.com/phycoforce/flake-gate/internal/update"
	"github.com/phycoforce/flake-gate/internal/workspace"
)

// stubNix stands in for nix. Its flake.lock pins inputs a, b and c; "flake
// update" moves the named ones to rev "new". The plan needs one package per
// moved input, plus whatever $STUB_PLAN says.
const stubNix = `#!/bin/sh
` + works + `
echo "$PWD|$*" >>"$STUB_LOG"
` + saysConfig + `
case "$1 $2" in
"flake update")
	shift 2
	for i; do
		case "$i" in --*) ;; *) sed -i "/\"$i-node\"/s/\"rev\":\"[a-z]*\"/\"rev\":\"new\"/" flake.lock ;; esac
	done
	echo "${STUB_UPDATE_SAYS:-updated}" >&2
	;;
"flake metadata")
	[ -z "$STUB_METADATA_KILLED" ] || kill -KILL $$
	exit "${STUB_METADATA_RC:-0}"
	;;
"derivation show")
	shift 2
	printf '{"version":4,"derivations":{'
	sep=
	for d; do
		case $d in /*) ;; *) continue ;; esac
		n=${d##*/}
		printf '%s"%s":{"system":"x86_64-linux","outputs":{"out":{"path":"%s"}}}' "$sep" "$n" "${n%.drv}"
		sep=,
	done
	printf '}}'
	;;
build*)
	case "$*" in *--no-link*) exit "${STUB_BUILD_RC:-0}" ;; esac
	[ ! -e outage.nix ] || { echo "error: unable to download 'https://h/x': HTTP error 502" >&2; exit 1; }
	[ -z "$STUB_PLAN" ] || { echo "$STUB_PLAN" >&2; exit 1; }
	if [ -n "$STUB_BLIP" ] && ! [ -e "$STUB_BLIP" ]; then # down for the first plan only
		touch "$STUB_BLIP"
		echo "error: unable to download 'https://h/x.narinfo': HTTP error 502" >&2
		exit 1
	fi
	moved=$(sed -n '/"rev":"new"/s/.*"\([abc]\)-node".*/\1/p' flake.lock)
	# With this input at "new", the flake imports from a package that needs too
	# much memory. "current" is the lock everything starts from.
	[ ! -e killed.nix ] || STUB_KILLED=" "
	case " ${moved:-current} " in *"${STUB_KILLED:-none}"*)
		[ "$STUB_KILLED_ONCE" = no ] || { [ -e "$STUB_LOG.killed" ] && STUB_KILLED=; touch "$STUB_LOG.killed"; }
		[ -z "$STUB_KILLED" ] || { echo "${STUB_KILLED_SAYS:-error: builder for '/nix/store/0000000000000000000000000000000k-pkg-k-1.0.drv' failed due to signal 9 (Killed)}" >&2; exit 1; } ;;
	esac
	# With this input at "new", or this file, the flake imports from package d.
	d=/nix/store/0000000000000000000000000000000d-pkg-d-1.0.drv
	case "$*" in *-vvv*) echo "instantiated 'pkg-d-1.0' -> '$d'" >&2 ;; esac # imported or not
	if [ -e imports.nix ] || { [ -n "$STUB_IMPORTS" ] && [ "${moved#*"$STUB_IMPORTS"}" != "$moved" ]; }; then
		case "$*" in *-vvv*) echo "building of '$d^out': woken up" >&2 ;; esac
		[ -e "$STUB_LOG.built" ] || echo "building '$d'..." >&2
		touch "$STUB_LOG.built"
	fi
	[ -n "$moved" ] || exit 0
	set -- $moved
	if [ $# = 1 ]; then echo "this derivation will be built:"; else echo "these $# derivations will be built:"; fi >&2
	for i in $moved; do echo "  /nix/store/0000000000000000000000000000000$i-pkg-$i-1.0.drv" >&2; done
	;;
esac
`

const stubLock = `{"nodes":{
"a-node":{"locked":{"rev":"old"}},
"b-node":{"locked":{"rev":"old"}},
"c-node":{"locked":{"rev":"old"}},
"root":{"inputs":{"a":"a-node","b":"b-node","c":"c-node","same":["a"]}}},"root":"root","version":7}
`

type updateRig struct {
	repo, out, log string
	pol            policy.Policy
}

// newRig is a git repository plus a cache that serves every package except
// the unserved ones.
func newRig(t *testing.T, unserved ...string) *updateRig {
	t.Helper()
	bin := t.TempDir()
	r := &updateRig{repo: t.TempDir(), out: t.TempDir(), log: filepath.Join(bin, "log")}
	for name, data := range map[string]string{
		filepath.Join(bin, "nix"): stubNix, filepath.Join(bin, "gh"): "#!/bin/sh\necho gh-token\n",
		filepath.Join(r.repo, "flake.lock"): stubLock, filepath.Join(r.repo, "flake.nix"): "generated for old old old\n",
	} {
		if err := os.WriteFile(name, []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("STUB_LOG", r.log)
	t.Setenv("NIX_CONFIG", "")
	t.Setenv("GITHUB_OUTPUT", filepath.Join(r.out, "output"))
	git := exec.Command("sh", "-euc", "git init -q && git add -A && git -c user.name=t -c user.email=t@t commit -qm init")
	git.Dir = r.repo
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		cachetest.Answer(w, req, func(hash string) bool { return !slices.Contains(unserved, strings.TrimLeft(hash, "0")) })
	}))
	t.Cleanup(cache.Close)
	t.Setenv("STUB_CACHE", cache.URL)
	r.pol = policy.Policy{
		Toplevel: ".#x", Substituters: []string{cache.URL}, Hydra: policy.HydraConfig{URL: "http://127.0.0.1:1"},
		Commands: policy.Commands{HydraCheck: "task hydra-check"},
		Update: policy.Update{CommitSubject: "subject", Checks: []policy.Check{
			{Name: "codegen", Run: `echo "generated for $(sed -n 's/.*"rev":"\([a-z]*\)".*/\1/p' flake.lock | tr '\n' ' ' | sed 's/ $//')" >flake.nix`},
		}},
	}
	return r
}

func (r *updateRig) run(t *testing.T, a updateArgs) (int, error) {
	t.Helper()
	pol, err := r.pol.Compile()
	if err != nil {
		t.Fatal(err)
	}
	a.Repo, a.Out = r.repo, r.out
	return executeUpdate(context.Background(), a, pol)
}

func (r *updateRig) state(t *testing.T) string {
	t.Helper()
	pins, err := (&candidate{Scratch: &workspace.Scratch{Dir: r.repo}}).Pins()
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s %s %s", pins["a"], pins["b"], pins["c"])
}

func slurp(name string) string {
	data, _ := os.ReadFile(name)
	return string(data)
}

func TestExecuteUpdate_KeepsGoodInputsAndHoldsTheBrokenOne(t *testing.T) {
	r := newRig(t, "b")
	if code, err := r.run(t, updateArgs{CI: true}); code != 0 || err != nil {
		t.Fatalf("code %d, err %v", code, err)
	}
	if got := r.state(t); got != "new old new" {
		t.Errorf("lock = %s, want only b held", got)
	}
	if got := slurp(filepath.Join(r.repo, "flake.nix")); got != "generated for new old new\n" {
		t.Errorf("flake.nix = %q, want it regenerated for the final lock", got)
	}
	want := "subject\n\nkept: a -> new\nkept: c -> new\nheld: b (unserved: pkg-b - Hydra inconclusive, run task hydra-check pkg-b before re-baselining)\n"
	if got := slurp(filepath.Join(r.out, "commit-message.txt")); got != want {
		t.Errorf("commit message\n got:  %q\n want: %q", got, want)
	}
	if got := slurp(filepath.Join(r.out, "output")); got != "changed=true\nheld=1\n" {
		t.Errorf("GITHUB_OUTPUT = %q", got)
	}
	if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, "| b | held | unserved: pkg-b") || !strings.Contains(got, "-a old\n+a new\n-c old\n+c new\n") {
		t.Errorf("summary:\n%s", got)
	}
	for _, call := range strings.Split(strings.TrimSpace(slurp(r.log)), "\n") {
		if dir, _, _ := strings.Cut(call, "|"); dir == r.repo {
			t.Errorf("nix ran in the real repository: %s", call)
		}
	}
}

// Only the input that needs the package is held, unless the current lock needs
// it as well. Killed once, by accident, it passes at the second try.
func TestExecuteUpdate_AKilledBuildOfAnImport(t *testing.T) {
	const reason = "held: b (the build of pkg-k was killed, and nix needs it to evaluate - maybe for lack of memory; tried again next time)\n"
	for _, c := range []struct {
		killed, once, inputs string
		code                 int
		lock, says           string
	}{
		{"b", "no", "a b c", 0, "new old new", reason},
		{"b", "no", "b", 0, "old old old", reason},
		{"b", "yes", "a b c", 0, "new new new", "kept: b -> new\n"},
		{"b", "yes", "b", 0, "old new old", "kept: b -> new\n"},
		{"", "no", "a b c", 2, "old old old", ""},
	} {
		r := newRig(t)
		t.Setenv("STUB_KILLED", c.killed)
		if c.killed == "" { // whatever the lock is
			t.Setenv("STUB_KILLED", " ")
		}
		t.Setenv("STUB_KILLED_ONCE", c.once)
		if code, err := r.run(t, updateArgs{CI: true, Wait: time.Hour, Inputs: strings.Fields(c.inputs)}); code != c.code || err != nil || r.state(t) != c.lock {
			t.Errorf("%+v: code %d, err %v, lock %s", c, code, err, r.state(t))
		}
		if got := slurp(filepath.Join(r.out, "commit-message.txt")); !strings.Contains(got, c.says) || (got == "") != (c.code == 2) {
			t.Errorf("%+v: commit message\n%s", c, got)
		}
	}
}

// A new version imports from a package, and this machine cannot build any. The
// others can still be updated.
func TestExecuteUpdate_NoNamespaces(t *testing.T) {
	for needs, c := range map[string]struct {
		code       int
		lock, says string
	}{
		"b": {0, "new old new", "| b | held | nix has to build a package to evaluate this flake, but is not allowed the namespaces it needs - see the run log |"},
		" ": {2, "old old old", "but is not allowed the namespaces it needs. No input was blamed or committed; re-running will not help, see the run log."},
	} {
		r := newRig(t)
		t.Setenv("STUB_KILLED", needs)
		t.Setenv("STUB_KILLED_ONCE", "no")
		t.Setenv("STUB_KILLED_SAYS", "error: this system does not support the kernel namespaces that are required for sandboxing")
		start := time.Now()
		if code, err := r.run(t, updateArgs{CI: true, Wait: 10 * time.Second}); code != c.code || err != nil || r.state(t) != c.lock || time.Since(start) > 9*time.Second {
			t.Errorf("%q: code %d, err %v, lock %s, after %v", needs, code, err, r.state(t), time.Since(start))
		}
		if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, c.says) {
			t.Errorf("%q: summary:\n%s", needs, got)
		}
	}
}

// The same if something else keeps nix from building it. If that may pass, the input
// gets a second chance, but no wait for an outage.
func TestExecuteUpdate_ABuildThatCannotStart(t *testing.T) {
	const reason = "nix could not start a process it needs to evaluate this flake: "
	for name, c := range map[string]struct {
		says, needs, once string
		code              int
		lock, summary     string
		plans             int // the rig makes two of an input that passes
	}{
		"forbidden":            {"cannot set host name: Operation not permitted", "b", "no", 0, "new old new", "| b | held | " + reason + "cannot set host name: Operation not permitted - see the run log |", 6},
		"for all, and forever": {"cannot set host name: Operation not permitted", " ", "no", 2, "old old old", reason + "cannot set host name: Operation not permitted. No input was blamed or committed; re-running will not help, see the run log.", 5},
		"busy":                 {"unable to fork: Resource temporarily unavailable", "b", "no", 0, "new old new", "| b | held | " + reason + "unable to fork: Resource temporarily unavailable - see the run log |", 7},
		"busy for all":         {"unable to fork: Resource temporarily unavailable", " ", "no", 2, "old old old", reason + "unable to fork: Resource temporarily unavailable. No input was blamed or committed; re-run it. If that does not help, there may be too many processes, ", 5},
		"no builder":           {"unable to start any build; either set '--max-jobs'", "b", "no", 0, "new old new", "| b | held | nix has to build a package to evaluate this flake, but has no machine that can: unable to start any build - see the run log |", 6},
		"a hook fails once":    {"program '/hook' failed with exit code 1", "b", "", 0, "new new new", "| b | kept | new |", 7},
		"not its repository":   {"opening Git repository \"/r\": repository path '/r' is not owned by current user", "b", "no", 0, "new old new", "| b | held | nix does not read a git repository of another user: repository path '/r' is not owned by current user - see the run log |", 6},
		"busy once":            {"unable to fork: Resource temporarily unavailable", "b", "", 0, "new new new", "| b | kept | new |", 7},
	} {
		r := newRig(t)
		t.Setenv("STUB_KILLED", c.needs)
		t.Setenv("STUB_KILLED_ONCE", c.once)
		t.Setenv("STUB_KILLED_SAYS", "error: "+c.says)
		if code, err := r.run(t, updateArgs{CI: true, Wait: time.Second}); code != c.code || err != nil || r.state(t) != c.lock {
			t.Errorf("%s: code %d, err %v, lock %s", name, code, err, r.state(t))
		}
		if n := strings.Count(slurp(r.log), "|build "); n != c.plans {
			t.Errorf("%s: nix planned %d times, want %d", name, n, c.plans)
		}
		if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, c.summary) {
			t.Errorf("%s: summary:\n%s", name, got)
		}
	}
}

// A new version needs a server that does not answer, maybe never again. Every night, that
// may only hold this input. The rest waits for it once.
func TestExecuteUpdate_AServerThatOnlyOneInputNeeds(t *testing.T) {
	const git = "fatal: unable to access 'https://gone/x.git/': Could not resolve host: gone\nerror: Failed to fetch git repository 'https://gone/x.git'"
	const held = "| b | held | a server that its new version needs does not answer - see the run log; tried again next time |"
	for name, c := range map[string]struct {
		says, needs, once string
		code              int
		lock, summary     string
	}{
		"a tarball":             {"error: unable to download 'https://gone/x.tar.gz': HTTP error 503", "b", "no", 0, "new old new", held},
		"a git repository":      {git, "b", "no", 0, "new old new", held},
		"it comes back":         {git, "b", "", 0, "new new new", "| b | kept | new |"},
		"the current lock, too": {git, " ", "no", 2, "old old old", "nix failed on a network error, not on this lock. No input was blamed or committed"},
		"a cache":               {"error: unable to download 'https://gone/x.narinfo': HTTP error 503", "b", "no", 2, "old old old", "nix failed on a network error, not on this lock. No input was blamed or committed"},
		"it is gone":            {"fatal: repository 'https://h/x.git/' not found\nerror: Failed to fetch git repository 'https://h/x.git'", "b", "no", 0, "new old new", "| b | held | eval failed: Failed to fetch git repository 'https://h/x.git' - see the run log |"},
	} {
		r := newRig(t)
		t.Setenv("STUB_KILLED", c.needs)
		t.Setenv("STUB_KILLED_ONCE", c.once)
		t.Setenv("STUB_KILLED_SAYS", c.says)
		if code, err := r.run(t, updateArgs{CI: true}); code != c.code || err != nil || r.state(t) != c.lock {
			t.Errorf("%s: code %d, err %v, lock %s", name, code, err, r.state(t))
		}
		if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, c.summary) {
			t.Errorf("%s: summary:\n%s", name, got)
		}
	}
}

// Nix may not even update a lock. That is no fault of the flake, nor of a submodule
// that is not checked out.
func TestExecuteUpdate_AFeatureIsOff(t *testing.T) {
	for _, feature := range []string{"nix-command", "flakes"} {
		r := newRig(t)
		nix := filepath.Join(filepath.Dir(r.log), "nix")
		if err := os.WriteFile(nix, []byte("#!/bin/sh\necho \"error: experimental Nix feature '"+feature+"' is disabled; add '--extra-experimental-features "+feature+"' to enable it\" >&2\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, submodule := range []string{"", "absent"} {
			if submodule != "" {
				setup := exec.Command("sh", "-euc", `
					git() { command git -c user.name=t -c user.email=t@t -c protocol.file.allow=always "$@"; }
					cd "$0"; git init -q; echo m >m; git add .; git commit -qm1
					cd "$1"; git submodule --quiet add "$0" absent; git commit -qm mod; git submodule --quiet deinit -f absent`, t.TempDir(), r.repo)
				if out, err := setup.CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				r.pol.Toplevel = ".?submodules=1#x"
			}
			if code, err := r.run(t, updateArgs{CI: true}); code != 2 || err != nil || r.state(t) != "old old old" {
				t.Errorf("%s %s: code %d, err %v, lock %s", feature, submodule, code, err, r.state(t))
			}
			if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, "nix's experimental feature '"+feature+"' is switched off. No input was blamed or committed; ") || !strings.HasSuffix(got, "add this line at the end of your nix.conf, usually ~/.config/nix/nix.conf: extra-experimental-features = nix-command flakes\n") {
				t.Errorf("%s %s: summary:\n%s", feature, submodule, got)
			}
		}
	}
}

// The daemon restarts, or nix.conf has a mistake. That is no fault of an input.
func TestExecuteUpdate_NixDoesNotWork(t *testing.T) {
	const noDaemon = "echo \"error: cannot connect to socket at '/s': Connection refused\" >&2; exit 1"
	for name, c := range map[string]struct {
		call, says string // what fails, and how
		works      string
		code       int
		fails      bool
		summary    string
	}{
		"no daemon to fetch":        {`"flake update")`, noDaemon, "0", 2, false, "nix cannot reach its store or a cache: cannot connect to socket at '/s': Connection refused. No input was blamed or committed; re-run it. If that does not help, the nix daemon or that cache may not be running"},
		"no daemon to judge":        {"build*)", noDaemon, "0", 2, false, "nix cannot reach its store or a cache: cannot connect to socket at '/s': Connection refused. No input was blamed or committed; re-run it. If that does not help, the nix daemon or that cache may not be running"},
		"a mistake in nix.conf":     {`"flake "*)`, "echo 'error: broken' >&2; exit 1", "1", 2, false, "nix fails without this flake too: exit status 1. No input was blamed or committed; re-run it. If that does not help, correct what nix complains about, or start the nix daemon."},
		"nothing can be built":      {"build*)", "echo 'error: broken' >&2; exit 1", "1", 2, false, "nix fails without this flake too: exit status 1. No input was blamed or committed; re-run it. If that does not help, correct what nix complains about, or start the nix daemon."},
		"the flake is to be blamed": {`"flake "*)`, "echo 'error: broken' >&2; exit 1", "0", 1, true, ""},
	} {
		r := newRig(t)
		t.Setenv("STUB_WORKS", "exit "+c.works)
		nix := filepath.Join(filepath.Dir(r.log), "nix")
		if err := os.WriteFile(nix, []byte(strings.Replace(slurp(nix), "\ncase \"$1 $2\" in\n\"flake update\")", "\ncase \"$1 $2\" in\n"+c.call+" "+c.says+" ;;\n\"flake update\")", 1)), 0o755); err != nil {
			t.Fatal(err)
		}
		if code, err := r.run(t, updateArgs{CI: true}); code != c.code || (err != nil) != c.fails || r.state(t) != "old old old" {
			t.Errorf("%s: code %d, err %v, lock %s", name, code, err, r.state(t))
		}
		if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, c.summary) || name == "nothing can be built" && !strings.Contains(got, "\nerror: broken\n") {
			t.Errorf("%s: summary:\n%s", name, got)
		}
	}
}

// The daemon restarts while an input is fetched, or while the flake is read because one
// cannot be. It is back a moment later.
func TestExecuteUpdate_WaitsForTheDaemon(t *testing.T) {
	const away = `[ -e "$STUB_LOG.away" ] || { touch "$STUB_LOG.away"; echo "error: cannot connect to socket at '/s': Connection refused" >&2; exit 1; }`
	for call, lock := range map[string]string{`"flake update")`: "new new new", `"flake metadata")`: "old new new"} {
		for wait, code := range map[time.Duration]int{0: 2, time.Second: 0} {
			r := newRig(t)
			if call == `"flake metadata")` {
				r.fetching(t, `case "$*" in *" a "*) echo "error: 404" >&2; exit 1 ;; esac`)
			}
			nix := filepath.Join(filepath.Dir(r.log), "nix")
			if err := os.WriteFile(nix, []byte(strings.Replace(slurp(nix), "\n"+call+"\n", "\n"+call+"\n"+away+"\n", 1)), 0o755); err != nil {
				t.Fatal(err)
			}
			want := lock
			if code == 2 {
				want = "old old old"
			}
			if got, err := r.run(t, updateArgs{Wait: wait}); got != code || err != nil || r.state(t) != want {
				t.Errorf("%s, --wait %v: code %d, err %v, lock %s", call, wait, got, err, r.state(t))
			}
		}
	}
}

// One input needs a package whose copy in the cache is damaged. The others do not.
func TestExecuteUpdate_ADamagedDownload(t *testing.T) {
	const reason = "| b | held | a download that nix needs to evaluate this flake is damaged or not complete - see the run log |"
	for once, c := range map[string]struct{ lock, says string }{"no": {"new old new", reason}, "": {"new new new", "| b | kept | new |"}} {
		r := newRig(t)
		t.Setenv("STUB_KILLED", "b")
		t.Setenv("STUB_KILLED_ONCE", once)
		t.Setenv("STUB_KILLED_SAYS", "error: some substitutes for the outputs of derivation '/nix/store/0000000000000000000000000000000k-k.drv' failed (usually happens due to networking issues)")
		if code, err := r.run(t, updateArgs{CI: true, Wait: time.Hour}); code != 0 || err != nil || r.state(t) != c.lock {
			t.Errorf("once %q: code %d, err %v, lock %s", once, code, err, r.state(t))
		}
		if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, c.says) {
			t.Errorf("once %q: summary:\n%s", once, got)
		}
	}
}

// fetching makes "nix flake update" do something else first.
func (r *updateRig) fetching(t *testing.T, script string) {
	t.Helper()
	nix := filepath.Join(filepath.Dir(r.log), "nix")
	if err := os.WriteFile(nix, []byte(strings.Replace(slurp(nix), "\"flake update\")\n", "\"flake update\")\n"+script+"\n", 1)), 0o755); err != nil {
		t.Fatal(err)
	}
}

// The current lock already needs such a build. That must not stop the others, whose
// new versions may do without it, nor hide behind a check that fails after it.
func TestExecuteUpdate_NoNamespacesForTheCurrentLock(t *testing.T) {
	t.Setenv("STUB_KILLED_ONCE", "no")
	t.Setenv("STUB_KILLED_SAYS", "error: this system does not support the kernel namespaces that are required for sandboxing")
	r := newRig(t)
	t.Setenv("STUB_KILLED", "current")
	r.fetching(t, `case "$*" in *" a "*) echo "error: 404" >&2; exit 1 ;; esac`)
	if code, err := r.run(t, updateArgs{CI: true}); code != 0 || err != nil || r.state(t) != "old new new" {
		t.Errorf("one input is gone: code %d, err %v, lock %s", code, err, r.state(t))
	}
	r = newRig(t)
	t.Setenv("STUB_KILLED", "")
	r.pol.Update.Checks = []policy.Check{{Name: "codegen", Run: "echo >killed.nix"}, {Name: "evaluate", Run: "false"}}
	if code, err := r.run(t, updateArgs{CI: true}); code != 2 || err != nil || r.state(t) != "old old old" {
		t.Errorf("a check adds the import: code %d, err %v, lock %s", code, err, r.state(t))
	}
	if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, "but is not allowed the namespaces it needs. No input was blamed or committed; re-running will not help, see the run log.") {
		t.Errorf("a check adds the import: summary:\n%s", got)
	}
}

// Nix runs out of memory while it fetches one input, which is not to blame. If
// nix breaks down instead, the new version of that input is.
func TestExecuteUpdate_AKilledFetchBlamesNoInput(t *testing.T) {
	for signal, c := range map[string]struct {
		code       int
		lock, says string
	}{
		"KILL": {2, "old old old", "nix was stopped while re-resolving a. No input was blamed or committed; re-run it. If that does not help, there may not be enough memory."},
		"ABRT": {0, "old old new", "| a | held | could not be fetched |"},
		"SEGV": {0, "old old new", "| a | held | could not be fetched |"},
	} {
		r := newRig(t, "b")
		r.fetching(t, `[ "$3 $4" != "a --log-format" ] || kill -`+signal+` $$`)
		if code, err := r.run(t, updateArgs{CI: true}); code != c.code || err != nil || r.state(t) != c.lock {
			t.Errorf("%s: code %d, err %v, lock %s", signal, code, err, r.state(t))
		}
		if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, c.says) {
			t.Errorf("%s: summary:\n%s", signal, got)
		}
	}
}

// The current lock imports from a package that needs too much memory, and one
// input is gone. The new versions of the others may do without that package.
func TestExecuteUpdate_AKilledBuildDoesNotStopTheOthers(t *testing.T) {
	r := newRig(t)
	t.Setenv("STUB_KILLED", "current")
	t.Setenv("STUB_KILLED_ONCE", "no")
	r.fetching(t, `case "$*" in *" a "*) echo "error: 404" >&2; exit 1 ;; esac`)
	if code, err := r.run(t, updateArgs{CI: true}); code != 0 || err != nil || r.state(t) != "old new new" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
}

// What the first check wrote needs a compile, and the second one fails as well.
// The compile is what a reader has to know about.
func TestExecuteUpdate_AFailedCheckAfterAViolation(t *testing.T) {
	r := newRig(t, "z")
	nix := filepath.Join(filepath.Dir(r.log), "nix")
	stub := strings.Replace(slurp(nix), `[ -n "$moved" ] || exit 0`, `[ ! -e packages.nix ] || moved=$(cat packages.nix); [ -n "$moved" ] || exit 0`, 1)
	if err := os.WriteFile(nix, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	const forB = `grep -q '"b-node".*new' flake.lock`
	r.pol.Update.Checks = []policy.Check{{Name: "one", Run: "! " + forB + " || echo z >packages.nix"}, {Name: "two", Run: "! " + forB}}
	if code, err := r.run(t, updateArgs{CI: true}); code != 0 || err != nil || r.state(t) != "new old new" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
	if got := slurp(filepath.Join(r.out, "commit-message.txt")); !strings.Contains(got, "held: b (unserved: pkg-z") {
		t.Errorf("commit message:\n%s", got)
	}
}

// The first check writes half of something, which cannot be judged. The second
// one completes it, but not for b. That holds b, and stops nothing.
func TestExecuteUpdate_AFailedCheckAfterAnOutage(t *testing.T) {
	r := newRig(t)
	r.pol.Update.Checks = []policy.Check{{Name: "one", Run: "echo >outage.nix"}, {Name: "two", Run: `rm outage.nix; ! grep -q '"b-node".*new' flake.lock`}}
	if code, err := r.run(t, updateArgs{CI: true}); code != 0 || err != nil || r.state(t) != "new old new" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
	if got := slurp(filepath.Join(r.out, "commit-message.txt")); !strings.Contains(got, "held: b (two failed)\n") {
		t.Errorf("commit message:\n%s", got)
	}
}

// Not a build this time, but nix itself, in any of its calls.
func TestExecuteUpdate_AKilledNixMayLackMemory(t *testing.T) {
	for _, call := range []string{"build*)", `"derivation show")`} {
		r := newRig(t)
		nix := filepath.Join(filepath.Dir(r.log), "nix")
		if err := os.WriteFile(nix, []byte(strings.Replace(slurp(nix), "\n"+call+"\n", "\n"+call+"\nkill -KILL $$\n", 1)), 0o755); err != nil {
			t.Fatal(err)
		}
		if code, err := r.run(t, updateArgs{CI: true}); code != 2 || err != nil || r.state(t) != "old old old" {
			t.Errorf("%s: code %d, err %v, lock %s", call, code, err, r.state(t))
		}
		if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, "nix was stopped (signal: killed). No input was blamed or committed; re-run it. If that does not help, there may not be enough memory.\n") {
			t.Errorf("%s: summary:\n%s", call, got)
		}
	}
}

// Killed with all of them, and then each on its own fails for its own reason.
func TestExecuteUpdate_SaysWhyNothingCanBeFetched(t *testing.T) {
	r := newRig(t)
	r.fetching(t, `case "$*" in *" a b "*) kill -KILL $$ ;; esac; echo "error: https://me:secret@h/x does not exist" >&2; exit 1`)
	if code, err := r.run(t, updateArgs{CI: true}); code != 2 || err != nil {
		t.Errorf("code %d, err %v", code, err)
	}
	if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, "no input could be fetched (exit status 1, error: https://me:xxxxx@h/x does not exist)") {
		t.Errorf("summary:\n%s", got)
	}
}

// The first check writes a file that nix cannot evaluate for lack of memory, and
// so the second one fails. That is no reason to blame a lock.
func TestExecuteUpdate_AFailedCheckAfterAKilledBuild(t *testing.T) {
	r := newRig(t)
	t.Setenv("STUB_KILLED_ONCE", "no")
	r.pol.Update.Checks = []policy.Check{{Name: "codegen", Run: "echo >killed.nix"}, {Name: "evaluate", Run: "false"}}
	if code, err := r.run(t, updateArgs{CI: true}); code != 2 || err != nil || r.state(t) != "old old old" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
	if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, "pkg-k-1.0.drv was killed, and nix needs it to evaluate. No input was blamed or committed; re-run it. If that does not help, there may not be enough memory.\n") {
		t.Errorf("summary:\n%s", got)
	}
}

// Nix builds what the flake imports from while it evaluates the batch, and is
// silent about it from then on.
func TestExecuteUpdate_RemembersWhatNixBuiltToEvaluate(t *testing.T) {
	for _, c := range []struct{ unserved, want string }{
		{"d", "old new new"},
		{"", "new new new"},
	} {
		r := newRig(t, c.unserved)
		t.Setenv("STUB_IMPORTS", "a")
		if code, err := r.run(t, updateArgs{CI: true}); code != 0 || err != nil {
			t.Fatalf("code %d, err %v", code, err)
		}
		if got := r.state(t); got != c.want {
			t.Errorf("unserved %q: lock = %s, want %s", c.unserved, got, c.want)
		}
		if got := slurp(filepath.Join(r.out, "commit-message.txt")); strings.Contains(got, "held: a (unserved: pkg-d") != (c.unserved == "d") {
			t.Errorf("unserved %q: commit message\n%s", c.unserved, got)
		}
		if asked := strings.Contains(slurp(r.log), "-vvv"); asked != (c.unserved == "d") {
			t.Errorf("unserved %q: evaluated a second time: %v", c.unserved, asked)
		}
	}
}

func TestExecuteUpdate_ChecksCanHold(t *testing.T) {
	r := newRig(t)
	r.pol.Update.Checks = append(r.pol.Update.Checks, policy.Check{
		Name: "lint", CIOnly: true, Run: `! grep -q '"c-node".*new' flake.lock`,
	})
	if code, err := r.run(t, updateArgs{CI: true}); code != 0 || err != nil {
		t.Fatalf("code %d, err %v", code, err)
	}
	if got := slurp(filepath.Join(r.out, "commit-message.txt")); r.state(t) != "new new old" || !strings.Contains(got, "held: c (lint failed)\n") {
		t.Errorf("lock = %s, message %q", r.state(t), got)
	}
	r = newRig(t)
	r.pol.Update.Checks = []policy.Check{{Name: "lint", CIOnly: true, Run: "false"}}
	if code, err := r.run(t, updateArgs{}); code != 0 || err != nil || r.state(t) != "new new new" {
		t.Errorf("a ciOnly check ran locally: code %d, err %v, lock %s", code, err, r.state(t))
	}
}

func TestExecuteUpdate_ExitTwoChangesNothing(t *testing.T) {
	for name, env := range map[string][2]string{
		"outage":     {"STUB_PLAN", "error: unable to download 'https://h/x': HTTP error 502"},
		"rate limit": {"STUB_UPDATE_SAYS", "warning: using cached version of github:x/y"},
	} {
		r := newRig(t)
		t.Setenv(env[0], env[1])
		code, err := r.run(t, updateArgs{CI: true})
		os.Unsetenv(env[0])
		if code != 2 || err != nil {
			t.Errorf("%s: code %d, err %v, want 2", name, code, err)
		}
		if r.state(t) != "old old old" || slurp(filepath.Join(r.repo, "flake.nix")) != "generated for old old old\n" {
			t.Errorf("%s: the repository changed", name)
		}
		if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.HasPrefix(got, "## flake-update: cannot judge\n") {
			t.Errorf("%s: summary %q", name, got)
		}
		if got := slurp(filepath.Join(r.out, "commit-message.txt")) + slurp(filepath.Join(r.out, "output")); got != "" {
			t.Errorf("%s: left something to commit: %q", name, got)
		}
	}
}

func TestExecuteUpdate_WaitsOutAnOutage(t *testing.T) {
	for wait, want := range map[time.Duration]int{0: 2, time.Second: 0} {
		r := newRig(t)
		t.Setenv("STUB_BLIP", filepath.Join(t.TempDir(), "over"))
		if code, err := r.run(t, updateArgs{Wait: wait}); code != want || err != nil {
			t.Errorf("wait %v: code %d, err %v, want %d", wait, code, err, want)
		}
	}
}

func TestExecuteUpdate_FailedBuildKeepsTheOldLock(t *testing.T) {
	r := newRig(t)
	t.Setenv("STUB_BUILD_RC", "1")
	if code, err := r.run(t, updateArgs{Build: true}); code != 1 || err == nil || r.state(t) != "old old old" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
	t.Setenv("STUB_BUILD_RC", "0")
	if code, err := r.run(t, updateArgs{Build: true}); code != 0 || err != nil || r.state(t) != "new new new" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
}

// b is refused. A check then makes nix lock b again, behind the gate's back.
func TestExecuteUpdate_ALockChangedByACheckIsJudgedAgain(t *testing.T) {
	r := newRig(t, "b")
	r.pol.Update.Checks = []policy.Check{{
		Name: "relocks", Run: `if grep -q '"c-node".*new' flake.lock; then sed -i '/"b-node"/s/"old"/"new"/' flake.lock; fi`,
	}}
	if code, err := r.run(t, updateArgs{CI: true}); code != 0 || err != nil {
		t.Fatalf("code %d, err %v", code, err)
	}
	if got := r.state(t); got != "new old old" {
		t.Errorf("lock = %s, want neither b nor c, which drags b in", got)
	}
}

func TestExecuteUpdate_ACheckMayFailOnceByAccident(t *testing.T) {
	r := newRig(t)
	flag := filepath.Join(t.TempDir(), "flag")
	r.pol.Update.Checks = []policy.Check{{Name: "flaky", Run: "[ -e '" + flag + "' ] || { touch '" + flag + "'; false; }"}}
	if code, err := r.run(t, updateArgs{}); code != 0 || err != nil || r.state(t) != "new new new" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
}

func TestExecuteUpdate_ACheckThatFailsOnTheCurrentLockToo(t *testing.T) {
	r := newRig(t)
	runs := filepath.Join(t.TempDir(), "runs")
	r.pol.Update.Checks = []policy.Check{{Name: "lint", Run: "echo >>'" + runs + "'; echo junk >flake.nix; false"}}
	if code, err := r.run(t, updateArgs{CI: true}); code != 0 || err != nil || r.state(t) != "old old old" {
		t.Fatalf("code %d, err %v, lock %s", code, err, r.state(t))
	}
	if got := slurp(filepath.Join(r.out, "flake-update-summary.md")); !strings.Contains(got, "The current lock fails the same check, so these holds may not be the inputs' fault: lint failed") {
		t.Errorf("summary:\n%s", got)
	}
	if n := strings.Count(slurp(runs), "\n"); n > 5 { // batch, a, b, c, current lock
		t.Errorf("the check ran %d times", n)
	}
	if got := slurp(filepath.Join(r.repo, "flake.nix")); got != "generated for old old old\n" {
		t.Errorf("flake.nix = %q", got)
	}
}

// Kept inputs do not mean a new lock: a tip can move back.
func TestExecuteUpdate_UnchangedLockIsNotAChange(t *testing.T) {
	r := newRig(t)
	r.pol.Update.Checks = []policy.Check{{Name: "moves back", Run: "git show HEAD:flake.lock >flake.lock"}}
	if code, err := r.run(t, updateArgs{CI: true}); code != 0 || err != nil {
		t.Fatalf("code %d, err %v", code, err)
	}
	if got := slurp(filepath.Join(r.out, "output")); got != "changed=false\nheld=0\n" {
		t.Errorf("GITHUB_OUTPUT = %q", got)
	}
}

func TestExecuteUpdate_BadOutputPathFailsBeforeTheWork(t *testing.T) {
	r := newRig(t)
	for name, spoil := range map[string]func(){
		"--out":         func() { r.out = filepath.Join(r.out, "missing") },
		"GITHUB_OUTPUT": func() { t.Setenv("GITHUB_OUTPUT", r.repo) }, // a directory
	} {
		good := r.out
		spoil()
		if code, err := r.run(t, updateArgs{CI: true}); code != 1 || err == nil || slurp(r.log) != "" {
			t.Errorf("%s: code %d, err %v, nix calls %q", name, code, err, slurp(r.log))
		}
		r.out = good
		t.Setenv("GITHUB_OUTPUT", "")
	}
}

// sh does not forward a kill, so stopping a check must reach its children.
func TestJudge_InterruptStopsTheWholeCheck(t *testing.T) {
	r := newRig(t)
	pidfile := filepath.Join(r.out, "pid")
	r.pol.Update.Checks = []policy.Check{{Name: "slow", Run: "sleep 60 & echo $! >'" + pidfile + "'; wait"}}
	pol, err := r.pol.Compile()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for strings.TrimSpace(slurp(pidfile)) == "" {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	if code, err := executeUpdate(ctx, updateArgs{Repo: r.repo}, pol); code != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("code %d, err %v", code, err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(slurp(pidfile)))
	for range 200 {
		if stat := slurp(fmt.Sprintf("/proc/%d/stat", pid)); stat == "" || strings.Contains(stat, ") Z ") {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Error("the check's child outlived the interrupt")
}

func TestExecuteUpdate_ChecksGetAnAbsoluteTMPDIR(t *testing.T) {
	r := newRig(t)
	t.Chdir(r.out)
	os.Mkdir("t", 0o755)
	t.Setenv("TMPDIR", "t")
	r.pol.Update.Checks = []policy.Check{{Name: "mktemp", Run: "mktemp"}}
	if code, err := r.run(t, updateArgs{}); code != 0 || err != nil || r.state(t) != "new new new" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
}

// The scratch copy only has tracked files; the baseline must not depend on it.
func TestExecuteUpdate_ReadsAnUntrackedBaseline(t *testing.T) {
	r := newRig(t, "b")
	if err := os.WriteFile(filepath.Join(r.repo, "flake-gate-baseline.txt"), []byte("pkg-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, err := r.run(t, updateArgs{}); code != 0 || err != nil || r.state(t) != "new new new" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
}

// The parent of a symlink is not the one in its path, where another flake is.
func TestExecuteUpdate_ReadsTheBaselineOfTheRightFlake(t *testing.T) {
	r := newRig(t, "b")
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(r.repo, "hosts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(r.repo, "hosts"), filepath.Join(other, "hosts")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "flake-gate-baseline.txt"), []byte("pkg-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol, err := r.pol.Compile()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(other, "hosts"))
	if code, err := executeUpdate(context.Background(), updateArgs{Repo: ".."}, pol); code != 0 || err != nil || r.state(t) != "new old new" {
		t.Errorf("code %d, err %v, lock %s, want b held", code, err, r.state(t))
	}
}

func TestExecuteUpdate_InASubdirectory(t *testing.T) {
	r := newRig(t, "b")
	sub := filepath.Join(r.repo, "hosts", "a")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.repo, "flake-gate-baseline.txt"), []byte("pkg-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pol, err := r.pol.Compile()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	if code, err := executeUpdate(context.Background(), updateArgs{Repo: "."}, pol); code != 0 || err != nil || r.state(t) != "new new new" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
	// Nix does not look above a repository, and this one is not ours to change.
	if err := os.WriteFile(filepath.Join(r.repo, "flake.lock"), []byte(stubLock), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", "../a").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if code, err := executeUpdate(context.Background(), updateArgs{Repo: "."}, pol); code != 1 || err == nil || !strings.Contains(err.Error(), "there is no flake.nix in .,") || r.state(t) != "old old old" {
		t.Errorf("in a repository of its own: code %d, err %v, lock %s", code, err, r.state(t))
	}
	if err := os.RemoveAll(filepath.Join(sub, ".git")); err != nil {
		t.Fatal(err)
	}
	rm := exec.Command("git", "rm", "-q", "--cached", "../../flake.lock")
	if out, err := rm.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := executeUpdate(context.Background(), updateArgs{Repo: "."}, pol); err == nil || !strings.HasSuffix(err.Error(), " run: cd ../.. && nix flake lock && git add flake.lock") {
		t.Errorf("err = %v", err)
	}
}

func TestExecuteUpdate_AStoppedBuildIsNoBrokenLock(t *testing.T) {
	r := newRig(t)
	nix := filepath.Join(filepath.Dir(r.log), "nix")
	if err := os.WriteFile(nix, []byte(strings.Replace(slurp(nix), `*--no-link*) exit`, `*--no-link*) kill -KILL $$; exit`, 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, err := r.run(t, updateArgs{Build: true}); code != 1 || err == nil || strings.Contains(err.Error(), "does not build") || r.state(t) != "old old old" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
}

func TestExecuteUpdate_AnInterruptedBuildIsNoBrokenLock(t *testing.T) {
	r := newRig(t)
	nix, ready := filepath.Join(filepath.Dir(r.log), "nix"), filepath.Join(r.out, "ready")
	stub := strings.Replace(slurp(nix), `*--no-link*) exit`, `*--no-link*) trap "touch '`+ready+`.asked'; exit 1" TERM; touch '`+ready+`'; for i in $(seq 5000); do sleep 0.01; done; exit`, 1)
	if err := os.WriteFile(nix, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	pol, err := r.pol.Compile()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for _, err := os.Stat(ready); err != nil; _, err = os.Stat(ready) {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	if code, err := executeUpdate(ctx, updateArgs{Repo: r.repo, Build: true}, pol); code != 1 || err != context.Canceled || r.state(t) != "old old old" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
	if _, err := os.Stat(ready + ".asked"); err != nil {
		t.Error("nix was killed, and leaves what it was building")
	}
}

func TestExecuteUpdate_NoTrackedLock(t *testing.T) {
	r := newRig(t)
	cmd := exec.Command("git", "rm", "-q", "--cached", "flake.lock")
	cmd.Dir = r.repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if code, err := r.run(t, updateArgs{}); code != 1 || err == nil || !strings.HasSuffix(err.Error(), " && nix flake lock && git add flake.lock") {
		t.Errorf("code %d, err %v", code, err)
	}
}

func TestExecuteUpdate_OnlyTheRequestedInputs(t *testing.T) {
	r := newRig(t)
	if code, err := r.run(t, updateArgs{Inputs: []string{"c", "nope", "same"}}); code != 0 || err != nil || r.state(t) != "old old new" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
	for _, bad := range [][]string{{"nope"}, {"--impure"}, {"a;b"}} {
		if code, err := r.run(t, updateArgs{Inputs: bad}); code != 1 || err == nil {
			t.Errorf("%v: code %d, err %v, want a refusal", bad, code, err)
		}
	}
}

// What nix makes of it is in tests/nix-versions.sh.
func TestExecuteUpdate_GitHubTokenIsOnlyBorrowedLocally(t *testing.T) {
	const own = "access-tokens = gitlab.example=mine"
	for ci, want := range map[bool]string{true: own, false: own + "\nextra-access-tokens = github.com=gh-token"} {
		r := newRig(t)
		t.Setenv("NIX_CONFIG", own)
		if _, err := r.run(t, updateArgs{CI: ci}); err != nil {
			t.Fatal(err)
		}
		if got := os.Getenv("NIX_CONFIG"); got != want {
			t.Errorf("ci=%v: NIX_CONFIG = %q, want %q", ci, got, want)
		}
	}
}

// A pre-commit hook runs with GIT_DIR set.
func TestExecuteUpdate_IgnoresAnInheritedGitDir(t *testing.T) {
	r := newRig(t)
	index := slurp(filepath.Join(r.repo, ".git", "index"))
	t.Setenv("GIT_DIR", filepath.Join(r.repo, ".git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(r.repo, ".git", "index"))
	if code, err := r.run(t, updateArgs{}); code != 0 || err != nil || r.state(t) != "new new new" {
		t.Errorf("code %d, err %v, lock %s", code, err, r.state(t))
	}
	if slurp(filepath.Join(r.repo, ".git", "index")) != index {
		t.Error("the real index was written to")
	}
}

func TestParseUpdateArgs(t *testing.T) {
	t.Setenv("RUNNER_TEMP", "")
	if _, err := parseUpdateArgs([]string{"--ci"}, os.Stderr); err == nil {
		t.Error("--ci without anywhere to write must fail before doing any work")
	}
	t.Setenv("RUNNER_TEMP", "/rt")
	a, err := parseUpdateArgs([]string{"--ci", "--build", "--repo", "/r", "a", "b"}, os.Stderr)
	if err != nil || !a.CI || !a.Build || a.Repo != "/r" || a.Out != "/rt" || strings.Join(a.Inputs, ",") != "a,b" {
		t.Errorf("%+v, %v", a, err)
	}
	for want, args := range map[time.Duration][]string{
		15 * time.Minute: {"--ci"}, 0: {}, time.Minute: {"--ci", "--wait", "1m"},
	} {
		if a, err := parseUpdateArgs(args, os.Stderr); err != nil || a.Wait != want {
			t.Errorf("%v: Wait = %v (%v), want %v", args, a.Wait, err, want)
		}
	}
	if a, _ := parseUpdateArgs([]string{"--ci", "--wait", "0"}, os.Stderr); a.Wait != 0 {
		t.Errorf("--wait 0 must switch waiting off, got %v", a.Wait)
	}
}

func TestExecuteUpdate_Submodules(t *testing.T) {
	r := newRig(t)
	mod := t.TempDir()
	setup := exec.Command("sh", "-euc", `
		git() { command git -c user.name=t -c user.email=t@t -c protocol.file.allow=always "$@"; }
		cd "$0"; git init -q; echo m >m; git add .; git commit -qm1
		cd "$1"; git submodule --quiet add "$0" mod; git submodule --quiet add "$0" absent; git commit -qm mod
		git submodule --quiet deinit -f absent`, mod, r.repo)
	if out, err := setup.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	r.pol.Toplevel = ".?submodules=1#x"
	r.pol.Update.Checks = append(r.pol.Update.Checks, policy.Check{Name: "reads it", Run: "test -e mod/m"})

	stdout := os.Stdout
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = pw
	code, err := r.run(t, updateArgs{Inputs: []string{"a"}})
	os.Stdout = stdout
	pw.Close()
	said, _ := io.ReadAll(pr)
	if code != 0 || err != nil || r.state(t) != "new old old" {
		t.Fatalf("code %d, err %v, lock %s", code, err, r.state(t))
	}
	if !strings.Contains(string(said), "not checked out: the submodule absent\n") {
		t.Errorf("said:\n%s", said)
	}
	if log := slurp(r.log); !strings.Contains(log, "|flake update a --flake .?submodules=1 --log-format raw\n") || !strings.Contains(log, "|flake metadata .?submodules=1 ") {
		t.Errorf("nix calls:\n%s", log)
	}

	// Nix needs the absent one: no input is to blame, so none is tried.
	t.Setenv("STUB_METADATA_RC", "1")
	if code, err := r.run(t, updateArgs{Inputs: []string{"b"}}); code != 1 || err == nil || !strings.Contains(err.Error(), "(absent) - run: cd "+r.repo+" && git submodule update --init --recursive") {
		t.Errorf("code %d, err %v", code, err)
	}
	if strings.Contains(slurp(r.log), "|flake update b") {
		t.Error("went on without the submodule")
	}
	t.Setenv("STUB_METADATA_RC", "0")
	t.Setenv("STUB_METADATA_KILLED", "1")
	if _, err := r.run(t, updateArgs{Inputs: []string{"b"}}); err == nil || strings.Contains(err.Error(), "not checked out") {
		t.Errorf("err = %v, though nix was killed", err)
	}
	t.Setenv("STUB_METADATA_KILLED", "")

	r.pol.Update.Checks = []policy.Check{{Name: "writes it", Run: "echo x >mod/m"}}
	if _, err := r.run(t, updateArgs{Inputs: []string{"b"}}); err == nil || !strings.Contains(err.Error(), "changed the submodule mod") {
		t.Errorf("err = %v", err)
	}
	if got := slurp(filepath.Join(r.repo, "mod", "m")); got != "m\n" || r.state(t) != "new old old" {
		t.Errorf("mod/m = %q, lock %s: something was written", got, r.state(t))
	}
}

// Any other reference would make nix read, and even lock, the real
// repository from inside the copy.
func TestExecuteUpdate_RefusesAToplevelThatIsNotTheCopy(t *testing.T) {
	for toplevel, ok := range map[string]bool{
		".#x": true, "#x": true, "./#x": true, ".?submodules=1#x": true, "git+file:.?submodules=1#x": true, "path:.#x": true,
		"/etc/nixos#x": false, "git+file:///etc/nixos?submodules=1#x": false, "path:/etc/nixos#x": false, "github:me/flake#x": false,
		"nixpkgs#x": false, "..#x": false, "hosts/..#x": false, "/#x": false, "git+file:#x": false, "path:#x": false, "path:?submodules=1#x": false, ".//.#x": true, "./hosts#x": false, ".?dir=hosts#x": false, ".?ref=main#x": false, ".?submodules=1&rev=abc#x": false,
	} {
		if got := isHere(toplevel); got != ok {
			t.Errorf("isHere(%q) = %v", toplevel, got)
		}
	}
	r := newRig(t)
	r.pol.Toplevel = "git+file://" + r.repo + "?submodules=1#x"
	if code, err := r.run(t, updateArgs{}); code != 1 || err == nil || !strings.Contains(err.Error(), ".?submodules=1#attribute") {
		t.Errorf("code %d, err %v", code, err)
	}
	if calls := slurp(r.log); calls != "" || r.state(t) != "old old old" {
		t.Errorf("lock %s, nix was called:\n%s", r.state(t), calls)
	}
}

// A check can regenerate more than flake.lock. All of it is written back, so
// all of it has to be judged.
func TestExecuteUpdate_JudgesWhatAChecksWrote(t *testing.T) {
	r := newRig(t, "z")
	// The plan follows a file the check writes.
	nix := filepath.Join(filepath.Dir(r.log), "nix")
	stub := strings.Replace(slurp(nix), `[ -n "$moved" ] || exit 0`, `[ ! -e packages.nix ] || moved=$(cat packages.nix); [ -n "$moved" ] || exit 0`, 1)
	if err := os.WriteFile(nix, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	r.pol.Update.Checks = []policy.Check{{Name: "codegen", Run: `grep -q '"b-node".*new' flake.lock && echo z >packages.nix || :`}}
	if code, err := r.run(t, updateArgs{}); code != 0 || err != nil {
		t.Fatalf("code %d, err %v", code, err)
	}
	if got := r.state(t); got != "new old new" {
		t.Errorf("lock = %s, want b held: what it makes the check write needs a compile", got)
	}
	if _, err := os.Stat(filepath.Join(r.repo, "packages.nix")); err == nil {
		t.Error("packages.nix was written although it was never accepted")
	}
}

// Nix goes on with an old copy and exits 0 when it cannot reach an input.
func TestBump_WhatNixSaysDecides(t *testing.T) {
	r := newRig(t)
	pol, err := r.pol.Compile()
	if err != nil {
		t.Fatal(err)
	}
	c := &candidate{Scratch: &workspace.Scratch{Dir: r.repo}, pol: pol}
	for says, want := range map[string]string{
		"updated": "",
		"warning: error: unable to download 'https://api.github.com/repos/a/b/commits/HEAD': HTTP error 403\n\n response body:\n\n {\"message\":\"API rate limit exceeded for 1.2.3.4\"}; using cached version": "limited",
		"error: unable to download 'https://api.github.com/x': HTTP error 403\n\n response body:\n\n You have exceeded a secondary rate limit.":                                                                 "limited",
		"warning: error: unable to download 'https://api.github.com/x': HTTP error 403\n\n response body:\n\n Resource protected by organization SAML enforcement; using cached version":                        "old copy",
		"error: unable to download 'https://api.github.com/x': HTTP error 429":                                                                                                                                  "limited",
		"API rate limit exceeded for 1.2.3.4": "limited",
		"warning: error: unable to download 'https://example.org/x.tar.gz': HTTP error 404; using cached version":        "old copy",
		"warning: could not update local clone of Git repository 'https://h/x'; continuing with the most recent version": "old copy",
	} {
		t.Setenv("STUB_UPDATE_SAYS", says)
		err := c.Bump(context.Background(), []string{"a"})
		got := ""
		if errors.Is(err, update.ErrRateLimited) {
			got = "limited"
		} else if err != nil {
			got = "old copy"
		}
		if got != want {
			t.Errorf("%s: %v, want %q", says, err, want)
		}
	}
}

// The second check evaluates what the first one wrote, and so builds what that
// imports before the lock is looked at again.
func TestExecuteUpdate_JudgesBeforeTheNextCheckBuilds(t *testing.T) {
	r := newRig(t, "d")
	r.pol.Update.Checks = []policy.Check{
		{Name: "codegen", Run: `if grep -q '"b-node".*new' flake.lock; then echo >imports.nix; else rm -f imports.nix; fi`},
		{Name: "evaluate", Run: `nix build .#x --dry-run`},
	}
	if code, err := r.run(t, updateArgs{}); code != 0 || err != nil {
		t.Fatalf("code %d, err %v", code, err)
	}
	if got := r.state(t); got != "new old new" {
		t.Errorf("lock = %s, want b held: no cache has what the generated file imports", got)
	}
}

// Generated in two steps, it only has to pass in the end.
func TestExecuteUpdate_ALaterCheckMayCompleteTheFirst(t *testing.T) {
	r := newRig(t, "z")
	nix := filepath.Join(filepath.Dir(r.log), "nix")
	stub := strings.Replace(slurp(nix), `[ -n "$moved" ] || exit 0`, `[ ! -e packages.nix ] || moved=$(cat packages.nix); [ -n "$moved" ] || exit 0`, 1)
	if err := os.WriteFile(nix, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	// The second one may also fail once by accident.
	for _, two := range []string{"echo a >packages.nix", "[ -e '" + r.out + "/failed' ] || { touch '" + r.out + "/failed'; exit 1; }; echo a >packages.nix"} {
		r.pol.Update.Checks = []policy.Check{{Name: "one", Run: "echo z >packages.nix"}, {Name: "two", Run: two}}
		if err := os.WriteFile(filepath.Join(r.repo, "flake.lock"), []byte(stubLock), 0o644); err != nil {
			t.Fatal(err)
		}
		if code, err := r.run(t, updateArgs{}); code != 0 || err != nil {
			t.Fatalf("code %d, err %v", code, err)
		}
		if got := r.state(t); got != "new new new" {
			t.Errorf("%s: lock = %s, want everything kept", two, got)
		}
	}
}
