package probe

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/phycoforce/flake-gate/internal/cachetest"
)

// Read off the real caches, whose hashes come in different notations.
var realNarinfos = map[string]struct{ key, body string }{
	"official": {"cache.nixos.org-1:6NCHdD59X431o0gWypbMrAURkbJ16ZPMQFGspcDShjY=", `StorePath: /nix/store/mlx6dhgyl5p9j3fids20bpzzpj0yncyw-switch-to-configuration-0.1.0
NarHash: sha256:0c8szc0m0186qjrzrzqsnslwp8sfxwibxxbjjzmvzm0b9anjpdnq
NarSize: 2932592
References: 08c2qxhng9yl93c53nzhmw4zj1hc4a9s-dbus-1.16.4-lib 3r57nrabqka34f0rscv7i167sivz3fly-gcc-16.2.0-lib fnbham638axrrfpkmkhrmkhs50d76cyh-glibc-2.44-79
Sig: cache.nixos.org-1:v6FcJosRCRHwmw+NrvFcsPm89kw6npdg6o5RFBp6OlP7Vnx83PEzh8HlRHrKXuoVYqSUXdeZuguf/pHPxkkfCA==
`},
	"lantian": {"lantian:WVGO7vsRMSEN+h7Lp7kv6SAmrkEXgUGbbXm7jMDjBuQ=", `StorePath: /nix/store/g05s15jiyxjhrxf7zn4vgzs4jq2q17bl-python3.14-pycparser-3.12
NarHash: sha256:0dead14014af23ac7db94ac342604eae573cb3a96f0e3691838df053ca664189
NarSize: 946480
References: g05s15jiyxjhrxf7zn4vgzs4jq2q17bl-python3.14-pycparser-3.12 phzh0ymkfypfmmcgcdmj6rhd73iypiax-python3-3.14.10
Sig: lantian:7TRDCWyU992X7N7+SOKRcV08B0w52pOsPpOJ/m0JzDeN8yKzH9gknSDGhr5UUJmmVqt5OD+laDd8Q0P2vd3GDQ==
`},
	"nix-community": {"nix-community.cachix.org-1:mB9FSh9qf2dCimDSUo8Zy7bkq5CX+/rkCWyvRCYg3Fs=", `StorePath: /nix/store/p818kry1rnvbsr8zjswr83zx4216a9gq-steam-1.0.0.87
NarHash: sha256:1clh7ziyzqcl05a1vx97j0zb7kix3m4ggxas6fchfirln1p6cs0g
NarSize: 776
References: bv26rajyfs32qza62cx2hvnjb4pjy72c-steam-1.0.0.87-bwrap hjiiqqyad71j0k2myn3mkq9hww6hgkzd-steam-unwrapped-1.0.0.87
Sig: nix-community.cachix.org-1:AIGuWWfvj7/d9WZleDOGuhbNS8jwre1jZn9+W5Zjsm91A8sm5o3AawLOghSf6pxXOu6gsZj2np1RkY8YZiSRAw==
`},
}

func TestSignedBy_RealCaches(t *testing.T) {
	var keys []string
	for _, r := range realNarinfos {
		keys = append(keys, r.key)
	}
	for name, r := range realNarinfos {
		n := parseNarinfo(r.body)
		if !n.signedBy(keys) || !n.signedBy([]string{r.key}) {
			t.Errorf("%s: a good signature was refused", name)
		}
		if n.signedBy(slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return k == r.key })) {
			t.Errorf("%s: accepted without its key", name)
		}
		// The cache changed its key and kept the name.
		keyName, _, _ := strings.Cut(r.key, ":")
		_, other, _ := strings.Cut(newKey(1).public("x"), ":")
		if n.signedBy([]string{keyName + ":" + other}) {
			t.Errorf("%s: accepted by the name of the key alone", name)
		}
		n.narSize += "0"
		if n.signedBy(keys) {
			t.Errorf("%s: accepted although the size was changed", name)
		}
	}
}

func TestNix32Hash(t *testing.T) {
	const want = "sha256:0mdqa9w1p6cmli6976v4wi0sw9r4p5prkj7lzfd1877wk11c9c73" // of the empty string
	raw, _ := hex.DecodeString("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	b64 := base64.StdEncoding.EncodeToString(raw)
	for _, in := range []string{want, "sha256:" + hex.EncodeToString(raw), "sha256:" + b64, "sha256-" + b64} {
		if got, ok := nix32Hash(in); !ok || got != want {
			t.Errorf("nix32Hash(%q) = %q, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "sha1:abc", "sha256:xyz", "md5-" + b64} {
		if _, ok := nix32Hash(in); ok {
			t.Errorf("nix32Hash(%q) was accepted", in)
		}
	}
}

type testKey struct{ priv ed25519.PrivateKey }

func newKey(seed byte) testKey {
	return testKey{ed25519.NewKeyFromSeed(slices.Repeat([]byte{seed}, 32))}
}

func (k testKey) public(name string) string {
	return name + ":" + base64.StdEncoding.EncodeToString(k.priv.Public().(ed25519.PublicKey))
}

// signedCache has every path for which has is true, signed by k as name.
func signedCache(t *testing.T, k testKey, name string, has func(string) bool, extra string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hash := strings.TrimSuffix(path.Base(r.URL.Path), ".narinfo")
		if hash == "nix-cache-info" {
			cachetest.Answer(w, r, has)
			return
		}
		if !has(hash) {
			w.WriteHeader(404)
			return
		}
		p, h := "/nix/store/"+hash+"-x", "sha256:"+strings.Repeat("0", 52)
		refs := []string{p, "/nix/store/b-dep"}
		slices.Sort(refs)
		sig := ed25519.Sign(k.priv, []byte("1;"+p+";"+h+";7;"+strings.Join(refs, ",")))
		fmt.Fprintf(w, "StorePath: %s\nNarHash: %s\nNarSize: 7\nReferences: %s-x b-dep\nSig: %s:%s\n%s", p, h, hash, name, base64.StdEncoding.EncodeToString(sig), extra)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCheckFetched(t *testing.T) {
	good, bad := newKey(1), newKey(2)
	keys := []string{good.public("good"), good.public("bad")} // "bad" has a new key since
	only := func(hashes ...string) func(string) bool {
		return func(h string) bool { return h == "nix-cache-info" || slices.Contains(hashes, h) }
	}
	first := signedCache(t, good, "good", only("a"), "").URL
	second := signedCache(t, bad, "bad", only("a", "b"), "").URL
	addressed := signedCache(t, bad, "bad", cachetest.Everything, "CA: fixed:r:sha256:0\n").URL
	failing := func(status int) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "nix-cache-info") {
				cachetest.Answer(w, r, cachetest.Nothing)
				return
			}
			w.WriteHeader(status)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	busy, missing := failing(429), failing(403)
	br := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "br")
		fmt.Fprint(w, "\x0b\x02")
	}))
	defer br.Close()
	brotli := br.URL
	a, b, c := "/nix/store/a-one", "/nix/store/b-two", "/nix/store/c-nowhere"
	refusedB := []Refused{{Path: b, Sub: second, Signers: "bad"}}
	for name, tc := range map[string]struct {
		subs, keys []string
		want       Fetched
	}{
		"one refused, one gone":                {[]string{first, second}, keys, Fetched{Refused: refusedB, Unconfirmed: []string{c}}},
		"S3 answers 403 for a missing file":    {[]string{first, second, missing}, keys, Fetched{Refused: refusedB, Unconfirmed: []string{c}}},
		"another cache has it, needing no key": {[]string{second, addressed}, keys, Fetched{}},
		"a cache is too busy":                  {[]string{first, second, busy}, keys, Fetched{Refused: []Refused{{Path: b, Sub: second, Signers: "bad", Unsure: true}}, Unconfirmed: []string{c}}},
		"a cache is down":                      {[]string{first, "http://127.0.0.1:1"}, keys, Fetched{Unconfirmed: []string{b, c}}},
		"a cache is not on the web":            {[]string{first, "s3://bucket"}, keys, Fetched{Unconfirmed: []string{b, c}}},
		"nix is told to trust the cache":       {[]string{second + "?trusted=1"}, keys, Fetched{Unconfirmed: []string{c}}},
		"in another word":                      {[]string{second + "?priority=1&trusted=yes"}, keys, Fetched{Unconfirmed: []string{c}}},
		"its key is trusted":                   {[]string{second}, []string{bad.public("bad")}, Fetched{Unconfirmed: []string{c}}},
		"without the = at the end":             {[]string{second}, []string{strings.TrimRight(bad.public("bad"), "=")}, Fetched{Unconfirmed: []string{c}}},
		"a cache wants a password":             {[]string{first, failing(401)}, keys, Fetched{Unconfirmed: []string{b, c}}},
		"packed in a way only nix reads":       {[]string{brotli}, keys, Fetched{}},
		"nix trusts no key at all":             {[]string{first}, nil, Fetched{Refused: []Refused{{Path: a, Sub: first, Signers: "good"}}, Unconfirmed: []string{b, c}}},
	} {
		cl := &Client{RetryPause: time.Millisecond}
		if got := cl.CheckFetched(context.Background(), []string{c, b, a}, tc.subs, tc.keys); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\ngot  %+v\nwant %+v", name, got, tc.want)
		}
	}
}

// What a cache said is remembered between candidates, not what was made of
// it: a candidate can change the keys.
func TestCheckFetched_RemembersTheAnswerNotTheVerdict(t *testing.T) {
	var asked atomic.Int64
	k := newKey(1)
	inner := signedCache(t, k, "k", cachetest.Everything, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".narinfo") {
			asked.Add(1)
		}
		http.Redirect(w, r, inner.URL+r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()
	c := &Client{}
	paths := []string{"/nix/store/a-x", "/nix/store/b-x"}
	for range 3 {
		if got := c.CheckFetched(context.Background(), paths, []string{srv.URL}, []string{k.public("k")}); !reflect.DeepEqual(got, Fetched{}) {
			t.Fatalf("got %+v", got)
		}
	}
	if n := asked.Load(); n != 2 {
		t.Errorf("asked %d times for 2 paths", n)
	}
	if got := c.CheckFetched(context.Background(), paths, []string{srv.URL}, nil); len(got.Refused) != 2 {
		t.Errorf("the key is gone: got %+v", got)
	}
}

func TestNarinfo_TriesAgain(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1) < 3 {
			w.WriteHeader(503)
			return
		}
		cachetest.Answer(w, r, cachetest.Everything)
	}))
	defer srv.Close()
	c := &Client{RetryPause: time.Millisecond}
	if res := c.Probe(context.Background(), []Candidate{{Outs: []string{"a-x"}}}, []string{srv.URL}); !res[0].Served {
		t.Errorf("got %+v after %d tries", res[0], asked.Load())
	}
}

func TestSignedBy_OrderOfReferences(t *testing.T) {
	for name, r := range realNarinfos {
		n := parseNarinfo(r.body)
		slices.Reverse(n.references)
		n.references = append(n.references, n.references[0])
		if !n.signedBy([]string{r.key}) {
			t.Errorf("%s: nix signs a sorted set, whatever the cache writes", name)
		}
	}
}

// Options belong to nix. Appended to, they asked for the cache's front page,
// which answers 200 to everything.
func TestProbe_URLWithOptions(t *testing.T) {
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.RawQuery != "" {
			fmt.Fprint(w, "<html>Welcome</html>")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/sub/") {
			cachetest.Answer(w, r, func(h string) bool { return h == "have" })
			return
		}
		w.WriteHeader(404)
	}))
	defer front.Close()
	for _, sub := range []string{"/sub", "/sub/", "/sub?priority=10", "/sub/?priority=10&trusted=1"} {
		c := &Client{}
		if h := c.CheckHealth(context.Background(), []string{front.URL + sub}); !h[0].Up {
			t.Errorf("%s: %+v", sub, h[0])
		}
		res := c.Probe(context.Background(), []Candidate{{Outs: []string{"have-x"}}, {Outs: []string{"miss-x"}}}, []string{front.URL + sub})
		if !res[0].Served || res[1].Served {
			t.Errorf("%s: %+v", sub, res)
		}
	}
}

func TestAPageIsNotACache(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html>Log in</html>") }))
	defer page.Close()
	c := &Client{}
	if h := c.CheckHealth(context.Background(), []string{page.URL}); h[0].Up || !h[0].NotACache {
		t.Errorf("health = %+v", h[0])
	}
	if res := c.Probe(context.Background(), []Candidate{{Outs: []string{"a-x"}}}, []string{page.URL}); res[0].Served {
		t.Errorf("served by a web page: %+v", res[0])
	}
}

func TestProbe_NeedsEveryOutput(t *testing.T) {
	cache := func(hashes ...string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cachetest.Answer(w, r, func(h string) bool { return slices.Contains(hashes, h) })
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	outOnly, devOnly := cache("out"), cache("dev")
	cand := []Candidate{{Drv: "d", Outs: []string{"out-p", "dev-p-dev"}}}
	if r := (&Client{}).Probe(context.Background(), cand, []string{outOnly})[0]; r.Served || r.Out != "dev-p-dev" {
		t.Errorf("got %+v, want it unserved for lack of dev", r)
	}
	if r := (&Client{}).Probe(context.Background(), cand, []string{outOnly, devOnly})[0]; !r.Served || !slices.Equal(r.Subs, []string{outOnly, devOnly}) || r.Out != "out-p" {
		t.Errorf("got %+v, want it served by both", r)
	}
}

// A cache that stopped answering must not be asked for every path of a system.
func TestCheckFetched_GivesUpOnACache(t *testing.T) {
	var asked atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "nix-cache-info") {
			cachetest.Answer(w, r, cachetest.Nothing)
			return
		}
		asked.Add(1)
		w.WriteHeader(429)
	}))
	defer srv.Close()
	var paths []string
	for i := range 2000 {
		paths = append(paths, fmt.Sprintf("/nix/store/%d-x", i))
	}
	c := &Client{RetryPause: time.Millisecond}
	if got := c.CheckFetched(context.Background(), paths, []string{srv.URL}, nil); len(got.Unconfirmed) != len(paths) || len(got.Refused) != 0 {
		t.Errorf("unconfirmed %d of %d, refused %d", len(got.Unconfirmed), len(paths), len(got.Refused))
	}
	if n := asked.Load(); n > 3*(64+giveUpAfter+64) {
		t.Errorf("asked %d times", n)
	}
}
