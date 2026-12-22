package nixexec

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDryRunArgs_FlakeConfigIsOptIn(t *testing.T) {
	got := strings.Join(dryRunArgs(DryRunOptions{Toplevel: ".#x"}), " ")
	if want := "build .#x --dry-run --no-write-lock-file --option narinfo-cache-positive-ttl 3600 --option narinfo-cache-negative-ttl 0 --log-format raw --option eval-cache false"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if args := dryRunArgs(DryRunOptions{Toplevel: ".#x", AcceptFlakeConfig: true}); !slices.Contains(args, "--accept-flake-config") {
		t.Fatalf("args = %v, want --accept-flake-config", args)
	}
}

func TestDryRunArgs_OverrideBeatsAcceptedFlakeConfig(t *testing.T) {
	// nix takes the last assignment, so the override must follow the flag.
	args := dryRunArgs(DryRunOptions{
		Toplevel: ".#x", AcceptFlakeConfig: true, Store: "/tmp/s",
		SubstitutersOverride: []string{"https://a", "https://b"},
		ExtraArgs:            []string{"--override-input", "nixpkgs", "x"},
	})
	want := "build .#x --dry-run --accept-flake-config --no-write-lock-file --option narinfo-cache-positive-ttl 3600 --option narinfo-cache-negative-ttl 0 --store /tmp/s" +
		" --option accept-flake-config false --option substituters https://a https://b --override-input nixpkgs x --log-format raw --option eval-cache false"
	if got := strings.Join(args, " "); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if i := slices.Index(args, "substituters"); args[i+1] != "https://a https://b" {
		t.Fatalf("substituters must be one argument, got %q", args[i+1])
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
