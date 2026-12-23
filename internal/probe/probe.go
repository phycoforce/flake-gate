// Package probe does substituter health checks and narinfo probing with a
// bounded goroutine pool over net/http.
package probe

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/phycoforce/flake-gate/internal/nixconf"
)

// Candidate is one BUILD row classified "check" with a resolvable output.
type Candidate struct {
	Drv    string
	Outs   []string // the outputs that are needed, the one to name first
	System string
}

// Result says whether caches have every output of a candidate.
type Result struct {
	Drv    string
	Served bool
	Subs   []string // the caches it takes, if served
	Out    string   // the first output no cache has, else the main one
	System string
	// Unanswered are caches that did not say whether they have Out.
	Unanswered []Health
}

// Health is one substituter's reachability, probed once before any verdict
// so every cannot-judge path can name the cache that is down.
type Health struct {
	Sub string
	Up  bool
	// Code is "HTTP <status>", or what is wrong.
	Code string
	// Fix is what to do about it. Empty if it may just be an outage.
	Fix string
	// Asked is what it gave no answer about, if not nix-cache-info.
	Asked string
}

// Client lets tests inject a short-timeout http.Client against httptest
// servers; the zero value uses production defaults.
type Client struct {
	HTTP          *http.Client
	HealthTimeout time.Duration // default 5s
	ProbeTimeout  time.Duration // default 8s
	Concurrency   int           // default 8

	RetryPause time.Duration // default 1s, longer with each try

	// NetrcFile names the file nix has passwords in. Asked at most once.
	NetrcFile func() string

	found sync.Map // narinfos by cache and hash

	netrcOnce            sync.Once
	netrcPath, netrcText string
	netrcErr             error
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) healthTimeout() time.Duration {
	if c.HealthTimeout > 0 {
		return c.HealthTimeout
	}
	return 5 * time.Second
}

func (c *Client) probeTimeout() time.Duration {
	if c.ProbeTimeout > 0 {
		return c.ProbeTimeout
	}
	return 8 * time.Second
}

func (c *Client) concurrency() int {
	if c.Concurrency > 0 {
		return c.Concurrency
	}
	return 8
}

// CheckHealth GETs "<sub>/nix-cache-info" for every substituter, in order,
// sequentially - the health dump must stay in substituter-list order.
func (c *Client) CheckHealth(ctx context.Context, subs []string) []Health {
	out := make([]Health, 0, len(subs))
	for _, sub := range subs {
		out = append(out, c.checkOne(ctx, sub))
	}
	return out
}

func (c *Client) checkOne(ctx context.Context, sub string) Health {
	if OffWeb(sub) {
		return Health{Sub: sub, Code: "not on the web", Fix: "flake-gate cannot ask " + sub + ", only http:// and https:// caches. Leave it out of the policy: nix still uses it, and what it has does not count as a build."}
	}
	status, body, err := c.get(ctx, c.healthTimeout(), sub, "nix-cache-info")
	switch {
	case err != nil:
		return c.silent(sub, "", err)
	case status != 200:
		return c.silent(sub, "", httpStatus(status))
	case body != packed && !strings.Contains(body, "StoreDir:") && !strings.Contains(body, "WantMassQuery:") && !strings.Contains(body, "Priority:"):
		// A login page, or the page about a cache instead of the cache.
		return Health{Sub: sub, Code: "answers, but is not a binary cache", Fix: nixconf.Shown(sub) + " is not the address of a binary cache - correct it in the policy."}
	}
	return Health{Sub: sub, Up: true, Code: "200"}
}

// silent describes a cache that gave no answer about what was asked.
func (c *Client) silent(sub, asked string, err error) Health {
	h := Health{Sub: sub, Code: "no response", Asked: asked}
	var status httpStatus
	if errors.As(err, &status) {
		h.Code = status.Error()
	}
	if status == 401 {
		h.Code += ", wants a password"
		h.Fix = c.PasswordFix(sub)
	}
	if asked != "" {
		h.Code += ", for " + asked
	}
	return h
}

type httpStatus int

func (s httpStatus) Error() string { return "HTTP " + strconv.Itoa(int(s)) }

// Probe asks the substituters, in order, for the outputs of every candidate.
// One missing output is enough for nix to build all of them. Returns exactly
// len(candidates) results.
func (c *Client) Probe(ctx context.Context, candidates []Candidate, subs []string) []Result {
	results := make([]Result, len(candidates))
	each(len(candidates), c.concurrency(), func(i int) {
		results[i] = c.probeOne(ctx, candidates[i], subs)
	})
	return results
}

func (c *Client) probeOne(ctx context.Context, cand Candidate, subs []string) Result {
	res := Result{Drv: cand.Drv, System: cand.System}
outputs:
	for _, out := range cand.Outs {
		res.Unanswered = nil
		for _, sub := range subs {
			_, found, err := c.narinfo(ctx, sub, out)
			if err != nil && !errors.Is(err, errNotNarinfo) {
				res.Unanswered = append(res.Unanswered, c.silent(sub, NarinfoOf(out), err))
			}
			if found {
				if !slices.Contains(res.Subs, sub) {
					res.Subs = append(res.Subs, sub)
				}
				continue outputs
			}
		}
		res.Subs, res.Out = nil, out
		return res
	}
	res.Served, res.Out, res.Unanswered = true, cand.Outs[0], nil
	return res
}

// Fetched says what is wrong with the paths nix plans to fetch.
type Fetched struct {
	// Refused: some cache has it, but nix trusts none of its signatures.
	Refused []Refused
	// Unconfirmed: no cache said it has it. One may need a password, be busy
	// or not on the web. Nix found it somewhere, so that proves nothing.
	Unconfirmed []string
}

type Refused struct {
	Path, Sub, Signers string
	// Unsure: another cache, which did not answer, may have it with a
	// signature that is fine.
	Unsure bool
}

// CheckFetched asks subs, the caches nix uses, for paths it plans to fetch.
// The plan counts what a cache has, or once had, whoever signed it.
func (c *Client) CheckFetched(ctx context.Context, paths, subs, keys []string) Fetched {
	failures := map[string]*atomic.Int32{} // in a row
	for _, h := range c.CheckHealth(ctx, slices.DeleteFunc(slices.Clone(subs), OffWeb)) {
		failures[h.Sub] = &atomic.Int32{}
		if !h.Up {
			failures[h.Sub].Store(giveUpAfter)
		}
	}
	var all Fetched
	var mu sync.Mutex
	// Every path of a system is asked for, unlike the few that need building.
	each(len(paths), 64, func(i int) {
		one := c.checkFetched(ctx, paths[i], subs, keys, failures)
		mu.Lock()
		defer mu.Unlock()
		all.Refused = append(all.Refused, one.Refused...)
		all.Unconfirmed = append(all.Unconfirmed, one.Unconfirmed...)
	})
	slices.SortFunc(all.Refused, func(a, b Refused) int { return strings.Compare(a.Path, b.Path) })
	slices.Sort(all.Unconfirmed)
	return all
}

// giveUpAfter failures in a row, a cache is not asked any more. Each has been
// tried three times by then.
const giveUpAfter = 10

func (c *Client) checkFetched(ctx context.Context, p string, subs, keys []string, failures map[string]*atomic.Int32) Fetched {
	var refused *Refused
	unclear := false
	for _, sub := range subs {
		if OffWeb(sub) || failures[sub].Load() >= giveUpAfter {
			unclear = true
			continue
		}
		n, found, err := c.narinfo(ctx, sub, p)
		if err == nil {
			failures[sub].Store(0)
		}
		switch {
		case err != nil:
			failures[sub].Add(1)
			unclear = true
		case !found:
		case n.ca || trustsAll(sub) || n.signedBy(keys):
			return Fetched{}
		case refused == nil:
			refused = &Refused{Path: p, Sub: sub, Signers: n.signers()}
		}
	}
	if refused == nil {
		return Fetched{Unconfirmed: []string{p}}
	}
	refused.Unsure = unclear
	return Fetched{Refused: []Refused{*refused}}
}

// OffWeb reports a cache only nix can ask: it can also fetch from s3://, ssh:// and file://.
func OffWeb(sub string) bool {
	return !strings.HasPrefix(sub, "http://") && !strings.HasPrefix(sub, "https://")
}

// trustsAll reports whether the URL tells nix not to check signatures.
func trustsAll(sub string) bool {
	u, err := url.Parse(sub)
	if err != nil {
		return false
	}
	v := u.Query().Get("trusted")
	return v == "1" || v == "true" || v == "yes"
}

// narinfo looks up a store path. Only a body about that very path counts:
// some servers answer 200 to everything. What was found is remembered for the
// next candidate; it does not change, unlike the keys nix trusts.
func (c *Client) narinfo(ctx context.Context, sub, storePath string) (narinfo, bool, error) {
	hash := hashOf(storePath)
	key := sub + " " + hash
	if n, ok := c.found.Load(key); ok {
		return n.(narinfo), true, nil
	}
	var status int
	var body string
	var err error
	for try := 1; ; try++ {
		status, body, err = c.get(ctx, c.probeTimeout(), sub, NarinfoOf(storePath))
		if err == nil && status != 429 && status < 500 || try == 3 || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(try) * c.retryPause()):
		}
	}
	if err != nil {
		return narinfo{}, false, err
	}
	switch status {
	case 200:
		n := parseNarinfo(body)
		if body == packed {
			n = narinfo{storePath: storePath, ca: true}
		}
		if hashOf(n.storePath) != hash {
			return narinfo{}, false, errNotNarinfo
		}
		c.found.Store(key, n)
		return n, true, nil
	case 404, 403: // S3 says 403 for a missing file
		return narinfo{}, false, nil
	}
	return narinfo{}, false, httpStatus(status)
}

// errNotNarinfo is a server that answers 200 to everything, so it has nothing.
var errNotNarinfo = errors.New("not a narinfo")

func (c *Client) retryPause() time.Duration {
	if c.RetryPause > 0 {
		return c.RetryPause
	}
	return time.Second
}

func (c *Client) get(ctx context.Context, timeout time.Duration, sub, name string) (int, string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	target, err := joinURL(sub, name)
	if err != nil {
		return 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, "", err
	}
	c.authorize(req)
	client := *c.client()
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		c.authorize(req) // net/http would send the first host's login to its subdomains
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Encoding") != "" { // gzip is already undone
		return resp.StatusCode, packed, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, string(body), err
}

// packed stands for a body in a compression that nix can read and this
// cannot, such as brotli.
const packed = "\x00packed"

// each calls f(0) to f(n-1), at most limit at a time.
func each(n, limit int, f func(int)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, limit)
	for i := range n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			f(i)
		})
	}
	wg.Wait()
}

// NarinfoOf is what a cache calls the description of a path.
func NarinfoOf(storePath string) string { return hashOf(storePath) + ".narinfo" }

// hashOf returns the store hash of an output path.
func hashOf(out string) string {
	hash, _, _ := strings.Cut(path.Base(out), "-")
	return hash
}

// joinURL puts name below a substituter, which may have options for nix
// behind a "?".
func joinURL(sub, name string) (string, error) {
	u, err := url.Parse(sub)
	if err != nil {
		return "", err
	}
	u.RawQuery = ""
	return u.JoinPath(name).String(), nil
}
