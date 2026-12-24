package nixexec

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/phycoforce/flake-gate/internal/nixconf"
)

// settings is the least that nix config show --json has to say.
const settings = `{"substituters":{"value":[]},"require-sigs":{"value":false}}`

// stub puts a nix on PATH that answers each subcommand with a file. The
// daemon's view of the settings is what it shows without the user's files.
func stub(t *testing.T, config, daemon, flake, store string) {
	t.Helper()
	dir := t.TempDir()
	for name, data := range map[string]string{
		"config": config, "daemon": daemon, "flake": flake, "store": store,
		"nix": "#!/bin/sh\ncase \"$1\" in config) f=config; [ \"$NIX_USER_CONF_FILES\" != /dev/null ] || f=daemon ;; eval) f=flake; [ -s '" + dir + "'/flake ] || { echo \"error: attribute 'nixConfig' in selection path 'nixConfig' not found\" >&2; exit 1; } ;; store) f=store ;; esac\n[ -s '" + dir + "'/$f ] && cat '" + dir + "'/$f\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestConfigSources(t *testing.T) {
	const conf = `{"substituters":{"value":["https://a/"]},"trusted-public-keys":{"value":["a-1:x"]},"require-sigs":{"value":true},"cores":{"value":0},"accept-flake-config":{"value":"ask"}}`
	const daemon = `{"substituters":{"value":["https://d"]},"require-sigs":{"value":false}}`
	const flake = `{"extra-substituters":["https://c"],"substituters":"https://d https://e","sandbox":false}`
	top := t.TempDir()
	sub := filepath.Join(top, "hosts", "x")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(top, "flake.nix"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	client := nixconf.Settings{"substituters": {"https://a/"}, "trusted-public-keys": {"a-1:x"}, "accept-flake-config": {"ask"}}
	asks := nixconf.Settings{"extra-substituters": {"https://c"}, "substituters": {"https://d", "https://e"}}

	for name, c := range map[string]struct {
		dir, conf, flake, store string
		elsewhere               bool
		want                    nixconf.Sources
	}{
		"trusted":            {top, conf, flake, `{"trusted":true}`, false, nixconf.Sources{Client: client, RequireSigs: true, Flake: asks}},
		"below the flake":    {sub, conf, flake, `{"trusted":1}`, false, nixconf.Sources{Client: client, RequireSigs: true, Flake: asks}},
		"nix does not say":   {top, conf, "", `{"trusted":null}`, false, nixconf.Sources{Client: client, RequireSigs: true}},
		"another flake":      {top, conf, flake, `{}`, true, nixconf.Sources{Client: client, RequireSigs: true, FlakeUnknown: true, NoSigCheck: "the toplevel is not the flake in this directory"}},
		"no flake here":      {t.TempDir(), conf, flake, `{}`, false, nixconf.Sources{Client: client, RequireSigs: true, FlakeUnknown: true, NoSigCheck: "the toplevel is not the flake in this directory"}},
		"untrusted, old nix": {top, conf, flake, `{"trusted":0}`, false, nixconf.Sources{Client: client, Untrusted: true, Daemon: nixconf.Settings{"substituters": {"https://d"}}, Flake: asks}},
		"untrusted":          {top, conf, flake, `{"trusted":false}`, false, nixconf.Sources{Client: client, Untrusted: true, Daemon: nixconf.Settings{"substituters": {"https://d"}}, Flake: asks}},
	} {
		stub(t, c.conf, daemon, c.flake, c.store)
		if got, err := ConfigSources(context.Background(), c.dir, c.elsewhere, nil, false); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\ngot  %+v, %v\nwant %+v", name, got, err, c.want)
		}
	}
}

// Without an answer, nobody would notice a key nix does not trust.
func TestConfigSources_NoAnswerIsAnError(t *testing.T) {
	const good = `{"substituters":{"value":["https://a"]},"require-sigs":{"value":true}}`
	top := t.TempDir()
	if err := os.WriteFile(filepath.Join(top, "flake.nix"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for bad, unreadable := range map[string]bool{
		"":                                      false, // exit 1
		"not json":                              true,
		"{}":                                    true,
		`{"version":1,"settings":` + good + `}`: true,
		`{"require-sigs":{"value":true}}`:       true,
		`{"substituters":{"value":["https://a"]}}`:   true,
		strings.Replace(good, "true", `"always"`, 1): true,
	} {
		stub(t, bad, good, "", `{"trusted":true}`)
		if _, err := ConfigSources(context.Background(), top, false, nil, false); err == nil || errors.Is(err, ErrUnreadable) != unreadable {
			t.Errorf("%q: err = %v", bad, err)
		}
		stub(t, good, bad, "", `{"trusted":false}`)
		if _, err := ConfigSources(context.Background(), top, false, nil, false); err == nil || errors.Is(err, ErrUnreadable) != unreadable {
			t.Errorf("from the daemon, %q: err = %v", bad, err)
		}
	}
}

// The daemon does not know what this user has switched on, and ignores the caches
// this user asks for.
func TestConfigSources_AsksWhatAnUntrustedUserGets(t *testing.T) {
	dir := t.TempDir()
	stub := `#!/bin/sh
case "$1 $NIX_USER_CONF_FILES $*" in
*"--extra-experimental-features nix-command"*) ;;
*) echo "error: experimental Nix feature 'nix-command' is disabled" >&2; exit 1 ;;
esac
case "$1 $*" in
"store "*) echo '{"trusted":false}' ;;
"config "*https://mine*) echo '{"substituters":{"value":["https://daemon","https://mine"]},"secret-key-files":{"value":["/gone"]},"require-sigs":{"value":true}}' ;;
"config "*) echo '{"substituters":{"value":["https://daemon"]},"require-sigs":{"value":true}}' ;;
"eval "*) echo '{"extra-trusted-public-keys":["f-1:F"]}' ;;
esac
`
	for name, data := range map[string]string{"nix": stub, "flake.nix": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for count, want := range map[bool][]string{false: {"https://daemon"}, true: {"https://daemon", "https://mine"}} {
		s, err := ConfigSources(context.Background(), dir, false, []string{"--option", "extra-substituters", "https://mine"}, count)
		if got := s.Effective("").Substituters; err != nil || !slices.Equal(got, want) || s.NoTrust != "" || s.FlakeUnknown {
			t.Errorf("arguments count: %v: got %v, %v, %+v", count, got, err, s)
		}
		if unreadable := s.NoSigCheck != ""; unreadable != count { // only this user signs with that file
			t.Errorf("arguments count: %v: %q", count, s.NoSigCheck)
		}
	}
}

func TestConfigSources_SaysWhyNixDoesNotAnswer(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\necho 'error: https://me:secret@h is not a setting' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := ConfigSources(context.Background(), dir, false, nil, false); err == nil || err.Error() != "cannot tell which caches nix uses: exit status 1, https://me:xxxxx@h is not a setting" {
		t.Errorf("err = %v", err)
	}
}

func TestConfigSources_KeysNixSignsWith(t *testing.T) {
	top := t.TempDir()
	if err := os.WriteFile(filepath.Join(top, "flake.nix"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	file := filepath.Join(top, "sk")
	if err := os.WriteFile(file, []byte("mine-1:"+base64.StdEncoding.EncodeToString(priv)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	conf := func(f string) string {
		return `{"substituters":{"value":[]},"trusted-public-keys":{"value":["a-1:x"]},"secret-key-files":{"value":["` + f + `"]},"require-sigs":{"value":true}}`
	}
	stub(t, conf(file), "", "", `{}`)
	s, _ := ConfigSources(context.Background(), top, false, nil, false)
	if want := []string{"a-1:x", "mine-1:" + base64.StdEncoding.EncodeToString(pub)}; !slices.Equal(s.Client["trusted-public-keys"], want) || s.NoSigCheck != "" {
		t.Errorf("got %q, %q", s.Client["trusted-public-keys"], s.NoSigCheck)
	}
	stub(t, conf(file+".gone"), "", "", `{}`)
	if s, _ := ConfigSources(context.Background(), top, false, nil, false); s.NoSigCheck == "" {
		t.Error("an unreadable key must switch the check off, and say so")
	}
}

func TestConfigSources_UnreadableNixConfig(t *testing.T) {
	top := t.TempDir()
	if err := os.WriteFile(filepath.Join(top, "flake.nix"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	stub(t, `{"substituters":{"value":["https://a"]},"require-sigs":{"value":true}}`, "", "not json", `{}`)
	if s, err := ConfigSources(context.Background(), top, false, nil, false); err != nil || !s.FlakeUnknown || s.NoSigCheck == "" {
		t.Errorf("got %+v, %v", s, err)
	}
}

func TestSettingsIn(t *testing.T) {
	got := settingsIn(strings.Fields("--override-input nixpkgs x --option extra-substituters https://a --extra-trusted-public-keys k:x --impure --no-require-sigs --substituters https://b --netrc-file /n --option cores"))
	if want := "--option extra-substituters https://a --extra-trusted-public-keys k:x --no-require-sigs --substituters https://b --netrc-file /n"; strings.Join(got, " ") != want {
		t.Errorf("got %q", got)
	}
}

// Lix has no "store info".
func TestConfigSources_AsksLixWhoIsTrusted(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\ncase \"$1 $2\" in 'config show') echo '" + settings + "' ;; 'store ping') echo '{\"trusted\":false}' ;; *) exit 1 ;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if s, err := ConfigSources(context.Background(), dir, true, nil, false); err != nil || !s.Untrusted {
		t.Errorf("got %+v, %v, want an untrusted user", s, err)
	}
}

func TestNetrcFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\necho \"/$*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if got := NetrcFile(context.Background(), dir, []string{"--impure", "--option", "netrc-file", "/n"}); got != "/config show netrc-file --option netrc-file /n --extra-experimental-features nix-command --log-format raw" {
		t.Errorf("got %q", got)
	}
}

// The user may only have switched it on for nix build, in the arguments after --.
func TestDerivationShow_SwitchesTheCommandOn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\necho \"$*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if docs, err := DerivationShow(context.Background(), dir, "/s", []string{"/a.drv", "/b.drv"}, 1); err != nil || len(docs) != 2 || string(docs[1]) != "derivation show --store /s /b.drv --extra-experimental-features nix-command --log-format raw\n" {
		t.Errorf("got %q, %v", docs, err)
	}
}

// Nix and Lix each have words for it, and Nix 2.36 may add a reason.
func TestDryRunPlan_AFeatureIsOff(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\nprintf '%s\\n' \"$STUB_SAYS\" >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for said, want := range map[string]string{
		"error: experimental Nix feature 'nix-command' is disabled; add '--extra-experimental-features nix-command' to enable it":                                                                      "nix-command",
		"error: experimental Lix feature 'flakes' is disabled; use '--extra-experimental-features flakes' to override":                                                                                 "flakes",
		"error: experimental Nix feature 'flakes' is disabled (for a reason); add '--extra-experimental-features flakes' to enable it":                                                                 "flakes",
		"warning: Ignoring setting 'accept-flake-config' because experimental feature 'flakes' is not enabled\nerror: experimental Nix feature 'nix-command' is disabled; add '--extra-expe' to do so": "nix-command",
		// The flake is to blame for all of these.
		"error: experimental Nix feature 'pipe-operators' is disabled; add '--extra-experimental-features pipe-operators' to enable it":        "",
		"warning: Ignoring setting 'accept-flake-config' because experimental feature 'flakes' is not enabled\nerror: attribute 'x' missing":   "",
		"trace: experimental Nix feature 'flakes' is disabled\nerror: broken":                                                                  "",
		"error: Cannot build 'x'.\n       Last 1 log lines:\n       > error: experimental Nix feature 'nix-command' is disabled; add it":       "",
		"error: experimental Nix feature 'nix-command' is disabled; add it\nerror: a program that the flake runs said that, and this is worse": "",
	} {
		t.Setenv("STUB_SAYS", said)
		_, rc, err := DryRunPlan(context.Background(), DryRunOptions{Dir: dir})
		var trouble Trouble
		if errors.As(err, &trouble); want == "" && (rc != 1 || err != nil) || want != "" && trouble != featureOff(want) {
			t.Errorf("%s:\n got rc %d, err %v, want %q", said, rc, err, want)
		}
	}
	const add = "add this line at the end of your nix.conf, usually ~/.config/nix/nix.conf: extra-experimental-features = nix-command flakes"
	t.Setenv("NIX_CONFIG", "extra-access-tokens = github.com=x")
	if got := featureOff("nix-command").Next; got != add {
		t.Errorf("got %q", got)
	}
	t.Setenv("NIX_CONFIG", "experimental-features = nix-command")
	if got := featureOff("nix-command").Next; got != strings.Replace(add, "your nix.conf, usually ~/.config/nix/nix.conf", "$NIX_CONFIG, which wins over nix.conf", 1) {
		t.Errorf("got %q, though $NIX_CONFIG wins over the file", got)
	}
	t.Setenv("NIX_CONFIG", "")
	// The flake can do that too, if nix accepts its settings.
	if got := featureOff("flakes").Next; !strings.Contains(got, "the flake's nixConfig") || !strings.HasSuffix(got, add) {
		t.Errorf("got %q", got)
	}
}

// Each version has words for a daemon that is not there, does not answer or goes away.
func TestDryRunPlan_NoDaemon(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\nprintf '%s\\n' \"$STUB_SAYS\" >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for said, why := range map[string]string{
		"error:\n       … while fetching the input 'path:.'\n\n       error: cannot connect to socket at '/s': No such file or directory": "cannot connect to socket at '/s': No such file or directory",
		"error: could not connect to any lix socket (tried /s)":                                                                           "could not connect to any lix socket (tried /s)",
		"error: cannot open connection to remote store 'ssh-ng://me:secret@h': error: reading from file: Connection reset by peer":        "cannot open connection to remote store 'ssh-ng://me:xxxxx@h': error: reading from file: Connection reset by peer",
		"error:\n       … while evaluating x\n\n       error: reading from file: Connection reset by peer":                                "reading from file: Connection reset by peer",
		"error: write of 72 bytes: Broken pipe":                           "write of 72 bytes: Broken pipe",
		"error: read failed: Connection reset by peer":                    "read failed: Connection reset by peer",
		"error: Nix daemon disconnected unexpectedly (maybe it crashed?)": "Nix daemon disconnected unexpectedly (maybe it crashed?)",
		"error: stream ended unexpectedly":                                "stream ended unexpectedly",
		"error: failed to start SSH connection to 'cache'":                "failed to start SSH connection to 'cache'",
		"error: cannot connect to 'cache'":                                "cannot connect to 'cache'",
		// The flake is to blame for these.
		"trace: error: cannot connect to socket at '/s'\nerror: broken":                                          "",
		"error: Cannot build 'x'.\n       Last 1 log lines:\n       > error: cannot connect to socket at '/s'":   "",
		"error: cannot connect to socket at '/s'\nerror: a program that the flake runs said that, this is worse": "",
	} {
		t.Setenv("STUB_SAYS", said)
		_, rc, err := DryRunPlan(context.Background(), DryRunOptions{Dir: dir})
		var trouble Trouble
		if errors.As(err, &trouble); why == "" && (rc != 1 || err != nil) || why != "" && (trouble.Why != "nix cannot reach its store or a cache: "+why || trouble.Permanent || trouble.Next == "") {
			t.Errorf("%s:\n got rc %d, err %+v", said, rc, trouble)
		}
	}
}

// A flake that failed is to blame if nix can build something else, in the same place and
// with the same settings.
func TestWorks(t *testing.T) {
	defer func(d time.Duration) { signalTime = d }(signalTime)
	signalTime = time.Millisecond
	asked := map[string]bool{}
	const badStore = "correct what nix complains about. The store is set in $FLAKE_GATE_STORE, in $NIX_REMOTE or in nix.conf."
	const busy = "GC Warning: Marker thread creation failed\nerror: Resource temporarily unavailable"
	for name, c := range map[string]struct {
		build, config string // what each call says before it fails
		want          *Trouble
	}{
		"it works":                 {"", "", nil},
		"a mistake in nix.conf":    {"error: Boolean setting 'x' has invalid value 'y'", "error: Boolean setting 'x' has invalid value 'y'", &Trouble{"nix fails without this flake too: Boolean setting 'x' has invalid value 'y'", "correct what nix complains about, in a nix.conf, in $NIX_CONFIG or in the arguments after --.", true}},
		"no access to the store":   {"error:\n       error: opening lock file '/l': Permission denied", "", &Trouble{"nix fails without this flake too: opening lock file '/l': Permission denied", "re-run it. If that does not help, correct what nix complains about, or start the nix daemon.", false}},
		"a store it does not know": {"error: don't know how to open Nix store with scheme 'x'", "", &Trouble{"nix fails without this flake too: don't know how to open Nix store with scheme 'x'", badStore, true}},
		"a store below a symlink":  {"error: the path '\"/x\"' is a symlink; this is not allowed for the Nix store and its parent directories", "", &Trouble{"nix fails without this flake too: the path '\"/x\"' is a symlink; this is not allowed for the Nix store and its parent directories", badStore, true}},
		"no address of a store":    {"error: Cannot parse Nix store 'x'\nTry 'nix --help' for more information.", "", &Trouble{"nix fails without this flake too: Cannot parse Nix store 'x'", badStore, true}},
		"a store needs a feature":  {"error: experimental Nix feature 'read-only-local-store' is disabled; add x", "", &Trouble{"nix fails without this flake too: experimental Nix feature 'read-only-local-store' is disabled; add x", badStore, true}},
		"a store that is a file":   {"error: creating directory '/f/nix/store': Not a directory", "", &Trouble{"nix fails without this flake too: creating directory '/f/nix/store': Not a directory", badStore, true}},
		"a store in a file, lix":   {"error: '/f' is not a directory", "", &Trouble{"nix fails without this flake too: '/f' is not a directory", badStore, true}},
		"an option of a store":     {"error: Boolean setting 'read-only' has invalid value 'x'", "", &Trouble{"nix fails without this flake too: Boolean setting 'read-only' has invalid value 'x'", badStore, true}},
		"no host for a store":      {"error: invalid SSH authority: '-x': host name must not start with '-'", "", &Trouble{"nix fails without this flake too: invalid SSH authority: '-x': host name must not start with '-'", badStore, true}},
		"a newer store":            {"error: current Nix store schema is version 11, but I only support 10", "", &Trouble{"nix fails without this flake too: current Nix store schema is version 11, but I only support 10", badStore, true}},
		"a relative store":         {"error: not an absolute path: 'x'", "", &Trouble{"nix fails without this flake too: not an absolute path: 'x'", badStore, true}},
		"then it is stopped":       {"error: x", "kill", &Trouble{"nix fails without this flake too: x", "re-run it. If that does not help, correct what nix complains about, or start the nix daemon.", false}},
		"it does not say why":      {" ", "", &Trouble{"nix fails without this flake too: exit status 1", "re-run it. If that does not help, correct what nix complains about, or start the nix daemon.", false}},
		"no daemon":                {"error: cannot connect to socket at '/s': Connection refused", "", &Trouble{"nix cannot reach its store or a cache: cannot connect to socket at '/s': Connection refused", "re-run it. If that does not help, the nix daemon or that cache may not be running, or may not let this user in.", false}},
		"there are many processes": {busy, busy, &Trouble{"nix fails without this flake too: Resource temporarily unavailable", "re-run it. If that does not help, there may be too many processes, or not enough memory.", false}},
	} {
		dir := t.TempDir()
		stub := "#!/bin/sh\necho \"$*\" >>'" + dir + "/calls'\ncase $1 in build) says=$BUILD ;; *) says=$CONFIG ;; esac\n[ \"$says\" != kill ] || kill -KILL $$\n[ -z \"$says\" ] || { echo \"$says\" >&2; exit 1; }\n"
		if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("BUILD", c.build)
		t.Setenv("CONFIG", c.config)
		err := Works(context.Background(), DryRunOptions{
			Dir: dir, Toplevel: ".#x", AcceptFlakeConfig: true, Store: "/cold",
			ExtraArgs: []string{"--override-input", "a", "b", "--store", "/first", "--option", "max-jobs", "1", "--store", "/own"}, // the last one counts
		})
		var got Trouble
		if errors.As(err, &got); (err == nil) != (c.want == nil) || c.want != nil && got != *c.want {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
		calls, _ := os.ReadFile(dir + "/calls")
		first, _, _ := strings.Cut(string(calls), "\n")
		if !strings.HasPrefix(first, "build --expr derivation {") || !strings.Contains(first, " --store /cold --option max-jobs 1 --store /first --store /own --extra-experimental-features nix-command --option substitute false ") {
			t.Errorf("%s: asked %q", name, first)
		}
		if asked[first] { // nix would find what it wrote the last time
			t.Errorf("%s: asked the same again", name)
		}
		asked[first] = true
		for _, not := range []string{".#x", "--override-input", "--accept-flake-config"} { // that would need the flake, or a feature
			if strings.Contains(first, not) {
				t.Errorf("%s: asked %q", name, first)
			}
		}
	}
	t.Setenv("BUILD", "")
	if err := Works(context.Background(), DryRunOptions{ExtraArgs: []string{"--store"}}); err != nil { // nix complains about that itself
		t.Error(err)
	}
}

func TestFlakeMetadata_TellsABrokenFlakeFromABrokenNix(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\ncase $1 in build) exit $WORKS ;; esac\necho 'error: https://me:secret@h/x' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for works, want := range map[string]bool{"0": false, "1": true} {
		t.Setenv("WORKS", works)
		err := FlakeMetadata(context.Background(), dir, ".#x", false)
		if trouble := (Trouble{}); err == nil || errors.As(err, &trouble) != want {
			t.Errorf("another build exits %s: got %v", works, err)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("another build exits %s: %v", works, err)
		}
	}
	var log strings.Builder // which is public, in GitHub Actions
	if _, err := FlakeUpdate(context.Background(), dir, ".#x", nil, false, &log); err == nil || log.String() != "error: https://me:xxxxx@h/x\n" {
		t.Errorf("err %v, logged %q", err, &log)
	}
}

// The daemon may be restarting. A user it does not trust would pass for trusted.
func TestConfigSources_ADaemonThatIsNotThereIsNoAnswer(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\n[ \"$1\" != store ] || { echo \"error: cannot connect to socket\" >&2; exit 1; }\necho '" + settings + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if s, err := ConfigSources(context.Background(), t.TempDir(), false, nil, false); err != nil || !strings.HasSuffix(s.NoTrust, "trusts this user: exit status 1, cannot connect to socket") {
		t.Errorf("got %+v, %v", s, err)
	}
}

// Some versions obey FORCE_COLOR even into a pipe, and then nothing is recognized.
func TestReadable_NixAlwaysAnswersInPlainText(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\ncase \"$IN_SYSTEMD$NO_COLOR$LC_ALL $*\" in 1C*\"--log-format raw\") ;; *) false ;; esac || echo \"$*\" >>'" + dir + "/coloured'\ncase \"$1\" in config) echo '" + settings + "' ;; store|eval) echo '{\"trusted\":false}' ;; esac\n"
	for name, data := range map[string]string{"nix": stub, "flake.nix": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NO_COLOR", "")
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("IN_SYSTEMD", "0") // with 1, no line of a plan would be recognized
	ctx := context.Background()
	_, _, errs := DryRunPlan(ctx, DryRunOptions{Dir: dir})
	_, err := ConfigSources(ctx, dir, false, nil, false)
	errs = errors.Join(errs, err, FlakeMetadata(ctx, dir, ".#x", false))
	_, err = FlakeUpdate(ctx, dir, ".#x", nil, false, io.Discard)
	errs = errors.Join(errs, err)
	_, err = DerivationShow(ctx, dir, "", []string{"x"}, 0)
	if errs = errors.Join(errs, err); errs != nil {
		t.Error(errs)
	}
	NetrcFile(ctx, dir, nil)
	if got, err := os.ReadFile(dir + "/coloured"); err == nil {
		t.Errorf("in colour, or in any format:\n%s", got)
	}
}

// Going on without an answer would skip the check of caches and keys.
func TestConfigSources_AStoppedNixIsNoAnswer(t *testing.T) {
	top := t.TempDir()
	if err := os.WriteFile(filepath.Join(top, "flake.nix"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { signalTime = d }(signalTime)
	signalTime = time.Millisecond
	for _, call := range []string{"config show", "store info", "daemon config", "eval --json"} {
		for _, stop := range []string{"kill -KILL $$", "echo 'error: interrupted by the user' >&2; exit 1"} {
			dir := t.TempDir()
			stub := `#!/bin/sh
call="$1 $2"
[ "$NIX_USER_CONF_FILES" != /dev/null ] || call="daemon config"
if [ "$call" = "` + call + `" ]; then ` + stop + `; fi
case "$call" in "store info") echo '{"trusted":false}' ;; *) echo '` + settings + `' ;; esac
`
			if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			if _, err := ConfigSources(context.Background(), top, false, nil, false); !errors.Is(err, ErrStopped) {
				t.Errorf("%s, %s: err %v", call, stop, err)
			}
		}
	}
}

// The answer is kept for the whole run.
func TestNetrcFile_AsksAgainWhenNixWasStopped(t *testing.T) {
	defer func(d time.Duration) { signalTime = d }(signalTime)
	signalTime = time.Millisecond
	dir := t.TempDir()
	stub := "#!/bin/sh\n[ -e '" + dir + "/asked' ] || { touch '" + dir + "/asked'; kill -KILL $$; }\necho /n\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if got := NetrcFile(context.Background(), dir, nil); got != "/n" {
		t.Errorf("got %q", got)
	}
}
