package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/phycoforce/flake-gate/internal/gate"
	"github.com/phycoforce/flake-gate/internal/nixexec"
	"github.com/phycoforce/flake-gate/internal/probe"
)

// patience is how much longer a run may wait for outages to pass. All checks
// of one run share it, so a long bisect cannot wait over and over.
type patience struct {
	left  time.Duration
	pause time.Duration // between two looks
}

func newPatience(total time.Duration) *patience {
	return &patience{left: total, pause: min(time.Minute, max(total, time.Second))}
}

// judge runs the gate, and again after an outage as long as patience lasts.
// What no wait can fix is returned at once, and so is a build that was killed or
// could not start: a package that needs too much memory would use up all of it.
func (p *patience) judge(ctx context.Context, opts executeOptions) (int, gate.Result) {
	if opts.Built == nil {
		opts.Built = evalBuilds{}
	}
	if opts.Probe == nil {
		opts.Probe = newProbe(ctx, opts.Repo, opts.ExtraArgs)
	}
	for first := true; ; first = false {
		start := time.Now()
		code, res := executeGate(ctx, opts)
		if !first { // a slow cache makes looking again slow, and that is waiting too
			p.left = max(0, p.left-time.Since(start))
		}
		if res.Verdict != gate.CannotJudge || res.Permanent || res.Killed != "" || res.CannotBuild || p.left < p.pause || ctx.Err() != nil {
			return code, res
		}
		fmt.Fprintf(os.Stderr, "?? flake-gate: %s - waiting up to %s for that to pass\n", res.Reason, p.left)
		if !p.waitOut(ctx, opts.Probe, res.Health) {
			return code, res
		}
	}
}

// retry calls nix again while its daemon is away, as long as patience lasts.
func (p *patience) retry(ctx context.Context, client *probe.Client, nix func() error) error {
	err := nix()
	for trouble := (nixexec.Trouble{}); errors.As(err, &trouble) && !trouble.Permanent && p.left >= p.pause; {
		fmt.Fprintf(os.Stderr, "?? flake-update: %s - waiting up to %s for that to pass\n", trouble.Why, p.left)
		p.waitOut(ctx, client, nil)
		start := time.Now()
		err = nix()
		p.left = max(0, p.left-time.Since(start))
	}
	return err
}

// waitOut pauses at least once, then until every cache answers. false when
// patience or the context ends first.
func (p *patience) waitOut(ctx context.Context, client *probe.Client, health []probe.Health) bool {
	var subs []string
	for _, h := range health {
		subs = append(subs, h.Sub)
	}
	for p.left >= p.pause {
		p.left -= p.pause
		select {
		case <-ctx.Done():
			return false
		case <-time.After(p.pause):
		}
		allUp := true
		for _, h := range client.CheckHealth(ctx, subs) {
			allUp = allUp && (h.Up || h.Fix != "") // waiting does not fix that
		}
		if allUp {
			return ctx.Err() == nil
		}
	}
	return false
}
