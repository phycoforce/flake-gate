package gate

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/phycoforce/flake-gate/internal/nixconf"
	"github.com/phycoforce/flake-gate/internal/probe"
)

// logins knows who lacks the password of a cache: this user, or the nix daemon,
// which ignores this user's netrc-file unless it trusts the user.
type logins struct {
	client  *probe.Client
	sources func() (nixconf.Sources, bool)
	cold    bool // nix planned without the daemon
}

// daemonFile is where a daemon that ignores this user takes passwords from, ""
// if it does not ignore them.
func (l logins) daemonFile() string {
	sources, known := l.sources()
	if !known || !sources.Untrusted {
		return ""
	}
	return cmp.Or(strings.Join(sources.Daemon["netrc-file"], " "), "/etc/nix/netrc")
}

// fix is what to do about a cache that turned nix away when it asked for name,
// "" if that may pass by itself.
func (l logins) fix(ctx context.Context, address, name string) string {
	if !l.client.GetsIn(ctx, address, name) {
		return l.client.PasswordFix(address)
	}
	if file := l.daemonFile(); file != "" && !l.cold {
		return fmt.Sprintf("put the password for %s in %s: the nix daemon ignores this user's netrc-file.", nixconf.Shown(address), file)
	}
	return ""
}
