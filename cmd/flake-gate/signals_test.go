package main

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/phycoforce/flake-gate/internal/cachetest"
)

// program is flake-gate as a process of its own, with a stub nix and its own
// directory for temporary files.
type program struct {
	*exec.Cmd
	dir, tmp    string
	said, wrote bytes.Buffer // stderr and stdout
}

func newProgram(t *testing.T, nix, policy string, args ...string) *program {
	t.Helper()
	p := &program{dir: t.TempDir(), tmp: t.TempDir()}
	syscall.ForkLock.RLock() // a process that a parallel test starts now would keep nix open: text file busy
	defer syscall.ForkLock.RUnlock()
	for name, data := range map[string]string{"nix": "#!/bin/sh\n" + works + nix, "policy.json": policy, "flake.nix": ""} {
		if err := os.WriteFile(filepath.Join(p.dir, name), []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p.Cmd = exec.Command(os.Args[0], append(args, "--policy", "policy.json")...)
	p.Dir, p.Stderr, p.Stdout = p.dir, &p.said, &p.wrote
	p.Env = append(os.Environ(), asProgram+"=1", "TMPDIR="+p.tmp, "HERE="+p.dir, "CI=", "GORACE=atexit_sleep_ms=0", "PATH="+p.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Whoever runs the tests may ignore some of these, and a child inherits that.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	t.Cleanup(func() {
		signal.Stop(caught)
		if p.Process != nil {
			_ = syscall.Kill(-p.Process.Pid, syscall.SIGKILL) // after a failure
		}
	})
	return p
}

// leftovers lists what is still in the directory for temporary files.
func (p *program) leftovers(t *testing.T) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(p.tmp, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return left
}

func waitFor(t *testing.T, file string) {
	t.Helper()
	for range 12_000 {
		if _, err := os.Stat(file); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s never appeared", file)
}

func TestCheck_StoppedLeavesNothingAndNoVerdict(t *testing.T) {
	// Like the real one: the store is read-only, Ctrl-C reaches nix as well, and it
	// deletes what it was building if it is asked to stop.
	const nix = `
case $1 in build) ;; *) exit 1 ;; esac
while [ "$1" != --store ]; do shift; done
mkdir -p "$2/nix/store/x" && echo x >"$2/nix/store/x/f" && chmod -R a-w "$2/nix/store"
building=$(mktemp -d)
trap 'rm -r "$building"; echo "error: interrupted by the user" >&2; exit 1' INT TERM HUP
touch "$HERE/ready"
for i in $(seq 6000); do sleep 0.01; done
`
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		for _, group := range []bool{false, true} {
			p := newProgram(t, nix, `{"toplevel": ".#x"}`, "check", "--cold", "--wait", "1h", "--json", "result.json")
			if err := p.Start(); err != nil {
				t.Fatal(err)
			}
			waitFor(t, filepath.Join(p.dir, "ready"))
			pid := p.Process.Pid
			if group {
				pid = -pid
			}
			if err := syscall.Kill(pid, sig); err != nil {
				t.Fatal(err)
			}
			p.Wait()
			if status := p.ProcessState.Sys().(syscall.WaitStatus); !status.Signaled() || status.Signal() != sig {
				t.Errorf("%v, group %v: ended with %v, want the signal", sig, group, p.ProcessState)
			}
			if left := p.leftovers(t); len(left) > 0 {
				t.Errorf("%v, group %v: left %v", sig, group, left)
			}
			if p.wrote.Len() > 0 || slurp(filepath.Join(p.dir, "result.json")) != "" || p.said.String() != "flake-gate: interrupted, cleaning up\n" {
				t.Errorf("%v, group %v: said\n%s%s%s", sig, group, &p.said, &p.wrote, slurp(filepath.Join(p.dir, "result.json")))
			}
		}
	}
}

// Something else stops nix, for example a machine that runs out of memory.
func TestCheck_AStoppedNixIsNoBrokenFlake(t *testing.T) {
	for nix, want := range map[string]struct {
		code int
		says string
	}{
		`echo "error: interrupted by the user" >&2; exit 1`:                                          {2, "nix was stopped\n"},
		`echo "error: download of 'http://h/x.narinfo' was interrupted" >&2; exit 1`:                 {2, "nix was stopped\n"},
		`printf "error:\n   ... while calling x\n\n   error: interrupted by the user\n" >&2; exit 1`: {2, "nix was stopped\n"},
		`kill -KILL $$`: {2, "nix was stopped (signal: killed)\n"},
		`echo "error: the module was interrupted" >&2; exit 1`:                                                {1, "evaluation failed"},
		`printf "error: Cannot build x\n  Last log lines:\n  > error: interrupted by the user\n" >&2; exit 1`: {1, "evaluation failed"},
		`printf "trace: error: interrupted by the user\nerror: broken\n" >&2; exit 1`:                         {1, "evaluation failed"},
		`printf "error: interrupted by the user\nerror: broken\n" >&2; exit 1`:                                {1, "evaluation failed"},
		`printf "\rshutting down\033[Kerror: interrupted by the user\n" >&2; exit 1`:                          {2, "nix was stopped\n"},
	} {
		t.Run("", func(t *testing.T) { // each takes a second
			t.Parallel()
			p := newProgram(t, nix, `{"toplevel": ".#x"}`, "check")
			p.Run()
			if p.ProcessState.ExitCode() != want.code || !strings.Contains(p.said.String(), want.says) {
				t.Errorf("%s: ended with %v, said\n%s", nix, p.ProcessState, &p.said)
			}
		})
	}
}

// Nix does not say which caches and keys it goes by. Without that, a signature
// it does not trust would go unnoticed.
func TestCheck_WithoutTheConfigOfNixThereIsNoVerdict(t *testing.T) {
	for how, says := range map[string]string{
		"kill -KILL $$":                    "nix was stopped (signal: killed)\n   nothing was judged; re-run it. If that does not help, there may not be enough memory.\n",
		"echo 'error: broken' >&2; exit 1": "exit status 1, broken\n   nothing was judged; correct what nix complains about, in a nix.conf or in $NIX_CONFIG. To see the line: nix config show\n",
		"echo 'error: Resource temporarily unavailable' >&2; exit 1": "exit status 1, Resource temporarily unavailable\n   nothing was judged; re-run it. If that does not help, there may be too many processes, or not enough memory.\n",
		"echo '{}'; exit": "its answer is not in a known form\n   nothing was judged; this gate cannot read this nix's output - update flake-gate, or run it with an older nix.\n",
	} {
		for _, args := range [][]string{{"check", "--json", "r"}, {"check", "--json", "r", "--write-baseline"}, {"check", "--json", "r", "--cold"}} {
			t.Run("", func(t *testing.T) {
				t.Parallel()
				p := newProgram(t, `[ "$1 $2 $3" != "config show --json" ] || { `+how+`; }`+planOne, missing(t, ""), args...)
				p.Env = append(p.Env, "CI=1") // where the gate goes by the policy alone in other respects
				p.Run()
				if p.ProcessState.ExitCode() != 2 || !strings.Contains(p.said.String(), "?? flake-gate: cannot tell which caches nix uses: "+says) || slurp(filepath.Join(p.dir, "flake-gate-baseline.txt")) != "" {
					t.Errorf("%s, %v: ended with %v, said\n%s", how, args, p.ProcessState, &p.said)
				}
				if permanent := strings.Contains(slurp(filepath.Join(p.dir, "r")), `"permanent": true`); permanent == strings.Contains(says, "re-run it") {
					t.Errorf("%s, %v: permanent: %v", how, args, permanent)
				}
			})
		}
	}
}

// The flake is not to blame if nix cannot build anything else either.
func TestCheck_NixDoesNotWork(t *testing.T) {
	for works, want := range map[string]struct {
		code int
		says string
	}{
		"0": {1, "!! flake-gate: evaluation failed (see above).\n"},
		"1": {2, "error: no\n?? flake-gate: nix fails without this flake too: exit status 1\n   nothing was judged; re-run it. If that does not help, correct what nix complains about, or start the nix daemon.\n"},
	} {
		for _, cold := range []string{"--cold", "--cold=false"} {
			p := newProgram(t, `case $1 in build) echo "error: no" >&2; exit 1 ;; esac`, `{"toplevel": ".#x"}`, "check", cold, "--json", "r")
			p.Env = append(p.Env, "STUB_WORKS=exit "+works)
			p.Run()
			if evaluated := strings.Contains(slurp(filepath.Join(p.dir, "r")), `"eval": null`); p.ProcessState.ExitCode() != want.code || !strings.Contains(p.said.String(), want.says) || evaluated != (want.code == 2) {
				t.Errorf("another build exits %s, %s: ended with %v, said\n%s", works, cold, p.ProcessState, &p.said)
			}
		}
	}
}

// What nix said is printed, but nothing that may be secret.
func TestCheck_NixDoesNotWork_KeepsSecrets(t *testing.T) {
	p := newProgram(t, `echo "error: syntax error in configuration line 'access-tokens x=secret' in 'f'" >&2; exit 1`, `{"toplevel": ".#x"}`, "check", "--json", "r")
	p.Env = append(p.Env, "STUB_WORKS=echo \"error: illegal configuration line 'secret' in 'f'\" >&2; exit 1")
	p.Run()
	if said := p.said.String() + slurp(filepath.Join(p.dir, "r")); p.ProcessState.ExitCode() != 2 || strings.Contains(said, "secret") || !strings.HasPrefix(said, "error: syntax error in configuration line '...' in 'f'\n") {
		t.Errorf("ended with %v, said\n%s", p.ProcessState, said)
	}
}

// Ctrl-C while nix is asked for something else is no broken nix.
func TestCheck_StoppedWhileNixIsTried(t *testing.T) {
	p := newProgram(t, `case $1 in build) echo "error: no" >&2; exit 1 ;; esac`, `{"toplevel": ".#x"}`, "check", "--cold")
	p.Env = append(p.Env, `STUB_WORKS=touch "$HERE/ready"; exec sleep 50`)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, filepath.Join(p.dir, "ready"))
	p.Process.Signal(syscall.SIGINT)
	p.Wait()
	if p.said.String() != "flake-gate: interrupted, cleaning up\n" || len(p.leftovers(t)) > 0 {
		t.Errorf("ended with %v, left %v, said\n%s", p.ProcessState, p.leftovers(t), &p.said)
	}
}

// Nix takes no store below a symlink, and looks for a relative one in the repository.
func TestCheck_ResolvesTMPDIR(t *testing.T) {
	const nix = `case $1 in build) echo "$TMPDIR" >"$HERE/tmp"; while [ "$1" != --store ]; do shift; done; echo "$2" >"$HERE/store" ;; esac`
	p := newProgram(t, nix+planOne, `{"toplevel": ".#x"}`)
	real, err := filepath.EvalSymlinks(p.tmp)
	if err != nil {
		t.Fatal(err)
	}
	if p.dir, err = filepath.EvalSymlinks(p.dir); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Mkdir(filepath.Join(p.dir, "repo"), 0o755), os.Symlink(p.tmp, filepath.Join(p.dir, "link")), os.Mkdir(filepath.Join(p.tmp, "below"), 0o755)); err != nil {
		t.Fatal(err)
	}
	for tmp, want := range map[string]string{p.dir + "/link": real, "link": real, "link/below": real + "/below", "link/below/..": real, p.dir + "/link/below/../": real} {
		sees := tmp // a check may need the short name
		if !filepath.IsAbs(tmp) {
			sees = p.dir + "/" + tmp
		}
		if strings.Contains(tmp, "..") { // which git and nix understand in different ways
			sees = real
		}
		run := exec.Command(p.Path, "check", "--cold", "--repo", "repo", "--policy", "policy.json")
		run.Dir, run.Env = p.dir, append(slices.Clone(p.Env), "TMPDIR="+tmp)
		out, _ := run.CombinedOutput()
		if store := slurp(filepath.Join(p.dir, "store")); !strings.HasPrefix(store, want+"/flake-gate.") || slurp(filepath.Join(p.dir, "tmp")) != sees+"\n" {
			t.Errorf("%s: the store is %q, TMPDIR %q, and it said\n%s", tmp, store, slurp(filepath.Join(p.dir, "tmp")), out)
		}
		if left := p.leftovers(t); len(left) != 1 {
			t.Errorf("%s: left %v", tmp, left)
		}
	}
}

// Below a directory with a "?", nix would use a store next to it, which nobody deletes.
// The next check would find there what this one built.
func TestCheck_NoPlaceForTheStore(t *testing.T) {
	odd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	odd += "/a?b"
	if err := os.Mkdir(odd, 0o755); err != nil {
		t.Fatal(err)
	}
	for tmp, why := range map[string]string{
		"/gone": "lstat /gone: no such file or directory",
		odd:     "nix takes the ? in " + odd + " for the start of options",
	} {
		p := newProgram(t, planOne, `{"toplevel": ".#x"}`, "check", "--cold", "--json", "r")
		p.Env = append(p.Env, "TMPDIR="+tmp)
		if p.Run(); p.ProcessState.ExitCode() != 2 || !strings.Contains(slurp(filepath.Join(p.dir, "r")), `"permanent": true`) || p.said.String() != "?? flake-gate: there is no place for the throwaway store of --cold: "+why+"\n   nothing was judged; set TMPDIR to another directory, which you can write to.\n" {
			t.Errorf("%s: ended with %v, said\n%s", tmp, p.ProcessState, &p.said)
		}
	}
}

// A flake's own symlinks are in the store, and may lead to a key.
func TestCleanupCold_StaysInItsDirectory(t *testing.T) {
	outside, workdir := filepath.Join(t.TempDir(), "key"), filepath.Join(t.TempDir(), "w")
	if err := errors.Join(os.WriteFile(outside, nil, 0o400), os.MkdirAll(workdir+"/s", 0o755), os.Symlink(outside, workdir+"/s/link"), os.WriteFile(workdir+"/s/f", nil, 0o400), os.Chmod(workdir+"/s", 0o555)); err != nil {
		t.Fatal(err)
	}
	cleanupCold(workdir)
	if info, err := os.Stat(outside); err != nil || info.Mode() != 0o400 {
		t.Errorf("the file outside: %v, %v", info.Mode(), err)
	}
	if _, err := os.Lstat(workdir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("left its own directory: %v", err)
	}
}

// As root, nix does not build below a directory that others can write to.
func TestColdDir_AsRoot(t *testing.T) {
	defer func(uid int, dirs []string) { euid, rootOnly = uid, dirs }(euid, rootOnly)
	own, tmp, full := t.TempDir(), t.TempDir(), "/proc" // where nobody can create one
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(own, link); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		uid    int
		dirs   []string
		tmpdir string
		want   string
	}{
		"root":                         {0, []string{"/gone", full, link}, "", own},
		"root who chose a directory":   {0, []string{own}, tmp, tmp},
		"a symlink":                    {1000, nil, link, own},
		"root without a better one":    {0, []string{"/gone"}, "", os.TempDir()},
		"anybody else, with no TMPDIR": {1000, []string{own}, "", os.TempDir()},
	} {
		euid, rootOnly = c.uid, c.dirs
		want := c.want
		if c.want != own && c.want != tmp {
			want = "/tmp"
		}
		t.Setenv("TMPDIR", c.tmpdir)
		dir, err := coldDir()
		if err != nil {
			t.Fatal(err)
		}
		os.Remove(dir)
		if want, _ = filepath.EvalSymlinks(want); filepath.Dir(dir) != want {
			t.Errorf("%s: got %s, want it in %s", name, dir, want)
		}
	}
}

// Nobody reads, but the pipe is open: what it writes would block it for ever.
func TestCheck_GivesUpWhenItCannotCleanUp(t *testing.T) {
	p := newProgram(t, `touch "$HERE/ready"; head -c 200000 /dev/zero | tr "\0" x >&2; exit 1`, `{"toplevel": ".#x"}`, "check")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	p.Stderr = w
	p.Env = append(p.Env, "FLAKE_GATE_TEST_GIVE_UP=10ms")
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(r, make([]byte, 1)); err != nil { // it has begun to write
		t.Fatal(err)
	}
	p.Process.Signal(syscall.SIGTERM)
	p.Wait()
	if status := p.ProcessState.Sys().(syscall.WaitStatus); !status.Signaled() {
		t.Errorf("ended with %v", p.ProcessState)
	}
}

const planOne = saysConfig + `
case $1 in
build) printf 'this derivation will be built:\n  /nix/store/00000000000000000000000000000000-some-pkg-1.0.drv\n' >&2 ;;
derivation) echo '{"version":4,"derivations":{"00000000000000000000000000000000-some-pkg-1.0.drv":{"system":"x86_64-linux","outputs":{"out":{"path":"00000000000000000000000000000000-some-pkg-1.0"}}}}}' ;;
*) exit 1 ;;
esac
`

// silentCache takes questions about packages and never answers them.
func silentCache(t *testing.T) (url string, asked chan struct{}) {
	t.Helper()
	asked, done := make(chan struct{}, 100), make(chan struct{})
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".narinfo") {
			asked <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-done:
			}
			return
		}
		cachetest.Answer(w, r, cachetest.Nothing)
	}))
	t.Cleanup(cache.Close)
	t.Cleanup(func() { close(done) })
	return cache.URL, asked
}

// A probe that was cut off has found nothing, which is not a package that no
// cache has.
func TestCheck_StoppedWritesNoBaseline(t *testing.T) {
	url, asked := silentCache(t)
	p := newProgram(t, planOne, `{"toplevel": ".#x", "substituters": ["`+url+`"], "hydra": {"maxLookups": 0}}`, "check", "--write-baseline")
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-asked:
	case <-time.After(time.Minute):
		t.Error("the cache was never asked")
	}
	p.Process.Signal(syscall.SIGTERM)
	p.Wait()
	if got := slurp(filepath.Join(p.dir, "flake-gate-baseline.txt")); got != "" || p.said.String() != "flake-gate: interrupted, cleaning up\n" {
		t.Errorf("wrote %q, said\n%s", got, &p.said)
	}
}

// brokenPipe is a pipe nobody reads.
func brokenPipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	t.Cleanup(func() { w.Close() })
	return w
}

func TestCheck_AReaderThatLeavesDoesNotChangeTheVerdict(t *testing.T) {
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cachetest.Answer(w, r, cachetest.Nothing) }))
	defer cache.Close()
	p := newProgram(t, planOne, `{"toplevel": ".#x", "substituters": ["`+cache.URL+`"], "hydra": {"maxLookups": 0}}`, "check", "--cold", "--json", "result.json")
	p.Stdout, p.Stderr = brokenPipe(t), brokenPipe(t)
	p.Run()
	if got := p.ProcessState.ExitCode(); got != 1 || !strings.Contains(slurp(filepath.Join(p.dir, "result.json")), `"exitCode": 1`) {
		t.Errorf("ended with %v and %q, want 1", p.ProcessState, slurp(filepath.Join(p.dir, "result.json")))
	}
	if left := p.leftovers(t); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// There is no verdict yet when the message about Hydra finds nobody.
func TestCheck_StopsWhenNobodyReads(t *testing.T) {
	url, _ := silentCache(t)
	p := newProgram(t, planOne, `{"toplevel": ".#x", "substituters": ["`+url+`"], "hydra": {"url": "http://127.0.0.1:1"}}`, "check", "--write-baseline", "--json", "result.json")
	p.Stderr = brokenPipe(t)
	p.Run()
	if p.ProcessState.ExitCode() != 141 || slurp(filepath.Join(p.dir, "flake-gate-baseline.txt"))+slurp(filepath.Join(p.dir, "result.json")) != "" {
		t.Errorf("ended with %v, want 141 and nothing written", p.ProcessState)
	}
}

// Saying that it stops must not keep it from stopping.
func TestCheck_StopsAlthoughThePipeIsFull(t *testing.T) {
	p := newProgram(t, `touch "$HERE/ready"; exec sleep 50`, `{"toplevel": ".#x"}`, "check")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	fd := int(w.Fd())
	syscall.SetNonblock(fd, true)
	for err = nil; err == nil; _, err = syscall.Write(fd, make([]byte, 1)) {
	}
	syscall.SetNonblock(fd, false)
	p.Stderr = w
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, filepath.Join(p.dir, "ready"))
	p.Process.Signal(syscall.SIGTERM)
	p.Wait()
	if status := p.ProcessState.Sys().(syscall.WaitStatus); !status.Signaled() {
		t.Errorf("ended with %v", p.ProcessState)
	}
}

// nohup, and what a script runs in the background.
func TestCheck_GoesOnWhenTheSignalIsIgnored(t *testing.T) {
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cachetest.Answer(w, r, cachetest.Nothing) }))
	defer cache.Close()
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGHUP} {
		p := newProgram(t, `[ "$1" != build ] || { touch "$HERE/ready"; until [ -e "$HERE/go" ]; do sleep 0.01; done; }`+planOne,
			`{"toplevel": ".#x", "substituters": ["`+cache.URL+`"], "hydra": {"maxLookups": 0}}`, "check")
		p.Args = append([]string{"sh", "-c", `trap "" INT HUP; exec "$0" "$@"`}, p.Args...)
		p.Path = "/bin/sh"
		if err := p.Start(); err != nil {
			t.Fatal(err)
		}
		waitFor(t, filepath.Join(p.dir, "ready"))
		p.Process.Signal(sig)
		if err := os.WriteFile(filepath.Join(p.dir, "go"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if p.Wait(); p.ProcessState.ExitCode() != 1 {
			t.Errorf("%v: ended with %v, want the verdict:\n%s", sig, p.ProcessState, &p.said)
		}
	}
}

func TestUpdate_StopsWhenNobodyReads(t *testing.T) {
	r := newRig(t)
	p := newProgram(t, `case "$1 $2" in "build "*) exec sleep 50 ;; esac; exec "$STUB" "$@"`, `{"toplevel": ".#x"}`, "update", "--repo", r.repo)
	p.Env = append(p.Env, "STUB="+filepath.Join(filepath.Dir(r.log), "nix"))
	p.Stdout = brokenPipe(t)
	p.Run()
	if p.ProcessState.ExitCode() != 141 || r.state(t) != "old old old" {
		t.Errorf("ended with %v, lock %s, said\n%s", p.ProcessState, r.state(t), &p.said)
	}
	if left := p.leftovers(t); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// A script must not go on with its next command, as after an exit code.
func TestUpdate_EndsWithTheSignal(t *testing.T) {
	r := newRig(t)
	p := newProgram(t, `case "$1 $2" in "build "*) touch "$HERE/ready"; exec sleep 50 ;; esac; exec "$STUB" "$@"`, `{"toplevel": ".#x"}`, "update", "--repo", r.repo)
	p.Env = append(p.Env, "STUB="+filepath.Join(filepath.Dir(r.log), "nix"))
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, filepath.Join(p.dir, "ready"))
	p.Process.Signal(syscall.SIGINT)
	p.Wait()
	status := p.ProcessState.Sys().(syscall.WaitStatus)
	if !status.Signaled() || status.Signal() != syscall.SIGINT || strings.Contains(p.said.String(), "!!") || len(p.leftovers(t)) > 0 || r.state(t) != "old old old" {
		t.Errorf("ended with %v, left %v, lock %s, said\n%s", p.ProcessState, p.leftovers(t), r.state(t), &p.said)
	}
}

// A cache that resets a connection makes the kernel send SIGPIPE.
func TestUpdate_ABrokenConnectionIsNoReasonToStop(t *testing.T) {
	r := newRig(t)
	p := newProgram(t, `case "$1 $2" in "build "*) touch "$HERE/ready"; until [ -e "$HERE/go" ]; do sleep 0.01; done ;; esac; exec "$STUB" "$@"`, `{"toplevel": ".#x"}`, "update", "--repo", r.repo)
	if err := os.WriteFile(filepath.Join(p.dir, "policy.json"), []byte(`{"toplevel": ".#x", "substituters": ["`+r.pol.Substituters[0]+`"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	p.Env = append(p.Env, "STUB="+filepath.Join(filepath.Dir(r.log), "nix"))
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, filepath.Join(p.dir, "ready"))
	p.Process.Signal(syscall.SIGPIPE)
	time.Sleep(50 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(p.dir, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if p.Wait(); p.ProcessState.ExitCode() != 0 || r.state(t) != "new new new" {
		t.Errorf("ended with %v, lock %s, said\n%s", p.ProcessState, r.state(t), &p.said)
	}
}

// The kernel also sends SIGPIPE for a connection that a cache has reset.
func TestUntilStopped_ABrokenConnectionIsNoReasonToStop(t *testing.T) {
	ctx, stop := untilStopped()
	defer stop()
	for range 20 {
		if err := syscall.Kill(os.Getpid(), syscall.SIGPIPE); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Error("stopped")
	}
}

func TestAbandoned(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if abandoned(int(w.Fd())) {
		t.Error("a pipe that is read")
	}
	r.Close()
	if !abandoned(int(w.Fd())) {
		t.Error("a pipe that nobody reads")
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if abandoned(int(f.Fd())) {
		t.Error("a file")
	}
}

// The daemon may be restarting, or there is none and the check does not need one.
func TestCheck_NobodyToAskAboutTrust(t *testing.T) {
	for _, c := range []struct {
		code int
		args []string
	}{
		{2, []string{"check"}},
		{1, []string{"check", "--cold"}},
		{1, []string{"check", "--", "--store", "/s"}},
	} {
		p := newProgram(t, `[ "$1" != store ] || exit 1`+planOne, missing(t, ""), c.args...)
		p.Args = slices.Insert(append([]string{p.Args[0]}, c.args...), 2, "--policy", "policy.json")
		p.Run()
		if p.ProcessState.ExitCode() != c.code || !strings.Contains(p.said.String(), "cannot tell whether the nix daemon trusts this user") {
			t.Errorf("%v: ended with %v, said\n%s", c.args, p.ProcessState, &p.said)
		}
	}
}

func TestCheck_WithoutADirectory(t *testing.T) {
	p := newProgram(t, planOne, `{"toplevel": ".#x"}`, "check", "--repo", "gone", "--wait", "1h")
	if p.Run(); p.ProcessState.ExitCode() != 2 || p.said.String() != "?? flake-gate: gone is not a directory\n   nothing was judged; correct --repo.\n" {
		t.Errorf("ended with %v, said\n%s", p.ProcessState, &p.said)
	}
}

func TestCheck_WithoutNix(t *testing.T) {
	p := newProgram(t, "", `{"toplevel": ".#x"}`, "check")
	if err := os.Remove(filepath.Join(p.dir, "nix")); err != nil {
		t.Fatal(err)
	}
	p.Env = append(p.Env, "PATH="+p.dir)
	if p.Run(); p.ProcessState.ExitCode() != 2 || !strings.Contains(p.said.String(), "\n   nothing was judged; nix has to be on your PATH.\n") {
		t.Errorf("ended with %v, said\n%s", p.ProcessState, &p.said)
	}
}
