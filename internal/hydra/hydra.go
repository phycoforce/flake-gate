// Package hydra looks up a Hydra build matching a violation's EXACT output
// hash, to explain WHY an unserved row is unserved (never to change the
// verdict).
package hydra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// Class is hydra_verdict()'s hv_class.
type Class string

const (
	FailedUpstream Class = "failed-upstream"
	Pending        Class = "hydra-pending"
	NoJob          Class = "no-hydra-job"
	Inconclusive   Class = "inconclusive" // default: skipped, unreachable, or no match in the last 10
)

// Verdict is hv_class + hv_detail.
type Verdict struct {
	Class  Class
	Detail string
	// Unreachable: Hydra gave no answer, so this says nothing.
	Unreachable bool
}

// Client is a budget-limited Hydra API client. The budget (MaxLookups) is
// shared across every Verdict call made on one Client - a large held set
// cannot blow up run time on API calls.
type Client struct {
	HTTP       *http.Client
	BaseURL    string
	Jobset     string // "project/jobset", e.g. "nixos/unstable"
	MaxLookups int
	// CheckCommand, if set, is suggested (plus a pname) wherever the lookup
	// could not settle it.
	CheckCommand string
	RetryPause   time.Duration
	lookups      int
	running      map[string]int // output hash -> build
	down         bool           // it failed three times in a row
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

type apiBuild struct {
	ID          int    `json:"id"`
	BuildStatus *int   `json:"buildstatus"`
	Finished    int    `json:"finished"`
	NixName     string `json:"nixname"`
	Timestamp   int64  `json:"timestamp"`
}

func (b apiBuild) statusStr() string {
	if b.BuildStatus == nil {
		return "-"
	}
	return strconv.Itoa(*b.BuildStatus)
}

// statusName names a Hydra buildstatus code.
func statusName(s string) string {
	switch s {
	case "0":
		return "succeeded"
	case "1":
		return "failed"
	case "2":
		return "dependency failed"
	case "3":
		return "aborted"
	case "4":
		return "cancelled"
	case "6":
		return "failed with output"
	case "7":
		return "timed out"
	case "9":
		return "unsupported system"
	case "10":
		return "log limit exceeded"
	case "11":
		return "output limit exceeded"
	case "12":
		return "non-deterministic"
	default:
		return "status " + s
	}
}

// deadAfter is how much older than another guess a job must be to count as
// abandoned: nixpkgs.plasma-workspace still answers with builds from 2020.
const deadAfter = 30 * 24 * 60 * 60

// Verdict looks up the Hydra build that made out, the output of drv. Hydra
// lists builds by attribute path, which the store name only hints at, so every
// path attrsOf suggests is tried. The lookup budget must survive across calls,
// so that state lives on the Client; it counts packages, not requests.
func (c *Client) Verdict(ctx context.Context, pname, drv, out, system string) Verdict {
	if system == "" {
		system = "x86_64-linux"
	}
	drv = strings.TrimSuffix(path.Base(drv), ".drv") + ".drv"
	hash, name := hashOf(out), nameOf(drv)
	attrs := attrsOf(pname, name)
	if c.lookups >= c.MaxLookups {
		return Verdict{Class: Inconclusive, Detail: fmt.Sprintf(
			"lookup skipped (budget of %d spent)%s", c.MaxLookups, c.checkHint(attrs[0]))}
	}
	c.lookups++
	// "No job" leads to the baseline, so it takes an answer to every question.
	unreachable := Verdict{Class: Inconclusive, Unreachable: true, Detail: "Hydra unreachable" + c.checkHint(attrs[0])}
	if c.down {
		return unreachable
	}

	project, jobsetName := splitJobset(c.Jobset)
	prefix := "nixpkgs."
	if project == "nixpkgs" {
		prefix = ""
	}
	var closest string // the attribute to name, should no build have made out
	var newest apiBuild
	closestIsSame, unread := false, false
	for _, attr := range attrs {
		builds, err := c.latestBuilds(ctx, project, jobsetName, prefix+attr+"."+system)
		if err != nil {
			c.down = true
			return unreachable
		}
		same := false
		for _, b := range builds {
			// Another version, or another package that shares the attribute.
			if b.NixName != "" && b.NixName != name {
				continue
			}
			same = true
			outs, err := c.buildOutputs(ctx, b.ID)
			if err != nil {
				unread = true
			} else if containsHash(outs, hash) {
				return c.explain(b, builds[0])
			}
		}
		if len(builds) == 0 || closestIsSame {
			continue
		}
		if closest == "" || same || builds[0].Timestamp > newest.Timestamp+deadAfter {
			closest, newest, closestIsSame = prefix+attr, builds[0], same
		}
	}
	// The jobs only list finished builds.
	running, err := c.runningBuild(ctx, hash)
	if err != nil || unread && running == 0 {
		return unreachable
	}
	if running != 0 {
		return Verdict{Class: Pending, Detail: fmt.Sprintf("Hydra is building it right now: %s/build/%d", c.BaseURL, running)}
	}
	// Hydra keeps the log of a build under its derivation, whatever the job is
	// called. No log says nothing: not every build leaves one.
	log := c.BaseURL + "/log/" + url.PathEscape(drv)
	switch found, err := c.exists(ctx, log); {
	case err != nil:
		return unreachable
	case found:
		return Verdict{Class: FailedUpstream, Detail: "Hydra tried to build exactly this, and no cache has the result: " + log}
	case closest == "":
		return Verdict{Class: NoJob, Detail: fmt.Sprintf(
			"no %s job on %s for %s (unfree, not built by Hydra, or under another name)%s",
			c.Jobset, system, strings.Join(attrs, ", "), c.checkHint(attrs[0]))}
	}
	return Verdict{Class: Inconclusive, Detail: fmt.Sprintf(
		"none of the last 10 builds of %s.%s made this output (newest: %s, %s, %s/build/%d)%s",
		closest, system, newest.NixName, statusName(newest.statusStr()), c.BaseURL, newest.ID,
		c.checkHint(strings.TrimPrefix(closest, prefix)))}
}

// explain says what became of b, the build that made the output. newest is the
// latest build of the same job.
func (c *Client) explain(b, newest apiBuild) Verdict {
	buildURL := fmt.Sprintf("%s/build/%d", c.BaseURL, b.ID)
	switch b.statusStr() {
	case "0":
		return Verdict{Class: Pending, Detail: "Hydra built it but no cache serves it yet: " + buildURL}
	case "3", "4":
		return Verdict{Class: Pending, Detail: fmt.Sprintf("%s on Hydra, may be retried: %s", statusName(b.statusStr()), buildURL)}
	}
	detail := fmt.Sprintf("%s on Hydra for this exact output: %s", statusName(b.statusStr()), buildURL)
	if newest.statusStr() == "0" {
		detail += fmt.Sprintf("; a later build succeeded (%s/build/%d), so it is fixed upstream and waits for the channel", c.BaseURL, newest.ID)
	}
	return Verdict{Class: FailedUpstream, Detail: detail}
}

func (c *Client) checkHint(attr string) string {
	if c.CheckCommand == "" {
		return ""
	}
	return "; check: " + c.CheckCommand + " " + attr
}

func (c *Client) latestBuilds(ctx context.Context, project, jobsetName, job string) ([]apiBuild, error) {
	q := url.Values{"nr": {"10"}, "project": {project}, "jobset": {jobsetName}, "job": {job}}
	var builds []apiBuild
	if err := c.getJSON(ctx, c.BaseURL+"/api/latestbuilds?"+q.Encode(), &builds); err != nil {
		return nil, err
	}
	return builds, nil
}

// runningBuild is the build making the output with this hash at the moment, in
// any jobset, or 0. One answer serves the whole run.
func (c *Client) runningBuild(ctx context.Context, hash string) (int, error) {
	if c.running == nil {
		var builds []struct {
			apiBuild
			buildDetail
		}
		if err := c.getJSON(ctx, c.BaseURL+"/status", &builds); err != nil {
			return 0, err
		}
		c.running = map[string]int{}
		for _, b := range builds {
			if b.Finished == 1 {
				continue
			}
			for _, o := range b.BuildOutputs {
				c.running[hashOf(o.Path)] = b.ID
			}
		}
	}
	return c.running[hash], nil
}

// exists reports whether there is something at url. Only a 404 is a no.
func (c *Client) exists(ctx context.Context, url string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return false, err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("hydra: %s: HTTP %d", url, resp.StatusCode)
}

type buildDetail struct {
	BuildOutputs map[string]struct {
		Path string `json:"path"`
	} `json:"buildoutputs"`
}

func (c *Client) buildOutputs(ctx context.Context, id int) ([]string, error) {
	u := fmt.Sprintf("%s/build/%d", c.BaseURL, id)
	var d buildDetail
	if err := c.getJSON(ctx, u, &d); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(d.BuildOutputs))
	for _, o := range d.BuildOutputs {
		out = append(out, o.Path)
	}
	return out, nil
}

// getJSON tries three times: one failure among hundreds of requests is common,
// and would be taken for Hydra being down.
func (c *Client) getJSON(ctx context.Context, url string, v interface{}) error {
	var err error
	for try := range 3 {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(c.RetryPause):
			}
		}
		err = c.getJSONOnce(ctx, url, v)
		if status := httpStatus(0); err == nil || errors.As(err, &status) && status < 500 && status != 429 {
			return err
		}
	}
	return err
}

type httpStatus int

func (s httpStatus) Error() string { return fmt.Sprintf("hydra: HTTP %d", int(s)) }

func (c *Client) getJSONOnce(ctx context.Context, url string, v interface{}) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return httpStatus(resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, v)
}

// splitJobset splits "project/jobset" at the first slash.
func splitJobset(jobset string) (project, name string) {
	if idx := strings.Index(jobset, "/"); idx >= 0 {
		return jobset[:idx], jobset[idx+1:]
	}
	return jobset, ""
}

// containsHash reports whether any output path carries "/<hash>-".
func containsHash(outs []string, hash string) bool {
	needle := "/" + hash + "-"
	for _, o := range outs {
		if strings.Contains(o, needle) {
			return true
		}
	}
	return false
}

func hashOf(out string) string {
	base := path.Base(out)
	if idx := strings.Index(base, "-"); idx >= 0 {
		return base[:idx]
	}
	return base
}

// nameOf is the name and version in "<hash>-<name>.drv".
func nameOf(drv string) string {
	_, name, _ := strings.Cut(strings.TrimSuffix(drv, ".drv"), "-")
	return name
}
