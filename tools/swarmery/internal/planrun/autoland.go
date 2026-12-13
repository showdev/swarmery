package planrun

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/atretyak1985/swarmery/tools/swarmery/internal/mdfence"
	"github.com/atretyak1985/swarmery/tools/swarmery/internal/runcore"
	"github.com/atretyak1985/swarmery/tools/swarmery/internal/store"
	"github.com/atretyak1985/swarmery/tools/swarmery/internal/wsingest"
)

// The plan-level auto-[LAND] pass: phaserun's pass (internal/phaserun/autoland.go,
// decision D-4) over every phase doc of a plan. A plan run may not push, open a
// PR or merge, so a criterion like "PR merged into main" written WITHOUT the
// `[LAND]` marker can never be ticked by it, and the run ends blocked over work
// that is in fact finished. When every open unmarked criterion of a doc is worded
// as a landing step (wsingest.AutoLandable), the daemon marks those criteria
// `[LAND]` and records an `(auto: land)` D-n under that phase's `## Decisions`,
// in the same line format phaserun writes. The operator reverts a mark from the
// Criteria tab, as for a phase run.
//
// Two "every" bounds keep it from closing real work:
//   - per doc, as in phaserun: one ordinary open criterion leaves the doc alone;
//   - per plan: no doc is touched unless the pass would leave every executable
//     criterion of the plan ticked. A plan with work left elsewhere is not
//     finished, and marks made then would only write D-n rows a later operator
//     edit may contradict.

// autoLandAnswer / autoLandSource: the decision's answer and the doc line's
// source tuple — the same strings phaserun records, so both engines' auto marks
// read alike in a doc.
const (
	autoLandAnswer = "marked [LAND]"
	autoLandSource = "auto: land"
)

// autoLandCandidates returns the open, unmarked criteria of doc when each of
// them is AutoLandable; ok=false when at least one is not (the doc holds real
// work). The wording is judged on the FULL line, not on ListCriteria's capped
// label, so a veto word past the cap still vetoes. Pure.
func autoLandCandidates(doc string) (cs []wsingest.Criterion, ok bool) {
	lines := strings.Split(doc, "\n")
	for _, c := range wsingest.ListCriteria(doc) {
		if c.Done || c.Class != "" {
			continue
		}
		if c.Line >= len(lines) || !wsingest.AutoLandable(lines[c.Line]) {
			return nil, false
		}
		cs = append(cs, c)
	}
	return cs, true
}

// autoLandQuestion is the decision's question: the labels it marked, in doc
// order.
func autoLandQuestion(cs []wsingest.Criterion) string {
	labels := make([]string, len(cs))
	for i, c := range cs {
		labels[i] = c.Text
	}
	return strings.Join(labels, "; ")
}

// autoLandPlan runs the pass over the plan's phase docs and returns how many
// criteria it marked. A doc that cannot be read is skipped, as planCriteria
// skips it. Failures are logged, never returned: a failed auto-mark must never
// turn an honest ending into a worse one.
func (s *Service) autoLandPlan(taskID int64, phases []Phase) int {
	if s.DB == nil {
		return 0
	}
	var qualifying []Phase
	for _, p := range phases {
		body, err := os.ReadFile(p.DocPath)
		if err != nil {
			continue
		}
		cs, ok := autoLandCandidates(string(body))
		if !ok {
			return 0
		}
		if len(cs) > 0 {
			qualifying = append(qualifying, p)
		}
	}
	marked := 0
	for _, p := range qualifying {
		n, err := s.autoLandDoc(taskID, p)
		if err != nil {
			log.Printf("warning: planrun: plan=%d phase %d auto-[LAND] skipped: %v", taskID, p.Seq, err)
			continue
		}
		marked += n
	}
	return marked
}

// autoLandDoc marks one phase doc. The doc is read again and judged again here,
// so an edit landed since autoLandPlan's look is what gets judged. It mints the
// decided D-n row first (the doc line needs its number), then writes the marks
// and the decision line in ONE atomic write, and takes the row back out when the
// write fails, so no D-n exists the doc never names.
//
// There is no per-doc lock here: phaserun's lockDoc is its own, and a plan run's
// docs are written by the controller in place, not copied back.
func (s *Service) autoLandDoc(taskID int64, p Phase) (int, error) {
	body, err := os.ReadFile(p.DocPath)
	if err != nil {
		return 0, fmt.Errorf("read phase doc: %w", err)
	}
	doc := string(body)
	cs, ok := autoLandCandidates(doc)
	if !ok || len(cs) == 0 {
		return 0, nil
	}
	for _, c := range cs {
		// ListCriteria's Line is 0-based; the marker takes a 1-based address.
		out, _, merr := wsingest.MarkCriterionClassText(doc, c.Line+1, wsingest.ClassLand)
		if merr != nil {
			return 0, fmt.Errorf("mark line %d: %w", c.Line+1, merr)
		}
		doc = out
	}
	question := autoLandQuestion(cs)
	d, err := store.InsertAutoDecision(s.DB, taskID, p.ID, question, autoLandAnswer, s.ts())
	if err != nil {
		return 0, fmt.Errorf("record the decision: %w", err)
	}
	doc = wsingest.AppendPhaseDecision(doc, wsingest.FormatPhaseDecisionLine(d.Seq, autoLandSource, question, autoLandAnswer))
	if err := wsingest.WriteDocAtomic(p.DocPath, doc); err != nil {
		if derr := store.DeleteDecision(s.DB, d.ID); derr != nil {
			log.Printf("warning: planrun: plan=%d phase %d auto-[LAND] %s left without its doc line: %v", taskID, p.Seq, d.DecisionID, derr)
		}
		return 0, fmt.Errorf("write phase doc: %w", err)
	}
	log.Printf("planrun: plan=%d phase %d auto-marked %d landing-worded criteria [LAND] as %s: %s",
		taskID, p.Seq, len(cs), d.DecisionID, question)
	return len(cs), nil
}

// endingOwnedByAgent reports whether the run's ending carries something the
// class rule must not overrule — phaserun's rule of the same name:
//
//   - a `kind: stop` block (readable or not): a structured question for the
//     operator; the run stopped for a reason of its own, not for the PR it may
//     not open;
//   - a safeguard refusal (stop_reason=refusal), which ClassifyRunEnd ranks above
//     any tick count.
//
// A plain `PLAN BLOCKED at phase <n>: …` line is NOT owned: "I may not push" is
// exactly the ending the class rule answers.
func endingOwnedByAgent(db *sql.DB, uuid string) (why string, owned bool) {
	if uuid == "" || db == nil {
		return "", false
	}
	st, err := mdfence.ParseStop(runcore.LastAssistantText(db, uuid))
	if err != nil || st != nil {
		return "the run ended with a kind: stop block for the operator", true
	}
	if reason, refused := runcore.RefusalDetail(runcore.LastStopReason(db, uuid), runcore.RefusalCategory(db, uuid)); refused {
		return "the run ended on a " + reason, true
	}
	return "", false
}

// settledOnExecutable is the plan run's class rule, shared by settle and the
// adopt path: when every executable criterion is ticked and the only open ones
// are `[LAND]` / `[MANUAL]` — after the auto-[LAND] pass — the run is done,
// whatever blocked line its transcript ends on (that line is the "I cannot push"
// the rule exists to answer). An ending the agent owns (endingOwnedByAgent) is
// never overruled and the pass does not run for it. Returns the counts the
// decision was taken on (re-read after the pass marked anything).
func (s *Service) settledOnExecutable(taskID int64, uuid string, phases []Phase, c planCounts) (planCounts, bool) {
	if why, owned := endingOwnedByAgent(s.DB, uuid); owned {
		if c.classOpen() > 0 {
			log.Printf("planrun: plan=%d uuid=%s class rule skipped: %s", taskID, uuid, why)
		}
		return c, false
	}
	if s.autoLandPlan(taskID, phases) > 0 {
		if rc, ok := planCriteria(phases); ok {
			c = rc
		}
	}
	if c.classOpen() == 0 {
		return c, false
	}
	if end, _ := runcore.ClassifyEnd("", c.Done, c.Executable()); end != runcore.EndDone {
		return c, false
	}
	return c, true
}

// awaitingOperator records what a `done` run left for the operator. No-op when
// no classed criterion is open.
func (s *Service) awaitingOperator(taskID int64, uuid string, c planCounts) {
	if c.classOpen() == 0 {
		return
	}
	s.event(taskID, uuid, runcore.EventAwaitingOperator, 0,
		fmt.Sprintf("%d [LAND], %d [MANUAL] open", c.LandOpen, c.ManualOpen))
}
