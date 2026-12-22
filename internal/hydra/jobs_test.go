package hydra

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every pair was read off nixpkgs' package index.
func TestAttrsOf(t *testing.T) {
	for _, c := range []struct{ pname, version, want string }{
		{"hello", "2.12", "hello"},
		{"python3", "3.14.2", "python3"},
		{"python3.14-pdfplumber", "0.11.11", "python314Packages.pdfplumber"},
		{"python3.13-pytest-relaxed", "2.0.2", "python313Packages.pytest-relaxed"},
		{"python3.14-gyp-unstable", "2024-02-07", "python314Packages.gyp"},
		{"perl5.42.3-App-FatPacker", "0.010008", "perlPackages.AppFatPacker"},
		{"ruby3.4-addressable", "2.8.7", "rubyPackages_3_4.addressable"},
		{"ruby4.0-uglifier", "4.2.1", "rubyPackages_4_0.uglifier"},
		{"ruby3.4-anystyle-cli", "1.5.0", "anystyle-cli"},
		{"ocaml5.5.2-atdml", "4.2.0", "ocamlPackages.atdml"},
		{"lua5.4-luasocket", "3.1.0-1", "lua54Packages.luasocket"},
		{"lua5.4-ldbus-scm", "0", "lua54Packages.ldbus"},
		{"lua5.2-rocks-git.nvim", "2.5.3-1", "lua52Packages.rocks-git-nvim"},
		{"luajit2.1-luasocket", "3.1.0-1", "luajitPackages.luasocket"},
		{"vimplugin-luajit2.1-telescope.nvim-scm", "1", "vimPlugins.telescope-nvim"},
		{"vimplugin-vCoolor.vim", "1.4", "vimPlugins.vCoolor-vim"},
		{"gnome-shell-extension-audio-event-history", "3", "gnomeExtensions.audio-event-history"},
		{"gst-libav", "1.28.9", "gst_all_1.gst-libav"},
		{"gstreamer", "1.28.9", "gst_all_1.gstreamer"},
		{"tree-sitter-hcl", "1.2.0", "tree-sitter-grammars.tree-sitter-hcl"},
		{"tree-sitter", "0.26", "tree-sitter"},
		{"qtwebengine", "6.12.1", "kdePackages.qtwebengine"},
		{"aeson", "2.2.5.1", "haskellPackages.aeson"},
		{"libqtpas", "2.15", "libsForQt5.libqtpas"},
		{"dejavu-fonts", "2.37", "dejavu_fonts"},
		{"electron", "44.11.5", "electron_44"},
		{"todo.txt-cli", "2.13.0", "todo-txt-cli"},
		{"sonic-unstable", "2020-12-27", "sonic"},
	} {
		got := attrsOf(c.pname, c.pname+"-"+c.version)
		if !slices.Contains(got, c.want) {
			t.Errorf("attrsOf(%q) = %v, want %s among them", c.pname, got, c.want)
		}
		if len(got) > 7 {
			t.Errorf("attrsOf(%q) = %v: too many requests", c.pname, got)
		}
		if u := slices.Clone(got); len(got) != len(slices.Compact(slices.Sorted(slices.Values(u)))) {
			t.Errorf("attrsOf(%q) = %v asks for the same job twice", c.pname, got)
		}
	}
	// The language is in the name, so its set comes first.
	if got := attrsOf("python3.14-requests", "python3.14-requests-2.34.2"); !slices.Equal(got, []string{"python314Packages.requests", "requests"}) {
		t.Errorf("got %v", got)
	}
	// No program is named like this, so the bare name would find a stranger.
	if got := attrsOf("vimplugin-ale", "vimplugin-ale-4.0.0"); !slices.Equal(got, []string{"vimPlugins.ale"}) {
		t.Errorf("got %v", got)
	}
}

// fakeHydra serves the builds of each job and the logs of some derivations,
// and remembers what it was asked for.
type fakeHydra struct {
	jobset string // nixos/unstable unless set
	system string
	jobs   map[string][]fakeBuild // by attribute
	logs   []string
	status string // what is being built
	broken string // the path or attribute it answers 503 for
	asked  []string
}

type fakeBuild struct {
	id, status int
	name       string
	time       int64
	out        string
}

func (f *fakeHydra) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	what := r.URL.Path
	if what == "/api/latestbuilds" {
		what = r.URL.Query().Get("job")
	}
	f.asked = append(f.asked, what)
	id, isBuild := strings.CutPrefix(what, "/build/")
	drv, isLog := strings.CutPrefix(what, "/log/")
	switch {
	case f.broken != "" && strings.Contains(what, f.broken):
		w.WriteHeader(503)
	case isLog:
		if !slices.Contains(f.logs, drv) {
			w.WriteHeader(404)
		}
	case what == "/status":
		w.Write([]byte("[" + f.status + "]"))
	case isBuild:
		for _, builds := range f.jobs {
			for _, b := range builds {
				if strconv.Itoa(b.id) == id {
					json.NewEncoder(w).Encode(map[string]any{"buildoutputs": map[string]any{"out": map[string]string{"path": "/nix/store/" + b.out}}})
				}
			}
		}
	default:
		rows := []map[string]any{}
		for _, b := range f.jobs[what] {
			rows = append(rows, map[string]any{"id": b.id, "buildstatus": b.status, "finished": 1, "nixname": b.name, "timestamp": b.time})
		}
		json.NewEncoder(w).Encode(rows)
	}
}

const (
	drvHash = "deadbeefdeadbeefdeadbeefdeadbeef-"
	outHash = "cafef00dcafef00dcafef00dcafef00d-"
	day     = 24 * 60 * 60
)

// verdict looks up name-version.
func (f *fakeHydra) verdict(t *testing.T, name, version string) Verdict {
	t.Helper()
	srv := httptest.NewServer(f)
	defer srv.Close()
	if f.jobset == "" {
		f.jobset = "nixos/unstable"
	}
	c := &Client{BaseURL: srv.URL, Jobset: f.jobset, MaxLookups: 10, CheckCommand: "check"}
	full := name + "-" + version
	v := c.Verdict(context.Background(), name, drvHash+full+".drv", outHash+full, f.system)
	v.Detail = strings.ReplaceAll(v.Detail, srv.URL, "HYDRA")
	return v
}

func TestVerdict_LooksPastADeadJobOfTheSameName(t *testing.T) {
	f := &fakeHydra{jobs: map[string][]fakeBuild{
		"nixpkgs.plasma-workspace.x86_64-linux":             {{id: 1, name: "plasma-workspace-5.18.5", time: 100}},
		"nixpkgs.kdePackages.plasma-workspace.x86_64-linux": {{id: 9, status: 2, name: "plasma-workspace-6.8.4", out: outHash + "plasma-workspace-6.8.4"}},
	}}
	v := f.verdict(t, "plasma-workspace", "6.8.4")
	if v.Class != FailedUpstream || v.Detail != "dependency failed on Hydra for this exact output: HYDRA/build/9" {
		t.Fatalf("got %+v", v)
	}
	// Another version cannot have made the output, and nothing is left to ask
	// after the match.
	if want := []string{"nixpkgs.plasma-workspace.x86_64-linux", "nixpkgs.kdePackages.plasma-workspace.x86_64-linux", "/build/9"}; !slices.Equal(f.asked, want) {
		t.Errorf("asked for %v, want %v", f.asked, want)
	}
}

func TestVerdict_NamesTheRightJobWhenNoneMatches(t *testing.T) {
	for name, c := range map[string]struct {
		plain, haskell fakeBuild
		want           string
	}{
		"same version, though the namesake is newer": {
			fakeBuild{id: 1, name: "cairo-1.18.6", time: 900 * day}, fakeBuild{id: 2, name: "cairo-0.13", time: 990 * day}, "cairo"},
		"built about the same time": {
			fakeBuild{id: 1, name: "cairo-1.18.7", time: 900 * day}, fakeBuild{id: 2, name: "cairo-0.13", time: 901 * day}, "cairo"},
		"the plain job is dead": {
			fakeBuild{id: 1, name: "cairo-1.0", time: 100 * day}, fakeBuild{id: 2, name: "cairo-0.13", time: 900 * day}, "haskellPackages.cairo"},
		"the later guess has the version": {
			fakeBuild{id: 1, name: "cairo-1.0", time: 900 * day}, fakeBuild{id: 2, name: "cairo-1.18.6", time: 900 * day}, "haskellPackages.cairo"},
	} {
		f := &fakeHydra{jobs: map[string][]fakeBuild{
			"nixpkgs.cairo.x86_64-linux":                 {c.plain},
			"nixpkgs.haskellPackages.cairo.x86_64-linux": {c.haskell},
		}}
		b := c.plain
		if c.want != "cairo" {
			b = c.haskell
		}
		v := f.verdict(t, "cairo", "1.18.6")
		want := "none of the last 10 builds of nixpkgs." + c.want + ".x86_64-linux made this output (newest: " + b.name +
			", succeeded, HYDRA/build/" + strconv.Itoa(b.id) + "); check: check " + c.want
		if v.Class != Inconclusive || v.Detail != want {
			t.Errorf("%s:\ngot  %+v\nwant %s", name, v, want)
		}
	}
}

func TestVerdict_FallsBackToTheLog(t *testing.T) {
	log := drvHash + "gtk+odd-1.0.drv"
	for name, jobs := range map[string]map[string][]fakeBuild{
		"no job":             nil,
		"not in the last 10": {"nixpkgs.gtk+odd.x86_64-linux": {{id: 1, name: "gtk+odd-1.1"}}},
	} {
		f := &fakeHydra{jobs: jobs, logs: []string{log}}
		if v := f.verdict(t, "gtk+odd", "1.0"); v.Class != FailedUpstream || !strings.HasSuffix(v.Detail, "HYDRA/log/"+log) {
			t.Errorf("%s: got %+v", name, v)
		}
		if f.asked[0] != "nixpkgs.gtk+odd.x86_64-linux" {
			t.Errorf("%s: asked for %q, the + was lost", name, f.asked[0])
		}
	}
	f := &fakeHydra{logs: []string{"another.drv"}, system: "i686-linux"}
	v := f.verdict(t, "gtk+odd", "1.0")
	if v.Class != NoJob || !strings.HasPrefix(v.Detail, "no nixos/unstable job on i686-linux for gtk+odd, kdePackages.gtk+odd, ") || !strings.HasSuffix(v.Detail, "; check: check gtk+odd") {
		t.Errorf("no job and no log: got %+v", v)
	}
}

// A build has a log from its first line on, so the log alone reads as a failure.
func TestVerdict_ARunningBuildHasNotFailed(t *testing.T) {
	const blender = `{"id":7,"finished":0,"buildstatus":null,"buildoutputs":{"out":{"path":"/nix/store/` + outHash + `blender-5.2.3"}}}`
	f := &fakeHydra{status: `{"id":3,"finished":0,"buildoutputs":{}},` + blender, logs: []string{drvHash + "blender-5.2.3.drv"}}
	if v := f.verdict(t, "blender", "5.2.3"); v.Class != Pending || v.Detail != "Hydra is building it right now: HYDRA/build/7" {
		t.Errorf("got %+v", v)
	}
	// Listed for the steps it has left, but over.
	f.status = strings.Replace(blender, `"finished":0`, `"finished":1`, 1)
	if v := f.verdict(t, "blender", "5.2.3"); v.Class != FailedUpstream {
		t.Errorf("finished build: got %+v", v)
	}
}

func TestVerdict_AsksForRunningBuildsOnce(t *testing.T) {
	f := &fakeHydra{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Jobset: "nixos/unstable", MaxLookups: 10}
	for _, n := range []string{"aaa", "bbb"} {
		c.Verdict(context.Background(), n, drvHash+n+"-1.drv", outHash+n+"-1", "")
	}
	if n := strings.Count(strings.Join(f.asked, " "), "/status"); n != 1 {
		t.Errorf("asked %d times", n)
	}
}

// "No job" leads to the baseline and "did not make this output" is a claim, so
// both take an answer to every question.
func TestVerdict_NoAnswerIsNotANo(t *testing.T) {
	for _, broken := range []string{"haskellPackages.aeson", "/status", "/log/", "/build/5"} {
		f := &fakeHydra{broken: broken}
		if broken == "/build/5" {
			f.jobs = map[string][]fakeBuild{"nixpkgs.aeson.x86_64-linux": {{id: 5, status: 2, name: "aeson-2"}}}
		}
		if v := f.verdict(t, "aeson", "2"); v.Class != Inconclusive || v.Detail != "Hydra unreachable; check: check aeson" {
			t.Errorf("%s: got %+v", broken, v)
		}
	}
	// A build that could not be read does not hide the one that matches.
	f := &fakeHydra{broken: "/build/5", jobs: map[string][]fakeBuild{"nixpkgs.aeson.x86_64-linux": {
		{id: 5, status: 1, name: "aeson-2"}, {id: 4, status: 1, name: "aeson-2", out: outHash + "aeson-2"}}}}
	if v := f.verdict(t, "aeson", "2"); v.Class != FailedUpstream || !strings.Contains(v.Detail, "HYDRA/build/4") {
		t.Errorf("got %+v", v)
	}
}

func TestVerdict_StopsWhenHydraIsDown(t *testing.T) {
	f := &fakeHydra{broken: "x86_64-linux"}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Jobset: "nixos/unstable", MaxLookups: 10}
	for _, n := range []string{"aeson", "blender"} {
		if v := c.Verdict(context.Background(), n, drvHash+n+"-1.drv", outHash+n+"-1", ""); !v.Unreachable {
			t.Errorf("%s: got %+v", n, v)
		}
	}
	if want := slices.Repeat([]string{"nixpkgs.aeson.x86_64-linux"}, 3); !slices.Equal(f.asked, want) {
		t.Errorf("asked for %v, want one question, three times", f.asked)
	}
}

// The nixpkgs project names its jobs without the "nixpkgs." in front.
func TestVerdict_NixpkgsProject(t *testing.T) {
	f := &fakeHydra{jobset: "nixpkgs/unstable", jobs: map[string][]fakeBuild{
		"blender.x86_64-linux": {{id: 5, status: 1, name: "blender-5", out: outHash + "blender-5"}}}}
	if v := f.verdict(t, "blender", "5"); v.Class != FailedUpstream || !strings.Contains(v.Detail, "/build/5") {
		t.Errorf("got %+v", v)
	}
}
