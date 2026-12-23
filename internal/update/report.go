package update

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/phycoforce/flake-gate/internal/gate"
	"github.com/phycoforce/flake-gate/internal/hydra"
	"github.com/phycoforce/flake-gate/internal/policy"
)

func join(ss []string) string { return strings.Join(ss, " ") }

// HoldReason condenses a gate violation into one line. It leads with whether
// the hold clears by itself: that is what the reader of a commit body needs.
func HoldReason(res gate.Result, pol policy.Policy) string {
	if e := res.Eval; e != nil {
		switch e.Class {
		case "unfree":
			return "eval failed, needs a repo change: " + e.Detail + " - allowlist it as unfree or drop its consumer; never self-heals"
		case "non-source", "unsupported-platform", "refused":
			return "eval failed, needs a repo change: " + e.Detail + " - never self-heals"
		case "insecure":
			return "eval failed, needs a repo change: " + e.Detail + " - permit it or drop its consumer; self-heals only once nixpkgs ships a fix"
		case "broken":
			return "eval failed: " + e.Detail + " - self-heals once nixpkgs fixes it"
		default:
			return "eval failed: " + e.Detail + " - see the run log"
		}
	}

	channel := strings.Replace(pol.Hydra.Jobset, "/", "-", 1)
	var reasons []string
	for _, kind := range []string{"blocked", "new"} {
		for _, class := range []hydra.Class{hydra.FailedUpstream, hydra.Pending, hydra.NoJob, hydra.Inconclusive} {
			var names []string
			for _, v := range res.Violations {
				if v.Kind == kind && v.HydraClass == string(class) {
					names = append(names, v.Pname)
				}
			}
			if len(names) == 0 {
				continue
			}
			names = policy.SortedPnames(names)
			p := join(names)
			switch {
			case kind == "blocked" && class == hydra.FailedUpstream:
				p = "blocked, failed upstream on Hydra: " + p + " - self-heals once " + channel + " ships a fix"
			case kind == "blocked" && class == hydra.Pending:
				p = "blocked, Hydra pending: " + p + " - self-heals once Hydra finishes"
			case kind == "blocked":
				p = "blocked: " + p + " - see the BLOCK hint in the run log"
			case class == hydra.FailedUpstream:
				p = "failed upstream on Hydra: " + p + " - self-heals once " + channel + " ships a fix, never re-baseline"
			case class == hydra.Pending:
				p = "Hydra pending: " + p + " - self-heals once Hydra finishes, never re-baseline"
			case class == hydra.NoJob:
				p = "not in the baseline: " + p + " - no Hydra job found; look it up, and re-baseline if nothing builds it and it is cheap"
			default:
				p = "unserved: " + p + " - Hydra inconclusive, run " + pol.Commands.HydraCheck + " " + names[0] + " before re-baselining"
			}
			reasons = append(reasons, p)
		}
	}
	if res.I686OverCap {
		reasons = append(reasons, "i686 over cap")
	}
	if len(reasons) == 0 {
		return "gate failed (see run log)"
	}
	return strings.Join(reasons, "; ")
}

// Explain is the one-line form of a run that could not be judged.
func (j Judgement) Explain() string {
	why, advice := j.Reason, "re-run once it recovers."
	if why == "" {
		why = "the gate could not judge"
	}
	if len(j.Down) > 0 {
		why += " (down: " + strings.Join(j.Down, ", ") + ")"
	}
	switch {
	case j.Next != "":
		advice = j.Next
	case j.Permanent:
		advice = "re-running will not help, see the run log."
	case j.Killed:
		advice = gate.MaybeNoMemory
	}
	return why + ". No input was blamed or committed; " + advice
}

// CannotJudgeSummary is the markdown job summary for such a run.
func (j Judgement) CannotJudgeSummary() string {
	s := "## flake-update: cannot judge\n\n" + j.Explain() + "\n"
	if len(j.Log) > 0 {
		s += "\n```\n" + strings.Join(j.Log[max(0, len(j.Log)-40):], "\n") + "\n```\n"
	}
	return s
}

func short(rev string) string { return rev[:min(12, len(rev))] }

func (i Input) detail() string {
	switch i.Status {
	case Kept:
		return short(i.Rev)
	case Held:
		return i.Reason
	default:
		return "-"
	}
}

// Table is the terminal report.
func (r Result) Table() string {
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	for _, i := range r.Inputs {
		fmt.Fprintf(w, "   %s\t%s\t%s\n", i.Status, i.Name, i.detail())
	}
	w.Flush()
	return b.String()
}

// Summary is the markdown job summary.
func (r Result) Summary(lockDiff []string) string {
	var b strings.Builder
	b.WriteString("## flake-update\n\n| input | result | detail |\n| --- | --- | --- |\n")
	for _, i := range r.Inputs {
		fmt.Fprintf(&b, "| %s | %s | %s |\n", i.Name, i.Status, strings.ReplaceAll(i.detail(), "|", `\|`))
	}
	if r.CurrentFails != "" {
		b.WriteString("\nThe current lock fails the same check, so these holds may not be the inputs' fault: " + r.CurrentFails + "\n")
	}
	if len(lockDiff) > 0 {
		b.WriteString("\n### lock diff\n```diff\n" + strings.Join(lockDiff, "\n") + "\n```\n")
	}
	return b.String()
}

// CommitMessage names every kept and held input under subject.
func (r Result) CommitMessage(subject string) string {
	lines := []string{subject, ""}
	for _, i := range r.Kept() {
		lines = append(lines, "kept: "+i.Name+" -> "+short(i.Rev))
	}
	for _, i := range r.Held() {
		lines = append(lines, "held: "+i.Name+" ("+i.Reason+")")
	}
	return strings.Join(lines, "\n") + "\n"
}
