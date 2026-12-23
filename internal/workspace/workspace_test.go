package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func sh(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("sh", "-euc", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return string(out)
}

// repo is a repository whose working tree differs from HEAD in every way that
// matters.
func repo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	sh(t, dir, `
		git init -q
		mkdir sub
		echo 'ignored*' >.gitignore
		echo lock1 >flake.lock; echo nix1 >flake.nix; echo gone >deleted; echo s >sub/file
		echo tracked >ignored-but-tracked
		printf '#!/bin/sh\n' >run.sh; chmod +x run.sh
		ln -s flake.nix link
		git add -A; git add -f ignored-but-tracked
		git commit -qm init
		echo nix2 >flake.nix             # modified
		rm deleted                       # deleted, not staged
		echo new >added; git add -N added
		echo secret >untracked; echo junk >ignored-junk`)
	return dir
}

func open(t *testing.T, dir string) *Scratch {
	t.Helper()
	s, err := New(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func read(t *testing.T, name ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(name...))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func write(t *testing.T, data string, name ...string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(name...), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func missing(name ...string) bool {
	_, err := os.Lstat(filepath.Join(name...))
	return os.IsNotExist(err)
}

func TestNew_CopiesTheTrackedWorkingTree(t *testing.T) {
	src := repo(t)
	s := open(t, src)
	if got := read(t, s.Dir, "flake.nix"); got != "nix2\n" {
		t.Errorf("flake.nix = %q, want the uncommitted edit", got)
	}
	for _, name := range []string{"deleted", "untracked", "ignored-junk"} {
		if !missing(s.Dir, name) {
			t.Errorf("%s must not be copied", name)
		}
	}
	got := strings.Fields(sh(t, s.Dir, "git ls-files"))
	want := []string{".gitignore", "added", "flake.lock", "flake.nix", "ignored-but-tracked", "link", "run.sh", "sub/file"}
	if !slices.Equal(got, want) {
		t.Errorf("index = %v, want %v", got, want)
	}
	if target, err := os.Readlink(filepath.Join(s.Dir, "link")); err != nil || target != "flake.nix" {
		t.Errorf("link -> %q (%v)", target, err)
	}
	if info, err := os.Stat(filepath.Join(s.Dir, "run.sh")); err != nil || info.Mode()&0o100 == 0 {
		t.Errorf("run.sh lost its exec bit: %v %v", info, err)
	}
	if got, want := sh(t, s.Dir, "git rev-parse HEAD"), sh(t, src, "git rev-parse HEAD"); got != want {
		t.Errorf("HEAD = %s, want %s", got, want)
	}
}

func TestNew_FlakeInASubdirectoryAWorktreeAndAShallowClone(t *testing.T) {
	src := repo(t)
	if s := open(t, filepath.Join(src, "sub")); read(t, s.Dir, "file") != "s\n" || filepath.Base(s.Dir) != "sub" {
		t.Errorf("Dir = %s", s.Dir)
	}
	side := t.TempDir()
	sh(t, src, "git worktree add -q --detach '"+side+"/wt' HEAD && git clone -q --depth 1 'file://"+src+"' '"+side+"/shallow'")
	for _, name := range []string{"wt", "shallow"} {
		if s := open(t, filepath.Join(side, name)); read(t, s.Dir, "flake.nix") != "nix1\n" {
			t.Errorf("%s: wrong contents", name)
		}
	}
}

func TestNew_NotAGitRepository(t *testing.T) {
	if _, err := New(context.Background(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "not in a git repository") {
		t.Fatalf("err = %v", err)
	}
}

func TestSaveAndRestore(t *testing.T) {
	src := repo(t)
	s := open(t, src)
	write(t, "lock2\n", s.Dir, "flake.lock")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	// A refused candidate: edited, regenerated, created and deleted files.
	write(t, "lock3\n", s.Dir, "flake.lock")
	write(t, "nix3\n", s.Dir, "flake.nix")
	write(t, "x\n", s.Dir, "generated")
	os.Remove(filepath.Join(s.Dir, "sub", "file"))
	if err := s.Restore(); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Dir, "flake.lock") + read(t, s.Dir, "flake.nix") + read(t, s.Dir, "sub", "file"); got != "lock2\nnix2\ns\n" {
		t.Errorf("after Restore: %q", got)
	}
	if !missing(s.Dir, "generated") {
		t.Error("Restore left a file the candidate created")
	}
	if got, err := s.Original("flake.lock"); err != nil || string(got) != "lock1\n" {
		t.Errorf("Original = %q, %v", got, err)
	}
	if got := read(t, src, "flake.lock") + read(t, src, "flake.nix"); got != "lock1\nnix2\n" {
		t.Errorf("the real repository changed: %q", got)
	}
}

func TestWriteBack(t *testing.T) {
	src := repo(t)
	before := sh(t, src, "git status --porcelain --ignored")
	s := open(t, src)
	write(t, "lock2\n", s.Dir, "flake.lock")
	write(t, "x\n", s.Dir, "generated")
	os.Remove(filepath.Join(s.Dir, "sub", "file"))
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	write(t, "refused\n", s.Dir, "flake.lock") // never saved
	names, err := s.WriteBack()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"flake.lock", "generated", "sub/file"}; !slices.Equal(names, want) {
		t.Errorf("wrote %v, want %v", names, want)
	}
	if got := read(t, src, "flake.lock"); got != "lock2\n" {
		t.Errorf("flake.lock = %q", got)
	}
	if read(t, src, "generated") != "x\n" || !missing(src, "sub", "file") {
		t.Error("created or deleted files were not carried over")
	}
	sh(t, src, "git checkout -q flake.lock sub/file && rm generated")
	if after := sh(t, src, "git status --porcelain --ignored"); after != before {
		t.Errorf("WriteBack touched something else:\n%s\nwas:\n%s", after, before)
	}
}

func TestWriteBack_NeverOverwritesAConcurrentEdit(t *testing.T) {
	for name, edit := range map[string]string{
		"edited":    "echo mine >flake.lock",
		"deleted":   "rm flake.lock",
		"untracked": "echo mine >generated",
	} {
		src := repo(t)
		s := open(t, src)
		write(t, "aaa\n", s.Dir, "added") // sorts first: must not be written either
		write(t, "lock2\n", s.Dir, "flake.lock")
		write(t, "x\n", s.Dir, "generated")
		if err := s.Save(); err != nil {
			t.Fatal(err)
		}
		sh(t, src, edit)
		if names, err := s.WriteBack(); err == nil || !strings.Contains(err.Error(), "nothing was written") {
			t.Errorf("%s: wrote %v, err %v", name, names, err)
		}
		if got := read(t, src, "added"); got != "new\n" {
			t.Errorf("%s: added = %q, a partial write", name, got)
		}
	}
}

func status(t *testing.T, dir string) string {
	t.Helper()
	return sh(t, dir, "git status --porcelain --ignored; git ls-files --stage; ls -A . sub")
}

// The copy's git calls once landed in the surrounding repository.
func TestRelativeTMPDIR(t *testing.T) {
	src := repo(t)
	before := status(t, src)
	t.Chdir(filepath.Join(src, "sub"))
	sh(t, ".", "mkdir ignored-tmp")
	t.Setenv("TMPDIR", "ignored-tmp")
	s := open(t, ".")
	write(t, "lock2\n", s.Dir, "..", "flake.lock")
	write(t, "edited meanwhile\n", src, "added")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(); err != nil {
		t.Fatal(err)
	}
	if got := read(t, src, "added"); got != "edited meanwhile\n" {
		t.Errorf("an edit in the real repository was undone: %q", got)
	}
	s.Close()
	write(t, "new\n", src, "added")
	sh(t, ".", "rmdir ignored-tmp")
	if after := status(t, src); after != before {
		t.Errorf("the real repository changed:\n%s\nwas:\n%s", after, before)
	}
}

func TestWriteBack_AllOrNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	src := repo(t)
	s := open(t, src)
	write(t, "lock2\n", s.Dir, "flake.lock")
	write(t, "s2\n", s.Dir, "sub", "file")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	before := status(t, src)
	os.Chmod(filepath.Join(src, "sub"), 0o555)
	defer os.Chmod(filepath.Join(src, "sub"), 0o755)
	if names, err := s.WriteBack(); err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Errorf("wrote %v, err %v", names, err)
	}
	if after := status(t, src); after != before {
		t.Errorf("a failed write-back left something:\n%s\nwas:\n%s", after, before)
	}
}

// Deleting fails only once flake.lock has been replaced.
func TestWriteBack_RollsBack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	src := repo(t)
	s := open(t, src)
	write(t, "lock2\n", s.Dir, "flake.lock")
	write(t, "x\n", s.Dir, "generated")
	os.Remove(filepath.Join(s.Dir, "sub", "file"))
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	before := status(t, src)
	os.Chmod(filepath.Join(src, "sub"), 0o555)
	defer os.Chmod(filepath.Join(src, "sub"), 0o755)
	if names, err := s.WriteBack(); err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Errorf("wrote %v, err %v", names, err)
	}
	if got := read(t, src, "flake.lock"); got != "lock1\n" {
		t.Errorf("flake.lock = %q, want it rolled back", got)
	}
	if after := status(t, src); after != before {
		t.Errorf("a failed write-back left something:\n%s\nwas:\n%s", after, before)
	}
}

func TestWriteBack_KeepsTheMode(t *testing.T) {
	src := repo(t)
	for _, mode := range []os.FileMode{0o600, 0o664} {
		if err := os.Chmod(filepath.Join(src, "flake.lock"), mode); err != nil {
			t.Fatal(err)
		}
		s := open(t, src)
		write(t, "lock"+mode.String()+"\n", s.Dir, "flake.lock")
		if err := s.Save(); err != nil {
			t.Fatal(err)
		}
		if _, err := s.WriteBack(); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(filepath.Join(src, "flake.lock")); err != nil || info.Mode().Perm() != mode {
			t.Errorf("mode = %v, want %v", info.Mode(), mode)
		}
		s.Close()
	}
}

// A check may generate a file nobody committed; the next run makes it again.
func TestWriteBack_AcceptsAnIdenticalUntrackedFile(t *testing.T) {
	src := repo(t)
	write(t, "x\n", src, "generated")
	s := open(t, src)
	write(t, "x\n", s.Dir, "generated")
	write(t, "lock2\n", s.Dir, "flake.lock")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if names, err := s.WriteBack(); err != nil || !slices.Equal(names, []string{"flake.lock"}) {
		t.Errorf("wrote %v, err %v", names, err)
	}
}

func TestSymlinkedDirectoryIsNotFollowed(t *testing.T) {
	src, private := repo(t), t.TempDir()
	write(t, "SECRET\n", private, "file")
	sh(t, src, "rm -r sub && ln -s '"+private+"' sub")
	s := open(t, src)
	if !missing(s.Dir, "sub", "file") {
		t.Fatal("a file outside the repository was copied")
	}
	os.MkdirAll(filepath.Join(s.Dir, "sub"), 0o755)
	write(t, "x\n", s.Dir, "sub", "file")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if names, err := s.WriteBack(); err == nil || read(t, private, "file") != "SECRET\n" {
		t.Errorf("wrote %v outside the repository, err %v", names, err)
	}
}

func TestNew_DirectoryReplacedByAFile(t *testing.T) {
	src := repo(t)
	sh(t, src, "mkdir -p d/e && echo x >d/e/f && git add d && rm -r d sub && echo file >d && echo file >sub")
	if s := open(t, src); !missing(s.Dir, "d") || !missing(s.Dir, "sub") {
		t.Error("untracked files were copied")
	}
}

func TestNew_MergeConflict(t *testing.T) {
	src := repo(t)
	sh(t, src, `
		git reset -q --hard; git checkout -qb side; echo side >flake.nix; git commit -qam side
		git checkout -q -; echo main >flake.nix; git commit -qam main; git merge -q side || true`)
	if s := open(t, src); !strings.Contains(read(t, s.Dir, "flake.nix"), "<<<<<<<") {
		t.Error("want the conflicted file as it is on disk")
	}
}

func TestNew_OneUpdateAtATime(t *testing.T) {
	src := repo(t)
	first := open(t, src)
	if _, err := New(context.Background(), src); err == nil || !strings.Contains(err.Error(), "another update") {
		t.Fatalf("err = %v", err)
	}
	first.Close()
	open(t, src)
	if got := sh(t, src, "find .git -newer flake.nix -name '*flake-update*'"); got != "" {
		t.Errorf("left behind: %s", got)
	}
}

func TestClose(t *testing.T) {
	s, err := New(context.Background(), repo(t))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if !missing(s.tmp) {
		t.Error("the scratch copy was left behind")
	}
}

// State is asked for while checks run, and some of them look at git diff.
func TestState_LeavesTheIndexAlone(t *testing.T) {
	src := repo(t)
	s := open(t, src)
	before, err := s.State()
	if err != nil {
		t.Fatal(err)
	}
	write(t, "x", s.Dir, "new")
	was := status(t, s.Dir)
	after, err := s.State()
	if err != nil || after == before {
		t.Errorf("a new file does not change the state: %v", err)
	}
	if got := status(t, s.Dir); got != was || !strings.Contains(got, "?? new") {
		t.Errorf("status was\n%s\nis\n%s", was, got)
	}
	err = s.Staged(func() {
		if strings.Contains(status(t, s.Dir), "?? new") {
			t.Error("new is not staged")
		}
		if again, _ := s.State(); again != after {
			t.Error("staging changed the state")
		}
	})
	if got := status(t, s.Dir); err != nil || got != was {
		t.Errorf("%v: status was\n%s\nis\n%s", err, was, got)
	}
}

// A file that changes right after git looked at it keeps its time and size. Git
// then goes by the age of the index, so a copy must not look younger.
func TestAChangeWithinTheSameTick(t *testing.T) {
	src := repo(t)
	s := open(t, src)
	// Leaves git the time and size only, like a clock that is too coarse.
	for _, set := range [][]string{{"core.checkStat", "minimal"}, {"core.trustctime", "false"}} {
		if out, err := exec.Command("git", "-C", s.Dir, "config", set[0], set[1]).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	tick := time.Now().Add(-time.Hour).Truncate(time.Second)
	file, index := filepath.Join(s.Dir, "same-size"), filepath.Join(s.Dir, ".git", "index")
	at := func(name string) {
		t.Helper()
		if err := os.Chtimes(name, tick, tick); err != nil {
			t.Fatal(err)
		}
	}
	write(t, "one", s.Dir, "same-size")
	at(file)
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	at(index)
	before, err := s.State()
	if err != nil {
		t.Fatal(err)
	}
	write(t, "two", s.Dir, "same-size")
	at(file)
	if after, err := s.State(); err != nil || after == before {
		t.Errorf("State does not see the change: %v", err)
	}
	was := s.good
	if err := s.Staged(func() {}); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(); err != nil || s.good == was {
		t.Errorf("Save does not see the change after Staged: %v", err)
	}
}
