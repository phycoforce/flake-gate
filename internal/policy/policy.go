// Package policy holds the gate's rules as data loaded from a JSON file. It
// defaults what is true of any NixOS configuration; repo facts (BLOCK list,
// substituters, own cache) only ever come from that file.
package policy

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// HydraConfig is the Hydra API endpoint and lookup-budget policy.
type HydraConfig struct {
	URL        string `json:"url"`
	Jobset     string `json:"jobset"`
	MaxLookups *int   `json:"maxLookups"` // never nil once compiled
}

// BlockEntry is one never-tolerated name prefix, with a hint naming the
// substituter expected to own it. Order matters: first-prefix-match wins.
type BlockEntry struct {
	Prefix string `json:"prefix"`
	Hint   string `json:"hint"`
}

// Commands are the follow-up commands the gate's hints name, so a repo that
// wraps the gate in a task runner can point at its own tasks.
type Commands struct {
	CheckTip      string `json:"checkTip"`
	WriteBaseline string `json:"writeBaseline"`
	HydraCheck    string `json:"hydraCheck"` // a pname is appended
}

// Check is one of the repo's own tests a candidate lock must pass after the
// gate, run with sh in a scratch copy of the repo. Files it regenerates there
// are kept with the lock.
type Check struct {
	Name string `json:"name"`
	Run  string `json:"run"`
	// CIOnly skips it unless updating with --ci.
	CIOnly bool `json:"ciOnly"`
}

// Update configures `flake-gate update`.
type Update struct {
	CommitSubject string  `json:"commitSubject"`
	Checks        []Check `json:"checks"`
}

// Policy is the policy file's JSON schema. Only toplevel is required.
type Policy struct {
	Toplevel string `json:"toplevel"`
	// AcceptFlakeConfig passes --accept-flake-config. Off by default: a
	// flake's nixConfig can name substituters and keys nobody vetted. A flake
	// that names its own caches there needs it on, or those caches and their
	// public keys in nix.conf.
	AcceptFlakeConfig   bool         `json:"acceptFlakeConfig"`
	Baseline            string       `json:"baseline"`
	Substituters        []string     `json:"substituters"`
	OwnCache            string       `json:"ownCache"`
	MaxBuilds           int          `json:"maxBuilds"`
	MaxI686             *int         `json:"maxI686"` // never nil once compiled
	Hydra               HydraConfig  `json:"hydra"`
	ConfigArtifactRegex string       `json:"configArtifactRegex"`
	KmodClosureRegex    string       `json:"kmodClosureRegex"`
	Block               []BlockEntry `json:"block"`
	Commands            Commands     `json:"commands"` // see WithCommands
	Update              Update       `json:"update"`
}

const (
	// DefaultConfigArtifactRegex matches per-configuration NixOS/Home Manager
	// artifacts: no cache can ever serve them and they cost nothing to build,
	// so they are dropped without consulting the baseline. Keep it structural:
	// a real package must never match.
	DefaultConfigArtifactRegex = `^(unit-.+[.](service|timer|socket|target|mount|automount|slice|path|scope)|initrd-|system-path$|home-manager-path$|home-manager-files$|home-manager-generation$|nixos-system-|etc$|etc-|graphics-drivers$|system-generators$|user-generators$|X-Restart-Triggers|options[.]json$|home-configuration-reference-manpage$|.+[.]conf$|sddm-wrapped$|security-wrapper($|-)|pam[.]d$|hm-modules-messages$|jack-libs$)`

	// DefaultKmodClosureRegex matches host-specific kernel-module closures on
	// the FULL store name: PnameOf's version strip would collapse them onto
	// the kernel's own pname and fire a BLOCK rule for it.
	DefaultKmodClosureRegex = `^linux-.+-modules(-shrunk)?$`
)

// Compiled is a Policy with its regexes pre-compiled once at load time.
type Compiled struct {
	Policy
	ConfigArtifactRE *regexp.Regexp
	KmodClosureRE    *regexp.Regexp
	// Regenerate is Commands.WriteBaseline for the header of the baseline, where
	// it starts from the directory of the flake.
	Regenerate string
}

// Defaults apply to any field the JSON left at its zero value.
func (p Policy) defaulted() Policy {
	if p.MaxBuilds == 0 {
		p.MaxBuilds = 2000
	}
	if p.MaxI686 == nil {
		n := 25
		p.MaxI686 = &n
	}
	if len(p.Substituters) == 0 {
		p.Substituters = []string{"https://cache.nixos.org"}
	}
	if p.Hydra.URL == "" {
		p.Hydra.URL = "https://hydra.nixos.org"
	}
	if p.Hydra.Jobset == "" {
		p.Hydra.Jobset = "nixos/unstable"
	}
	if p.Hydra.MaxLookups == nil {
		n := 10
		p.Hydra.MaxLookups = &n
	}
	if p.Baseline == "" {
		p.Baseline = "flake-gate-baseline.txt"
	}
	if p.ConfigArtifactRegex == "" {
		p.ConfigArtifactRegex = DefaultConfigArtifactRegex
	}
	if p.KmodClosureRegex == "" {
		p.KmodClosureRegex = DefaultKmodClosureRegex
	}
	if p.Update.CommitSubject == "" {
		p.Update.CommitSubject = "chore(lock): update flake inputs"
	}
	return p
}

// ResolvePath picks the policy file: --policy flag, else
// $FLAKE_GATE_POLICY (set by the Nix wrapper's makeWrapper --set-default).
func ResolvePath(flagVal string, getenv func(string) string) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	if v := getenv("FLAKE_GATE_POLICY"); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("no policy file given: pass --policy FILE or set FLAKE_GATE_POLICY")
}

// Load reads and compiles a policy JSON file.
func Load(path string) (Compiled, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Compiled{}, fmt.Errorf("reading policy %s: %w", path, err)
	}
	var p Policy
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields() // a typo in "block" must not switch it off
	if err := dec.Decode(&p); err != nil {
		return Compiled{}, fmt.Errorf("parsing policy %s: %w", path, err)
	}
	return p.Compile()
}

// Compile applies defaults for omitted fields, validates p and pre-compiles
// its regexes. Exported so tests outside this package can build a Compiled
// from a literal Policy without a file on disk.
func (p Policy) Compile() (Compiled, error) {
	p = p.defaulted()
	if p.Toplevel == "" {
		return Compiled{}, fmt.Errorf("policy: \"toplevel\" is required")
	}
	car, err := regexp.Compile(p.ConfigArtifactRegex)
	if err != nil {
		return Compiled{}, fmt.Errorf("policy: configArtifactRegex: %w", err)
	}
	kmod, err := regexp.Compile(p.KmodClosureRegex)
	if err != nil {
		return Compiled{}, fmt.Errorf("policy: kmodClosureRegex: %w", err)
	}
	for i, s := range p.Substituters {
		if noScheme(s) {
			return Compiled{}, fmt.Errorf("policy: substituters[%d]: write %q with https:// in front", i, withoutLogin(s))
		}
	}
	if noScheme(p.OwnCache) {
		return Compiled{}, fmt.Errorf("policy: ownCache: write %q with https:// in front", withoutLogin(p.OwnCache))
	}
	if !strings.Contains(p.Hydra.URL, "://") {
		return Compiled{}, fmt.Errorf("policy: hydra.url: write %q with https:// in front", p.Hydra.URL)
	}
	for i, c := range p.Update.Checks {
		if c.Name == "" || c.Run == "" {
			return Compiled{}, fmt.Errorf("policy: update.checks[%d] needs a name and a run command", i)
		}
	}
	for i, b := range p.Block {
		if b.Prefix == "" {
			return Compiled{}, fmt.Errorf("policy: block[%d] has an empty prefix", i)
		}
	}
	return Compiled{Policy: p, ConfigArtifactRE: car, KmodClosureRE: kmod}, nil
}

// noScheme: nix also takes a directory as a cache.
func noScheme(cache string) bool {
	return cache != "" && !strings.HasPrefix(cache, "/") && !strings.Contains(cache, "://")
}

func withoutLogin(address string) string { return address[strings.LastIndexByte(address, '@')+1:] }

// WithCommands fills in the commands the policy leaves out, so that they can be
// pasted. check runs flake-gate check with this policy, branch is what nixpkgs
// follows if that is known.
func (c Compiled) WithCommands(check, branch string) Compiled {
	if release, ok := strings.CutPrefix(c.Hydra.Jobset, "nixos/release-"); ok && branch == "" {
		branch = "github:NixOS/nixpkgs/nixos-" + release
	}
	hydraCheck := "nix run nixpkgs#hydra-check --"
	if c.Hydra.Jobset != "nixos/unstable" {
		hydraCheck += " --channel " + c.Hydra.Jobset
	}
	c.Commands.CheckTip = cmp.Or(c.Commands.CheckTip, check+" -- --override-input nixpkgs "+cmp.Or(branch, "github:NixOS/nixpkgs/<branch>"))
	c.Commands.WriteBaseline = cmp.Or(c.Commands.WriteBaseline, check+" --write-baseline --cold")
	c.Commands.HydraCheck = cmp.Or(c.Commands.HydraCheck, hydraCheck)
	return c
}

// EnvOverrides is every env knob the gate reads, mapped to the Policy
// field it overrides - kept as names (not consulted here) so main can list
// exactly which vars it read.
var EnvOverrideNames = []string{
	"FLAKE_GATE_TOPLEVEL", "FLAKE_GATE_BASELINE", "FLAKE_GATE_MAX_BUILDS", "FLAKE_GATE_MAX_I686",
	"FLAKE_GATE_HYDRA", "FLAKE_GATE_HYDRA_JOBSET", "FLAKE_GATE_MAX_HYDRA_LOOKUPS",
}

// ApplyEnv overrides policy values from env (the FLAKE_GATE_* names). A
// present-but-unparsable integer var is a hard error (exit 1 via the
// caller), never a silently ignored override.
func ApplyEnv(c Compiled, getenv func(string) string) (Compiled, error) {
	if v := getenv("FLAKE_GATE_TOPLEVEL"); v != "" {
		c.Toplevel = v
	}
	if v := getenv("FLAKE_GATE_BASELINE"); v != "" {
		c.Baseline = v
	}
	if v := getenv("FLAKE_GATE_MAX_BUILDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return c, fmt.Errorf("FLAKE_GATE_MAX_BUILDS: %w", err)
		}
		c.MaxBuilds = n
	}
	if v := getenv("FLAKE_GATE_MAX_I686"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return c, fmt.Errorf("FLAKE_GATE_MAX_I686: %w", err)
		}
		c.MaxI686 = &n
	}
	if v := getenv("FLAKE_GATE_HYDRA"); v != "" {
		if !strings.Contains(v, "://") {
			return c, fmt.Errorf("FLAKE_GATE_HYDRA: write %q with https:// in front", v)
		}
		c.Hydra.URL = v
	}
	if v := getenv("FLAKE_GATE_HYDRA_JOBSET"); v != "" {
		c.Hydra.Jobset = v
	}
	if v := getenv("FLAKE_GATE_MAX_HYDRA_LOOKUPS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return c, fmt.Errorf("FLAKE_GATE_MAX_HYDRA_LOOKUPS: %w", err)
		}
		c.Hydra.MaxLookups = &n
	}
	return c, nil
}

var pnameVersionStrip = regexp.MustCompile(`-[0-9].*$`)

// PnameOf infers package identity by stripping a trailing version off a
// derivation's store name: basename, drop the leading hash, drop
// "-<digit>...$". The caller must run
// KmodClosureRE against the FULL name first (see gate.Run): the version
// strip alone collapses a kmod closure onto the kernel's own pname.
func PnameOf(drvBasenameNoExt string) string {
	rest := drvBasenameNoExt
	if idx := strings.IndexByte(drvBasenameNoExt, '-'); idx >= 0 {
		rest = drvBasenameNoExt[idx+1:]
	}
	return pnameVersionStrip.ReplaceAllString(rest, "")
}

// MatchBlock finds the first BLOCK prefix name matches, which has its version if
// it is known. The hint is optional, so only blocked says whether there was one.
func MatchBlock(block []BlockEntry, name string) (hint string, blocked bool) {
	for _, b := range block {
		if strings.HasPrefix(name, b.Prefix) {
			return b.Hint, true
		}
	}
	return "", false
}

// SortedPnames dedupes and byte-order sorts every printed pname list.
func SortedPnames(names []string) []string {
	set := map[string]struct{}{}
	for _, n := range names {
		set[n] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
