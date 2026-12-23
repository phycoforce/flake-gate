// Package nixconf works out which caches and keys nix goes by. It follows
// nix's own rules, because a cache or key that only looks usable means a
// package that compiles.
package nixconf

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Settings are nix settings by name. Only lists are kept.
type Settings map[string][]string

// Sources is everything the answer depends on.
type Sources struct {
	Client      Settings // what this user's nix is configured with
	Daemon      Settings // the same without the user's own configuration
	RequireSigs bool
	Flake       Settings // the flake's nixConfig
	// FlakeUnknown: the toplevel is another flake, whose nixConfig may add
	// caches and keys.
	FlakeUnknown bool
	// NoSigCheck says why signatures cannot be checked, "" if they can.
	NoSigCheck string
	// Untrusted: the daemon does not let this user add caches or keys.
	Untrusted bool
	// NoTrust says why that is not known, "" if it is.
	NoTrust string
}

// Config is what nix goes by.
type Config struct {
	Substituters []string
	Keys         []string // one per name
	CheckSigs    bool
}

const (
	substituters = "substituters"
	mayAskFor    = "trusted-substituters"
	keys         = "trusted-public-keys"
)

// Effective combines the sources. said is what nix printed while it planned:
// it names every setting of the flake that it ignored.
func (s Sources) Effective(said string) Config {
	wants := func(name string) []string {
		list := s.Client[name]
		accepted := func(n string) ([]string, bool) {
			v, set := s.Flake[n]
			return v, set && !strings.Contains(said, "ignoring untrusted flake configuration setting '"+n+"'")
		}
		if v, ok := accepted(name); ok {
			list = v // replaces, unlike the one with extra-
		}
		if v, ok := accepted("extra-" + name); ok {
			list = slices.Concat(list, v)
		}
		return list
	}
	c := Config{Substituters: wants(substituters), Keys: wants(keys), CheckSigs: s.RequireSigs}
	if s.Untrusted {
		c.Keys = s.Daemon[keys]
		// The user's list still replaces the daemon's, without what is not allowed
		// word for word, options included.
		allowed := slices.Concat(s.Daemon[substituters], s.Daemon[mayAskFor])
		c.Substituters = slices.DeleteFunc(slices.Clone(c.Substituters), func(u string) bool {
			return !slices.Contains(allowed, u) && !slices.Contains(allowed, u+"/")
		})
	}
	c.Keys = firstOfEachName(c.Keys)
	return c
}

// firstOfEachName: nix keeps one key per name, the first. A cache with a new
// key and the old name stays untrusted as long as the old key is listed first.
func firstOfEachName(list []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, k := range list {
		name, _, _ := strings.Cut(k, ":")
		if !seen[name] {
			seen[name] = true
			out = append(out, k)
		}
	}
	return out
}

// Without lists the substituters that are not among others, whatever options
// they carry.
func Without(subs, others []string) []string {
	var out []string
	for _, u := range subs {
		if !slices.ContainsFunc(others, func(o string) bool { return SameCache(u, o) }) {
			out = append(out, u)
		}
	}
	return out
}

// Shown is a substituter as it may be printed: without a password.
func Shown(sub string) string {
	if u, err := url.Parse(sub); err == nil {
		if u.User == nil {
			return sub
		}
		return u.Redacted()
	}
	scheme, rest, _ := strings.Cut(sub, "://")
	return scheme + "://" + rest[strings.LastIndexByte(rest, '@')+1:]
}

var password = regexp.MustCompile(`(://[^\s'"/@:]*):[^\s'"/@]*@`)

// WithoutPasswords does the same for every address in a text.
func WithoutPasswords(text string) string { return password.ReplaceAllString(text, "$1:xxxxx@") }

// SameCache compares two substituters without their options.
func SameCache(a, b string) bool {
	plain := func(u string) string {
		u, _, _ = strings.Cut(u, "?")
		return strings.TrimRight(u, "/")
	}
	return plain(a) == plain(b)
}
