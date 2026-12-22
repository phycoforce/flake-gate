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
// on disk, uncommitted changes included.
type Scratch struct {
	// Dir is the flake's directory inside the copy.
	Dir string

	ctx         context.Context
	source      string // the real repository's top level
	tmp, clone  string
	start, good string // git tree ids
	copied      map[string][sha256.Size]byte
	running     *os.File // holds the lock against a second update
}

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
	// A clone, not a bare copy: a flake may read its own rev.
	if _, err := git(s.ctx, s.source, "clone", "--quiet", "--no-checkout", s.source, s.clone); err != nil {
		return err
	}
	out, err := git(s.ctx, s.source, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	for _, entry := range nulls(out) {
		info, name, _ := strings.Cut(entry, "\t")
		if strings.HasPrefix(info, "160000 ") {
			return fmt.Errorf("%s is a submodule, which updating does not support yet", name)
		}
		if _, done := s.copied[name]; done { // one entry per side of a merge conflict
			continue
		}
		if linked, err := behindSymlink(s.source, name); err != nil {
			return err
		} else if linked {
			continue
		}
		sum, err := copyFile(filepath.Join(s.source, name), filepath.Join(s.clone, name))
		if gone(err) || errors.Is(err, errNotAFile) {
			continue // deleted, or replaced by a directory
		}
		if err != nil {
			return err
		}
		s.copied[name] = sum
	}
	// --force: a tracked file may match .gitignore.
	if _, err := s.git("add", "--all", "--force"); err != nil {
		return err
	}
	if s.start, err = s.tree(); err != nil {
		return err
	}
	s.good = s.start
	return nil
}

// Close deletes the copy.
func (s *Scratch) Close() {
	_ = os.RemoveAll(s.tmp)
	_ = s.running.Close()
}

// Save makes the current contents the state Restore returns to.
func (s *Scratch) Save() error {
	if _, err := s.git("add", "--all"); err != nil {
		return err
	}
	tree, err := s.tree()
	if err != nil {
		return err
	}
	s.good = tree
	return nil
}

// Restore drops everything since the last Save.
func (s *Scratch) Restore() error {
	// Staged first: read-tree leaves a file alone when only the work tree differs.
	if _, err := s.git("add", "--all"); err != nil {
		return err
	}
	_, err := s.git("read-tree", "--reset", "-u", s.good)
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

// git names the clone outright: discovery would walk up into whatever
// repository surrounds a damaged one.
func (s *Scratch) git(args ...string) ([]byte, error) {
	return git(s.ctx, s.clone, append([]string{"--git-dir=" + filepath.Join(s.clone, ".git"), "--work-tree=" + s.clone}, args...)...)
}

func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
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
