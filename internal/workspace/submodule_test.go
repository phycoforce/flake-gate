package workspace

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// withSubmodules is a clean repository with the submodule mod, which has the
// submodule inner. Their upstreams are beside it, at relative URLs.
func withSubmodules(t *testing.T) string {
	t.Helper()
	top := t.TempDir()
	sh(t, top, `
		git() { command git -c protocol.file.allow=always -c init.defaultBranch=main "$@"; }
		git init -q inner; cd inner; echo i1 >i; git add .; git commit -qm1; cd ..
		git init -q mod; cd mod; echo m1 >m; echo 'ignored*' >.gitignore; echo t >ignored-but-tracked
		git add -f .; git submodule --quiet add ../inner inner; git commit -qm1; cd ..
		git init -q real; cd real; echo a >a; echo '{}' >flake.lock
		git submodule --quiet add ../mod mod; git submodule --quiet update --init --recursive
		git add .; git commit -qm1`)
	return filepath.Join(top, "real")
}

// view is everything git, and so nix, can tell about a working tree.
func view(t *testing.T, dir string) string {
	return sh(t, dir, `
		git status --porcelain=v2 --untracked-files=no --ignore-submodules=none
		git submodule status --recursive | sed 's/ (.*//'
		git ls-files --recurse-submodules | while read -r f; do echo "$f $(cat "$f" 2>/dev/null || echo gone)"; done
		git rev-parse HEAD`)
}

func TestSubmodules_TheCopyLooksLikeTheSource(t *testing.T) {
	for name, change := range map[string]string{
		"clean":                          "",
		"uncommitted change":             "echo m2 >mod/m; echo i2 >mod/inner/i",
		"staged change":                  "echo m2 >mod/m; git -C mod add m",
		"deleted file":                   "rm mod/m",
		"another commit":                 "echo m2 >mod/m; git -C mod commit -qam2",
		"another commit, staged":         "echo m2 >mod/m; git -C mod commit -qam2; git add mod",
		"inner on another commit":        "echo i2 >mod/inner/i; git -C mod/inner commit -qam2",
		"not checked out":                "git submodule --quiet deinit -f mod",
		"inner not checked out":          "git -C mod submodule --quiet deinit -f inner",
		"not checked out, other changes": "git submodule --quiet deinit -f mod; echo b >a",
		"replaced by a file":             "rm -rf mod; echo f >mod",
		"not in use":                     "git config submodule.mod.active false",
		"in use, without a value":        "git config --unset submodule.mod.url; git config --unset submodule.mod.active || :; printf '[submodule \"mod\"]\\n\\tactive\\n' >>.git/config",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src := withSubmodules(t)
			sh(t, src, change+"\n:")
			before := view(t, src)
			s := open(t, src)
			if name == "another commit" || name == "another commit, staged" || name == "inner on another commit" || name == "staged change" ||
				name == "deleted file" || name == "uncommitted change" || name == "replaced by a file" ||
				strings.HasSuffix(name, "other changes") {
				// The copy stages what the source has not; nix reads both alike.
				sh(t, src, "git -C mod/inner add -A 2>/dev/null || :; git -C mod add -A 2>/dev/null || :; git add -A")
			}
			if got, want := view(t, s.Dir), view(t, src); got != want {
				t.Errorf("copy:\n%s\nsource:\n%s", got, want)
			}
			if name == "clean" && (before != view(t, src) || strings.Contains(before, "\n1 ")) {
				t.Errorf("the source changed or was not clean:\n%s", before)
			}
		})
	}
}

func TestSubmodules_Untracked(t *testing.T) {
	src := withSubmodules(t)
	write(t, "x", src, "mod", "new")
	write(t, "x", src, "mod", "ignored")
	if s := open(t, src); !missing(s.Dir, "mod", "new") || !missing(s.Dir, "mod", "ignored") || missing(s.Dir, "mod", "ignored-but-tracked") {
		t.Error("the copy must have the tracked files of a submodule, and only those")
	}
}

func TestSubmodules_Absent(t *testing.T) {
	src := withSubmodules(t)
	s := open(t, src)
	if len(s.Absent) != 0 {
		t.Errorf("Absent = %v", s.Absent)
	}
	s.Close()
	sh(t, src, "git -C mod submodule --quiet deinit -f inner")
	if s = open(t, src); !slices.Equal(s.Absent, []string{"mod/inner"}) {
		t.Errorf("Absent = %v", s.Absent)
	}
	s.Close()
	sh(t, src, "git submodule --quiet deinit -f mod")
	s = open(t, src)
	if !slices.Equal(s.Absent, []string{"mod"}) {
		t.Errorf("Absent = %v", s.Absent)
	}
	write(t, "{new}", s.Dir, "flake.lock")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if written, err := s.WriteBack(); err != nil || !slices.Equal(written, []string{"flake.lock"}) {
		t.Errorf("written = %v, %v", written, err)
	}
}

func TestSubmodules_BehindASymlink(t *testing.T) {
	src := withSubmodules(t)
	sh(t, src, "mv mod ../elsewhere; ln -s ../elsewhere mod")
	if s := open(t, src); !missing(s.Dir, "mod", "m") {
		t.Error("followed a symlink out of the repository")
	}
}

func TestSubmodules_RestoreAndSave(t *testing.T) {
	src := withSubmodules(t)
	write(t, "mine", src, "mod", "m") // the state to return to is not a commit
	s := open(t, src)
	for name, change := range map[string]string{
		"edit":            "echo x >mod/m",
		"new file":        "echo x >mod/new",
		"deletion":        "rm mod/m mod/inner/i",
		"commit":          "echo x >mod/m; git -C mod commit -qam x",
		"another branch":  "git -C mod checkout -q -b other; git -C mod commit -q --allow-empty -m x",
		"in inner":        "echo x >mod/inner/i",
		"commit in inner": "echo x >mod/inner/i; git -C mod/inner commit -qam x",
	} {
		clean := view(t, s.Dir)
		sh(t, s.Dir, change)
		if err := s.Save(); err == nil || !strings.Contains(err.Error(), "changed the submodule mod") {
			t.Errorf("%s: Save = %v", name, err)
		}
		if err := s.Restore(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := view(t, s.Dir); got != clean {
			t.Errorf("%s: after Restore\n%s\nwant\n%s", name, got, clean)
		}
	}
	// What a submodule ignores does not count as a change.
	write(t, "x", s.Dir, "mod", "ignored")
	write(t, "{new}", s.Dir, "flake.lock")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	before := view(t, filepath.Join(src, "mod"))
	if written, err := s.WriteBack(); err != nil || !slices.Equal(written, []string{"flake.lock"}) {
		t.Fatalf("written = %v, %v", written, err)
	}
	if read(t, src, "flake.lock") != "{new}" || view(t, filepath.Join(src, "mod")) != before {
		t.Error("only flake.lock may change in the source")
	}
}

// These settings make git reach into submodules, or look away, by itself.
func TestSubmodules_WithGitSettingsThatAffectThem(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config")
	write(t, "[submodule]\n\trecurse = true\n[diff]\n\tignoreSubmodules = all\n\tsubmodule = log\n[status]\n\tsubmoduleSummary = true\n", config)
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	src := withSubmodules(t)
	sh(t, src, "echo m2 >mod/m; git -C mod commit -qam2; git add -A; git config -f .gitmodules submodule.mod.ignore all; git add .gitmodules; git commit -qm2")
	s := open(t, src)
	if got, want := view(t, s.Dir), view(t, src); got != want {
		t.Errorf("copy:\n%s\nsource:\n%s", got, want)
	}
	write(t, "x", s.Dir, "mod", "m")
	write(t, "x", s.Dir, "a")
	if err := s.Restore(); err != nil {
		t.Fatal(err)
	}
	if read(t, s.Dir, "mod", "m") != "m2\n" || read(t, s.Dir, "a") != "a\n" {
		t.Error("not restored")
	}
	write(t, "{new}", s.Dir, "flake.lock")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if written, err := s.WriteBack(); err != nil || !slices.Equal(written, []string{"flake.lock"}) {
		t.Errorf("written = %v, %v", written, err)
	}
}

// Nix resolves them against the remote the branch tracks.
func TestSubmodules_RelativeURLsStartFromTheRealRemote(t *testing.T) {
	origin := func(dir string) string { return strings.TrimSpace(sh(t, dir, "git config remote.origin.url")) }
	for name, c := range map[string]struct{ setup, want string }{
		"no remote":        {"", "source"},
		"origin":           {"git remote add origin https://h/me/real", "https://h/me/real"},
		"detached":         {"git remote add origin https://h/me/real; git checkout -q --detach", "https://h/me/real"},
		"another name":     {"git remote add up https://h/up/real; git config branch.main.remote up", "https://h/up/real"},
		"a fork as origin": {"git remote add origin https://h/me/real; git remote add up https://h/up/real; git config branch.main.remote up", "https://h/up/real"},
		"a local branch":   {"git remote add origin https://h/me/real; git config branch.main.remote .", "https://h/me/real"},
		"rewritten":        {"git remote add origin gh:me/real; git config url.https://h/.insteadOf gh:", "https://h/me/real"},
		"a relative path":  {"git remote add origin ../upstream", "source"},
	} {
		src := withSubmodules(t)
		sh(t, src, c.setup+"\n:")
		s := open(t, src)
		if c.want == "source" {
			c.want = src
		}
		if got := origin(s.Dir); got != c.want {
			t.Errorf("%s: origin = %q, want %q", name, got, c.want)
		}
		if got, want := origin(filepath.Join(s.Dir, "mod")), origin(filepath.Join(src, "mod")); got != want {
			t.Errorf("%s: origin of mod = %q, want %q", name, got, want)
		}
	}
	// Without submodules nothing needs the remote, and a check that pushes
	// had better not reach it.
	src := repo(t)
	sh(t, src, "git remote add origin https://h/me/real")
	if got := origin(open(t, src).Dir); got != src {
		t.Errorf("no submodules: origin = %q", got)
	}
}

func TestSubmodules_ConfigWithSeveralValues(t *testing.T) {
	src := withSubmodules(t)
	sh(t, src, "git config --add submodule.active mod; git config --add submodule.active other")
	if got := sh(t, open(t, src).Dir, "git config --get-all submodule.active"); got != "mod\nother\n" {
		t.Errorf("submodule.active = %q", got)
	}
}

func TestSubmodules_HeadStaysDetachedOrNot(t *testing.T) {
	src := withSubmodules(t)
	head := func(dir string) string { return sh(t, dir, "git symbolic-ref -q HEAD || git rev-parse HEAD") }
	sh(t, src, "git -C mod checkout -q --detach; git -C mod/inner checkout -q main")
	s := open(t, src)
	for _, d := range []string{".", "mod", "mod/inner"} {
		if got, want := head(filepath.Join(s.Dir, d)), head(filepath.Join(src, d)); got != want {
			t.Errorf("%s: HEAD = %q, want %q", d, got, want)
		}
	}
}

// Lix takes a clean submodule from .git/modules, so a commit that was never
// pushed is fine in the source and has to be in the copy.
func TestSubmodules_UsualLayout(t *testing.T) {
	s := open(t, withSubmodules(t))
	for _, d := range []string{"mod", "mod/modules/inner"} {
		if missing(s.Dir, ".git", "modules", d, "HEAD") {
			t.Errorf(".git/modules/%s is missing", d)
		}
	}
	// Without an entry in .gitmodules it has no place there.
	src := withSubmodules(t)
	sh(t, src, "git rm -q --cached .gitmodules; rm .gitmodules")
	if s := open(t, src); missing(s.Dir, "mod", "m") {
		t.Error("mod is missing")
	}
}

func TestSubmodules_DirectoryDeleted(t *testing.T) {
	src := withSubmodules(t)
	sh(t, src, "rm -rf mod")
	s := open(t, src)
	if !slices.Equal(s.Absent, []string{"mod"}) {
		t.Errorf("Absent = %v", s.Absent)
	}
	write(t, "x", s.Dir, "mod", "gen")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if written, err := s.WriteBack(); err != nil || len(written) != 0 || !missing(src, "mod") {
		t.Errorf("written = %v, %v", written, err)
	}
}

func TestSubmodules_OwnLockFile(t *testing.T) {
	src := withSubmodules(t)
	sh(t, src, "echo theirs >mod/flake.lock; git -C mod add flake.lock; git -C mod commit -qm l; git add mod; git commit -qm l")
	s := open(t, src)
	write(t, "{new}", s.Dir, "flake.lock")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if written, err := s.WriteBack(); err != nil || !slices.Equal(written, []string{"flake.lock"}) || read(t, src, "mod", "flake.lock") != "theirs\n" {
		t.Errorf("written = %v, %v", written, err)
	}
}

func TestSubmodules_ACheckThatBreaksOne(t *testing.T) {
	src := withSubmodules(t)
	before := view(t, src)
	s := open(t, src)
	sh(t, s.Dir, "rm -rf mod/.git; echo x >mod/m; echo x >mod/new")
	if err := s.Save(); err == nil {
		t.Error("Save accepted it")
	}
	if err := s.Restore(); err == nil {
		t.Error("Restore claims to have repaired it")
	}
	if _, err := s.WriteBack(); err == nil || view(t, src) != before || !missing(src, "mod", "new") {
		t.Errorf("WriteBack: %v, source:\n%s", err, view(t, src))
	}
}

func TestSubmodules_MergeConflict(t *testing.T) {
	src := withSubmodules(t)
	sh(t, src, `
		c() { echo $1 >mod/m; git -C mod commit -qam $1; git add mod; git commit -qm $1; }
		c ours; git checkout -q -b other HEAD~1; git -C mod checkout -q HEAD~1; c theirs; git merge -q main || :`)
	if got := read(t, open(t, src).Dir, "mod", "m"); got != "theirs\n" {
		t.Errorf("mod/m = %q, want what is checked out", got)
	}
}

func TestSubmodules_SymlinkedDirectoryInside(t *testing.T) {
	src := withSubmodules(t)
	sh(t, src, "mkdir mod/d ../out; echo 1 >mod/d/f; git -C mod add d; git -C mod commit -qm d; rm -r mod/d; echo secret >../out/f; ln -s \"$PWD/../out\" mod/d")
	s := open(t, src)
	if info, err := os.Lstat(filepath.Join(s.Dir, "mod", "d")); err == nil && info.IsDir() {
		t.Error("followed a symlink out of the submodule")
	}
}

func TestSubmodules_InAWorktreeAShallowCloneAndFromInside(t *testing.T) {
	src := withSubmodules(t)
	sh(t, src, `
		git() { command git -c protocol.file.allow=always "$@"; }
		git worktree add -q ../tree
		cd ../tree; git submodule --quiet update --init --recursive
		cd ..; git clone -q --depth 1 --recurse-submodules --shallow-submodules "file://$PWD/real" shallow`)
	for _, dir := range []string{"tree", "shallow"} {
		dir = filepath.Join(filepath.Dir(src), dir)
		if got, want := view(t, open(t, dir).Dir), view(t, dir); got != want {
			t.Errorf("%s: copy:\n%s\nsource:\n%s", dir, got, want)
		}
	}
	// A flake that lives in a submodule is a repository like any other.
	mod := filepath.Join(src, "mod")
	write(t, "m2", mod, "m")
	s, err := New(context.Background(), mod)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	write(t, "m3", s.Dir, "m")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteBack(); err != nil || read(t, mod, "m") != "m3" {
		t.Errorf("m = %q, %v", read(t, mod, "m"), err)
	}
}

func TestSubmodules_ACheckMayFetchAnAbsentOne(t *testing.T) {
	src := withSubmodules(t)
	sh(t, src, "git submodule --quiet deinit -f mod")
	s := open(t, src)
	sh(t, s.Dir, "git -c protocol.file.allow=always submodule --quiet update --init")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if written, err := s.WriteBack(); err != nil || len(written) != 0 {
		t.Errorf("written = %v, %v", written, err)
	}
	if _, err := os.Stat(filepath.Join(src, "mod", "m")); err == nil {
		t.Error("wrote into the submodule")
	}
}
