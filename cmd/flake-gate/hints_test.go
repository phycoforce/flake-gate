package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckCommand(t *testing.T) {
	onPath := t.TempDir()
	if err := os.WriteFile(filepath.Join(onPath, "flake-gate"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	defer func(v string) { version = v }(version)
	defer func(args []string) { os.Args = args }(os.Args)
	const builtIn, elsewhere = "/nix/store/x-policy.json", "/nix/store/y-flake-gate/bin/.flake-gate-wrapped"
	for _, c := range []struct{ path, version, builtIn, self, policy, repo, want string }{
		{"", "1.2.3", "", elsewhere, "p.json", ".", "nix run github:phycoforce/flake-gate/v1.2.3 -- check --policy p.json"},
		{"", "1.2.3", "", elsewhere, "it's mine.json", "a b", `nix run github:phycoforce/flake-gate/v1.2.3 -- check --policy 'it'\''s mine.json' --repo 'a b'`},
		{"", "1.2.3", builtIn, elsewhere, "", ".", "nix run .#flake-gate -- check"},
		{"", "1.2.3", builtIn, elsewhere, "", "/my/flake", "nix run /my/flake#flake-gate -- check --repo /my/flake"},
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
