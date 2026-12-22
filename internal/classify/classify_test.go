package classify

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func mustClassifyOne(t *testing.T, doc string) Row {
	t.Helper()
	derivs, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	rows := Classify(derivs)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1: %+v", len(rows), rows)
	}
	return rows[0]
}

func TestClassify_PlainEnvPreferLocalBuild(t *testing.T) {
	doc := `{"derivations":{"h1-foo.drv":{
		"env":{"preferLocalBuild":"1","stdenv":"/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-stdenv-linux"},
		"system":"x86_64-linux",
		"outputs":{"out":{"path":"h1-foo"}}
	}}}`
	if r := mustClassifyOne(t, doc); r.Kind != Local {
		t.Fatalf("Kind = %q, want local (plain env preferLocalBuild=1)", r.Kind)
	}
}

func TestClassify_PlainEnvAllowSubstitutesFalse(t *testing.T) {
	// nix's plain-env convention: a false boolean renders as "".
	doc := `{"derivations":{"h1-foo.drv":{
		"env":{"allowSubstitutes":"","stdenv":"x"},
		"system":"x86_64-linux",
		"outputs":{"out":{"path":"h1-foo"}}
	}}}`
	if r := mustClassifyOne(t, doc); r.Kind != Local {
		t.Fatalf("Kind = %q, want local (allowSubstitutes=\"\" means false)", r.Kind)
	}
}

func TestClassify_StructuredAttrsOnlyPreferLocalBuild(t *testing.T) {
	// The 2026-08-02 blind spot (d2bae36): nixpkgs defaults many packages
	// to structuredAttrs, where every plain .env key is absent. A
	// classifier reading only env.preferLocalBuild never fires here.
	doc := `{"derivations":{"h1-foo.drv":{
		"env":{"__structuredAttrs":""},
		"structuredAttrs":{"preferLocalBuild":true,"stdenv":"x"},
		"system":"x86_64-linux",
		"outputs":{"out":{"path":"h1-foo"}}
	}}}`
	if r := mustClassifyOne(t, doc); r.Kind != Local {
		t.Fatalf("Kind = %q, want local (structuredAttrs.preferLocalBuild=true, no plain-env equivalent)", r.Kind)
	}
}

func TestClassify_StructuredAttrsAllowSubstitutesFalse(t *testing.T) {
	doc := `{"derivations":{"h1-foo.drv":{
		"structuredAttrs":{"allowSubstitutes":false},
		"system":"x86_64-linux",
		"outputs":{"out":{"path":"h1-foo"}}
	}}}`
	if r := mustClassifyOne(t, doc); r.Kind != Local {
		t.Fatalf("Kind = %q, want local (structuredAttrs.allowSubstitutes=false)", r.Kind)
	}
}

func TestClassify_FOD_NoOutputPath(t *testing.T) {
	// Schema v4's FOD shape: {hash,method}, no "path" at all. Out must be
	// forced to "" so it can never reach the probe stage.
	doc := `{"derivations":{"h1-src.drv":{
		"env":{},
		"system":"x86_64-linux",
		"outputs":{"out":{"hash":"deadbeef","method":"flat"}}
	}}}`
	r := mustClassifyOne(t, doc)
	if r.Kind != FOD {
		t.Fatalf("Kind = %q, want fod", r.Kind)
	}
	if len(r.Outs) != 0 {
		t.Fatalf("Outs = %q, want none (a FOD row must never carry a probeable output path)", r.Outs)
	}
}

func TestClassify_CheckRow(t *testing.T) {
	doc := `{"derivations":{"h1-ordinary.drv":{
		"env":{"name":"ordinary"},
		"system":"x86_64-linux",
		"outputs":{"out":{"path":"h1-ordinary"}}
	}}}`
	r := mustClassifyOne(t, doc)
	if r.Kind != Check {
		t.Fatalf("Kind = %q, want check", r.Kind)
	}
	if !slices.Equal(r.Outs, []string{"h1-ordinary"}) {
		t.Fatalf("Outs = %q", r.Outs)
	}
}

func TestClassify_TrivialInlineBuildCommandNoSrc(t *testing.T) {
	doc := `{"derivations":{"h1-etc.drv":{
		"env":{"stdenv":"/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-stdenv-linux-no-cc","buildCommand":"mkdir -p $out","src":"","srcs":""},
		"system":"x86_64-linux",
		"outputs":{"out":{"path":"h1-etc"}}
	}}}`
	if r := mustClassifyOne(t, doc); !r.Trivial {
		t.Fatalf("expected Trivial=true for an inline buildCommand with no source under a compiler-less stdenv")
	}
}

func TestClassify_TrivialNupkgRepack(t *testing.T) {
	// a9bc00c's carve-out: a fetchNupkg repack has phases, not
	// buildCommand, so it's detected by src ending in ".nupkg" instead.
	doc := `{"derivations":{"h1-SomePkg.1.2.3.nupkg.drv":{
		"env":{"stdenv":"/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-stdenv-linux-no-cc","src":"h2-SomePkg.1.2.3.nupkg"},
		"system":"x86_64-linux",
		"outputs":{"out":{"path":"h1-out"}}
	}}}`
	if r := mustClassifyOne(t, doc); !r.Trivial {
		t.Fatalf("expected Trivial=true for a .nupkg repack")
	}
}

func TestClassify_NotTrivialWithRealSource(t *testing.T) {
	// BLOCK-precedence depends on this NOT firing for llvm-src-shaped
	// derivations with a real source under a compiler-less stdenv.
	doc := `{"derivations":{"h1-llvm-src.drv":{
		"env":{"stdenv":"/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-stdenv-linux-no-cc","buildCommand":"cp -r $src $out","src":"h2-llvm-source"},
		"system":"x86_64-linux",
		"outputs":{"out":{"path":"h1-out"}}
	}}}`
	if r := mustClassifyOne(t, doc); r.Trivial {
		t.Fatalf("expected Trivial=false when src is non-empty and it's not a .nupkg - this is exactly the shape BLOCK must still catch")
	}
}

func TestClassify_I686System(t *testing.T) {
	doc := `{"derivations":{"h1-foo.drv":{
		"env":{"name":"foo"},
		"system":"i686-linux",
		"outputs":{"out":{"path":"h1-foo"}}
	}}}`
	r := mustClassifyOne(t, doc)
	if r.System != "i686-linux" || r.Kind != Check {
		t.Fatalf("got System=%q Kind=%q, want i686-linux/check", r.System, r.Kind)
	}
}

func TestClassify_MultiDocMerge(t *testing.T) {
	// xargs may split a large build-drvs list across several `nix
	// derivation show` invocations; Parse must merge them like `jq -rs`.
	doc1 := `{"derivations":{"h1-a.drv":{"env":{},"system":"x86_64-linux","outputs":{"out":{"path":"h1-a"}}}}}`
	doc2 := `{"derivations":{"h2-b.drv":{"env":{},"system":"x86_64-linux","outputs":{"out":{"path":"h2-b"}}}}}`
	derivs, err := Parse([]byte(doc1), []byte(doc2))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if rows := Classify(derivs); len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
}

// Each fixture is one nix version's `nix derivation show` of the same ten
// derivations, cut down to the attributes the classifier reads.
func TestClassify_SameRowsFromEveryNixVersion(t *testing.T) {
	want := []Row{
		{Drv: "0lhxx914nd3j4f1wv1q498arci22c6sx-fx-local.drv", Kind: Local, Trivial: true},
		{Drv: "3rxas6j4x80hbi1z9jcb7m459ckflxlk-fx-multi-1.0.drv", Outs: []string{"lrqvajxz097l4wqdnigv3wjc0fcxiw61-fx-multi-1.0", "jgrv41vm7z5fbkp0zpjr6k5ihn28yiyv-fx-multi-1.0-dev"}, Kind: Check},
		{Drv: "98g65skqk76r8km4v8b2kk8f2mv34bzk-fx-structured-trivial.drv", Outs: []string{"bgmdy21pkix87jmyzbbmvfil4h77np0q-fx-structured-trivial"}, Kind: Check, Trivial: true},
		{Drv: "c3yyr35yxsgaj2ivsxpzl3n64ffrd5ks-fx.tar.gz.drv", Kind: FOD},
		{Drv: "cb2h94fi1crfqjymm62c4bwc6wx13bhi-fx-noout-1.0.drv", Outs: []string{"a913zyfih9vmrg72nv3kqw3qlydwr84w-fx-noout-1.0-bin", "342239wb3gl4501dl1q3i4zc2h8826pb-fx-noout-1.0-lib"}, Kind: Check},
		{Drv: "i2nhd8vwl2x6s6vihfb3rhmrpmw8c4fn-fx-plain-1.0.drv", Kind: Check},
		{Drv: "z9q8palm48lp3n28fy0ciy2hxnwnisgk-fx-structured-local-1.0.drv", Kind: Local},
	}
	fixtures, err := filepath.Glob("../../testdata/derivation-show/*.json")
	if err != nil || len(fixtures) != 5 {
		t.Fatalf("fixtures = %v (%v), want 5", fixtures, err)
	}
	var first []Row
	for _, f := range fixtures {
		t.Run(filepath.Base(f), func(t *testing.T) {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			derivs, err := Parse(data)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			rows := Classify(derivs)
			if len(rows) != 10 {
				t.Fatalf("got %d rows, want 10", len(rows))
			}
			if first == nil {
				first = rows
			}
			if !reflect.DeepEqual(rows, first) {
				t.Errorf("rows differ from %s:\n got:  %+v\n want: %+v", filepath.Base(fixtures[0]), rows, first)
			}
			byDrv := map[string]Row{}
			for _, r := range rows {
				byDrv[r.Drv] = r
			}
			for _, w := range want {
				got, ok := byDrv[w.Drv]
				if !ok {
					t.Errorf("no row for %s", w.Drv)
					continue
				}
				if got.Kind != w.Kind || got.Trivial != w.Trivial || got.System != "x86_64-linux" || (w.Outs != nil && !slices.Equal(got.Outs, w.Outs)) {
					t.Errorf("got %+v, want %+v", got, w)
				}
			}
		})
	}
}

func TestParse_RefusesNewerSchema(t *testing.T) {
	for _, doc := range []string{
		`{"version":5,"derivations":{"h1-foo.drv":{"outputs":{"out":{"path":"h1-foo"}}}}}`,
		`{"derivations":{"h1-foo.drv":{"version":5,"outputs":{"out":{"path":"h1-foo"}}}}}`,
		`{"h1-foo.drv":{"version":5,"outputs":{"out":{"path":"h1-foo"}}}}`,
	} {
		if _, err := Parse([]byte(doc)); err == nil || !strings.Contains(err.Error(), "schema v5 is newer") {
			t.Errorf("Parse(%s): err = %v, want a newer-schema error", doc, err)
		}
	}
}

func TestClassify_RealDerivationShowFixture(t *testing.T) {
	data, err := os.ReadFile("../../testdata/real-drvs.json")
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	derivs, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	rows := Classify(derivs)
	if len(rows) != 10 {
		t.Fatalf("got %d rows, want 10 (real home-manager-bump plan)", len(rows))
	}
	var local, check int
	var sawPlainEnvLocal, sawStructuredAttrsLocal bool
	for _, r := range rows {
		switch r.Kind {
		case Local:
			local++
		case Check:
			check++
		case FOD:
			t.Fatalf("unexpected fod row in this fixture: %+v", r)
		}
		if r.Drv == "1dy2qi5xbr705f9ij4l91y8pvz8gqg30-home-manager-generation.drv" && r.Kind == Local {
			sawPlainEnvLocal = true
		}
		if r.Drv == "xvh1xh3hz4b9pbw6xj8ljb91q5jmvafq-home-manager-path.drv" && r.Kind == Local {
			sawStructuredAttrsLocal = true
		}
	}
	// Captured run: 8 local-by-policy (3 plain-env, 5 structuredAttrs-only)
	// + 2 check (later probed unserved and classified as config-artifacts).
	if local != 8 {
		t.Fatalf("local = %d, want 8", local)
	}
	if check != 2 {
		t.Fatalf("check = %d, want 2", check)
	}
	if !sawPlainEnvLocal {
		t.Fatalf("expected home-manager-generation.drv (plain-env preferLocalBuild) classified local")
	}
	if !sawStructuredAttrsLocal {
		t.Fatalf("expected home-manager-path.drv (structuredAttrs-only preferLocalBuild) classified local - the real-world shape of the Aug-02 blind spot")
	}
}

// nix builds a package for the outputs something needs. A cache may well lack
// the others.
func TestClassify_OnlyTheOutputsThatAreNeeded(t *testing.T) {
	outputs := `"outputs":{"out":{"path":"o-p"},"dev":{"path":"d-p-dev"},"doc":{"path":"c-p-doc"}}`
	for name, doc := range map[string]string{
		"nix before v4": `{"/nix/store/p.drv":{` + outputs + `},"/nix/store/u.drv":{"outputs":{"out":{"path":"/nix/store/u-u"}},"inputDrvs":{"/nix/store/p.drv":{"dynamicOutputs":{},"outputs":["dev","out"]},"/nix/store/cached.drv":{"outputs":["out"]}}}}`,
		"a plain list":  `{"/nix/store/p.drv":{` + outputs + `},"/nix/store/u.drv":{"outputs":{"out":{"path":"/nix/store/u-u"}},"inputDrvs":{"/nix/store/p.drv":["dev","out"]}}}`,
		"v4":            `{"version":4,"derivations":{"p.drv":{` + outputs + `},"u.drv":{"outputs":{"out":{"path":"u-u"}},"inputs":{"drvs":{"p.drv":{"dynamicOutputs":{},"outputs":["dev"]}},"srcs":[]}},"v.drv":{"outputs":{"out":{"path":"v-v"}},"inputs":{"drvs":{"p.drv":{"outputs":["out"]}}}}}}`,
	} {
		derivs, err := Parse([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		if got := Classify(derivs)[0].Outs; !slices.Equal(got, []string{"o-p", "d-p-dev"}) {
			t.Errorf("%s: Outs = %q", name, got)
		}
	}
	derivs, _ := Parse([]byte(`{"p.drv":{` + outputs + `}}`))
	if got := Classify(derivs)[0].Outs; len(got) != 3 {
		t.Errorf("nothing says what is needed: Outs = %q, want all", got)
	}
}
