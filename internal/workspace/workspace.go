// Package workspace gives the updater a disposable copy of a flake's git
// working tree, so no candidate ever touches the real one.
package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Scratch is a clone carrying the source's tracked files exactly as they are
// on disk, uncommitted changes and submodules included.
type Scratch struct {
	// Dir is the flake's directory inside the copy.
	Dir string
	// Absent are the submodules that are not checked out in the source.
	Absent []string

	ctx         context.Context
	source      string // the real repository's top level
	tmp, clone  string
	start, good string // git tree ids
	copied      map[string][sha256.Size]byte
	submodules  []submodule // the ones checked out, inner before outer
	running     *os.File    // holds the lock against a second update
}

// submodule is what a submodule of the copy has to stay like: the real one is
// never written to.
type submodule struct{ path, head, tree string }

// New copies the git repository around flakeDir.
func New(ctx context.Context, flakeDir string) (*Scratch, error) {
	top, err := git(ctx, flakeDir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("%s is not in a git repository: %w", flakeDir, err)
	}
	prefix, err := git(ctx, flakeDir, "rev-parse", "--show-prefix")
	if err != nil {
		return nil, err
	}
	gitDir, err := git(ctx, flakeDir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	running, err := lockRepo(line(gitDir))
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "flake-update.*")
	if err == nil {
		tmp, err = filepath.Abs(tmp) // TMPDIR may be relative; git runs elsewhere
	}
	if err != nil {
		running.Close()
		return nil, err
	}
	s := &Scratch{
		ctx: ctx, source: line(top), tmp: tmp, clone: filepath.Join(tmp, "repo"),
		copied: map[string][sha256.Size]byte{}, running: running,
	}
	s.Dir = filepath.Join(s.clone, filepath.FromSlash(line(prefix)))
	if err := s.fill(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Scratch) fill() error {
	if err := s.copyRepo("."); err != nil {
		return err
	}
	var err error
	if s.start, err = s.tree(); err != nil {
		return err
	}
	s.good = s.start
	return nil
}

// copyRepo copies the repository at a path below source, "." for source
// itself, and the submodules checked out in it.
func (s *Scratch) copyRepo(at string) error {
	source, clone := filepath.Join(s.source, at), filepath.Join(s.clone, at)
	// A clone, not a bare copy: a flake may read its own rev.
	if _, err := git(s.ctx, source, "clone", "--quiet", "--no-checkout", "--origin", "origin", source, clone); err != nil {
		return err
	}
	if _, err := git(s.ctx, source, "symbolic-ref", "--quiet", "HEAD"); err != nil {
		// Detached, but clone picks a branch if one is at the same commit.
		head, err := git(s.ctx, source, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if _, err := gitIn(s.ctx, clone, "update-ref", "--no-deref", "HEAD", line(head)); err != nil {
			return err
		}
	}
	out, err := git(s.ctx, source, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	seen, submodules := map[string]bool{}, false
	for _, entry := range nulls(out) {
		info, name, _ := strings.Cut(entry, "\t")
		if seen[name] { // one entry per side of a merge conflict
			continue
		}
		seen[name] = true
		if linked, err := behindSymlink(source, name); err != nil {
			return err
		} else if linked {
			continue
		}
		if commit, ok := strings.CutPrefix(info, "160000 "); ok {
			submodules = true
			if there, err := os.Lstat(filepath.Join(source, name)); gone(err) || err == nil && there.IsDir() {
				commit, _, _ = strings.Cut(commit, " ")
				if err := s.copySubmodule(at, name, commit); err != nil {
					return err
				}
				continue
			} // else replaced by a file
		}
		sum, err := copyFile(filepath.Join(source, name), filepath.Join(clone, name))
		if gone(err) || errors.Is(err, errNotAFile) {
			continue // deleted, or replaced by a directory
		}
		if err != nil {
			return err
		}
		if at == "." { // the only files WriteBack may touch
			s.copied[name] = sum
		}
	}
	if submodules {
		if err := copySubmoduleConfig(s.ctx, source, clone); err != nil {
			return err
		}
	}
	// --force: a tracked file may match .gitignore.
	if _, err = gitIn(s.ctx, clone, "add", "--all", "--force"); err != nil {
		return err
	}
	if submodules {
		// Lix looks for them in .git/modules before it asks their URL. It is
		// fine for one to stay where it is, as those without a URL do.
		_, _ = git(s.ctx, clone, "submodule", "--quiet", "absorbgitdirs")
	}
	return nil
}

// copySubmodule copies the submodule name of the repository at a path below
// source. commit is the one recorded there; staging replaces it with the one
// checked out, which is what nix reads.
func (s *Scratch) copySubmodule(at, name, commit string) error {
	path := filepath.Join(at, name)
	_, err := os.Lstat(filepath.Join(s.source, path, ".git"))
	switch {
	case err == nil:
		if err := s.copyRepo(path); err != nil {
			return err
		}
		m := submodule{path: path}
		if m.head, m.tree, err = s.stateOf(path); err != nil {
			return err
		}
		s.submodules = append(s.submodules, m)
	case gone(err):
		s.Absent = append(s.Absent, path)
		if err := os.MkdirAll(filepath.Join(s.clone, path), 0o755); err != nil {
			return err
		}
	default:
		return err
	}
	_, err = gitIn(s.ctx, filepath.Join(s.clone, at), "update-index", "--add", "--cacheinfo", "160000,"+commit+","+name)
	return err
}

// copySubmoduleConfig carries over what git and nix resolve submodules with:
// which ones are in use, and the remote a relative URL starts from. That is
// the one the branch tracks, else origin.
func copySubmoduleConfig(ctx context.Context, source, clone string) error {
	out, err := git(ctx, source, "config", "--local", "--null", "--list")
	if err != nil {
		return err
	}
	branch, _ := git(ctx, source, "symbolic-ref", "--quiet", "--short", "HEAD") // fails if detached
	remote := "origin"
	for _, entry := range nulls(out) {
		key, value, ok := strings.Cut(entry, "\n")
		if !ok { // a key without "=" is a yes
			value = "true"
		}
		if strings.HasPrefix(key, "submodule.") {
			if _, err := gitIn(ctx, clone, "config", "--add", key, value); err != nil {
				return err
			}
		}
		if key == "branch."+line(branch)+".remote" && value != "." {
			remote = value
		}
	}
	if _, err := git(ctx, source, "config", "remote."+remote+".url"); err != nil {
		return nil // no remote: relative to the source, where the clone came from
	}
	url, err := git(ctx, source, "ls-remote", "--get-url", remote) // applies insteadOf
	if err != nil || strings.HasPrefix(string(url), ".") {
		return err
	}
	_, err = gitIn(ctx, clone, "config", "remote.origin.url", line(url))
	return err
}

// stateOf stages everything in the submodule at path, and returns its HEAD
// and the tree.
func (s *Scratch) stateOf(path string) (head, tree string, err error) {
	dir := filepath.Join(s.clone, path)
	if _, err := gitIn(s.ctx, dir, "add", "--all"); err != nil {
		return "", "", err
	}
	out, err := gitIn(s.ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", "", err
	}
	head = line(out)
	out, err = gitIn(s.ctx, dir, "write-tree")
	return head, line(out), err
}

// Close deletes the copy.
func (s *Scratch) Close() {
	_ = os.RemoveAll(s.tmp)
	_ = s.running.Close()
}

// Save makes the current contents the state Restore returns to.
func (s *Scratch) Save() error {
	for _, m := range s.submodules {
		head, tree, err := s.stateOf(m.path)
		if err != nil {
			return err
		}
		if head != m.head || tree != m.tree {
			return fmt.Errorf("a check changed the submodule %s, and an update cannot write to submodules", m.path)
		}
	}
	tree, err := s.stage()
	if err != nil {
		return err
	}
	s.good = tree
	return nil
}

// State identifies the contents Save would keep. It changes with any of them.
// The index stays as it is, for checks that look at git diff.
func (s *Scratch) State() (string, error) {
	index := filepath.Join(s.tmp, "index")
	if err := os.Remove(index); err != nil && !gone(err) {
		return "", err
	}
	original := filepath.Join(s.clone, ".git", "index")
	info, err := os.Stat(original)
	if err != nil {
		return "", err
	}
	if _, err := copyFile(original, index); err != nil {
		return "", err
	}
	if err := keepAge(index, info); err != nil {
		return "", err
	}
	return s.stage("GIT_INDEX_FILE=" + index)
}

// Staged runs f with new files visible to nix, which only sees what git knows.
// The index is then as it was, for checks that look at git diff.
func (s *Scratch) Staged(f func()) error {
	index := filepath.Join(s.clone, ".git", "index")
	info, err := os.Stat(index)
	if err != nil {
		return err
	}
	before, err := os.ReadFile(index)
	if err != nil {
		return err
	}
	if _, err := s.stage(); err != nil {
		return err
	}
	f()
	if err := os.WriteFile(index, before, 0o644); err != nil {
		return err
	}
	return keepAge(index, info)
}

// keepAge matters to git: it only looks into a file whose time and size are
// unchanged if the index is no younger than that file.
func keepAge(index string, was fs.FileInfo) error {
	return os.Chtimes(index, was.ModTime(), was.ModTime())
}

func (s *Scratch) stage(env ...string) (string, error) {
	at := []string{"--git-dir=" + filepath.Join(s.clone, ".git"), "--work-tree=" + s.clone}
	if _, err := gitEnv(s.ctx, env, s.clone, append(at, "add", "--all")...); err != nil {
		return "", err
	}
	out, err := gitEnv(s.ctx, env, s.clone, append(at, "write-tree")...)
	return line(out), err
}

// Restore drops everything since the last Save.
func (s *Scratch) Restore() error {
	for _, m := range s.submodules {
		if err := s.restoreSubmodule(m); err != nil {
			return err
		}
	}
	// Staged first: read-tree leaves a file alone when only the work tree differs.
	if _, err := s.git("add", "--all"); err != nil {
		return err
	}
	_, err := s.git("read-tree", "--reset", "-u", "--no-recurse-submodules", s.good)
	return err
}

func (s *Scratch) restoreSubmodule(m submodule) error {
	dir := filepath.Join(s.clone, m.path)
	if head, tree, err := s.stateOf(m.path); err != nil || head == m.head && tree == m.tree {
		return err
	}
	if _, err := gitIn(s.ctx, dir, "read-tree", "--reset", "-u", "--no-recurse-submodules", m.tree); err != nil {
		return err
	}
	_, err := gitIn(s.ctx, dir, "update-ref", "--no-deref", "HEAD", m.head)
	return err
}

func (s *Scratch) tree() (string, error) {
	out, err := s.git("write-tree")
	return line(out), err
}

// Original returns a file of the flake as it was before any Save.
func (s *Scratch) Original(name string) ([]byte, error) {
	rel, err := filepath.Rel(s.clone, filepath.Join(s.Dir, name))
	if err != nil {
		return nil, err
	}
	return s.git("cat-file", "blob", s.start+":"+filepath.ToSlash(rel))
}

// WriteBack copies the files that differ between the original and the last
// Save into the real repository: all of them, or none if one changed there in
// the meantime or cannot be written.
func (s *Scratch) WriteBack() ([]string, error) {
	if err := s.Restore(); err != nil {
		return nil, err
	}
	out, err := s.git("diff", "--name-only", "--no-renames", "-z", s.start, s.good)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, name := range nulls(out) {
		same, err := s.unchanged(name)
		if err != nil {
			return nil, fmt.Errorf("%w; nothing was written", err)
		}
		if !same {
			names = append(names, name)
		}
	}

	// Everything is staged beside its target first, so a full disk or a
	// permission error comes before the first replacement.
	staged := map[string]string{}
	defer func() {
		for _, tmp := range staged {
			_ = os.Remove(tmp) // gone already unless something failed
		}
	}()
	for _, name := range names {
		tmp, err := stage(filepath.Join(s.clone, name), filepath.Join(s.source, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted by the candidate
		}
		if err != nil {
			return nil, fmt.Errorf("%w; nothing was written", err)
		}
		staged[name] = tmp
	}
	var undo []func()
	for _, name := range names {
		target := filepath.Join(s.source, name)
		old, err := backup(target)
		if err == nil {
			if tmp, ok := staged[name]; ok {
				err = os.Rename(tmp, target)
			} else {
				err = os.Remove(target)
			}
		}
		if err != nil {
			_ = os.Remove(old)
			for _, f := range slices.Backward(undo) {
				f()
			}
			return nil, fmt.Errorf("%w; nothing was written", err)
		}
		if old == "" {
			undo = append(undo, func() { _ = os.Remove(target) })
		} else {
			defer os.Remove(old)
			undo = append(undo, func() { _ = os.Rename(old, target) })
		}
	}
	return names, nil
}

// backup keeps a second name for target beside it, "" if there is no target.
func backup(target string) (string, error) {
	if _, err := os.Lstat(target); gone(err) {
		return "", nil
	}
	dir, err := os.MkdirTemp(filepath.Dir(target), ".flake-update-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(dir)
	old := dir + ".old"
	if err := os.Link(target, old); err != nil { // not every filesystem has links
		if _, err := copyFile(target, old); err != nil {
			return "", err
		}
	}
	return old, nil
}

// unchanged refuses a file that is no longer what was copied, and reports
// whether the real one already has the new contents.
func (s *Scratch) unchanged(name string) (alreadyNew bool, err error) {
	if linked, err := behindSymlink(s.source, name); err != nil {
		return false, err
	} else if linked {
		return false, fmt.Errorf("%s is behind a symlinked directory", name)
	}
	was, tracked := s.copied[name]
	have, err := hashFile(filepath.Join(s.source, name))
	if gone(err) {
		if tracked {
			return false, fmt.Errorf("%s was deleted during the update", name)
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if want, err := hashFile(filepath.Join(s.clone, name)); err == nil && want == have {
		return true, nil
	}
	if !tracked {
		return false, fmt.Errorf("%s would overwrite an untracked file", name)
	}
	if have != was {
		return false, fmt.Errorf("%s changed during the update", name)
	}
	return false, nil
}

// lockRepo keeps two updates of one repository apart. It locks the git
// directory itself: a lock file made by root would shut its owner out.
func lockRepo(gitDir string) (*os.File, error) {
	f, err := os.Open(gitDir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("another update of this repository is running")
		}
		return nil, err
	}
	return f, nil
}

// behindSymlink reports whether a directory above name, inside top, is a
// symlink. git calls such a path deleted; following it would leave the
// repository.
func behindSymlink(top, name string) (bool, error) {
	for dir := filepath.Dir(name); dir != "."; dir = filepath.Dir(dir) {
		info, err := os.Lstat(filepath.Join(top, dir))
		if gone(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return true, nil
		}
	}
	return false, nil
}

// stage copies from into target's directory, ready to be renamed over it with
// target's mode and, for root, owner.
func stage(from, target string) (string, error) {
	if _, err := os.Lstat(from); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(filepath.Dir(target), ".flake-update-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	tmp := filepath.Join(dir, "new")
	if _, err := copyFile(from, tmp); err != nil {
		return "", err
	}
	if have, err := os.Lstat(target); err == nil && have.Mode().IsRegular() {
		if new, err := os.Lstat(tmp); err == nil && new.Mode().IsRegular() {
			if err := os.Chmod(tmp, have.Mode().Perm()); err != nil {
				return "", err
			}
		}
		if owner, ok := have.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
			if err := os.Lchown(tmp, int(owner.Uid), int(owner.Gid)); err != nil {
				return "", err
			}
		}
	}
	ready := dir + ".new"
	return ready, os.Rename(tmp, ready)
}

func (s *Scratch) git(args ...string) ([]byte, error) { return gitIn(s.ctx, s.clone, args...) }

// gitIn names the clone outright: discovery would walk up into whatever
// repository surrounds a damaged one.
func gitIn(ctx context.Context, clone string, args ...string) ([]byte, error) {
	return git(ctx, clone, append([]string{"--git-dir=" + filepath.Join(clone, ".git"), "--work-tree=" + clone}, args...)...)
}

func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return gitEnv(ctx, nil, dir, args...)
}

func gitEnv(ctx context.Context, env []string, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func line(out []byte) string { return strings.TrimSuffix(string(out), "\n") }

func nulls(out []byte) []string {
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 })
}

var errNotAFile = errors.New("not a file or symlink")

// gone reports that nothing is at a path, a parent that is now a file included.
func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// copyFile copies a regular file with its mode, or a symlink as a symlink.
func copyFile(from, to string) ([sha256.Size]byte, error) {
	var none [sha256.Size]byte
	data, info, err := readFile(from)
	if err != nil {
		return none, err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return none, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		err = os.Symlink(string(data), to)
	} else {
		err = os.WriteFile(to, data, info.Mode().Perm())
	}
	return sha256.Sum256(data), err
}

func hashFile(name string) ([sha256.Size]byte, error) {
	data, _, err := readFile(name)
	return sha256.Sum256(data), err
}

// readFile returns a file's contents, or a symlink's target.
func readFile(name string) ([]byte, fs.FileInfo, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(name)
		return []byte(target), info, err
	case info.Mode().IsRegular():
		data, err := os.ReadFile(name)
		return data, info, err
	default:
		return nil, nil, fmt.Errorf("%s: %w", name, errNotAFile)
	}
}
