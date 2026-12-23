package update

import (
	"fmt"
	"strings"
	"testing"

	"github.com/phycoforce/flake-gate/internal/gate"
	"github.com/phycoforce/flake-gate/internal/nixplan"
	"github.com/phycoforce/flake-gate/internal/policy"
)

func TestHoldReason(t *testing.T) {
	pol := policy.Policy{Hydra: policy.HydraConfig{Jobset: "nixos/unstable"}, Commands: policy.Commands{HydraCheck: "task hydra-check"}}
	row := func(pname, kind, class string) gate.ViolationRow {
		return gate.ViolationRow{Pname: pname, Kind: kind, HydraClass: class}
	}
	eval := func(class string) gate.Result {
		return gate.Result{Eval: &nixplan.EvalCause{Class: class, Detail: "foo-1.0 is bad"}}
	}
	cases := []struct {
		res  gate.Result
		want string
	}{
		{eval("unfree"), "eval failed, needs a repo change: foo-1.0 is bad - allowlist it as unfree or drop its consumer; never self-heals"},
		{eval("non-source"), "eval failed, needs a repo change: foo-1.0 is bad - never self-heals"},
		{eval("unsupported-platform"), "eval failed, needs a repo change: foo-1.0 is bad - never self-heals"},
		{eval("refused"), "eval failed, needs a repo change: foo-1.0 is bad - never self-heals"},
		{eval("insecure"), "eval failed, needs a repo change: foo-1.0 is bad - permit it or drop its consumer; self-heals only once nixpkgs ships a fix"},
		{eval("broken"), "eval failed: foo-1.0 is bad - self-heals once nixpkgs fixes it"},
		{eval("other"), "eval failed: foo-1.0 is bad - see the run log"},
		{gate.Result{}, "gate failed (see run log)"},
		{gate.Result{Violations: []gate.ViolationRow{{Kind: "unprobeable"}}}, "gate failed (see run log)"},
		{gate.Result{I686OverCap: true}, "i686 over cap"},
		{gate.Result{
			I686OverCap: true,
			Violations: []gate.ViolationRow{
				row("i", "new", "inconclusive"), row("j", "new", "inconclusive"), row("k", "new", "inconclusive"), row("l", "new", "inconclusive"), row("n", "new", "no-hydra-job"), row("p", "new", "hydra-pending"),
				row("z", "new", "failed-upstream"), row("a", "new", "failed-upstream"), row("a", "new", "failed-upstream"),
				row("bi", "blocked", "inconclusive"), row("bn", "blocked", "no-hydra-job"), row("bp", "blocked", "hydra-pending"), row("bf", "blocked", "failed-upstream"),
			},
		}, strings.Join([]string{
			"blocked, failed upstream on Hydra: bf - self-heals once nixos-unstable ships a fix",
			"blocked, Hydra pending: bp - self-heals once Hydra finishes",
			"blocked: bn - see the BLOCK hint in the run log",
			"blocked: bi - see the BLOCK hint in the run log",
			"failed upstream on Hydra: a z - self-heals once nixos-unstable ships a fix, never re-baseline",
			"Hydra pending: p - self-heals once Hydra finishes, never re-baseline",
			"not in the baseline: n - no Hydra job found; look it up, and re-baseline if nothing builds it and it is cheap",
			"unserved: i j k l - Hydra inconclusive, run task hydra-check i before re-baselining",
			"i686 over cap",
		}, "; ")},
	}
	for _, c := range cases {
		if got := HoldReason(c.res, pol); got != c.want {
			t.Errorf("got:  %s\nwant: %s", got, c.want)
		}
	}
}

func TestExplain(t *testing.T) {
	for want, j := range map[string]Judgement{
		"net (down: https://a (HTTP 502), https://b (no response)). No input was blamed or committed; re-run once it recovers.": {
			Reason: "net", Down: []string{"https://a (HTTP 502)", "https://b (no response)"},
		},
		"schema. No input was blamed or committed; re-running will not help, see the run log.": {Reason: "schema", Permanent: true},
		"the gate could not judge. No input was blamed or committed; re-run once it recovers.": {},
	} {
		if got := j.Explain(); got != want {
			t.Errorf("got:  %s\nwant: %s", got, want)
		}
	}
	var log []string
	for i := range 50 {
		log = append(log, fmt.Sprint("line", i))
	}
	if s := (Judgement{Reason: "r", Log: log}).CannotJudgeSummary(); strings.Contains(s, "line9\n") || !strings.Contains(s, "```\nline10\n") || !strings.HasSuffix(s, "line49\n```\n") {
		t.Errorf("want the log's last 40 lines, got:\n%s", s)
	}
}

func TestReports(t *testing.T) {
	r := Result{Inputs: []Input{
		{Name: "a", Status: Kept, Rev: "0123456789abcdef"}, {Name: "bb", Status: Held, Reason: "x | y"}, {Name: "c", Status: Current}, {Name: "d", Status: Kept, Rev: "short"},
	}}
	if got, want := r.CommitMessage("subject"), "subject\n\nkept: a -> 0123456789ab\nkept: d -> short\nheld: bb (x | y)\n"; got != want {
		t.Errorf("commit message\n got:  %q\n want: %q", got, want)
	}
	if got, want := r.Table(), "   kept     a   0123456789ab\n   held     bb  x | y\n   current  c   -\n   kept     d   short\n"; got != want {
		t.Errorf("table\n got:  %q\n want: %q", got, want)
	}
	got := r.Summary([]string{"-a 1", "+a 2"})
	for _, want := range []string{"| a | kept | 0123456789ab |\n", `| bb | held | x \| y |` + "\n", "| c | current | - |\n", "```diff\n-a 1\n+a 2\n```\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	r.CurrentFails = "old trouble"
	if !strings.Contains(r.Summary(nil), "The current lock fails the same check") || !strings.Contains(r.Summary(nil), "old trouble") {
		t.Error("the summary must say that the current lock fails too")
	}
	if strings.Contains(r.Summary(nil), "lock diff") {
		t.Error("an unchanged lock has no diff section")
	}
}
