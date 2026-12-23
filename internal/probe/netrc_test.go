package probe

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/phycoforce/flake-gate/internal/cachetest"
)

func TestLogin(t *testing.T) {
	const file = `# a comment machine c.example password no
machine a.example login me password one
machine b.cachix.org password two machine d.example
  login "you there"
  password "a \"b\" \\ c"
macdef init
machine e.example password in-a-macro

machine a.example login later password three
default login anonymous password mail
`
	for at, want := range map[string]string{
		"@a.example": "me one", "@A.Example": "me one", "@b.cachix.org": " two", "@d.example": `you there a "b" \ c`,
		"@c.example": "anonymous mail", "@e.example": "anonymous mail",
		"later@a.example": "later three", "you@b.cachix.org": "you two",
	} {
		as, host, _ := strings.Cut(at, "@")
		if user, password, ok := login(file, host, as); !ok || user+" "+password != want {
			t.Errorf("%s: got %q %q %v, want %q", at, user, password, ok, want)
		}
	}
	// A value may look like a keyword, and the entries after it still count.
	const odd = "machine x.example login default password secret\nMACHINE y.example Login machine PASSWORD default\nmachine z.example password z"
	for host, want := range map[string]string{"x.example": "default secret", "y.example": "machine default", "z.example": " z", "a.example": "none"} {
		user, password, ok := login(odd, host, "")
		if got := user + " " + password; ok != (want != "none") || ok && got != want {
			t.Errorf("%s: got %q %v, want %q", host, got, ok, want)
		}
	}
	for _, text := range []string{"", "machine", "machine b.example password x", "password x"} {
		if _, _, ok := login(text, "a.example", ""); ok {
			t.Errorf("found a login in %q", text)
		}
	}
}

func TestACacheThatWantsAPassword(t *testing.T) {
	cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := r.BasicAuth(); user != "" && user != "me" || password != "token" {
			w.WriteHeader(401)
			return
		}
		cachetest.Answer(w, r, cachetest.Everything)
	}))
	defer cache.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, sent := r.BasicAuth(); sent {
			t.Error("the password went to another cache")
		}
		cachetest.Answer(w, r, cachetest.Nothing)
	}))
	defer other.Close()
	elsewhere := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	withLogin := func(u, password string) string {
		p, _ := url.Parse(u)
		p.User = url.UserPassword("", password)
		return p.String()
	}

	for name, c := range map[string]struct {
		netrc string // "" for no file
		mode  os.FileMode
		sub   string
		fix   string // "" if it works
	}{
		"in the netrc":                {netrc: "machine 127.0.0.1 password token"},
		"in the address":              {netrc: "machine 127.0.0.1 password wrong", sub: withLogin(cache.URL, "token")},
		"no file":                     {fix: "Put it in "},
		"not for this cache":          {netrc: "machine a.example password token", fix: "has none for 127.0.0.1"},
		"wrong":                       {netrc: "machine 127.0.0.1 password old", fix: "refuses the password for 127.0.0.1"},
		"wrong, in the address":       {sub: withLogin(cache.URL, "old"), fix: "refuses the password in its address"},
		"for the user in the address": {netrc: "machine 127.0.0.1 login x password y machine 127.0.0.1 login me password token", sub: strings.Replace(cache.URL, "://", "://me@", 1)},
		"unreadable":                  {netrc: "machine 127.0.0.1 password token", mode: 0o200, fix: "this user cannot read"},
	} {
		if c.mode != 0 && os.Getuid() == 0 {
			continue // root reads everything
		}
		file, asked := filepath.Join(t.TempDir(), "netrc"), 0
		if c.netrc != "" {
			if err := os.WriteFile(file, []byte(c.netrc), 0o600); err != nil {
				t.Fatal(err)
			}
			if c.mode != 0 {
				if err := os.Chmod(file, c.mode); err != nil {
					t.Fatal(err)
				}
			}
		}
		if c.sub == "" {
			c.sub = cache.URL
		}
		client := &Client{RetryPause: 1, NetrcFile: func() string { asked++; return file }}
		h := client.CheckHealth(context.Background(), []string{c.sub, elsewhere})
		if h[0].Up != (c.fix == "") || !strings.Contains(h[0].Fix, c.fix) || strings.Contains(h[0].Fix, "old") || !h[1].Up {
			t.Errorf("%s: %+v", name, h)
		}
		res := client.Probe(context.Background(), []Candidate{{Outs: []string{"a-x"}}}, []string{elsewhere, c.sub})
		if res[0].Served != (c.fix == "") {
			t.Errorf("%s: served = %v", name, res[0].Served)
		}
		if asked > 1 {
			t.Errorf("%s: asked nix %d times", name, asked)
		}
	}
}

func TestACacheOnlyNixCanAsk(t *testing.T) {
	for _, sub := range []string{"s3://bucket", "file:///mnt/cache", "/mnt/cache"} {
		if h := (&Client{}).CheckHealth(context.Background(), []string{sub}); h[0].Up || !strings.Contains(h[0].Fix, sub) {
			t.Errorf("%s: %+v", sub, h[0])
		}
	}
}

// The first host's login goes nowhere else, not even to its subdomains, and
// the next one gets its own.
func TestRedirectsTakeNoPasswordAlong(t *testing.T) {
	var got []string
	var target string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, password, _ := r.BasicAuth()
		got = append(got, r.Host[:strings.Index(r.Host, ":")]+"="+password)
		if strings.HasPrefix(r.Host, "cache.test") {
			http.Redirect(w, r, target+r.URL.Path, http.StatusFound)
			return
		}
		cachetest.Answer(w, r, cachetest.Everything)
	}))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":"):]
	file := filepath.Join(t.TempDir(), "netrc")
	if err := os.WriteFile(file, []byte("machine cache.test password one\nmachine other.test password two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Whatever the name, it is this server.
	dial := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}}}
	for host, want := range map[string]string{"cdn.cache.test": "cache.test=one cdn.cache.test=", "other.test": "cache.test=one other.test=two"} {
		got, target = nil, "http://"+host+port
		c := &Client{HTTP: dial, NetrcFile: func() string { return file }}
		if h := c.CheckHealth(context.Background(), []string{"http://cache.test" + port}); !h[0].Up || strings.Join(got, " ") != want {
			t.Errorf("%s: %+v, sent %q, want %q", host, h[0], got, want)
		}
	}
}

func TestOnlyWithLogin(t *testing.T) {
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); password != "token" && !strings.HasPrefix(r.URL.Path, "/open") && r.URL.Path != "/half/nix-cache-info" {
			w.WriteHeader(404) // some do not even say that there is something
			return
		}
		cachetest.Answer(w, r, func(hash string) bool { return hash == "has" })
	}))
	defer private.Close()
	file := filepath.Join(t.TempDir(), "netrc")
	if err := os.WriteFile(file, []byte("default password token"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{NetrcFile: func() string { return file }}
	for _, x := range []struct {
		sub, name string
		want      bool
	}{{"", "has.narinfo", true}, {"", "not.narinfo", false}, {"/open", "has.narinfo", false}} {
		if got := c.OnlyWithLogin(context.Background(), private.URL+x.sub, x.name); got != x.want {
			t.Errorf("%s%s: %v", x.sub, x.name, got)
		}
	}
	// A cache that hides single paths only: they have to be known to be there.
	paths := []string{"/nix/store/not-x", "/nix/store/has-x"}
	for sub, want := range map[string]bool{private.URL + "/half": true, private.URL + "/open": false} {
		if c.WantsLogin(context.Background(), sub, paths) {
			t.Errorf("%s: asked about paths it is not known to have", sub)
		}
		c.Probe(context.Background(), []Candidate{{Outs: []string{paths[1]}}}, []string{sub})
		if got := c.WantsLogin(context.Background(), sub, paths); got != want {
			t.Errorf("%s: %v, want %v", sub, got, want)
		}
	}
}

func TestProbe_NoAnswerIsNotANo(t *testing.T) {
	for status, want := range map[int]string{200: "", 403: "", 404: "", 401: "HTTP 401, wants a password, for a.narinfo", 503: "HTTP 503, for a.narinfo"} {
		cache := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		defer cache.Close()
		res := (&Client{RetryPause: 1}).Probe(context.Background(), []Candidate{{Outs: []string{"a-x"}}}, []string{cache.URL})[0]
		if res.Served || len(res.Unanswered) != min(1, len(want)) || len(want) > 0 && res.Unanswered[0].Code != want {
			t.Errorf("%d: %+v", status, res)
		}
	}
}
