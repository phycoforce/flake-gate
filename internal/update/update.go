// Package update bumps flake inputs so that a lock the gate refuses never
// survives, and a broken input holds back only itself.
//
// Batch first, the cheap path on a healthy day. When the batch fails, one
// input at a time, then one retry of everything held: coupled inputs would
// otherwise deadlock each other forever.
package update

import (
	"context"
	"errors"
	"fmt"

	"github.com/phycoforce/flake-gate/internal/nixplan"
)

// ErrRateLimited is a bump that GitHub's API limit cut short: nix may keep the
// old rev and still exit 0, which reads as "already current".
var ErrRateLimited = errors.New("GitHub API rate-limited")

// Workspace is a disposable copy of the flake holding one candidate at a time.
type Workspace interface {
	// Pins maps the candidate's root inputs to their locked revs.
	Pins() (map[string]string, error)
	// Bump moves the named inputs of the candidate to their tips.
	Bump(ctx context.Context, inputs []string) error
	// Judge runs the gate and then the repo's own checks on the candidate.
	Judge(ctx context.Context, label string) (Judgement, error)
	// Save makes the candidate the last good state; Restore returns to it.
	Save() error
	Restore() error
}

// Judgement is what a candidate was found to be.
type Judgement struct {
	Verdict nixplan.Verdict
	Reason  string // why it is held, or why it cannot be judged
	// The rest is only set on CannotJudge.
	Permanent bool     // no re-run will clear it
	Down      []string // unreachable substituters
	Log       []string // the gate's own explanation
}

type Status string

const (
	Kept    Status = "kept"
	Held    Status = "held"
	Current Status = "current"
)

// Input is one input's outcome.
type Input struct {
	Name   string
	Status Status
	Rev    string // Kept only
	Reason string // Held only
}

// Result is a finished run. When CannotJudge is set nothing was decided: there
// are no Inputs, and no candidate may be used.
type Result struct {
	Inputs      []Input
	CannotJudge *Judgement
	// CurrentFails is why the lock everything started from does not pass
	// either, "" if it does. Only checked when every moved input was held.
	CurrentFails string
}

// CurrentLock labels the judgement of the lock as it was before any bump.
const CurrentLock = "current lock"

func (r Result) with(s Status) []Input {
	var out []Input
	for _, i := range r.Inputs {
		if i.Status == s {
			out = append(out, i)
		}
	}
	return out
}

func (r Result) Kept() []Input { return r.with(Kept) }
func (r Result) Held() []Input { return r.with(Held) }

type run struct {
	ctx     context.Context
	ws      Workspace
	logf    func(format string, args ...any)
	results map[string]Input
	current string
}

// Run updates targets. An error means the run itself broke; the workspace then
// holds no usable result.
func Run(ctx context.Context, ws Workspace, targets []string, logf func(format string, args ...any)) (Result, error) {
	r := &run{ctx: ctx, ws: ws, logf: logf, results: map[string]Input{}}
	for _, t := range targets {
		r.results[t] = Input{Name: t, Status: Current}
	}
	stop, err := r.update(targets)
	if err != nil {
		return Result{}, err
	}
	res := Result{CannotJudge: stop, CurrentFails: r.current}
	if stop != nil {
		return res, nil
	}
	// Read last: a check that regenerates flake.nix can make nix lock an
	// input again, one kept earlier included.
	pins, err := ws.Pins()
	if err != nil {
		return Result{}, err
	}
	for _, t := range targets {
		i := r.results[t]
		if i.Status == Kept {
			i.Rev = pins[t]
		}
		res.Inputs = append(res.Inputs, i)
	}
	return res, nil
}

func (r *run) update(targets []string) (*Judgement, error) {
	before, err := r.ws.Pins()
	if err != nil {
		return nil, err
	}
	r.logf(">> flake-update: batch attempt (%d inputs)", len(targets))
	if err := r.bump(targets); errors.Is(err, ErrRateLimited) {
		return rateLimited("while resolving inputs"), nil
	} else if err != nil {
		return nil, fmt.Errorf("batch bump failed to resolve: %w", err)
	}
	pins, err := r.ws.Pins()
	if err != nil {
		return nil, err
	}
	var moved []string
	for _, t := range targets {
		if pins[t] != before[t] {
			moved = append(moved, t)
		}
	}
	if len(moved) == 0 {
		r.logf(">> flake-update: every requested input is already at its tip; nothing to verify.")
		return nil, r.ws.Restore()
	}

	j, err := r.judge("batch")
	if err != nil {
		return nil, err
	}
	switch j.Verdict {
	case nixplan.CannotJudge:
		return &j, nil
	case nixplan.Pass:
		return nil, r.keep(moved)
	}

	r.logf(">> flake-update: batch gate failed - bisecting %d moved inputs", len(moved))
	var held []string
	for _, name := range moved {
		stop, err := r.tryOne(name)
		if stop != nil || err != nil {
			return stop, err
		}
		if r.results[name].Status == Held {
			held = append(held, name)
		}
	}
	if len(held) > 1 {
		if err := r.retryTogether(held); err != nil {
			return nil, err
		}
	}
	if len(held) < len(moved) || r.results[held[0]].Status != Held {
		return nil, nil
	}
	// Each input was judged on top of the current lock. If that fails by
	// itself, the reasons above blame the wrong thing.
	j, err = r.judge(CurrentLock)
	if err == nil && j.Verdict == nixplan.Violation {
		r.current = j.Reason
	}
	return nil, err
}

// tryOne judges a single input on top of the last good state.
func (r *run) tryOne(name string) (*Judgement, error) {
	if err := r.ws.Restore(); err != nil {
		return nil, err
	}
	good, err := r.ws.Pins()
	if err != nil {
		return nil, err
	}
	if err := r.bump([]string{name}); errors.Is(err, ErrRateLimited) {
		return rateLimited("while re-resolving " + name), nil
	} else if r.ctx.Err() != nil {
		return nil, r.ctx.Err()
	} else if err != nil {
		return nil, r.hold(name, "fetch/rate-limit while re-resolving")
	}
	pins, err := r.ws.Pins()
	if err != nil {
		return nil, err
	}
	if pins[name] == good[name] {
		return nil, r.ws.Restore()
	}
	j, err := r.judge(name)
	if err != nil {
		return nil, err
	}
	switch j.Verdict {
	case nixplan.CannotJudge:
		return &j, nil
	case nixplan.Pass:
		return nil, r.keep([]string{name})
	}
	return nil, r.hold(name, j.Reason)
}

// retryTogether tries the held inputs as one candidate. Anything short of a
// pass leaves the individual holds standing: those were judged.
func (r *run) retryTogether(held []string) error {
	r.logf(">> flake-update: retrying held set as a group: %s", join(held))
	if err := r.bump(held); r.ctx.Err() != nil {
		return r.ctx.Err()
	} else if err != nil {
		return r.ws.Restore()
	}
	j, err := r.judge("held-group")
	if err != nil {
		return err
	}
	if j.Verdict != nixplan.Pass {
		return r.ws.Restore()
	}
	return r.keep(held)
}

func (r *run) bump(inputs []string) error { return r.ws.Bump(r.ctx, inputs) }

// judge turns an interrupted run into an error: a killed nix looks exactly
// like a broken input.
func (r *run) judge(label string) (Judgement, error) {
	j, err := r.ws.Judge(r.ctx, label)
	if err == nil {
		err = r.ctx.Err()
	}
	return j, err
}

func (r *run) keep(names []string) error {
	for _, n := range names {
		r.results[n] = Input{Name: n, Status: Kept}
	}
	return r.ws.Save()
}

func (r *run) hold(name, reason string) error {
	r.results[name] = Input{Name: name, Status: Held, Reason: reason}
	return r.ws.Restore()
}

func rateLimited(when string) *Judgement {
	return &Judgement{Verdict: nixplan.CannotJudge, Reason: "GitHub API rate-limited " + when}
}
