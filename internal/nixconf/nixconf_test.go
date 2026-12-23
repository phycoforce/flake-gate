package nixconf

import (
	"slices"
	"testing"
)

func TestEffective(t *testing.T) {
	conf := Settings{"substituters": {"https://a/"}, "trusted-public-keys": {"a-1:A"}}
	ignored := func(name string) string {
		return "warning: ignoring untrusted flake configuration setting '" + name + "'.\nPass '--accept-flake-config' to trust it\n"
	}
	for name, c := range map[string]struct {
		s          Sources
		said       string
		subs, keys []string
	}{
		"nix.conf only": {s: Sources{Client: conf}, subs: []string{"https://a/"}, keys: []string{"a-1:A"}},
		"the flake adds": {
			s:    Sources{Client: conf, Flake: Settings{"extra-substituters": {"https://b"}, "extra-trusted-public-keys": {"b-1:B"}}},
			subs: []string{"https://a/", "https://b"}, keys: []string{"a-1:A", "b-1:B"}},
		"the flake replaces": {
			s:    Sources{Client: conf, Flake: Settings{"substituters": {"https://b"}, "trusted-public-keys": {"b-1:B"}, "extra-trusted-public-keys": {"c-1:C"}}},
			subs: []string{"https://b"}, keys: []string{"b-1:B", "c-1:C"}},
		"nix ignored one setting of the flake": {
			s:    Sources{Client: conf, Flake: Settings{"extra-substituters": {"https://b"}, "extra-trusted-public-keys": {"b-1:B"}}},
			said: ignored("extra-trusted-public-keys"), subs: []string{"https://a/", "https://b"}, keys: []string{"a-1:A"}},
		"ignoring extra- is not ignoring the plain one": {
			s:    Sources{Client: conf, Flake: Settings{"substituters": {"https://c"}, "extra-substituters": {"https://b"}}},
			said: ignored("extra-substituters"), subs: []string{"https://c"}, keys: []string{"a-1:A"}},
		"an old key of the same name comes first": {
			s:    Sources{Client: conf, Flake: Settings{"extra-trusted-public-keys": {"a-1:NEW"}}},
			subs: []string{"https://a/"}, keys: []string{"a-1:A"}},
		"the daemon does not trust the user": {
			s: Sources{Untrusted: true, Daemon: Settings{"substituters": {"https://d"}, "trusted-public-keys": {"d-1:D"}, "trusted-substituters": {"https://ok/"}},
				Client: Settings{"substituters": {"https://d", "https://mine", "https://ok?priority=1"}, "trusted-public-keys": {"d-1:D", "mine:M"}},
				Flake:  Settings{"extra-substituters": {"https://b"}, "extra-trusted-public-keys": {"b-1:B"}}},
			subs: []string{"https://d"}, keys: []string{"d-1:D"}},
		"the daemon lets the user choose from its list": {
			s: Sources{Untrusted: true, Daemon: Settings{"substituters": {"https://d", "https://e?x=1"}, "trusted-substituters": {"https://ok/"}},
				Client: Settings{"substituters": {"https://ok", "https://d/", "https://e?x=1"}}},
			subs: []string{"https://ok", "https://e?x=1"}},
		"allowed, but nobody asks for it": {
			s:    Sources{Client: Settings{"substituters": {"https://a"}, "trusted-substituters": {"https://ok"}}},
			subs: []string{"https://a"}},
	} {
		got := c.s.Effective(c.said)
		if !slices.Equal(got.Substituters, c.subs) || !slices.Equal(got.Keys, c.keys) {
			t.Errorf("%s: got %q and %q, want %q and %q", name, got.Substituters, got.Keys, c.subs, c.keys)
		}
	}
}

func TestWithout(t *testing.T) {
	got := Without([]string{"https://a/", "https://b?priority=1", "https://c/x"}, []string{"https://a?trusted=1", "https://b/", "https://c"})
	if !slices.Equal(got, []string{"https://c/x"}) {
		t.Errorf("got %q", got)
	}
}
