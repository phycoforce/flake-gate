package policy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var realBlock = []BlockEntry{
	{Prefix: "linux-cachyos", Hint: "kernel-cache.example"},
	{Prefix: "nvidia-x11", Hint: "kernel-cache.example or own.example"},
	{Prefix: "mesa", Hint: "cache.nixos.org"},
	{Prefix: "niri", Hint: "cache.nixos.org"},
}

func mustCompile(t *testing.T) Compiled {
	t.Helper()
	p := Policy{
		Toplevel: ".#x", Substituters: []string{"https://cache.nixos.org"}, Block: realBlock,
	}
	c, err := p.Compile()
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	return c
}

func TestPnameOf(t *testing.T) {
	cases := map[string]string{
		"h1-firefox-unwrapped-130.0.1":      "firefox-unwrapped",
		"h1-niri-25.08":                     "niri",
		"h1-mesa":                           "mesa",
		"h1-unit-home-manager-demo.service": "unit-home-manager-demo.service",
	}
	for in, want := range cases {
		if got := PnameOf(in); got != want {
			t.Errorf("PnameOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPnameOf_KmodCollapseOntoKernelPname(t *testing.T) {
	// The d2bae36 defect: a kmod closure's full name collapses, under the
	// version strip, onto the kernel's OWN pname - exactly why
	// KmodClosureRE must run on the FULL name before PnameOf ever does.
	c := mustCompile(t)
	full := "h1-linux-cachyos-6.1.2-modules-shrunk"
	got := PnameOf(full)
	if got != "linux-cachyos" {
		t.Fatalf("PnameOf(%q) = %q, want %q (the collapse the carve-out guards against)", full, got, "linux-cachyos")
	}
	if _, blocked := MatchBlock(c.Block, got); !blocked {
		t.Fatalf("expected the collapsed pname %q to hit BLOCK (that's the bug being guarded against)", got)
	}
	if !c.KmodClosureRE.MatchString(full[len("h1-"):]) {
		t.Fatalf("KmodClosureRE must match the full kmod-closure name so the carve-out fires before the collapse")
	}
}

func TestKmodClosureRE_DoesNotMatchKernelItself(t *testing.T) {
	c := mustCompile(t)
	if c.KmodClosureRE.MatchString("linux-cachyos-6.1.2") {
		t.Fatalf("KmodClosureRE must not match the kernel derivation itself, only its modules closure")
	}
	for _, name := range []string{"linux-6.1-modules-extra", "foo-linux-6.1-modules"} {
		if c.KmodClosureRE.MatchString(name) {
			t.Errorf("KmodClosureRE matched %q", name)
		}
	}
}

func TestMatchBlock(t *testing.T) {
	c := mustCompile(t)
	if _, blocked := MatchBlock(c.Block, "niri"); !blocked {
		t.Fatalf("expected niri to hit BLOCK")
	}
	if _, blocked := MatchBlock(c.Block, "niri-unstable"); !blocked {
		t.Fatalf("expected a niri-prefixed pname to still hit BLOCK (prefix match, not exact)")
	}
	if hint, blocked := MatchBlock(c.Block, "totally-unrelated-package"); blocked {
		t.Fatalf("expected no BLOCK match, got %q", hint)
	}
	// nvidia-x11 is deliberately NOT a bare "nvidia" prefix.
	if hint, blocked := MatchBlock(c.Block, "nvidia-persistenced"); blocked {
		t.Fatalf("nvidia-persistenced must NOT hit BLOCK: got %q", hint)
	}
	if _, blocked := MatchBlock(c.Block, "nvidia-x11"); !blocked {
		t.Fatalf("expected nvidia-x11 to hit BLOCK")
	}
}

func TestConfigArtifactRE(t *testing.T) {
	c := mustCompile(t)
	matches := []string{
		"etc", "options.json", "home-configuration-reference-manpage",
		"home-manager-path", "unit-home-manager-demo.service", "nixos-system-host-26.11",
	}
	for _, m := range matches {
		if !c.ConfigArtifactRE.MatchString(m) {
			t.Errorf("ConfigArtifactRE did not match %q, want match", m)
		}
	}
	nonMatches := []string{
		"firefox-unwrapped", "niri", "linux-cachyos",
		// One per anchor.
		"iana-etc", "make-initrd-ng", "etcd", "lazy-options.json", "dconf", "security-wrappers", "foo-system-path",
	}
	for _, m := range nonMatches {
		if c.ConfigArtifactRE.MatchString(m) {
			t.Errorf("ConfigArtifactRE matched %q, want no match (a real package must never match)", m)
		}
	}
}

func TestLoad_MissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.json")); err == nil {
		t.Fatalf("expected an error for a missing policy file")
	}
}

func TestLoad_InvalidJSON(t *testing.T) {
	p := filepath.Join(t.TempDir(), "policy.json")
	os.WriteFile(p, []byte("{not json"), 0o644)
	if _, err := Load(p); err == nil {
		t.Fatalf("expected an error for invalid JSON")
	}
}

func TestLoad_MissingRequiredField(t *testing.T) {
	p := filepath.Join(t.TempDir(), "policy.json")
	data, _ := json.Marshal(map[string]any{"substituters": []string{"https://cache.nixos.org"}})
	os.WriteFile(p, data, 0o644)
	if _, err := Load(p); err == nil {
		t.Fatalf("expected an error for a policy missing \"toplevel\"")
	}
}

func TestLoad_AppliesDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "policy.json")
	os.WriteFile(p, []byte(`{"toplevel":".#x"}`), 0o644)
	c, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.MaxBuilds != 2000 || *c.MaxI686 != 25 {
		t.Fatalf("defaults not applied: MaxBuilds=%d MaxI686=%d", c.MaxBuilds, *c.MaxI686)
	}
	if c.Hydra.URL != "https://hydra.nixos.org" || c.Hydra.Jobset != "nixos/unstable" || *c.Hydra.MaxLookups != 10 {
		t.Fatalf("hydra defaults not applied: %+v", c.Hydra)
	}
	if len(c.Substituters) != 1 || c.Substituters[0] != "https://cache.nixos.org" {
		t.Fatalf("substituters default not applied: %v", c.Substituters)
	}
	if c.Baseline != "flake-gate-baseline.txt" {
		t.Fatalf("baseline default not applied: %q", c.Baseline)
	}
	if !c.ConfigArtifactRE.MatchString("etc") || !c.KmodClosureRE.MatchString("linux-6.18.68-modules-shrunk") {
		t.Fatalf("artifact pattern defaults not applied")
	}
	if c.AcceptFlakeConfig {
		t.Fatalf("acceptFlakeConfig must stay opt-in")
	}
}

func TestLoad_PolicyOverridesDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "policy.json")
	os.WriteFile(p, []byte(`{"toplevel":".#x","substituters":["https://cache.nixos.org"],
		"acceptFlakeConfig":true,"configArtifactRegex":"^only-this$","kmodClosureRegex":"^only-that$",
		"commands":{"hydraCheck":"just hydra"}}`), 0o644)
	c, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !c.AcceptFlakeConfig || c.ConfigArtifactRE.MatchString("etc") || c.KmodClosureRE.MatchString("linux-6.18.68-modules") {
		t.Fatalf("policy values not honoured: %+v", c.Policy)
	}
	if c = c.WithCommands("gate check", ""); c.Commands.HydraCheck != "just hydra" || c.Commands.WriteBaseline != "gate check --write-baseline --cold" {
		t.Fatalf("commands must default one by one: %+v", c.Commands)
	}
}

func TestLoad_BadRegex(t *testing.T) {
	p := filepath.Join(t.TempDir(), "policy.json")
	os.WriteFile(p, []byte(`{"toplevel":".#x","substituters":["https://cache.nixos.org"],"kmodClosureRegex":"("}`), 0o644)
	if _, err := Load(p); err == nil {
		t.Fatalf("expected an error for an invalid regex")
	}
}

func TestResolvePath(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	if _, err := ResolvePath("", getenv); err == nil {
		t.Fatalf("expected an error when neither --policy nor $FLAKE_GATE_POLICY is set")
	}
	if got, err := ResolvePath("/explicit.json", getenv); err != nil || got != "/explicit.json" {
		t.Fatalf("got %q, %v, want /explicit.json flag to win", got, err)
	}
	env["FLAKE_GATE_POLICY"] = "/from-env.json"
	if got, err := ResolvePath("", getenv); err != nil || got != "/from-env.json" {
		t.Fatalf("got %q, %v, want env fallback", got, err)
	}
}

func TestApplyEnv_OverridesAndRejectsBadInt(t *testing.T) {
	c := mustCompile(t)
	env := map[string]string{"FLAKE_GATE_MAX_BUILDS": "5", "FLAKE_GATE_TOPLEVEL": ".#overridden"}
	getenv := func(k string) string { return env[k] }
	got, err := ApplyEnv(c, getenv)
	if err != nil {
		t.Fatalf("ApplyEnv: %v", err)
	}
	if got.MaxBuilds != 5 || got.Toplevel != ".#overridden" {
		t.Fatalf("got %+v", got)
	}
	env["FLAKE_GATE_MAX_I686"] = "not-a-number"
	if _, err := ApplyEnv(c, getenv); err == nil {
		t.Fatalf("expected an error for an unparsable FLAKE_GATE_MAX_I686")
	}
}

func TestLoadBaselineFixture_NeverMatchesBlock(t *testing.T) {
	c := mustCompile(t)
	data, err := os.ReadFile("../../testdata/real-baseline.txt")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	for _, line := range splitLines(string(data)) {
		if line == "" || line[0] == '#' {
			continue
		}
		if hint, blocked := MatchBlock(c.Block, line); blocked {
			t.Errorf("baseline contains %q, which matches a BLOCK pattern (%s) - the writer must never persist a BLOCK-matching pname", line, hint)
		}
	}
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return out
}

func TestSortedPnames_DedupesAndSorts(t *testing.T) {
	got := SortedPnames([]string{"b", "a", "b", "c", "a"})
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestCompile_Update(t *testing.T) {
	base := Policy{Toplevel: ".#x", Substituters: []string{"https://a"}}
	c, err := base.Compile()
	if err != nil || c.Update.CommitSubject == "" {
		t.Fatalf("subject %q, err %v, want a default", c.Update.CommitSubject, err)
	}
	for _, bad := range []Check{{Name: "x"}, {Run: "x"}} {
		base.Update.Checks = []Check{{Name: "ok", Run: "true"}, bad}
		if _, err := base.Compile(); err == nil || !strings.Contains(err.Error(), "update.checks[1]") {
			t.Errorf("%+v: err = %v, want it to name the bad check", bad, err)
		}
	}
}

func TestLoad_ZeroMeansZero(t *testing.T) {
	p := filepath.Join(t.TempDir(), "policy.json")
	os.WriteFile(p, []byte(`{"toplevel":".#x","maxI686":0,"hydra":{"maxLookups":0}}`), 0o644)
	c, err := Load(p)
	if err != nil || *c.MaxI686 != 0 || *c.Hydra.MaxLookups != 0 {
		t.Fatalf("maxI686 %d, maxLookups %d, err %v", *c.MaxI686, *c.Hydra.MaxLookups, err)
	}
}

func TestLoad_UnknownKeyIsAnError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "policy.json")
	for _, doc := range []string{`{"toplevel":".#x","blocks":[]}`, `{"toplevel":".#x","update":{"check":[]}}`} {
		os.WriteFile(p, []byte(doc), 0o644)
		if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: err = %v", doc, err)
		}
	}
}

func TestMatchBlock_HintIsOptional(t *testing.T) {
	if hint, blocked := MatchBlock([]BlockEntry{{Prefix: "mesa"}}, "mesa-demos"); !blocked || hint != "" {
		t.Fatalf("got %q, %v", hint, blocked)
	}
}

func TestWithCommands_FollowTheJobset(t *testing.T) {
	for _, x := range []struct{ jobset, branch, tip, hydraCheck string }{
		{"nixos/unstable", "", "github:NixOS/nixpkgs/<branch>", "nix run nixpkgs#hydra-check --"},
		{"nixos/unstable", "github:NixOS/nixpkgs/nixos-26.11", "github:NixOS/nixpkgs/nixos-26.11", "nix run nixpkgs#hydra-check --"},
		{"nixos/release-26.11", "", "github:NixOS/nixpkgs/nixos-26.11", "nix run nixpkgs#hydra-check -- --channel nixos/release-26.11"},
		{"mine/main", "", "github:NixOS/nixpkgs/<branch>", "nix run nixpkgs#hydra-check -- --channel mine/main"},
	} {
		c, err := Policy{Toplevel: ".#x", Hydra: HydraConfig{Jobset: x.jobset}}.Compile()
		if err != nil {
			t.Fatal(err)
		}
		got := c.WithCommands("gate check", x.branch).Commands
		if got.CheckTip != "gate check -- --override-input nixpkgs "+x.tip || got.HydraCheck != x.hydraCheck {
			t.Errorf("%+v: %+v", x, got)
		}
	}
}

func TestCompile_AddressesNeedAScheme(t *testing.T) {
	for name, p := range map[string]Policy{
		"substituters[1]": {Substituters: []string{"https://a", "cache.nixos.org"}},
		"ownCache":        {OwnCache: "me.cachix.org"},
		"hydra.url":       {Hydra: HydraConfig{URL: "hydra.nixos.org"}},
	} {
		p.Toplevel = ".#x"
		if _, err := p.Compile(); err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "https://") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := (Policy{Toplevel: ".#x", OwnCache: "me:secret@a"}).Compile(); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("got %v", err)
	}
	c, err := Policy{Toplevel: ".#x", Substituters: []string{"http://a", "s3://b", "/mnt/cache"}, OwnCache: "/mnt/cache"}.Compile()
	if err != nil {
		t.Errorf("nix takes all of these: %v", err)
	}
	if _, err := ApplyEnv(c, func(string) string { return "" }); err != nil {
		t.Error(err)
	}
	if _, err := ApplyEnv(c, func(name string) string { return map[string]string{"FLAKE_GATE_HYDRA": "hydra.nixos.org"}[name] }); err == nil {
		t.Error("FLAKE_GATE_HYDRA without https:// was taken")
	}
}
