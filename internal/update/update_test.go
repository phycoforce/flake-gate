package update

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/phycoforce/flake-gate/internal/nixplan"
)

// fake is a Workspace over plain maps: every input starts at "old" and its tip
// is "new" unless tips says otherwise.
type fake struct {
	cand, good map[string]string
	tips       map[string]string
	bumpErr    func(inputs []string) error
	judge      func(label string, cand map[string]string) Judgement
	calls      []string
}

func newFake(inputs ...string) *fake {
	f := &fake{cand: map[string]string{}, tips: map[string]string{}}
	for _, i := range inputs {
		f.cand[i], f.tips[i] = "old", "new"
	}
	f.good = maps.Clone(f.cand)
	return f
}

func (f *fake) Pins() (map[string]string, error) { return maps.Clone(f.cand), nil }

func (f *fake) Bump(_ context.Context, inputs []string) error {
	f.calls = append(f.calls, "bump "+strings.Join(inputs, ","))
	if f.bumpErr != nil {
		if err := f.bumpErr(inputs); err != nil {
			return err
		}
	}
	for _, i := range inputs {
		f.cand[i] = f.tips[i]
	}
	return nil
}

func (f *fake) Judge(_ context.Context, label string) (Judgement, error) {
	f.calls = append(f.calls, "judge "+label)
	return f.judge(label, f.cand), nil
}

func (f *fake) Save() error    { f.good = maps.Clone(f.cand); return nil }
func (f *fake) Restore() error { f.cand = maps.Clone(f.good); return nil }

var pass = Judgement{Verdict: nixplan.Pass}

// refuses fails a candidate that has any of these inputs at its tip.
func refuses(bad ...string) func(string, map[string]string) Judgement {
	return func(_ string, cand map[string]string) Judgement {
		for _, b := range bad {
			if cand[b] == "new" {
				return Judgement{Verdict: nixplan.Violation, Reason: b + " is broken"}
			}
		}
		return pass
	}
}

func quiet(string, ...any) {}

func outcome(r Result) string {
	var out []string
	for _, i := range r.Inputs {
		s := i.Name + "=" + string(i.Status)
		if i.Rev != "" {
			s += "@" + i.Rev
		}
		if i.Reason != "" {
			s += "(" + i.Reason + ")"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func TestRun(t *testing.T) {
	pair := func(_ string, cand map[string]string) Judgement { // a and b only work together
		if cand["a"] != cand["b"] {
			return Judgement{Verdict: nixplan.Violation, Reason: "half a pair"}
		}
		if cand["c"] == "new" {
			return Judgement{Verdict: nixplan.Violation, Reason: "c is broken"}
		}
		return pass
	}
	cases := []struct {
		name  string
		setup func(*fake)
		want  string
		good  string // the last good state, which is what gets written back
		calls string // "" to skip
	}{
		{
			name:  "nothing moved is never judged",
			setup: func(f *fake) { f.tips = map[string]string{"a": "old", "b": "old", "c": "old"} },
			want:  "a=current b=current c=current", good: "a:old b:old c:old", calls: "bump a,b,c",
		},
		{
			name:  "healthy day costs one judgement",
			setup: func(f *fake) { f.judge = refuses(); f.tips["b"] = "old" },
			want:  "a=kept@new b=current c=kept@new", good: "a:new b:old c:new", calls: "bump a,b,c; judge batch",
		},
		{
			name:  "one broken input holds back only itself",
			setup: func(f *fake) { f.judge = refuses("b") },
			want:  "a=kept@new b=held(b is broken) c=kept@new", good: "a:new b:old c:new",
			calls: "bump a,b,c; judge batch; bump a; judge a; bump b; judge b; bump c; judge c",
		},
		{
			name:  "an unmoved input is not bisected",
			setup: func(f *fake) { f.judge = refuses("b"); f.tips["a"] = "old" },
			want:  "a=current b=held(b is broken) c=kept@new", good: "a:old b:old c:new",
			calls: "bump a,b,c; judge batch; bump b; judge b; bump c; judge c",
		},
		{
			name:  "two broken inputs are retried once and stay held",
			setup: func(f *fake) { f.judge = refuses("a", "c") },
			want:  "a=held(a is broken) b=kept@new c=held(c is broken)", good: "a:old b:new c:old",
			calls: "bump a,b,c; judge batch; bump a; judge a; bump b; judge b; bump c; judge c; bump a,c; judge held-group",
		},
		{
			name:  "a coupled pair passes together",
			setup: func(f *fake) { f.judge = pair; f.tips["c"] = "old"; f.failFirst("batch") },
			want:  "a=kept@new b=kept@new c=current", good: "a:new b:new c:old",
		},
		{
			name:  "a coupled pair stays held with a third broken input",
			setup: func(f *fake) { f.judge = pair },
			want:  "a=held(half a pair) b=held(half a pair) c=held(c is broken)", good: "a:old b:old c:old",
		},
		{
			name: "an outage in the group retry keeps the holds",
			setup: func(f *fake) {
				f.judge = func(label string, cand map[string]string) Judgement {
					if label == "held-group" {
						return Judgement{Verdict: nixplan.CannotJudge, Reason: "down"}
					}
					return refuses("a", "b")(label, cand)
				}
			},
			want: "a=held(a is broken) b=held(b is broken) c=kept@new", good: "a:old b:old c:new",
		},
		{
			name: "a rate limit in the group retry keeps the holds",
			setup: func(f *fake) {
				f.judge = refuses("a", "b")
				f.bumpErr = func(in []string) error {
					if slices.Equal(in, []string{"a", "b"}) {
						return ErrRateLimited
					}
					return nil
				}
			},
			want: "a=held(a is broken) b=held(b is broken) c=kept@new", good: "a:old b:old c:new",
		},
		{
			name: "an input that no longer fetches is held",
			setup: func(f *fake) {
				f.judge = refuses("c")
				f.bumpErr = func(in []string) error {
					if slices.Equal(in, []string{"a"}) {
						return errors.New("404")
					}
					return nil
				}
			},
			want: "a=held(fetch/rate-limit while re-resolving) b=kept@new c=held(c is broken)", good: "a:old b:new c:old",
		},
		{
			name: "a tip that moved back during the bisect is current",
			setup: func(f *fake) {
				f.judge = refuses("c")
				f.bumpErr = func(in []string) error {
					if slices.Equal(in, []string{"a"}) {
						f.tips["a"] = "old"
					}
					return nil
				}
			},
			want: "a=current b=kept@new c=held(c is broken)", good: "a:old b:new c:old",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFake("a", "b", "c")
			c.setup(f)
			res, err := Run(context.Background(), f, []string{"a", "b", "c"}, quiet)
			if err != nil || res.CannotJudge != nil {
				t.Fatalf("err %v, CannotJudge %+v", err, res.CannotJudge)
			}
			if got := outcome(res); got != c.want {
				t.Errorf("outcome\n got:  %s\n want: %s", got, c.want)
			}
			if got := fmt.Sprintf("a:%s b:%s c:%s", f.good["a"], f.good["b"], f.good["c"]); got != c.good {
				t.Errorf("last good state = %s, want %s", got, c.good)
			}
			if !reflect.DeepEqual(f.cand, f.good) {
				t.Errorf("a refused candidate was left behind: %v, good is %v", f.cand, f.good)
			}
			if got := strings.Join(f.calls, "; "); c.calls != "" && got != c.calls {
				t.Errorf("calls\n got:  %s\n want: %s", got, c.calls)
			}
		})
	}
}

// A check that regenerates flake.nix can make nix lock an input again.
func TestRun_ReportsTheRevThatWasSaved(t *testing.T) {
	for name, breaks := range map[string][]string{"batch": nil, "bisect, by a later input": {"b"}} {
		f := newFake("a", "b", "c")
		gate := refuses(breaks...)
		f.judge = func(label string, cand map[string]string) Judgement {
			j := gate(label, cand)
			if j.Verdict == nixplan.Pass && cand["c"] == "new" {
				cand["a"] = "relocked"
			}
			return j
		}
		res, err := Run(context.Background(), f, []string{"a", "b", "c"}, quiet)
		if err != nil || res.Inputs[0].Rev != "relocked" || f.good["a"] != "relocked" {
			t.Errorf("%s: %s, saved %v, err %v", name, outcome(res), f.good, err)
		}
	}
}

// failFirst makes the first judgement with this label fail whatever it holds.
func (f *fake) failFirst(label string) {
	next, failed := f.judge, false
	f.judge = func(l string, cand map[string]string) Judgement {
		if l == label && !failed {
			failed = true
			return Judgement{Verdict: nixplan.Violation, Reason: "flaky"}
		}
		return next(l, cand)
	}
}

// With a violation already in the current lock, every bump fails with it.
func TestRun_SaysWhenTheCurrentLockFailsToo(t *testing.T) {
	always := func(bad bool) func(string, map[string]string) Judgement {
		return func(label string, cand map[string]string) Judgement {
			if label == CurrentLock {
				if cand["a"] != "old" || cand["b"] != "old" {
					t.Errorf("judged %v as the current lock", cand)
				}
				if !bad {
					return pass
				}
			}
			return Judgement{Verdict: nixplan.Violation, Reason: "old trouble"}
		}
	}
	for _, bad := range []bool{true, false} {
		f := newFake("a", "b")
		f.judge = always(bad)
		res, err := Run(context.Background(), f, []string{"a", "b"}, quiet)
		if err != nil || len(res.Held()) != 2 || (res.CurrentFails == "old trouble") != bad {
			t.Errorf("bad=%v: %s, CurrentFails %q, err %v", bad, outcome(res), res.CurrentFails, err)
		}
	}
	f := newFake("a", "b")
	f.judge = refuses("a")
	if _, err := Run(context.Background(), f, []string{"a", "b"}, quiet); err != nil || slices.Contains(f.calls, "judge "+CurrentLock) {
		t.Errorf("something was kept, so the current lock is fine; calls %v, err %v", f.calls, err)
	}
}

func TestRun_CannotJudgeBlamesNoInput(t *testing.T) {
	down := Judgement{Verdict: nixplan.CannotJudge, Reason: "down", Down: []string{"https://a"}}
	for name, setup := range map[string]func(*fake){
		"batch gate": func(f *fake) { f.judge = func(string, map[string]string) Judgement { return down } },
		"bisect gate": func(f *fake) {
			f.judge = func(label string, cand map[string]string) Judgement {
				if label == "b" {
					return down
				}
				return refuses("a")(label, cand)
			}
		},
		"batch rate limit": func(f *fake) { f.bumpErr = func([]string) error { return ErrRateLimited } },
		"bisect rate limit": func(f *fake) {
			f.judge = refuses("a")
			f.bumpErr = func(in []string) error {
				if len(in) == 1 && in[0] == "b" {
					return fmt.Errorf("nix: %w", ErrRateLimited)
				}
				return nil
			}
		},
	} {
		f := newFake("a", "b")
		setup(f)
		res, err := Run(context.Background(), f, []string{"a", "b"}, quiet)
		if err != nil || res.CannotJudge == nil || res.CannotJudge.Reason == "" {
			t.Errorf("%s: err %v, CannotJudge %+v, want a reason", name, err, res.CannotJudge)
		}
		if last := f.calls[len(f.calls)-1]; strings.HasPrefix(name, "batch") && len(f.calls) > 2 || strings.Contains(last, "a,b") && strings.HasPrefix(name, "bisect") {
			t.Errorf("%s: went on after the outage: %v", name, f.calls)
		}
	}
}

func TestRun_BatchThatDoesNotResolveIsAnError(t *testing.T) {
	f := newFake("a")
	f.bumpErr = func([]string) error { return errors.New("no such host") }
	if _, err := Run(context.Background(), f, []string{"a"}, quiet); err == nil || !strings.Contains(err.Error(), "no such host") {
		t.Fatalf("err = %v", err)
	}
}

// Ctrl-C kills nix, which then looks like a failed gate or bump. It must end
// the run, never hold an input.
func TestRun_InterruptIsNotAHold(t *testing.T) {
	for _, at := range []string{"batch", "a", "b", "held-group", CurrentLock} {
		ctx, cancel := context.WithCancel(context.Background())
		f := newFake("a", "b")
		f.judge = func(label string, cand map[string]string) Judgement {
			if label == at {
				cancel()
			}
			return refuses("a", "b")(label, cand)
		}
		if res, err := Run(ctx, f, []string{"a", "b"}, quiet); !errors.Is(err, context.Canceled) {
			t.Errorf("judge %s: res %s, err %v, want context.Canceled", at, outcome(res), err)
		}
	}
	for _, at := range [][]string{{"a"}, {"a", "b"}} {
		ctx, cancel := context.WithCancel(context.Background())
		f, seen := newFake("a", "b"), 0
		f.judge = refuses("a", "b")
		f.bumpErr = func(in []string) error {
			if slices.Equal(in, at) {
				if seen++; len(at) == 1 || seen == 2 { // the second a,b is the group retry
					cancel()
					return errors.New("signal: killed")
				}
			}
			return nil
		}
		if res, err := Run(ctx, f, []string{"a", "b"}, quiet); !errors.Is(err, context.Canceled) {
			t.Errorf("bump %v: res %s, err %v, want context.Canceled", at, outcome(res), err)
		}
	}
}
