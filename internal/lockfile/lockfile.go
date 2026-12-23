// Package lockfile reads flake.lock just enough to resolve the root
// nixpkgs input - never by looking up a node literally named "nixpkgs",
// which can be a different input's OWN pin after flake.lock's dedup (e.g.
// nix-cachyos-kernel's).
package lockfile

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"
)

type node struct {
	Inputs map[string]json.RawMessage `json:"inputs"`
	Locked struct {
		LastModified int64  `json:"lastModified"`
		Rev          string `json:"rev"`
		NarHash      string `json:"narHash"`
	} `json:"locked"`
	Original struct {
		Type  string `json:"type"`
		Owner string `json:"owner"`
		Repo  string `json:"repo"`
		Ref   string `json:"ref"`
	} `json:"original"`
}

// pin identifies what a node is locked to.
func (n node) pin() string {
	if n.Locked.Rev != "" {
		return n.Locked.Rev
	}
	return n.Locked.NarHash
}

type lock struct {
	Nodes map[string]node `json:"nodes"`
}

// roots maps each root input to its node. One that follows another input has
// no node of its own, so nothing to bump, and is left out.
func (l lock) roots() map[string]string {
	out := map[string]string{}
	for name, raw := range l.Nodes["root"].Inputs {
		var node string
		if json.Unmarshal(raw, &node) == nil {
			out[name] = node
		}
	}
	return out
}

// Pins maps every root input to its locked rev (narHash without one).
func Pins(data []byte) (map[string]string, error) {
	var l lock
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, fmt.Errorf("flake.lock: %w", err)
	}
	pins := map[string]string{}
	for name, node := range l.roots() {
		pins[name] = l.Nodes[node].pin()
	}
	return pins, nil
}

// Diff lists the pins that differ, as "-name pin" and "+name pin". Root inputs
// go by their input name, never the node's: a node called "nixpkgs" can be
// another input's own. Transitive nodes are prefixed "~".
func Diff(before, after []byte) ([]string, error) {
	pins := func(data []byte) (map[string]string, error) {
		var l lock
		if err := json.Unmarshal(data, &l); err != nil {
			return nil, fmt.Errorf("flake.lock: %w", err)
		}
		alias := map[string]string{}
		for name, node := range l.roots() {
			alias[node] = name
		}
		out := map[string]string{}
		for name, n := range l.Nodes {
			if n.pin() == "" {
				continue
			}
			if a, ok := alias[name]; ok {
				out[a] = n.pin()
			} else {
				out["~"+name] = n.pin()
			}
		}
		return out, nil
	}
	old, err := pins(before)
	if err != nil {
		return nil, err
	}
	cur, err := pins(after)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for n := range old {
		names[n] = true
	}
	for n := range cur {
		names[n] = true
	}
	var out []string
	for _, n := range slices.Sorted(maps.Keys(names)) {
		if old[n] == cur[n] {
			continue
		}
		if old[n] != "" {
			out = append(out, "-"+n+" "+old[n])
		}
		if cur[n] != "" {
			out = append(out, "+"+n+" "+cur[n])
		}
	}
	return out, nil
}

func load(path string) (lock, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return lock{}, err
	}
	var l lock
	if err := json.Unmarshal(data, &l); err != nil {
		return lock{}, err
	}
	return l, nil
}

// rootNixpkgs resolves root.inputs.nixpkgs to the node it actually names.
// Root's own inputs are always direct node-name strings (never a
// follows-chain array), so a string assertion is enough here.
func rootNixpkgs(l lock) (node, error) {
	root, ok := l.Nodes["root"]
	if !ok {
		return node{}, fmt.Errorf("flake.lock has no \"root\" node")
	}
	raw, ok := root.Inputs["nixpkgs"]
	if !ok {
		return node{}, fmt.Errorf("root has no \"nixpkgs\" input")
	}
	var name string
	if err := json.Unmarshal(raw, &name); err != nil {
		return node{}, fmt.Errorf("root.inputs.nixpkgs is not a plain node name: %w", err)
	}
	target, ok := l.Nodes[name]
	if !ok {
		return node{}, fmt.Errorf("flake.lock node %q (root's nixpkgs) not found", name)
	}
	return target, nil
}

// RootNixpkgsAgeDays is best-effort only (the empty-plan age clause): a
// missing/unexpected flake.lock just omits the
// message, it never fails the gate.
func RootNixpkgsAgeDays(lockPath string) (int, bool) {
	l, err := load(lockPath)
	if err != nil {
		return 0, false
	}
	n, err := rootNixpkgs(l)
	if err != nil || n.Locked.LastModified == 0 {
		return 0, false
	}
	days := int((time.Now().Unix() - n.Locked.LastModified) / 86400)
	return days, true
}

// RootNixpkgsRev12 returns the root nixpkgs's rev, truncated to 12 chars,
// for the baseline file's "Last measured ... against <rev>" header.
func RootNixpkgsRev12(lockPath string) (string, error) {
	l, err := load(lockPath)
	if err != nil {
		return "", err
	}
	n, err := rootNixpkgs(l)
	if err != nil {
		return "", err
	}
	rev := n.Locked.Rev
	if len(rev) > 12 {
		rev = rev[:12]
	}
	return rev, nil
}

// RootNixpkgsBranch is the branch the root nixpkgs input follows, as a flake
// reference, or "" if it does not name one on GitHub.
func RootNixpkgsBranch(lockPath string) string {
	l, err := load(lockPath)
	if err != nil {
		return ""
	}
	n, err := rootNixpkgs(l)
	if o := n.Original; err == nil && o.Type == "github" && o.Ref != "" {
		return "github:" + o.Owner + "/" + o.Repo + "/" + o.Ref
	}
	return ""
}
