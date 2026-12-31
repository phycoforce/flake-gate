package nixexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestDryRunArgs_FlakeConfigIsOptIn(t *testing.T) {
	started = time.Now() // the seconds since then are in the arguments
	got := strings.Join(dryRunArgs(DryRunOptions{Toplevel: ".#x"}), " ")
	if want := "build .#x --dry-run --no-write-lock-file --option narinfo-cache-positive-ttl 3600 --option narinfo-cache-negative-ttl 0 --option eval-cache false"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if args := dryRunArgs(DryRunOptions{Toplevel: ".#x", AcceptFlakeConfig: true}); !slices.Contains(args, "--accept-flake-config") {
		t.Fatalf("args = %v, want --accept-flake-config", args)
	}
}

func TestDryRunArgs_OverrideBeatsAcceptedFlakeConfig(t *testing.T) {
	started = time.Now()
	// nix takes the last assignment, so the override must follow the flag.
	args := dryRunArgs(DryRunOptions{
		Toplevel: ".#x", AcceptFlakeConfig: true, Store: "/tmp/s",
		SubstitutersOverride: []string{"https://a", "https://b"},
		ExtraArgs:            []string{"--override-input", "nixpkgs", "x"},
	})
	want := "build .#x --dry-run --accept-flake-config --no-write-lock-file --option narinfo-cache-positive-ttl 3600 --option narinfo-cache-negative-ttl 0 --store /tmp/s" +
		" --option accept-flake-config false --option substituters https://a https://b --override-input nixpkgs x --option sandbox-fallback false --option eval-cache false"
	if got := strings.Join(args, " "); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if i := slices.Index(args, "substituters"); args[i+1] != "https://a https://b" {
		t.Fatalf("substituters must be one argument, got %q", args[i+1])
	}
}

// One that does not react must not keep flake-gate from ending.
func TestDryRunPlan_KillsANixThatDoesNotStop(t *testing.T) {
	defer func(d time.Duration) { stopTime = d }(stopTime)
	stopTime = time.Millisecond
	dir := t.TempDir()
	stub := "#!/bin/sh\ntrap '' TERM\ntouch '" + dir + "/ready'\nwhile :; do sleep 0.01; done\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for _, err := os.Stat(dir + "/ready"); err != nil; _, err = os.Stat(dir + "/ready") {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	if _, _, err := DryRunPlan(ctx, DryRunOptions{Dir: dir}); err == nil {
		t.Error("a killed nix must be an error, not an exit code")
	}
}

// Ctrl-C reaches nix and this program, but maybe nix first.
func TestDryRunPlan_WaitsForTheSignalThatStoppedNix(t *testing.T) {
	defer func(d time.Duration) { signalTime = d }(signalTime)
	signalTime = time.Minute
	dir := t.TempDir()
	stub := "#!/bin/sh\necho 'error: interrupted by the user' >&2\ntouch '" + dir + "/done'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for _, err := os.Stat(dir + "/done"); err != nil; _, err = os.Stat(dir + "/done") {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	if _, _, err := DryRunPlan(ctx, DryRunOptions{Dir: dir}); !errors.Is(err, ErrStopped) || ctx.Err() == nil {
		t.Errorf("err = %v, and the context: %v", err, ctx.Err())
	}
}

// A connection that ssh keeps open for later, for example.
func TestDryRunPlan_NixIsDoneButWhatItStartedIsNot(t *testing.T) {
	defer func(d time.Duration) { stopTime = d }(stopTime)
	stopTime = time.Millisecond
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\nsleep 3 &\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, rc, err := DryRunPlan(context.Background(), DryRunOptions{Dir: dir}); rc != 0 || err != nil {
		t.Errorf("rc %d, err %v", rc, err)
	}
}

// Nix stops at a signal that is ignored, so nohup would not keep it running.
func TestCommand_KeepsIgnoredSignalsFromNix(t *testing.T) {
	if signal.Ignored(syscall.SIGHUP) || signal.Ignored(syscall.SIGINT) {
		t.Skip("whoever runs the tests ignores them already")
	}
	if command(context.Background(), ".").SysProcAttr.Setpgid {
		t.Error("Ctrl-C has to reach what nix asks for a password")
	}
	for _, s := range []syscall.Signal{syscall.SIGHUP, syscall.SIGINT} {
		signal.Ignore(s)
		if !command(context.Background(), ".").SysProcAttr.Setpgid {
			t.Errorf("nix is in the group that gets %v", s)
		}
		caught := make(chan os.Signal, 1) // Reset alone leaves it ignored
		signal.Notify(caught, s)
		signal.Stop(caught)
	}
}

// slow is a terminal after Ctrl-S, and then a disk that is full.
type slow struct{}

func (slow) Write([]byte) (int, error) {
	time.Sleep(50 * time.Millisecond)
	return 0, errors.New("full")
}

// What nix says decides whether an input was fetched.
func TestFlakeUpdate_ReadsEverythingWhateverTheLogDoes(t *testing.T) {
	defer func(d time.Duration) { stopTime = d }(stopTime)
	stopTime = 10 * time.Second
	dir := t.TempDir()
	stub := "#!/bin/sh\necho first; sleep 0.02; echo 'using cached version' >&2\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := FlakeUpdate(context.Background(), dir, ".#x", nil, false, slow{}); err != nil || out != "first\nusing cached version\n" {
		t.Errorf("out %q, err %v", out, err)
	}
}

func TestFlakeDir_StaysInTheRepository(t *testing.T) {
	top := t.TempDir()
	if err := os.MkdirAll(filepath.Join(top, "inner", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(top, "flake.nix"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := FlakeDir(filepath.Join(top, "inner", "sub")); got == "" {
		t.Error("the flake above was not found")
	}
	for _, name := range []string{".git", "flake.nix"} { // nix does not follow a link that leads nowhere
		if err := os.Symlink("nowhere", filepath.Join(top, "inner", name)); err != nil {
			t.Fatal(err)
		}
		if got := FlakeDir(filepath.Join(top, "inner", "sub")); got != "" && name == ".git" || got == top {
			t.Errorf("%s: got %q, which nix does not use", name, got)
		}
		if err := os.Remove(filepath.Join(top, "inner", name)); err != nil {
			t.Fatal(err)
		}
	}
}

// A nix that is killed leaves git and ssh behind, and they hold its output.
func TestFlakeUpdate_AsksNixToStop(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\ntrap 'kill $!; touch \"" + dir + "/asked\"; exit 1' TERM\nsleep 50 &\ntouch '" + dir + "/ready'\nwait\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for _, err := os.Stat(dir + "/ready"); err != nil; _, err = os.Stat(dir + "/ready") {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	start := time.Now()
	if _, err := FlakeUpdate(ctx, dir, ".#x", nil, false, io.Discard); err == nil || time.Since(start) > 40*time.Second {
		t.Errorf("err %v after %v", err, time.Since(start))
	}
	if _, err := os.Stat(dir + "/asked"); err != nil {
		t.Error("nix was killed")
	}
}

// Nix stops its git, but not the ssh of that, which waits for its server.
func TestFlakeUpdate_StopsWhatNixStarted(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\ncd '" + dir + "'\ntrap 'kill -KILL $git; wait $git; exit 1' TERM\nsh -c 'sleep 60 & echo $! >pid; mv pid ssh; wait' >/dev/null 2>&1 &\ngit=$!\nwait\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(context.Background())
	var ssh int
	go func() {
		for ssh == 0 {
			time.Sleep(time.Millisecond)
			data, _ := os.ReadFile(dir + "/ssh")
			ssh, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		cancel()
	}()
	if _, err := FlakeUpdate(ctx, dir, ".#x", nil, false, io.Discard); err == nil || ctx.Err() == nil {
		t.Fatalf("err %v, but nix was to run until it is stopped", err)
	}
	for range 2000 {
		if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", ssh)); err != nil || strings.Contains(string(stat), ") Z ") {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = syscall.Kill(ssh, syscall.SIGKILL)
	t.Error("what nix started goes on")
}

// Nix has many threads, and any of them may start something.
func TestStartedBy_AnyThread(t *testing.T) {
	started, done := make(chan int), make(chan struct{})
	var threads sync.WaitGroup
	defer threads.Wait()
	for range 3 {
		threads.Go(func() {
			runtime.LockOSThread() // and never unlocked, so that each has its own
			for range 2 {
				cmd := exec.Command("sleep", "60")
				if err := cmd.Start(); err != nil {
					t.Error(err)
					started <- 0
					continue
				}
				defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
				started <- cmd.Process.Pid
			}
			<-done
		})
	}
	var all []int
	for range 6 {
		all = append(all, <-started)
	}
	got := startedBy(os.Getpid())
	close(done)
	for _, pid := range all {
		if !slices.Contains(got, pid) {
			t.Errorf("%d is not among %v", pid, got)
		}
	}
}

func TestCrashed(t *testing.T) {
	// A child inherits what is ignored, and another test leaves that behind.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(caught)
	for how, want := range map[string]bool{"kill -KILL $$": false, "kill -TERM $$": false, "kill -INT $$": false, "kill -HUP $$": false, "kill -ABRT $$": true, "kill -SEGV $$": true, "exit 1": false} {
		err := exec.Command("sh", "-c", how).Run()
		if err == nil || Crashed(fmt.Errorf("%w (%w)", ErrStopped, err)) != want {
			t.Errorf("%s: %v, %v", how, !want, err)
		}
	}
	if Crashed(ErrStopped) {
		t.Error("nix said that it was interrupted")
	}
}

// nix applies saved trust even under accept-flake-config=false, which would
// bring an excluded substituter back.
func TestDryRunPlan_OverrideHidesSavedTrust(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\necho \"$NIX_DATA_HOME|$XDG_DATA_HOME\" >&2\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NIX_DATA_HOME", "/saved/nix")
	t.Setenv("XDG_DATA_HOME", "/saved")

	dataHomes := func(override []string) string {
		t.Helper()
		out, rc, err := DryRunPlan(context.Background(), DryRunOptions{Dir: dir, SubstitutersOverride: override})
		if err != nil || rc != 0 {
			t.Fatalf("rc %d, err %v", rc, err)
		}
		return strings.TrimSpace(out)
	}
	if got := dataHomes(nil); got != "/saved/nix|/saved" {
		t.Errorf("an ordinary run must keep the user's saved trust, got %q", got)
	}
	got := dataHomes([]string{"https://a"})
	if strings.Contains(got, "/saved") || strings.HasPrefix(got, "|") || strings.HasSuffix(got, "|") {
		t.Errorf("an override must point both data homes elsewhere, got %q", got)
	}
}

// Nix can wait for ever, and shows nothing until it is done.
func TestEveryNix_SaysThatItStillRuns(t *testing.T) {
	// It waits for two notices and not for a time, or it would fail on a busy machine.
	const stub = `#!/bin/sh
i=0
while [ $i -lt "$TRIES" ] && [ "$(grep -c "has been running" "$LOG")" -lt 2 ]; do i=$((i+1)); sleep 0.01; done
echo '{}'
`
	defer func(d time.Duration, f *os.File) { slowPause, os.Stderr = d, f }(slowPause, os.Stderr)
	dir, ctx := t.TempDir(), context.Background()
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const secret, imports, server = "https://me:hunter2@a?x#y", "building a package that the flake imports", "nix daemon may not be answering"
	const pause = 20 * time.Millisecond
	said := func(tries string, call func()) string {
		log, err := os.CreateTemp(dir, "log")
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("LOG", log.Name())
		t.Setenv("TRIES", tries)
		os.Stderr, slowPause = log, pause
		call()
		time.Sleep(2 * pause) // one may just be on its way
		done, _ := os.ReadFile(log.Name())
		time.Sleep(3 * pause)
		if later, _ := os.ReadFile(log.Name()); len(later) > len(done) {
			t.Errorf("nix is done, and it still says %q", later[len(done):])
		}
		return string(done)
	}
	for _, c := range []struct {
		name, why string
		call      func()
	}{
		{"build", imports, func() { _, _, _ = DryRunPlan(ctx, DryRunOptions{Dir: dir, Toplevel: secret}) }},
		{"build", server, func() { _ = Works(ctx, DryRunOptions{Dir: dir}) }},
		{"derivation show", server, func() { _, _ = DerivationShow(ctx, dir, secret, []string{"x"}, 1) }},
		{"eval", server, func() { _ = nixJSON(ctx, dir, nil, new(any), "eval", secret) }},
		{"flake update", server, func() { _, _ = FlakeUpdate(ctx, dir, secret, nil, false, io.Discard) }},
		{"flake metadata", server, func() { _ = FlakeMetadata(ctx, dir, secret, false) }},
	} {
		got := said("1000", c.call)
		if n := strings.Count(got, "?? flake-gate: nix "+c.name+" has been running for "); n < 2 || strings.Count(got, c.why) != n || strings.Contains(got, "hunter2") {
			t.Errorf("nix %s: said %q", c.name, got)
		}
	}
	if got := said("10", func() { _ = BuildToplevel(ctx, dir, secret, false) }); got != "" {
		t.Errorf("nix shows its own log here, and this says %q too", got)
	}
}
