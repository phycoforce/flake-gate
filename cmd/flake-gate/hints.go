package main

import (
	"cmp"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// version is set when nix builds the package.
var version string

// checkCommand is how to run check again the way this run was started, for the
// hints. A policy that is built in belongs to the flake's own package.
func checkCommand(policyFlag, repo string) string {
	command, start := "flake-gate", ""
	builtIn := policyFlag == "" && strings.HasPrefix(os.Getenv("FLAKE_GATE_POLICY"), "/nix/store/")
	switch found, err := exec.LookPath("flake-gate"); {
	case builtIn && !(err == nil && sameDir(found, os.Args[0])): // the one on PATH has no policy, or another
		flake := "."
		if abs, err := realPath(repo); err == nil && repo != "." {
			if plainPath.MatchString(abs) {
				flake = abs // a bare name would be looked up in the registry
			} else {
				start, repo = goTo(abs), "."
			}
		}
		command = "nix run " + quote(flake+"#flake-gate") + " --"
	case err != nil && version != "":
		command = "nix run github:phycoforce/flake-gate/v" + version + " --"
	}
	command += " check"
	if policyFlag != "" {
		command += " --policy " + quote(policyFlag)
	}
	if repo != "." {
		command += " --repo " + quote(repo)
	}
	return start + command
}

// goTo starts a command that has to run in dir.
func goTo(dir string) string {
	if dir == "." {
		return ""
	}
	return "cd " + quote(dir) + " && "
}

// seenFrom rewrites the path of a file for a command that is run in dir.
func seenFrom(dir, file string) string {
	if file == "" || filepath.IsAbs(file) {
		return file
	}
	from, err := realPath(dir)
	if err != nil {
		return file
	}
	parent, name := filepath.Split(file) // Dir would undo a symlink by its name
	to, err := realPath(parent)
	if err != nil {
		return file
	}
	if to, err = filepath.Rel(from, to); err != nil {
		return file
	}
	return filepath.Join(to, name)
}

// realPath is the absolute path of a directory without symlinks. filepath.Abs
// takes the parent of a symlink from its name, unlike nix and git.
func realPath(dir string) (string, error) {
	real, err := filepath.EvalSymlinks(cmp.Or(dir, "."))
	if err != nil || filepath.IsAbs(real) {
		return real, err
	}
	cwd, err := os.Readlink("/proc/self/cwd") // Getwd may answer with a symlink
	return filepath.Join(cwd, real), err
}

// sameDir compares what is behind a link on PATH with the running program,
// whose wrappers keep the directory but not the name.
func sameDir(found, self string) bool {
	real, err := filepath.EvalSymlinks(found)
	return err == nil && filepath.Dir(real) == filepath.Dir(self)
}

// plainPath is a directory that every version takes in an address. A "?" starts
// options, a "^" outputs, and Lix does not even take a space.
var plainPath = regexp.MustCompile(`^[a-zA-Z0-9_./+=,-]+$`)

var plainWord = regexp.MustCompile(`^[a-zA-Z0-9_./:=@%+,#-]+$`)

// quote makes a word safe to paste into a shell.
func quote(word string) string {
	if plainWord.MatchString(word) {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}
