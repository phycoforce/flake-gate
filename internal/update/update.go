// Package update bumps flake inputs so that a lock the gate refuses never
// survives, and a broken input holds back only itself.
//
// Batch first, the cheap path on a healthy day. When the batch fails, one
// input at a time, then combinations of what is still held: inputs that need
// each other would otherwise deadlock forever.
package update

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/phycoforce/flake-gate/internal/nixexec"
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
	// Readable fails if the flake itself is broken.
	Readable(ctx context.Context) error
	// Save makes the candidate the last good state; Restore returns to it.
	Save() error
	Restore() error
}

// Judgement is what a candidate was found to be.
type Judgement struct {
	Verdict nixplan.Verdict
	Reason  string // why it is held, or why it cannot be judged
	// ByAccident: it may pass the next time, so it gets a second chance. One of
	// the repo's own checks failed, a download for example, or a build was killed or
	// could not start.
	ByAccident bool
	// The rest is only set on CannotJudge.
	Permanent bool     // no re-run will clear it
	NoSource  bool     // no cache is down, but a server that evaluation gets sources from
	Killed    bool     // nix or a build was killed, or cannot run here, which is no outage
	Next      string   // what to do about it, if that is known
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

const notFetched = "could not be fetched"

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
	before  map[string]string // pins of the lock everything started from
	moved   []string          // inputs with a newer tip, in target order
	failed  map[string]string // why a combination does not pass, by comboKey
	judged  bool              // the last good lock could be, so an outage is about what is new
}

// maxCombinations bounds the search among held inputs. It covers every
// combination of four; each costs an evaluation.
const maxCombinations = 15

// Run updates targets. An error means the run itself broke; the workspace then
// holds no usable result.
func Run(ctx context.Context, ws Workspace, targets []string, logf func(format string, args ...any)) (Result, error) {
	r := &run{ctx: ctx, ws: ws, logf: logf, results: map[string]Input{}, failed: map[string]string{}}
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
		switch why, known := r.failed[r.comboKey([]string{t})]; {
		case pins[t] != r.before[t]: // also one that a check locked again
			i = Input{Name: t, Status: Kept, Rev: pins[t]}
		case i.Status == Held && known:
			i.Reason = why // on top of what was kept in the end
		}
		res.Inputs = append(res.Inputs, i)
	}
	return res, nil
}

func (r *run) update(targets []string) (*Judgement, error) {
	var err error
	if r.before, err = r.ws.Pins(); err != nil {
		return nil, err
	}
	r.logf(">> flake-update: batch attempt (%d inputs)", len(targets))
	if err := r.bump(targets); err != nil {
		// A nix that was killed may get through with less at a time.
		if stop, err := r.undecided(err, "while resolving inputs"); stop != nil && !stop.Killed || err != nil {
			return stop, err
		}
		if stop, err := r.holdUnfetchable(targets, err); stop != nil || err != nil {
			return stop, err
		}
	}
	pins, err := r.ws.Pins()
	if err != nil {
		return nil, err
	}
	for _, t := range targets {
		if pins[t] != r.before[t] {
			r.moved = append(r.moved, t)
		}
	}
	if len(r.moved) == 0 {
		r.logf(">> flake-update: every input that could be fetched is already at its tip; nothing to verify.")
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
		return nil, r.keep(r.moved)
	}
	if !j.ByAccident {
		r.failed[r.comboKey(r.moved)] = j.Reason
	}

	r.logf(">> flake-update: batch gate failed - bisecting %d moved inputs", len(r.moved))
	for _, name := range r.moved {
		if stop, err := r.tryOne(name); stop != nil || err != nil {
			return stop, err
		}
	}
	if len(r.with(Held)) == len(r.moved) {
		// Each input was judged on top of the current lock. If that fails by
		// itself, the reasons blame the wrong thing, and so would a search.
		j, err := r.judge(CurrentLock)
		if err != nil {
			return nil, err
		}
		if err := r.ws.Restore(); err != nil { // checks write files
			return nil, err
		}
		switch j.Verdict {
		case nixplan.CannotJudge:
			return &j, nil
		case nixplan.Violation:
			r.current = j.Reason
			return nil, nil
		}
	}
	return nil, r.combine()
}

// holdUnfetchable follows a batch that could not be fetched. It holds the
// inputs that cannot be on their own, and bumps the others. If none can, that
// is an outage and not the inputs' fault.
func (r *run) holdUnfetchable(targets []string, why error) (*Judgement, error) {
	if err := r.ws.Restore(); err != nil {
		return nil, err
	}
	if err := r.ws.Readable(r.ctx); err != nil {
		if stop, err := r.undecided(err, "while reading this flake"); stop != nil || err != nil {
			return stop, err
		}
		return nil, fmt.Errorf("nix cannot read this flake: %w", err)
	}
	r.logf(">> flake-update: could not fetch every input (%v) - trying them one at a time", why)
	var rest []string
	for _, name := range targets {
		if err := r.ws.Restore(); err != nil {
			return nil, err
		}
		err := r.bump([]string{name})
		if stop, err := r.undecided(err, "while resolving "+name); stop != nil || err != nil {
			return stop, err
		}
		if err != nil {
			r.logf(">> flake-update: HOLD %s: %s", name, notFetched)
			r.results[name] = Input{Name: name, Status: Held, Reason: notFetched}
			why = err
		} else {
			rest = append(rest, name)
		}
	}
	if err := r.ws.Restore(); err != nil {
		return nil, err
	}
	if len(rest) == 0 {
		return &Judgement{
			Verdict: nixplan.CannotJudge,
			Reason:  "no input could be fetched (" + why.Error() + "). If this is not an outage, check the address of the input and your access to it",
		}, nil
	}
	// Every candidate still has the held ones at their old version. If nix
	// cannot get that either, nothing can be judged. A killed build is no sign of
	// that, and a new version may do without it.
	j, err := r.judge(CurrentLock)
	if err != nil {
		return nil, err
	}
	if err := r.ws.Restore(); err != nil {
		return nil, err
	}
	if j.Verdict == nixplan.CannotJudge && !j.Killed {
		return &j, nil
	}
	err = r.bump(rest)
	if stop, err := r.undecided(err, "while resolving inputs"); stop != nil || err != nil {
		return stop, err
	}
	if err != nil {
		return nil, fmt.Errorf("could not fetch %s together, though each can be on its own: %w", join(rest), err)
	}
	return nil, nil
}

// with lists the moved inputs of one status.
func (r *run) with(s Status) []string {
	var out []string
	for _, m := range r.moved {
		if r.results[m].Status == s {
			out = append(out, m)
		}
	}
	return out
}

// comboKey names a candidate by everything it has at a new tip: what was kept
// so far, and these.
func (r *run) comboKey(names []string) string {
	all := append(r.with(Kept), names...)
	slices.Sort(all)
	return join(slices.Compact(all))
}

// tryOne judges a single input on top of the last good state.
func (r *run) tryOne(name string) (*Judgement, error) {
	if err := r.ws.Restore(); err != nil {
		return nil, err
	}
	if why, known := r.failed[r.comboKey([]string{name})]; known {
		r.logf(">> flake-update: %s: everything else was kept, so this is the failed batch again - see gate [batch] above", name)
		return nil, r.hold(name, why)
	}
	good, err := r.ws.Pins()
	if err != nil {
		return nil, err
	}
	err = r.bump([]string{name})
	if stop, err := r.undecided(err, "while re-resolving "+name); stop != nil || err != nil {
		return stop, err
	}
	if err != nil {
		return nil, r.hold(name, notFetched)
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
	r.failed[r.comboKey([]string{name})] = j.Reason
	return nil, r.hold(name, j.Reason)
}

// combine lets held inputs through that pass together, or that pass now that
// another input was kept. Anything short of a pass leaves the holds standing:
// those were judged.
func (r *run) combine() error {
	for tries := 0; ; {
		// One that did not even fetch spoils every combination it is in, and so does one
		// whose server is gone.
		held := slices.DeleteFunc(r.with(Held), func(n string) bool {
			return r.results[n].Reason == notFetched || r.results[n].Reason == unreachable.Reason
		})
		progress := false
		for _, group := range combinations(held) {
			key := r.comboKey(group)
			if _, known := r.failed[key]; known {
				continue
			}
			if tries == maxCombinations {
				r.logf(">> flake-update: stopped after %d combinations of held inputs; untried ones may still pass together.", tries)
				return nil
			}
			tries++
			if len(group) == 1 {
				r.logf(">> flake-update: trying %s again on top of what was kept", group[0])
			} else {
				r.logf(">> flake-update: trying held inputs together: %s", join(group))
			}
			j, err := r.tryGroup(group)
			if err != nil {
				return err
			}
			if j.Verdict == nixplan.CannotJudge {
				return nil
			}
			if j.Verdict == nixplan.Pass {
				progress = true
				break
			}
			r.failed[key] = j.Reason
		}
		if !progress {
			return nil
		}
	}
}

func (r *run) tryGroup(group []string) (Judgement, error) {
	if err := r.bump(group); r.ctx.Err() != nil {
		return Judgement{}, r.ctx.Err()
	} else if err != nil {
		return Judgement{Verdict: nixplan.CannotJudge}, r.ws.Restore()
	}
	j, err := r.judge("together: " + join(group))
	if err != nil {
		return j, err
	}
	if j.Verdict != nixplan.Pass {
		return j, r.ws.Restore()
	}
	return j, r.keep(group)
}

// combinations lists the non-empty subsets of names, likeliest first: all,
// all but one (one broken input), single ones, pairs, then the rest.
func combinations(names []string) [][]string {
	n := len(names)
	sizes := []int{n, n - 1, 1, 2}
	for k := n - 2; k > 2; k-- {
		sizes = append(sizes, k)
	}
	var out [][]string
	seen := map[int]bool{}
	for _, k := range sizes {
		if k < 1 || k > n || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, choose(names, k)...)
	}
	return out
}

// choose lists the subsets of size k.
func choose(names []string, k int) [][]string {
	if k == 0 {
		return [][]string{nil}
	}
	var out [][]string
	for i := 0; i+k <= len(names); i++ {
		for _, rest := range choose(names[i+1:], k-1) {
			out = append(out, append([]string{names[i]}, rest...))
		}
	}
	return out
}

func (r *run) bump(inputs []string) error { return r.ws.Bump(r.ctx, inputs) }

// judge turns an interrupted run into an error: a killed nix looks exactly
// like a broken input.
func (r *run) judge(label string) (Judgement, error) {
	j, err := r.ws.Judge(r.ctx, label)
	if err == nil {
		err = r.ctx.Err()
	}
	if err != nil || label == CurrentLock || !j.NoSource {
		r.judged = r.judged || err == nil && j.Verdict != nixplan.CannotJudge && label == CurrentLock
		return j, err
	}
	if !r.judged {
		// Maybe only one new version needs that server, and maybe it is gone for good.
		if err := r.ws.Restore(); err != nil {
			return j, err
		}
		// If it can only not be built here, a new version may do without that.
		if now, err := r.judge(CurrentLock); err != nil || !r.judged && !now.Killed {
			return j, err
		}
		r.judged = true
	}
	return unreachable, nil
}

// unreachable holds an input whose new version needs a server that does not answer.
var unreachable = Judgement{Verdict: nixplan.Violation, Reason: "a server that its new version needs does not answer - see the run log; tried again next time", ByAccident: true}

func (r *run) keep(names []string) error {
	pins, err := r.ws.Pins()
	if err != nil {
		return err
	}
	for _, n := range names {
		r.results[n] = Input{Name: n, Status: Kept}
		if pins[n] == r.before[n] { // its tip moved back
			r.results[n] = Input{Name: n, Status: Current}
		}
	}
	r.judged = true
	return r.ws.Save()
}

func (r *run) hold(name, reason string) error {
	r.results[name] = Input{Name: name, Status: Held, Reason: reason}
	return r.ws.Restore()
}

// undecided is what to end with if err, which may be nil, says nothing about the
// inputs. Both results are nil if it does.
func (r *run) undecided(err error, when string) (*Judgement, error) {
	var trouble nixexec.Trouble
	switch {
	case r.ctx.Err() != nil: // first, because it stops nix as well
		return nil, r.ctx.Err()
	case errors.Is(err, ErrRateLimited):
		return &Judgement{Verdict: nixplan.CannotJudge, Reason: "GitHub API rate-limited " + when}, nil
	case errors.Is(err, nixexec.ErrStopped) && !nixexec.Crashed(err):
		return &Judgement{Verdict: nixplan.CannotJudge, Reason: "nix was stopped " + when, Killed: true}, nil
	case errors.As(err, &trouble):
		return &Judgement{Verdict: nixplan.CannotJudge, Reason: trouble.Why, Permanent: trouble.Permanent, Next: trouble.Next}, nil
	}
	return nil, nil
}
