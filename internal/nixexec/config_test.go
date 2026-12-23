package nixexec

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/phycoforce/flake-gate/internal/nixconf"
)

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
		"another flake":      {top, conf, flake, "", true, nixconf.Sources{Client: client, RequireSigs: true, FlakeUnknown: true, NoSigCheck: "the toplevel is not the flake in this directory"}},
		"no flake here":      {t.TempDir(), conf, flake, "", false, nixconf.Sources{Client: client, RequireSigs: true, FlakeUnknown: true, NoSigCheck: "the toplevel is not the flake in this directory"}},
		"untrusted, old nix": {top, conf, flake, `{"trusted":0}`, false, nixconf.Sources{Client: client, Untrusted: true, Daemon: nixconf.Settings{"substituters": {"https://d"}}, Flake: asks}},
		"untrusted":          {top, conf, flake, `{"trusted":false}`, false, nixconf.Sources{Client: client, Untrusted: true, Daemon: nixconf.Settings{"substituters": {"https://d"}}, Flake: asks}},
	} {
		stub(t, c.conf, daemon, c.flake, c.store)
		if got, ok := ConfigSources(context.Background(), c.dir, c.elsewhere, nil); !ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\ngot  %+v, %v\nwant %+v", name, got, ok, c.want)
		}
	}
	for _, bad := range []string{"", "not json"} {
		stub(t, bad, "", "", "")
		if _, ok := ConfigSources(context.Background(), top, false, nil); ok {
			t.Errorf("%q: ok", bad)
		}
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
		return `{"trusted-public-keys":{"value":["a-1:x"]},"secret-key-files":{"value":["` + f + `"]},"require-sigs":{"value":true}}`
	}
	stub(t, conf(file), "", "", "")
	s, _ := ConfigSources(context.Background(), top, false, nil)
	if want := []string{"a-1:x", "mine-1:" + base64.StdEncoding.EncodeToString(pub)}; !slices.Equal(s.Client["trusted-public-keys"], want) || s.NoSigCheck != "" {
		t.Errorf("got %q, %q", s.Client["trusted-public-keys"], s.NoSigCheck)
	}
	stub(t, conf(file+".gone"), "", "", "")
	if s, _ := ConfigSources(context.Background(), top, false, nil); s.NoSigCheck == "" {
		t.Error("an unreadable key must switch the check off, and say so")
	}
}

func TestConfigSources_UnreadableNixConfig(t *testing.T) {
	top := t.TempDir()
	if err := os.WriteFile(filepath.Join(top, "flake.nix"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	stub(t, `{"substituters":{"value":["https://a"]}}`, "", "not json", "")
	if s, ok := ConfigSources(context.Background(), top, false, nil); !ok || !s.FlakeUnknown || s.NoSigCheck == "" {
		t.Errorf("got %+v, %v", s, ok)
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
	stub := "#!/bin/sh\ncase \"$1 $2\" in 'config show') echo '{}' ;; 'store ping') echo '{\"trusted\":false}' ;; *) exit 1 ;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if s, ok := ConfigSources(context.Background(), dir, true, nil); !ok || !s.Untrusted {
		t.Errorf("got %+v, %v, want an untrusted user", s, ok)
	}
}

func TestNetrcFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nix"), []byte("#!/bin/sh\necho \"/$*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if got := NetrcFile(context.Background(), dir, []string{"--impure", "--option", "netrc-file", "/n"}); got != "/config show netrc-file --option netrc-file /n" {
		t.Errorf("got %q", got)
	}
}
