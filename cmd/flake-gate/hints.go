package main

import (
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
	command := "flake-gate"
	builtIn := policyFlag == "" && strings.HasPrefix(os.Getenv("FLAKE_GATE_POLICY"), "/nix/store/")
	switch found, err := exec.LookPath("flake-gate"); {
	case builtIn && !(err == nil && sameDir(found, os.Args[0])): // the one on PATH has no policy, or another
		flake := "."
		if abs, err := filepath.Abs(repo); err == nil && repo != "." {
			flake = abs // a bare name would be looked up in the registry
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
	return command
}

// sameDir compares what is behind a link on PATH with the running program,
// whose wrappers keep the directory but not the name.
func sameDir(found, self string) bool {
	real, err := filepath.EvalSymlinks(found)
	return err == nil && filepath.Dir(real) == filepath.Dir(self)
}

var plainWord = regexp.MustCompile(`^[a-zA-Z0-9_./:=@%+,#-]+$`)

// quote makes a word safe to paste into a shell.
func quote(word string) string {
	if plainWord.MatchString(word) {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}
