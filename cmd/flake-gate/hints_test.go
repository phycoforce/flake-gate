package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckCommand(t *testing.T) {
	onPath, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(onPath, "flake-gate"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Mkdir(filepath.Join(onPath, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(onPath, "sub"), link); err != nil {
		t.Fatal(err)
	}
	odd := func(name string) string {
		dir := filepath.Join(onPath, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	oddLink := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(odd("q?m/sub"), oddLink); err != nil {
		t.Fatal(err)
	}
	defer func(v string) { version = v }(version)
	defer func(args []string) { os.Args = args }(os.Args)
	const builtIn, elsewhere = "/nix/store/x-policy.json", "/nix/store/y-flake-gate/bin/.flake-gate-wrapped"
	for _, c := range []struct{ path, version, builtIn, self, policy, repo, want string }{
		{"", "1.2.3", "", elsewhere, "p.json", ".", "nix run github:phycoforce/flake-gate/v1.2.3 -- check --policy p.json"},
		{"", "1.2.3", "", elsewhere, "it's mine.json", "a b", `nix run github:phycoforce/flake-gate/v1.2.3 -- check --policy 'it'\''s mine.json' --repo 'a b'`},
		{"", "1.2.3", builtIn, elsewhere, "", ".", "nix run .#flake-gate -- check"},
		{"", "1.2.3", builtIn, elsewhere, "", link + "/..", "nix run " + onPath + "#flake-gate -- check --repo " + link + "/.."},
		{"", "1.2.3", builtIn, elsewhere, "", onPath, "nix run " + onPath + "#flake-gate -- check --repo " + onPath},
		{"", "1.2.3", builtIn, elsewhere, "", odd("q?m"), "cd '" + onPath + "/q?m' && nix run .#flake-gate -- check"},
		{"", "1.2.3", builtIn, elsewhere, "", odd("h#h"), "cd " + onPath + "/h#h && nix run .#flake-gate -- check"},
		{"", "1.2.3", builtIn, elsewhere, "", odd("a^b"), "cd '" + onPath + "/a^b' && nix run .#flake-gate -- check"},
		{"", "1.2.3", builtIn, elsewhere, "", odd("my flake"), "cd '" + onPath + "/my flake' && nix run .#flake-gate -- check"},
		{"", "1.2.3", builtIn, elsewhere, "", odd("a@b"), "cd " + onPath + "/a@b && nix run .#flake-gate -- check"},
		{"", "1.2.3", builtIn, elsewhere, "", oddLink + "/..", "cd '" + onPath + "/q?m' && nix run .#flake-gate -- check"}, // a shell would leave the link
		{"", "1.2.3", builtIn, elsewhere, "", odd("a%b"), "cd " + onPath + "/a%b && nix run .#flake-gate -- check"},
		{onPath, "1.2.3", builtIn, onPath + "/.flake-gate-wrapped_", "", odd("q?m"), "flake-gate check --repo '" + onPath + "/q?m'"},
		{"", "1.2.3", builtIn, elsewhere, "p.json", ".", "nix run github:phycoforce/flake-gate/v1.2.3 -- check --policy p.json"},
		{onPath, "1.2.3", builtIn, elsewhere, "", ".", "nix run .#flake-gate -- check"},
		{onPath, "1.2.3", builtIn, onPath + "/.flake-gate-wrapped_", "", ".", "flake-gate check"},
		{onPath, "1.2.3", "", elsewhere, "p.json", ".", "flake-gate check --policy p.json"},
		{"", "", "", elsewhere, "p.json", ".", "flake-gate check --policy p.json"},
	} {
		os.Args = []string{c.self}
		t.Setenv("PATH", c.path)
		t.Setenv("FLAKE_GATE_POLICY", c.builtIn)
		version = c.version
		if got := checkCommand(c.policy, c.repo); got != c.want {
			t.Errorf("got  %s\nwant %s", got, c.want)
		}
	}
}

func TestSeenFrom(t *testing.T) {
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	if err := os.MkdirAll(filepath.Join(top, "hosts", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(top, "hosts", "a"), filepath.Join(elsewhere, "link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(elsewhere, "link"))
	for _, c := range [][3]string{
		{"../..", "../../p.json", "p.json"},
		{top, "../../p.json", "p.json"},
		{top, "p.json", "hosts/a/p.json"},
		{"../..", "/etc/p.json", "/etc/p.json"},
		{"../..", elsewhere + "/link/../p.json", elsewhere + "/link/../p.json"},
		{"../..", "", ""},
	} {
		if got := seenFrom(c[0], c[1]); got != c[2] {
			t.Errorf("seenFrom(%q, %q) = %q, want %q", c[0], c[1], got, c[2])
		}
	}
}
