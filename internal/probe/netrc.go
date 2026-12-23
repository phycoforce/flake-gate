package probe

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"

	"github.com/phycoforce/flake-gate/internal/nixconf"
)

// netrc returns the file nix takes passwords for caches from, read only once.
func (c *Client) netrc() (file, text string, err error) {
	c.netrcOnce.Do(func() {
		if c.NetrcFile == nil {
			return
		}
		if c.netrcPath = c.NetrcFile(); c.netrcPath == "" {
			return
		}
		data, err := os.ReadFile(c.netrcPath)
		c.netrcText, c.netrcErr = string(data), err
	})
	return c.netrcPath, c.netrcText, c.netrcErr
}

// authorize adds the login nix has for the host of req, and none of another host.
func (c *Client) authorize(req *http.Request) {
	req.Header.Del("Authorization")
	if _, own := req.URL.User.Password(); own {
		return // net/http sends it
	}
	_, text, _ := c.netrc()
	if user, password, ok := login(text, req.URL.Hostname(), req.URL.User.Username()); ok {
		req.SetBasicAuth(user, password)
	}
}

// OnlyWithLogin reports whether sub has name for those with a password in nix's
// netrc-file, and for nobody else.
func (c *Client) OnlyWithLogin(ctx context.Context, sub, name string) bool {
	u, err := url.Parse(sub)
	if err != nil || OffWeb(sub) {
		return false
	}
	_, text, _ := c.netrc()
	if _, own := u.User.Password(); own {
		return false
	}
	if _, _, ok := login(text, u.Hostname(), u.User.Username()); !ok {
		return false
	}
	if status, _, err := c.get(ctx, c.probeTimeout(), sub, name); err != nil || status != 200 {
		return false
	}
	u.User = nil
	status, _, err := (&Client{HTTP: c.HTTP}).get(ctx, c.probeTimeout(), u.String(), name)
	return err == nil && status >= 400 && status < 500
}

// WantsLogin reports whether sub hides itself, or one of the paths it was found
// to have, from those without the login.
func (c *Client) WantsLogin(ctx context.Context, sub string, paths []string) bool {
	if c.OnlyWithLogin(ctx, sub, "nix-cache-info") {
		return true
	}
	var hidden atomic.Bool
	each(len(paths), 64, func(i int) {
		if _, has := c.found.Load(sub + " " + hashOf(paths[i])); has && !hidden.Load() && c.OnlyWithLogin(ctx, sub, NarinfoOf(paths[i])) {
			hidden.Store(true)
		}
	})
	return hidden.Load()
}

// GetsIn reports whether sub takes the login this user has, or needs none.
func (c *Client) GetsIn(ctx context.Context, sub, name string) bool {
	status, _, err := c.get(ctx, c.probeTimeout(), sub, name)
	return err == nil && status != 401
}

// NetrcPath is the file the logins come from.
func (c *Client) NetrcPath() string {
	file, _, _ := c.netrc()
	return file
}

// PasswordFix says why a cache that wants a password did not get the right one.
func (c *Client) PasswordFix(sub string) string {
	shown, host, user := nixconf.Shown(sub), sub, ""
	if u, err := url.Parse(sub); err == nil {
		if _, own := u.User.Password(); own {
			return shown + " refuses the password in its address - correct it."
		}
		host, user = u.Hostname(), u.User.Username()
	}
	file, text, err := c.netrc()
	_, _, known := login(text, host, user)
	switch {
	case file == "":
		return shown + " wants a password. Put it in the netrc-file of your nix.conf."
	case os.IsNotExist(err):
		return fmt.Sprintf("%s wants a password. Put it in %s, or set another netrc-file in nix.conf.", shown, file)
	case err != nil:
		return fmt.Sprintf("%s wants a password, and this user cannot read nix's %s. Set netrc-file in ~/.config/nix/nix.conf to one you can read.", shown, file)
	case !known:
		return fmt.Sprintf("%s wants a password, and %s has none for %s - add it.", shown, file, host)
	}
	return fmt.Sprintf("%s refuses the password for %s in %s - correct it.", shown, host, file)
}

// login finds the entry of a netrc file for host, and for user if the address
// names one, the way curl does for nix. Cachix writes entries without a login.
func login(text, host, user string) (name, password string, ok bool) {
	words := netrcWords(text)
	for i := 0; i < len(words); {
		ours := false
		switch strings.ToLower(words[i]) {
		case "default":
			ours = true
			i++
		case "machine":
			ours = i+1 < len(words) && strings.EqualFold(words[i+1], host)
			i += 2
		default:
			i++
			continue
		}
		name, password = "", ""
		// To the end of the entry, whoever it is for: a value may look like a keyword.
		for ; i+1 < len(words); i += 2 {
			key := strings.ToLower(words[i])
			if key == "machine" || key == "default" {
				break
			}
			switch key {
			case "login":
				name = words[i+1]
			case "password":
				password = words[i+1]
			}
		}
		if ours && (user == "" || name == "" || name == user) {
			return cmp.Or(user, name), password, true
		}
	}
	return "", "", false
}

// netrcWords leaves out comments and macros.
func netrcWords(text string) []string {
	var words []string
	macro := false
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		macro = (macro || strings.HasPrefix(line, "macdef")) && line != ""
		if macro || strings.HasPrefix(line, "#") {
			continue
		}
		for line != "" {
			var word string
			if line[0] == '"' {
				word, line = quoted(line[1:])
			} else if end := strings.IndexAny(line, " \t"); end < 0 {
				word, line = line, ""
			} else {
				word, line = line[:end], line[end:]
			}
			words = append(words, word)
			line = strings.TrimLeft(line, " \t")
		}
	}
	return words
}

// quoted reads up to the closing quote; a backslash keeps what follows it.
func quoted(s string) (word, rest string) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '"':
			return b.String(), s[i+1:]
		case s[i] == '\\' && i+1 < len(s):
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String(), ""
}
