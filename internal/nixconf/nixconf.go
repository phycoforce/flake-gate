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
	// The flake's nixConfig sets these, which replaces what anybody else says.
	FlakesSubstituters, FlakesKeys bool
}

const (
	substituters = "substituters"
	mayAskFor    = "trusted-substituters"
	keys         = "trusted-public-keys"
)

// Effective combines the sources. said is what nix printed while it planned:
// it names every setting of the flake that it ignored.
func (s Sources) Effective(said string) Config {
	wants := func(name string) (list []string, flakes bool) {
		accepted := func(n string) ([]string, bool) {
			v, set := s.Flake[n]
			return v, set && !strings.Contains(said, "ignoring untrusted flake configuration setting '"+n+"'")
		}
		if v, ok := accepted(name); ok {
			return v, true // nix sets the one with extra- first, and this replaces it
		}
		if v, ok := accepted("extra-" + name); ok {
			return slices.Concat(s.Client[name], v), false
		}
		return s.Client[name], false
	}
	c := Config{CheckSigs: s.RequireSigs}
	c.Substituters, c.FlakesSubstituters = wants(substituters)
	c.Keys, c.FlakesKeys = wants(keys)
	if s.Untrusted {
		c.Keys = s.Daemon[keys]
		// Nix tells the daemon twice, the first time without the flake's settings.
		// Each list replaces the one before it.
		first := allowed(s.Client[substituters], slices.Concat(s.Daemon[substituters], s.Daemon[mayAskFor]))
		// Before 2.34, a daemon goes by the exact words. Then nix says what it ignored.
		heard := slices.DeleteFunc(slices.Clone(c.Substituters), func(u string) bool {
			return strings.Contains(said, "ignoring untrusted substituter '"+u+"'")
		})
		c.Substituters = allowed(heard, slices.Concat(first, s.Daemon[mayAskFor]))
	}
	c.Keys = firstOfEachName(c.Keys)
	return c
}

// Allows: a daemon that does not trust this user has all of these in its lists.
func (s Sources) Allows(subs []string) bool {
	return len(Without(subs, slices.Concat(s.Daemon[substituters], s.Daemon[mayAskFor]))) == 0
}

// allowed is what a daemon takes of a list from a user it does not trust: only
// what is in its own, options included. A slash may be missing at the end.
func allowed(list, own []string) []string {
	var out []string
	for _, u := range list {
		i := slices.IndexFunc(own, func(o string) bool {
			return spelled(o, "") == spelled(u, "") || spelled(o, "") == spelled(u, "/")
		})
		if i >= 0 && !slices.Contains(out, own[i]) {
			out = append(out, own[i])
		}
	}
	return out
}

// spelled is an address with its options in order, as nix compares them since
// 2.34, and with end before them.
func spelled(sub, end string) string {
	address, options, _ := strings.Cut(sub, "?")
	list := strings.Split(options, "&")
	slices.Sort(list)
	return address + end + "?" + strings.Join(list, "&")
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

var (
	password = regexp.MustCompile(`(://[^\s'"/@:]*):[^\s'"/@]*@`)
	// Nix quotes a line it cannot read, which may be one with access-tokens.
	setting = regexp.MustCompile(` configuration line '.*' in `)
	// It names the type of a token, and that is all of it if there is none.
	gitlab = regexp.MustCompile(`(Unrecognized GitLab token type )\S+`)
)

// WithoutPasswords does the same for every address in a text, and for a setting.
func WithoutPasswords(text string) string {
	text = gitlab.ReplaceAllString(password.ReplaceAllString(text, "$1:xxxxx@"), "$1...")
	return setting.ReplaceAllString(text, " configuration line '...' in ")
}

// SameCache compares two substituters without their options.
func SameCache(a, b string) bool {
	plain := func(u string) string {
		u, _, _ = strings.Cut(u, "?")
		return strings.TrimRight(u, "/")
	}
	return plain(a) == plain(b)
}
