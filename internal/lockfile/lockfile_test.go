package lockfile

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// writeLock writes a flake.lock where a node literally named "nixpkgs" is a
// DECOY (e.g. nix-cachyos-kernel's own pin) - root's real nixpkgs is a
// different node, reached only through root.inputs.nixpkgs. Any resolver
// that looks up l.Nodes["nixpkgs"] directly would silently use the decoy.
func writeLock(t *testing.T, lastModified int64, rev string) string {
	t.Helper()
	data := `{
  "nodes": {
    "root": {"inputs": {"nixpkgs": "nixpkgs_2"}},
    "nixpkgs": {"locked": {"lastModified": 1, "rev": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"}},
    "nixpkgs_2": {"locked": {"lastModified": ` + itoa(lastModified) + `, "rev": "` + rev + `"}}
  }
}`
	p := filepath.Join(t.TempDir(), "flake.lock")
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatalf("writing fixture: %v", err)
	}
	return p
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}

func TestRootNixpkgsAgeDays_ResolvesAliasNotLiteralName(t *testing.T) {
	fiveDaysAgo := time.Now().Add(-5 * 24 * time.Hour).Unix()
	p := writeLock(t, fiveDaysAgo, "cafecafecafecafecafecafecafecafecafecafe")
	age, ok := RootNixpkgsAgeDays(p)
	if !ok {
		t.Fatalf("expected ok=true")
	}
	if age != 5 {
		t.Fatalf("age = %d, want 5 (must resolve root.inputs.nixpkgs -> nixpkgs_2, never the decoy node literally named \"nixpkgs\")", age)
	}
}

func TestRootNixpkgsRev12_ResolvesAliasNotLiteralName(t *testing.T) {
	p := writeLock(t, time.Now().Unix(), "cafecafecafecafecafecafecafecafecafecafe")
	rev, err := RootNixpkgsRev12(p)
	if err != nil {
		t.Fatalf("RootNixpkgsRev12: %v", err)
	}
	if rev != "cafecafecafe" {
		t.Fatalf("rev = %q, want %q (12-char prefix of the ALIASED node's rev, not the decoy's)", rev, "cafecafecafe")
	}
}

func TestRootNixpkgsAgeDays_MissingFileIsBestEffort(t *testing.T) {
	_, ok := RootNixpkgsAgeDays(filepath.Join(t.TempDir(), "nope.lock"))
	if ok {
		t.Fatalf("expected ok=false for a missing flake.lock, never an error/panic")
	}
}

func TestRootNixpkgsAgeDays_MalformedLockIsBestEffort(t *testing.T) {
	p := filepath.Join(t.TempDir(), "flake.lock")
	os.WriteFile(p, []byte("{not json"), 0o644)
	if _, ok := RootNixpkgsAgeDays(p); ok {
		t.Fatalf("expected ok=false for malformed JSON")
	}
}

const twoNixpkgs = `{"root":"root","nodes":{
	"root":{"inputs":{"kernel":"kernel","nixpkgs":"nixpkgs_2","same":["nixpkgs"],"src":"src"}},
	"kernel":{"inputs":{"nixpkgs":"nixpkgs"},"locked":{"rev":"k1"}},
	"nixpkgs":{"locked":{"rev":"inner1"}},
	"nixpkgs_2":{"locked":{"rev":"n1"}},
	"src":{"locked":{"narHash":"sha256-s1"}}}}`

func TestPins(t *testing.T) {
	pins, err := Pins([]byte(twoNixpkgs))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"kernel": "k1", "nixpkgs": "n1", "src": "sha256-s1"} // "same" only follows
	if !maps.Equal(pins, want) {
		t.Fatalf("pins = %v, want %v", pins, want)
	}
	if _, err := Pins([]byte("{")); err == nil {
		t.Fatal("want an error for a malformed lock")
	}
}

func TestDiff(t *testing.T) {
	after := strings.NewReplacer(`"n1"`, `"n2"`, `"inner1"`, `"inner2"`, `"src":{"locked":{"narHash":"sha256-s1"}}`, `"extra":{"locked":{"rev":"e1"}}`).Replace(twoNixpkgs)
	got, err := Diff([]byte(twoNixpkgs), []byte(after))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-nixpkgs n1", "+nixpkgs n2", "-src sha256-s1", "+~extra e1", "-~nixpkgs inner1", "+~nixpkgs inner2"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	if same, err := Diff([]byte(twoNixpkgs), []byte(twoNixpkgs)); err != nil || len(same) != 0 {
		t.Fatalf("got %q, %v for identical locks", same, err)
	}
}
