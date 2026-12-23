package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/phycoforce/flake-gate/internal/cachetest"
	"github.com/phycoforce/flake-gate/internal/policy"
)

// missing is a policy with a cache that has nothing.
func missing(t *testing.T, more string) string {
	t.Helper()
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cachetest.Answer(w, r, cachetest.Nothing) }))
	t.Cleanup(cache.Close)
	return `{"toplevel": ".#x", "substituters": ["` + cache.URL + `"], "hydra": {"maxLookups": 0}` + more + `}`
}

func TestCheck_ABaselineThatCannotBeWritten(t *testing.T) {
	// Waiting does not help, so --wait must not try.
	p := newProgram(t, planOne, missing(t, `, "baseline": "gone/baseline.txt"`), "check", "--write-baseline", "--wait", "1h", "--json", "result.json")
	p.Run()
	if p.ProcessState.ExitCode() != 2 || !strings.Contains(p.said.String(), "the baseline was not written: open gone/baseline.txt: no such file or directory\n   make sure that this file can be written") || p.wrote.Len() > 0 {
		t.Errorf("ended with %v, said\n%s%s", p.ProcessState, &p.said, &p.wrote)
	}
	result := slurp(filepath.Join(p.dir, "result.json"))
	for _, want := range []string{`"verdict": "cannot-judge"`, `"exitCode": 2`, `"permanent": true`, `"reason": "the baseline was not written: `} {
		if !strings.Contains(result, want) {
			t.Errorf("no %s in\n%s", want, result)
		}
	}
}

// Otherwise a name that was cut off would stay, and could be another package.
func TestWriteBaselineFile_AFullDiskKeepsTheOldOne(t *testing.T) {
	defer func(f func(string, string) error) { writeText = f }(writeText)
	pol, err := policy.Policy{Toplevel: ".#x"}.Compile()
	if err != nil {
		t.Fatal(err)
	}
	const old = "chromium-unwrapped\n"
	for _, full := range []int{1, 2} { // how many times the disk is full
		file := filepath.Join(t.TempDir(), "baseline.txt")
		if err := os.WriteFile(file, []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
		left := full
		writeText = func(path, text string) error {
			if left--; left < 0 {
				return os.WriteFile(path, []byte(text), 0o644)
			}
			return errors.Join(os.WriteFile(path, []byte(text[:8]), 0o644), errors.New("disk full"))
		}
		err := writeBaselineFile(file, old, []string{"foo"}, pol, "abc")
		if err == nil || strings.Contains(err.Error(), "not complete") != (full == 2) {
			t.Errorf("full %d times: err = %v", full, err)
		}
		if got := slurp(file); (got == old) != (full == 1) {
			t.Errorf("full %d times: left %q", full, got)
		}
	}
}

// The old text was empty, but so is a file that is not there.
func TestWriteBaselineFile_AFullDiskLeavesNoNewFile(t *testing.T) {
	defer func(f func(string, string) error) { writeText = f }(writeText)
	writeText = func(path, text string) error {
		return errors.Join(os.WriteFile(path, []byte(text[:8]), 0o644), errors.New("disk full"))
	}
	pol, err := policy.Policy{Toplevel: ".#x"}.Compile()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "baseline.txt")
	if err := writeBaselineFile(file, "", []string{"foo"}, pol, "abc"); err == nil {
		t.Error("no error")
	}
	if _, err := os.Stat(file); err == nil {
		t.Errorf("left %q", slurp(file))
	}
	link := file + ".link"
	if err := os.Symlink("baseline.txt", link); err != nil {
		t.Fatal(err)
	}
	if err := writeBaselineFile(link, "", []string{"foo"}, pol, "abc"); err == nil {
		t.Error("no error")
	}
	if _, err := os.Lstat(link); err != nil {
		t.Error("the link is gone")
	}
	if _, err := os.Stat(file); err == nil {
		t.Errorf("left %q behind the link", slurp(file))
	}
}

func TestCheck_SaysThatThereIsNothingToMeasure(t *testing.T) {
	p := newProgram(t, `[ "$1" != build ] || exit 0`+saysConfig+`exit 1`, missing(t, ""), "check", "--write-baseline", "--wait", "1h")
	p.Run()
	if p.ProcessState.ExitCode() != 2 || p.wrote.Len() > 0 || !strings.Contains(p.said.String(), "no baseline was written, because everything is built on this machine\n   add --cold") || slurp(filepath.Join(p.dir, "flake-gate-baseline.txt")) != "" {
		t.Errorf("ended with %v, said\n%s", p.ProcessState, &p.said)
	}
}

func TestCheck_InASubdirectory(t *testing.T) {
	const lock = `{"nodes":{"n":{"locked":{"rev":"0123456789abcdef","lastModified":1},"original":{"type":"github","owner":"NixOS","repo":"nixpkgs","ref":"nixos-x"}},"root":{"inputs":{"nixpkgs":"n"}}}}`
	elsewhere := t.TempDir()
	for name, c := range map[string]struct {
		toplevel, in string
		args         []string
		root         bool // the files beside flake.nix are the ones that count
		policy       string
	}{
		"below the flake":           {".#x", "hosts/a", []string{"--policy", "../../policy.json"}, true, "policy.json"},
		"--repo":                    {".#x", ".", []string{"--repo", "hosts/a", "--policy", "policy.json"}, true, "policy.json"},
		"a policy of its own":       {".#x", "hosts/a", []string{"--policy", "own.json"}, true, "hosts/a/own.json"},
		"behind a symlink":          {".#x", elsewhere + "/link", []string{"--policy", "../../policy.json"}, true, "policy.json"},
		"--repo behind a symlink":   {".#x", elsewhere, []string{"--repo", "link", "--policy", "link/own.json"}, true, "hosts/a/own.json"},
		"--repo back up a symlink":  {".#x", elsewhere, []string{"--repo", "link/../..", "--policy", "link/own.json"}, true, "hosts/a/own.json"},
		"--policy up a symlink":     {".#x", elsewhere, []string{"--repo", "link", "--policy", "link/../../policy.json"}, true, "policy.json"},
		"--repo is the flake":       {".#x", "..", []string{"--repo", "FLAKE", "--policy", "FLAKE/policy.json"}, true, "policy.json"},
		"--repo is empty":           {".#x", "hosts/a", []string{"--repo", "", "--policy", "own.json"}, true, "hosts/a/own.json"},
		"the toplevel is not above": {"path:/f#x", "hosts/a", []string{"--policy", "../../policy.json"}, false, "../../policy.json"},
		"in the flake's own folder": {".#x", ".", []string{"--policy", "policy.json"}, true, "policy.json"},
	} {
		p := newProgram(t, `[ -z "$EMPTY" ] || exit 0`+planOne, "", "check")
		sub := filepath.Join(p.dir, "hosts", "a")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		os.Remove(filepath.Join(elsewhere, "link"))
		if err := os.Symlink(sub, filepath.Join(elsewhere, "link")); err != nil {
			t.Fatal(err)
		}
		rules := strings.Replace(missing(t, ""), ".#x", c.toplevel, 1)
		for file, data := range map[string]string{"policy.json": rules, "hosts/a/own.json": rules, "flake.lock": lock} {
			if err := os.WriteFile(filepath.Join(p.dir, file), []byte(data), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for i := range c.args {
			c.args[i] = strings.Replace(c.args[i], "FLAKE", filepath.Base(p.dir), 1)
		}
		in := c.in
		if !filepath.IsAbs(in) {
			in = filepath.Join(p.dir, in)
		}
		run := func(more ...string) (int, string) {
			q := *p.Cmd
			q.Args = append(append([]string{q.Args[0], "check"}, c.args...), more...)
			q.Dir, q.Stdout, q.Stderr = in, nil, nil
			q.Env = append(q.Env, "EMPTY="+os.Getenv("EMPTY"), "PWD="+in) // as a shell sets it, symlinks and all
			said, _ := q.CombinedOutput()
			return q.ProcessState.ExitCode(), string(said)
		}

		beside, below := filepath.Join(p.dir, "flake-gate-baseline.txt"), filepath.Join(sub, "flake-gate-baseline.txt")
		if !c.root {
			beside, below = below, beside
		}
		if err := os.WriteFile(beside, []byte("old\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if code, said := run(); code != 1 || !strings.Contains(said, "not in flake-gate-baseline.txt") || c.root && !strings.Contains(said, "VIOLATION: some-pkg") {
			t.Errorf("%s: exit %d, want the baseline read and one violation:\n%s", name, code, said)
		}
		if code, said := run("--write-baseline"); code != 0 {
			t.Errorf("%s: exit %d:\n%s", name, code, said)
		}
		got := slurp(beside)
		if !strings.HasSuffix(got, "\nold\nsome-pkg\n") || slurp(below) != "" {
			t.Errorf("%s: wrote\n%s\nand elsewhere\n%s", name, got, slurp(below))
		}
		if !strings.Contains(got, " check --policy "+c.policy+" --write-baseline --cold\n") || c.root != strings.Contains(got, " against 0123456789ab.") {
			t.Errorf("%s: want the policy as %s in\n%s", name, c.policy, got)
		}
		if code, said := run(); code != 0 {
			t.Errorf("%s: exit %d with the package in the baseline:\n%s", name, code, said)
		}
		t.Setenv("EMPTY", "1")
		if _, said := run(); c.root && !strings.Contains(said, "--override-input nixpkgs github:NixOS/nixpkgs/nixos-x)") {
			t.Errorf("%s: want the branch from flake.lock in\n%s", name, said)
		}
		t.Setenv("EMPTY", "")
	}
}
