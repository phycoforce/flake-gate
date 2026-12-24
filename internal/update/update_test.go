package update

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/phycoforce/flake-gate/internal/nixexec"
	"github.com/phycoforce/flake-gate/internal/nixplan"
)

// fake is a Workspace over plain maps: every input starts at "old" and its tip
// is "new" unless tips says otherwise.
type fake struct {
	cand, good map[string]string
	tips       map[string]string
	bumpErr    func(inputs []string) error
	unreadable error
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
func (f *fake) Readable(context.Context) error   { return f.unreadable }

func (f *fake) Bump(_ context.Context, inputs []string) error {
	if !maps.Equal(f.cand, f.good) {
		panic(fmt.Sprintf("bump %v on top of leftovers: %v, last good %v", inputs, f.cand, f.good))
	}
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
	j := f.judge(label, f.cand)
	if label == CurrentLock || j.Verdict != nixplan.Pass {
		f.cand["written by a check"] = label
	}
	return j, nil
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
			name:  "a broken input that moved alone is judged once",
			setup: func(f *fake) { f.judge = refuses("b"); f.tips["a"], f.tips["c"] = "old", "old" },
			want:  "a=current b=held(b is broken) c=current", good: "a:old b:old c:old",
			calls: "bump a,b,c; judge batch; judge current lock",
		},
		{
			// b was only ever judged next to a, and a is broken.
			name:  "two broken inputs stay held",
			setup: func(f *fake) { f.judge = refuses("a", "c") },
			want:  "a=held(a is broken) b=kept@new c=held(c is broken)", good: "a:old b:new c:old",
			calls: "bump a,b,c; judge batch; bump a; judge a; bump b; judge b; bump c; judge c; bump a; judge together: a",
		},
		{
			name:  "a coupled pair passes although a third input is broken",
			setup: func(f *fake) { f.judge = pair },
			want:  "a=kept@new b=kept@new c=held(c is broken)", good: "a:new b:new c:old",
		},
		{
			name: "an input that needs a later one passes once that was kept",
			setup: func(f *fake) {
				f.judge = func(label string, cand map[string]string) Judgement {
					if cand["a"] == "new" && cand["b"] == "old" {
						return Judgement{Verdict: nixplan.Violation, Reason: "a needs the new b"}
					}
					return refuses("c")(label, cand)
				}
			},
			want: "a=kept@new b=kept@new c=held(c is broken)", good: "a:new b:new c:old",
		},
		{
			name: "an outage while combining keeps the holds",
			setup: func(f *fake) {
				f.judge = func(label string, cand map[string]string) Judgement {
					if strings.HasPrefix(label, "together") {
						return Judgement{Verdict: nixplan.CannotJudge, Reason: "down"}
					}
					return refuses("a", "b")(label, cand)
				}
			},
			want: "a=held(a is broken) b=held(b is broken) c=kept@new", good: "a:old b:old c:new",
		},
		{
			name: "a rate limit while combining keeps the holds",
			setup: func(f *fake) {
				f.judge = refuses("a", "b")
				f.bumpErr = func(in []string) error {
					if len(f.calls) > 8 { // batch and bisect are through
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
			want: "a=held(could not be fetched) b=kept@new c=held(c is broken)", good: "a:old b:new c:old",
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

// With a violation already in the current lock, every bump fails with it.
func TestRun_AFailedCheckGetsASecondChance(t *testing.T) {
	for name, inputs := range map[string][]string{"several": {"a", "b", "c"}, "one": {"a"}} {
		for _, fromCheck := range []bool{true, false} {
			f, first := newFake(inputs...), true
			f.judge = func(string, map[string]string) Judgement {
				if first {
					first = false
					return Judgement{Verdict: nixplan.Violation, Reason: "flake check failed", ByAccident: fromCheck}
				}
				return pass
			}
			res, err := Run(context.Background(), f, inputs, quiet)
			if err != nil || (len(res.Held()) == 0) != fromCheck {
				t.Errorf("%s, from a check %v: %s, err %v", name, fromCheck, outcome(res), err)
			}
		}
	}
}

// What a reader needs is why the input fails on the lock they get.
func TestRun_ReasonFitsTheFinalLock(t *testing.T) {
	f := newFake("a", "b", "c")
	f.judge = func(label string, cand map[string]string) Judgement {
		switch {
		case cand["a"] == "new" && cand["b"] == "old":
			return Judgement{Verdict: nixplan.Violation, Reason: "a needs the new b"}
		case cand["a"] == "new":
			return Judgement{Verdict: nixplan.Violation, Reason: "a is broken anyway"}
		}
		return refuses("c")(label, cand)
	}
	res, err := Run(context.Background(), f, []string{"a", "b", "c"}, quiet)
	if want := "a=held(a is broken anyway) b=kept@new c=held(c is broken)"; err != nil || outcome(res) != want {
		t.Errorf("got  %s (%v)\nwant %s", outcome(res), err, want)
	}
}

func TestRun_ATipThatMovedBackIsNotKept(t *testing.T) {
	f := newFake("a", "b", "c")
	f.judge = func(label string, cand map[string]string) Judgement {
		if label == "c" {
			f.tips["a"] = "old" // a is held by now, and tried again on top of c
		}
		return refuses("a", "b")(label, cand)
	}
	res, err := Run(context.Background(), f, []string{"a", "b", "c"}, quiet)
	if want := "a=current b=held(b is broken) c=kept@new"; err != nil || outcome(res) != want {
		t.Errorf("got  %s (%v)\nwant %s\n%v", outcome(res), err, want, f.calls)
	}
}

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

// A nix that was killed, for lack of memory perhaps, says nothing about an input.
func TestRun_AStoppedNixBlamesNoInput(t *testing.T) {
	killed := fmt.Errorf("%w (signal: killed)", nixexec.ErrStopped)
	gone := errors.New("404")
	for name, c := range map[string]struct {
		bump       map[string]error // by the names of the inputs
		unreadable error
		want       string // in the reason
	}{
		"all together":              {map[string]error{"a,b,c": killed}, nil, "while resolving inputs"},
		"one of a failed batch":     {map[string]error{"b": killed}, nil, "while re-resolving b"},
		"one of those it can fetch": {map[string]error{"a,b,c": gone, "a": gone, "b": killed}, nil, "while resolving b"},
		"the rest together":         {map[string]error{"a,b,c": gone, "a": gone, "b,c": killed}, nil, "while resolving inputs"},
		"at the flake":              {map[string]error{"a,b,c": gone}, killed, "while reading this flake"},
	} {
		f := newFake("a", "b", "c")
		f.judge, f.unreadable = refuses("a"), c.unreadable
		f.bumpErr = func(in []string) error { return c.bump[strings.Join(in, ",")] }
		res, err := Run(context.Background(), f, []string{"a", "b", "c"}, quiet)
		if err != nil || res.CannotJudge == nil || !res.CannotJudge.Killed || res.CannotJudge.Reason != "nix was stopped "+c.want || len(res.Inputs) != 0 {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
		if last := f.calls[len(f.calls)-1]; c.unreadable == nil && c.bump[strings.TrimPrefix(last, "bump ")] != killed {
			t.Errorf("%s: went on: %v", name, f.calls)
		}
	}
	// Killed once, with all of them. Each on its own is less work.
	f := newFake("a", "b", "c")
	f.judge = refuses("a")
	f.bumpErr = func([]string) error {
		if len(f.calls) == 1 {
			return killed
		}
		return nil
	}
	var said strings.Builder
	logf := func(format string, args ...any) { fmt.Fprintf(&said, format+"\n", args...) }
	if res, err := Run(context.Background(), f, []string{"a", "b", "c"}, logf); err != nil || outcome(res) != "a=held(a is broken) b=kept@new c=kept@new" {
		t.Errorf("only the first time: %s, %+v, %v", outcome(res), res.CannotJudge, err)
	}
	if !strings.Contains(said.String(), "could not fetch every input (nix was stopped (signal: killed)) - trying them one at a time") {
		t.Errorf("said:\n%s", said.String())
	}
	// Combining is only for what is held already.
	f = newFake("a", "b", "c")
	f.judge = refuses("a", "b")
	f.bumpErr = func(in []string) error {
		if len(in) == 2 {
			return killed
		}
		return nil
	}
	if res, err := Run(context.Background(), f, []string{"a", "b", "c"}, quiet); err != nil || outcome(res) != "a=held(a is broken) b=held(b is broken) c=kept@new" {
		t.Errorf("while combining: %s, %v", outcome(res), err)
	}
}

// Nix does not work on this machine, which no input can be blamed for.
func TestRun_NixDoesNotWork(t *testing.T) {
	why := nixexec.Trouble{Why: "a mistake", Next: "correct it.", Permanent: true}
	for name, setup := range map[string]func(*fake){
		"for the batch": func(f *fake) { f.bumpErr = func([]string) error { return why } },
		"for this flake": func(f *fake) {
			f.bumpErr, f.unreadable = func([]string) error { return errors.New("no") }, fmt.Errorf("nix: %w", why)
		},
		"for one of them": func(f *fake) {
			f.judge = refuses("a")
			f.bumpErr = func(in []string) error { return map[bool]error{true: why}[in[0] == "b"] }
		},
	} {
		f := newFake("a", "b")
		f.judge = refuses()
		setup(f)
		res, err := Run(context.Background(), f, []string{"a", "b"}, quiet)
		if j := res.CannotJudge; err != nil || j == nil || j.Reason != why.Why || j.Next != why.Next || !j.Permanent {
			t.Errorf("%s: err %v, got %+v", name, err, res.CannotJudge)
		}
	}
}

// The signal that ends the run also stops nix, which is no verdict to report.
func TestRun_AnInterruptIsNotAStoppedNix(t *testing.T) {
	for _, at := range []string{"a,b", "a"} {
		for _, why := range []error{nixexec.ErrStopped, ErrRateLimited, nil} {
			ctx, cancel := context.WithCancel(context.Background())
			f := newFake("a", "b")
			f.judge = refuses("b")
			f.bumpErr = func(in []string) error {
				if strings.Join(in, ",") == at {
					cancel()
					return why
				}
				return nil
			}
			if res, err := Run(ctx, f, []string{"a", "b"}, quiet); !errors.Is(err, context.Canceled) || res.CannotJudge != nil {
				t.Errorf("%s, %v: %+v, %v", at, why, res, err)
			}
			cancel()
		}
	}
}

// Nothing can be fetched: that is an outage, not every input's fault.
func TestRun_NothingCanBeFetched(t *testing.T) {
	for _, inputs := range [][]string{{"a"}, {"a", "b"}} {
		f := newFake(inputs...)
		f.bumpErr = func([]string) error { return errors.New("no such host") }
		r, err := Run(context.Background(), f, inputs, quiet)
		if err != nil || r.CannotJudge == nil || !strings.Contains(r.CannotJudge.Reason, "no input could be fetched (no such host)") || len(r.Inputs) != 0 {
			t.Errorf("%v: %+v, %v", inputs, r, err)
		}
	}
}

// A typo in flake.nix also makes every fetch fail.
func TestRun_BrokenFlakeIsAnErrorAndNoOutage(t *testing.T) {
	f := newFake("a", "b")
	f.bumpErr = func([]string) error { return errors.New("exit status 1") }
	f.unreadable = errors.New("syntax error, unexpected EQ")
	if _, err := Run(context.Background(), f, []string{"a", "b"}, quiet); err == nil || !strings.Contains(err.Error(), "nix cannot read this flake: syntax error") {
		t.Errorf("err = %v", err)
	}
	if len(f.calls) != 1 {
		t.Errorf("went on with %v", f.calls)
	}
}

func TestRun_HoldsWhatCannotBeFetched(t *testing.T) {
	gone := func(names ...string) func([]string) error {
		return func(inputs []string) error {
			for _, n := range names {
				if slices.Contains(inputs, n) {
					return errors.New("404 " + n)
				}
			}
			return nil
		}
	}
	for name, c := range map[string]struct {
		gone, broken []string
		want         string
	}{
		"one gone":              {[]string{"b"}, nil, "a=kept@new b=held(could not be fetched) c=kept@new"},
		"one gone, one broken":  {[]string{"a"}, []string{"c"}, "a=held(could not be fetched) b=kept@new c=held(c is broken)"},
		"all the others broken": {[]string{"a"}, []string{"b", "c"}, "a=held(could not be fetched) b=held(b is broken) c=held(c is broken)"},
	} {
		f := newFake("a", "b", "c")
		f.bumpErr, f.judge = gone(c.gone...), refuses(c.broken...)
		r, err := Run(context.Background(), f, []string{"a", "b", "c"}, quiet)
		if err != nil || outcome(r) != c.want {
			t.Errorf("%s: %s, %v; want %s", name, outcome(r), err, c.want)
		}
	}
	// The held input's old version cannot be fetched either, so every
	// candidate fails for a reason that is not its own.
	f := newFake("a", "b")
	f.bumpErr = gone("a")
	f.judge = func(label string, _ map[string]string) Judgement {
		return Judgement{Verdict: nixplan.CannotJudge, Reason: "cannot fetch a at " + label}
	}
	if r, err := Run(context.Background(), f, []string{"a", "b"}, quiet); err != nil || r.CannotJudge == nil || r.CannotJudge.Reason != "cannot fetch a at "+CurrentLock {
		t.Errorf("%+v, %v", r, err)
	}
	// Only the others are up to date: still held, still no error.
	f = newFake("a", "b")
	f.tips["b"], f.bumpErr, f.judge = "old", gone("a"), refuses()
	if r, err := Run(context.Background(), f, []string{"a", "b"}, quiet); err != nil || outcome(r) != "a=held(could not be fetched) b=current" {
		t.Errorf("%s, %v", outcome(r), err)
	}
	f = newFake("a", "b")
	f.bumpErr = func(inputs []string) error {
		if len(inputs) == 1 {
			return ErrRateLimited
		}
		return errors.New("404 a")
	}
	if r, err := Run(context.Background(), f, []string{"a", "b"}, quiet); err != nil || r.CannotJudge == nil {
		t.Errorf("rate limit: %+v, %v", r, err)
	}
	// The same, but only once the others are fetched together.
	f = newFake("a", "b", "c")
	f.judge = refuses()
	f.bumpErr = func(inputs []string) error {
		switch {
		case slices.Contains(inputs, "a"):
			return errors.New("404 a")
		case len(inputs) > 1:
			return ErrRateLimited
		}
		return nil
	}
	if r, err := Run(context.Background(), f, []string{"a", "b", "c"}, quiet); err != nil || r.CannotJudge == nil {
		t.Errorf("rate limit at the end: %+v, %v", r, err)
	}
}

// All inputs are held, and then the current lock cannot be judged.
func TestRun_OutageAtTheCurrentLockStops(t *testing.T) {
	f := newFake("a")
	f.judge = func(label string, _ map[string]string) Judgement {
		if label == CurrentLock {
			return Judgement{Verdict: nixplan.CannotJudge, Reason: "down"}
		}
		return Judgement{Verdict: nixplan.Violation, Reason: "x"}
	}
	if r, err := Run(context.Background(), f, []string{"a"}, quiet); err != nil || r.CannotJudge == nil || r.CannotJudge.Reason != "down" {
		t.Errorf("%+v, %v", r, err)
	}
}

func TestRun_InterruptWhileFetchingOneAtATime(t *testing.T) {
	for _, at := range []int{2, 3, 4} { // a alone, b alone, the rest
		ctx, cancel := context.WithCancel(context.Background())
		f := newFake("a", "b", "c")
		f.judge = refuses()
		calls := 0
		f.bumpErr = func(inputs []string) error {
			if calls++; calls == 1 || slices.Contains(inputs, "a") {
				return errors.New("404")
			}
			if calls >= at {
				cancel()
				return errors.New("signal: killed")
			}
			return nil
		}
		if r, err := Run(ctx, f, []string{"a", "b", "c"}, quiet); at > 2 && !errors.Is(err, context.Canceled) {
			t.Errorf("at %d: %+v, %v", at, r, err)
		}
		cancel()
	}
}

// Ctrl-C kills nix, which then looks like a failed gate or bump. It must end
// the run, never hold an input.
func TestRun_InterruptIsNotAHold(t *testing.T) {
	for _, at := range []string{"batch", "a", "b", CurrentLock, "together: a b"} {
		ctx, cancel := context.WithCancel(context.Background())
		f := newFake("a", "b", "c")
		f.judge = func(label string, cand map[string]string) Judgement {
			if label == at {
				cancel()
			}
			return refuses("a", "b", "c")(label, cand)
		}
		if res, err := Run(ctx, f, []string{"a", "b", "c"}, quiet); !errors.Is(err, context.Canceled) {
			t.Errorf("judge %s: res %s, err %v, want context.Canceled", at, outcome(res), err)
		}
	}
	for _, at := range [][]string{{"a"}, {"a", "b"}} { // bisecting, combining
		ctx, cancel := context.WithCancel(context.Background())
		f := newFake("a", "b", "c")
		f.judge = refuses("a", "b", "c")
		f.bumpErr = func(in []string) error {
			if slices.Equal(in, at) {
				cancel()
				return errors.New("signal: killed")
			}
			return nil
		}
		if res, err := Run(ctx, f, []string{"a", "b", "c"}, quiet); !errors.Is(err, context.Canceled) {
			t.Errorf("bump %v: res %s, err %v, want context.Canceled", at, outcome(res), err)
		}
	}
}

// Random inputs, some broken, some needing others. Whatever the order, the
// result must be the largest set that works, never more.
func TestRun_KeepsEverythingThatCanPass(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		all := []string{"a", "b", "c", "d", "e"}[:2+rnd.IntN(3)] // up to four
		broken, needs := map[string]bool{}, map[string][]string{}
		for _, i := range all {
			broken[i] = rnd.IntN(4) == 0
			for _, j := range all {
				if i != j && rnd.IntN(4) == 0 {
					needs[i] = append(needs[i], j)
				}
			}
		}
		works := func(cand map[string]string) bool {
			for _, i := range all {
				if cand[i] != "new" {
					continue
				}
				if broken[i] || slices.ContainsFunc(needs[i], func(n string) bool { return cand[n] != "new" }) {
					return false
				}
			}
			return true
		}
		// Sets that work can be joined, so the best is all of them together.
		best := map[string]bool{}
		for bits := range 1 << len(all) {
			cand := map[string]string{}
			for k, i := range all {
				cand[i] = map[bool]string{true: "new", false: "old"}[bits>>k&1 == 1]
			}
			if works(cand) {
				for i, rev := range cand {
					best[i] = best[i] || rev == "new"
				}
			}
		}
		f := newFake(all...)
		judged := map[string]bool{}
		f.judge = func(label string, cand map[string]string) Judgement {
			if key := fmt.Sprint(cand); label != CurrentLock && judged[key] {
				t.Fatalf("judged %v twice: %v", cand, f.calls)
			} else {
				judged[key] = true
			}
			if works(cand) {
				return pass
			}
			return Judgement{Verdict: nixplan.Violation, Reason: "no"}
		}
		res, err := Run(context.Background(), f, all, quiet)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range res.Inputs {
			if (i.Status == Kept) != best[i.Name] || (f.good[i.Name] == "new") != best[i.Name] {
				t.Fatalf("broken %v, needs %v:\n got  %s, saved %v\n want kept %v\n calls %v", broken, needs, outcome(res), f.good, best, f.calls)
			}
		}
		if n := len(f.calls); n > 2+2*len(all)+1+2*maxCombinations {
			t.Fatalf("%d calls for %d inputs", n, len(all))
		}
	}
}

// coupled passes a candidate only if each pair is at its tips together and
// nothing broken is in it.
func coupled(pairs [][2]string, broken ...string) func(string, map[string]string) Judgement {
	return func(label string, cand map[string]string) Judgement {
		for _, p := range pairs {
			if cand[p[0]] != cand[p[1]] {
				return Judgement{Verdict: nixplan.Violation, Reason: "half a pair"}
			}
		}
		return refuses(broken...)(label, cand)
	}
}

func TestRun_FindsEveryPairNextToTwoBrokenInputs(t *testing.T) {
	all := []string{"a", "b", "c", "d", "e", "f"}
	f := newFake(all...)
	f.judge = coupled([][2]string{{"a", "d"}, {"b", "e"}}, "c", "f")
	res, err := Run(context.Background(), f, all, quiet)
	if want := "a=kept@new b=kept@new c=held(c is broken) d=kept@new e=kept@new f=held(f is broken)"; err != nil || outcome(res) != want {
		t.Errorf("got  %s (%v)\nwant %s\n%v", outcome(res), err, want, f.calls)
	}
}

func TestRun_AnUnfetchableInputDoesNotSpoilTheSearch(t *testing.T) {
	f := newFake("a", "b", "c", "d")
	f.judge = coupled([][2]string{{"b", "c"}}, "d")
	f.bumpErr = func(in []string) error {
		if len(in) < 4 && slices.Contains(in, "a") {
			return errors.New("404")
		}
		return nil
	}
	res, err := Run(context.Background(), f, []string{"a", "b", "c", "d"}, quiet)
	if want := "a=held(could not be fetched) b=kept@new c=kept@new d=held(d is broken)"; err != nil || outcome(res) != want {
		t.Errorf("got  %s (%v)\nwant %s\n%v", outcome(res), err, want, f.calls)
	}
}

// A server that is no cache gives no answer. If the current lock does without it, that is
// about what is new, and holds only what needs it.
func TestRun_AServerIsGone(t *testing.T) {
	down := Judgement{Verdict: nixplan.CannotJudge, Reason: "down", NoSource: true}
	for name, c := range map[string]struct {
		current Judgement
		want    string // "" for cannot judge
		judged  int
	}{
		"only b needs it":                   {pass, "a=kept@new b=held(" + unreachable.Reason + ") c=kept@new", 5},
		"the current lock needs it":         {down, "", 2},
		"the current lock cannot be judged": {Judgement{Verdict: nixplan.CannotJudge, Permanent: true}, "", 2},
		"the current lock cannot be built":  {Judgement{Verdict: nixplan.CannotJudge, Permanent: true, Killed: true}, "a=kept@new b=held(" + unreachable.Reason + ") c=kept@new", 5},
		"the current lock is refused":       {Judgement{Verdict: nixplan.Violation, Reason: "x"}, "a=kept@new b=held(" + unreachable.Reason + ") c=kept@new", 5},
	} {
		f := newFake("a", "b", "c")
		f.judge = func(label string, cand map[string]string) Judgement {
			switch {
			case label == CurrentLock:
				if cand["b"] != "old" {
					t.Errorf("%s: judged %v as the current lock", name, cand)
				}
				return c.current
			case cand["b"] == "new":
				return down
			}
			return pass
		}
		res, err := Run(context.Background(), f, []string{"a", "b", "c"}, quiet)
		if err != nil || (res.CannotJudge != nil) != (c.want == "") || c.want != "" && outcome(res) != c.want {
			t.Errorf("%s: got %s, %+v, %v", name, outcome(res), res.CannotJudge, err)
		}
		if res.CannotJudge != nil && res.CannotJudge.Reason != "down" {
			t.Errorf("%s: %+v", name, res.CannotJudge)
		}
		if n := strings.Count(strings.Join(f.calls, "\n"), "judge "); n != c.judged {
			t.Errorf("%s: judged %d times, want %d: %v", name, n, c.judged, f.calls)
		}
	}
}

// Another input is broken too, and nix finds that first. It may also need the server only
// once another input was kept.
func TestRun_AServerIsGoneAndMore(t *testing.T) {
	down := Judgement{Verdict: nixplan.CannotJudge, Reason: "down", NoSource: true}
	broken := Judgement{Verdict: nixplan.Violation, Reason: "broken"}
	for name, c := range map[string]struct {
		inputs, broken, down string
		together             string // these only pass with each other
		current              Judgement
		want                 string
		judged               int
	}{
		"a is broken":                {"abc", "a", "b", "", pass, "a=held(broken) b=held(" + unreachable.Reason + ") c=kept@new", 6},
		"b is broken":                {"abc", "b", "c", "", pass, "a=kept@new b=held(broken) c=held(" + unreachable.Reason + ")", 4},
		"all need it, or are broken": {"ab", "a", "b", "", down, "", 4},
		"and it cannot be built":     {"ab", "", "ab", "", Judgement{Verdict: nixplan.CannotJudge, Killed: true}, "", 5},
		"others only pass together":  {"abcde", "", "abc", "de", pass, "a=held(" + unreachable.Reason + ") b=held(" + unreachable.Reason + ") c=held(" + unreachable.Reason + ") d=kept@new e=kept@new", 9},
	} {
		inputs := strings.Split(c.inputs, "")
		f := newFake(inputs...)
		f.judge = func(label string, cand map[string]string) Judgement {
			if label == CurrentLock {
				return c.current
			}
			has := func(names string) (n int) {
				for _, i := range strings.Split(names, "") {
					if cand[i] == "new" {
						n++
					}
				}
				return n
			}
			switch {
			case has(c.broken) > 0:
				return broken
			case has(c.down) > 0:
				return down
			case has(c.together) == 1:
				return broken
			}
			return pass
		}
		res, err := Run(context.Background(), f, inputs, quiet)
		if err != nil || (res.CannotJudge != nil) != (c.want == "") || c.want != "" && outcome(res) != c.want {
			t.Errorf("%s: got %s, %+v, %v", name, outcome(res), res.CannotJudge, err)
		}
		if n := strings.Count(strings.Join(f.calls, "\n"), "judge "); n != c.judged {
			t.Errorf("%s: judged %d times, want %d: %v", name, n, c.judged, f.calls)
		}
	}
}

func TestRun_AnOutageEndsTheSearch(t *testing.T) {
	f := newFake("a", "b", "c")
	f.judge = func(label string, cand map[string]string) Judgement {
		if strings.HasPrefix(label, "together") {
			return Judgement{Verdict: nixplan.CannotJudge, Reason: "down"}
		}
		return refuses("a", "b", "c")(label, cand)
	}
	res, err := Run(context.Background(), f, []string{"a", "b", "c"}, quiet)
	if err != nil || res.CannotJudge != nil || len(res.Held()) != 3 {
		t.Fatalf("%s, CannotJudge %v, err %v", outcome(res), res.CannotJudge, err)
	}
	if n := strings.Count(strings.Join(f.calls, "\n"), "judge together"); n != 1 {
		t.Errorf("tried %d combinations during an outage, want 1: %v", n, f.calls)
	}
}

func TestRun_SearchIsBounded(t *testing.T) {
	all := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	f := newFake(all...)
	f.judge = refuses(all...)
	var log []string
	res, err := Run(context.Background(), f, all, func(format string, args ...any) { log = append(log, fmt.Sprintf(format, args...)) })
	if err != nil || len(res.Held()) != len(all) {
		t.Fatalf("%s, err %v", outcome(res), err)
	}
	tried := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, "judge together") {
			tried++
		}
	}
	if tried != maxCombinations || !strings.Contains(strings.Join(log, "\n"), "stopped after 15 combinations") {
		t.Errorf("tried %d combinations, want %d and a note:\n%s", tried, maxCombinations, strings.Join(log, "\n"))
	}
}

func TestRun_NoSearchWhenTheCurrentLockFails(t *testing.T) {
	f := newFake("a", "b", "c")
	f.judge = func(string, map[string]string) Judgement {
		return Judgement{Verdict: nixplan.Violation, Reason: "old trouble"}
	}
	res, err := Run(context.Background(), f, []string{"a", "b", "c"}, quiet)
	if err != nil || res.CurrentFails == "" || slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "judge together") }) {
		t.Errorf("CurrentFails %q, err %v, calls %v", res.CurrentFails, err, f.calls)
	}
}

func TestCombinations(t *testing.T) {
	var got []string
	for _, c := range combinations([]string{"a", "b", "c", "d"}) {
		got = append(got, strings.Join(c, ""))
	}
	if want := "abcd abc abd acd bcd a b c d ab ac ad bc bd cd"; strings.Join(got, " ") != want {
		t.Errorf("got  %v\nwant %s", got, want)
	}
	if n := len(combinations(nil)); n != 0 {
		t.Errorf("%d combinations of nothing", n)
	}
	if n := len(combinations([]string{"a", "b", "c", "d", "e", "f"})); n != 63 {
		t.Errorf("%d combinations of six, want all 63", n)
	}
}
