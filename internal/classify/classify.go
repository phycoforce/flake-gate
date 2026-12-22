// Package classify decodes `nix derivation show` and sorts every
// BUILD-section derivation into fod / local-by-policy / check, plus a
// trivial-builder flag.
package classify

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Kind is a BUILD derivation's classification.
type Kind string

const (
	FOD   Kind = "fod"
	Local Kind = "local"
	Check Kind = "check"
)

// Row is one classified BUILD derivation.
type Row struct {
	Drv     string   // "<hash>-<name>.drv" (store-relative)
	Outs    []string // paths of the outputs that are needed, "out" first; none for a FOD, or if one is not known yet
	Kind    Kind
	System  string
	Trivial bool
}

// Derivation is as much of a derivation as the classifier needs, in the shape
// normalize produces: store-relative output paths, and StructuredAttrs set
// whichever way nix encoded them.
type Derivation struct {
	Version         int                    `json:"version"`
	Env             map[string]string      `json:"env"`
	StructuredAttrs map[string]interface{} `json:"structuredAttrs"`
	System          string                 `json:"system"`
	Outputs         map[string]Output      `json:"outputs"`
	InputDrvs       map[string]wanted      `json:"inputDrvs"` // before v4
	Inputs          struct {
		Drvs map[string]wanted `json:"drvs"`
	} `json:"inputs"`
}

// wanted are the outputs a derivation needs of another.
type wanted []string

// UnmarshalJSON also reads the plain list that Lix writes.
func (w *wanted) UnmarshalJSON(data []byte) error {
	var list []string
	if json.Unmarshal(data, &list) == nil {
		*w = list
		return nil
	}
	var o struct {
		Outputs []string `json:"outputs"`
	}
	err := json.Unmarshal(data, &o)
	*w = o.Outputs
	return err
}

type Output struct {
	Path   string  `json:"path"`
	Hash   *string `json:"hash"` // presence, not value, marks a FOD (jq has("hash"))
	Method string  `json:"method"`
}

// maxSchema is the newest derivation-show schema this decoder knows.
const maxSchema = 4

// stdenvNoCC is the trivial-builder stdenv test: a store
// path ending "-stdenv-<word>-no-cc".
var stdenvNoCC = regexp.MustCompile(`^/nix/store/[0-9a-z]{32}-stdenv-[a-z0-9]+-no-cc$`)

// Parse decodes and merges one or more `nix derivation show` documents, one
// per invocation. Known layouts:
//
//	nix <= 2.31, Lix  {"/nix/store/<drv>": {...}}, absolute paths; older nix
//	                  and Lix carry structuredAttrs as an env.__json string
//	nix 2.32 (v3)     {"<drv>": {..., "version": 3}}, store-relative paths
//	nix >= 2.33 (v4)  {"derivations": {"<drv>": {...}}, "version": 4}
//
// A newer schema is an error: misread, it would blame the lock.
func Parse(jsonDocs ...[]byte) (map[string]Derivation, error) {
	merged := map[string]Derivation{}
	for i, doc := range jsonDocs {
		if len(strings.TrimSpace(string(doc))) == 0 {
			continue
		}
		derivs, err := parseDoc(doc)
		if err != nil {
			return nil, fmt.Errorf("decoding derivation-show doc %d: %w", i, err)
		}
		for k, v := range derivs {
			merged[storeName(k)] = normalize(v)
		}
	}
	return merged, nil
}

func parseDoc(doc []byte) (map[string]Derivation, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(doc, &top); err != nil {
		return nil, err
	}
	if inner, ok := top["derivations"]; ok {
		var version int
		if raw, ok := top["version"]; ok {
			if err := json.Unmarshal(raw, &version); err != nil {
				return nil, fmt.Errorf("schema version: %w", err)
			}
		}
		if err := checkSchema(version); err != nil {
			return nil, err
		}
		doc = inner
	}
	var derivs map[string]Derivation
	if err := json.Unmarshal(doc, &derivs); err != nil {
		return nil, err
	}
	for _, d := range derivs {
		if err := checkSchema(d.Version); err != nil {
			return nil, err
		}
	}
	return derivs, nil
}

func checkSchema(version int) error {
	if version > maxSchema {
		return fmt.Errorf("schema v%d is newer than this gate understands (v%d)", version, maxSchema)
	}
	return nil
}

func normalize(d Derivation) Derivation {
	if raw := d.Env["__json"]; raw != "" && d.StructuredAttrs == nil {
		_ = json.Unmarshal([]byte(raw), &d.StructuredAttrs)
	}
	for name, o := range d.Outputs {
		o.Path = storeName(o.Path)
		d.Outputs[name] = o
	}
	return d
}

// storeName drops any leading store directory.
func storeName(p string) string {
	return p[strings.LastIndexByte(p, '/')+1:]
}

// Classify turns decoded derivations into Rows, sorted by Drv so output
// order is deterministic (jq's to_entries has no guaranteed order).
// Of those in whole every output counts, not only what the others need.
func Classify(derivs map[string]Derivation, whole ...string) []Row {
	// Nix builds a derivation because something else it builds needs an output
	// that is missing. Outputs nothing needs may well be in no cache.
	needed := map[string]map[string]bool{}
	for _, d := range derivs {
		for _, inputs := range []map[string]wanted{d.InputDrvs, d.Inputs.Drvs} {
			for drv, outputs := range inputs {
				drv = storeName(drv)
				if needed[drv] == nil {
					needed[drv] = map[string]bool{}
				}
				for _, o := range outputs {
					needed[drv][o] = true
				}
			}
		}
	}
	for _, drv := range whole {
		delete(needed, storeName(drv))
	}
	rows := make([]Row, 0, len(derivs))
	for drv, d := range derivs {
		rows = append(rows, classifyOne(drv, d, needed[drv]))
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Drv < rows[j].Drv })
	return rows
}

func classifyOne(drv string, d Derivation, needed map[string]bool) Row {
	outs, fod := resolveOutputs(d.Outputs, needed)
	row := Row{Drv: drv, Outs: outs, System: d.System}
	switch {
	case fod:
		row.Kind = FOD
		row.Outs = nil // a FOD row must never reach the probe
	case isLocalPolicy(d):
		row.Kind = Local
	default:
		row.Kind = Check
	}
	row.Trivial = isTrivial(d)
	return row
}

// resolveOutputs lists the path of every output that is needed, "out" first
// and the others by name, or nothing if one has no path. Without a word on
// what is needed, that is all of them. fod is true when any output carries a
// "hash" key.
func resolveOutputs(outputs map[string]Output, needed map[string]bool) (paths []string, fod bool) {
	names := slices.SortedFunc(maps.Keys(outputs), func(a, b string) int {
		if a == "out" || b == "out" {
			return cmp.Compare(btoi(a != "out"), btoi(b != "out"))
		}
		return cmp.Compare(a, b)
	})
	known := true
	for _, n := range names {
		o := outputs[n]
		fod = fod || o.Hash != nil
		if len(needed) > 0 && !needed[n] {
			continue
		}
		known = known && o.Path != ""
		paths = append(paths, o.Path)
	}
	if !known {
		return nil, fod
	}
	return paths, fod
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// isLocalPolicy checks preferLocalBuild/allowSubstitutes in env OR
// structuredAttrs.
func isLocalPolicy(d Derivation) bool {
	e, s := d.Env, d.StructuredAttrs
	if e["preferLocalBuild"] == "1" {
		return true
	}
	if v, ok := e["allowSubstitutes"]; ok && v == "" {
		return true
	}
	if b, ok := s["preferLocalBuild"].(bool); ok && b {
		return true
	}
	if b, ok := s["allowSubstitutes"].(bool); ok && !b {
		return true
	}
	return false
}

// isTrivial matches the two cheap-by-construction shapes: an inline
// buildCommand with no source under a compiler-less stdenv, or a fetchNupkg
// repack (src ends in ".nupkg", no buildCommand - phases are used instead).
// BLOCK is checked BEFORE this in the policy stage, deliberately.
func isTrivial(d Derivation) bool {
	e, s := d.Env, d.StructuredAttrs
	stdenv := firstString(e["stdenv"], anyToString(s["stdenv"]))
	if !stdenvNoCC.MatchString(stdenv) {
		return false
	}
	src := firstString(e["src"], anyToString(s["src"]))
	if strings.HasSuffix(src, ".nupkg") {
		return true
	}
	_, eHasBuildCmd := e["buildCommand"]
	_, sHasBuildCmd := s["buildCommand"]
	srcs := firstString(e["srcs"], anyToString(s["srcs"]))
	return (eHasBuildCmd || sHasBuildCmd) && src == "" && srcs == "" && len(d.Outputs) == 1
}

// firstString returns a, else b (env before structuredAttrs).
func firstString(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func anyToString(v interface{}) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}
