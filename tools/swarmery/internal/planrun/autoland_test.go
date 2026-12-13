package planrun

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ── the plan-level auto-[LAND] pass (SC-2) ──
//
// phaserun's pass (internal/phaserun/autoland.go, decision D-4) applied to every
// phase doc of a plan: an open criterion worded as a landing step and written
// without the marker can never be ticked by a run that may not push, so the
// daemon marks it [LAND] with an `(auto: land)` D-n — but only when every open
// unmarked criterion of the doc is landing-worded.

func readDoc(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// SC-2: "PR merged into main" left unmarked is marked [LAND] with its decision
// line, and the run settles done.
func TestPlanAutoLand_MarksUnmarkedLandingCriterion(t *testing.T) {
	db, taskID, planDir := fixture(t)
	doc1 := filepath.Join(planDir, "phase-1-schema.md")
	r := &stubRunner{}
	r.runFn = func(spec RunSpec) (*Run, error) {
		mustWrite(t, doc1, "# Phase 1 — Schema\n\n- [x] a\n- [x] b\n- [ ] PR merged into main\n")
		mustWrite(t, filepath.Join(planDir, "phase-2-ui.md"), "# Phase 2 — UI\n\n- [x] c\n")
		seedTranscript(t, db, spec.SessionUUID, "PLAN BLOCKED at phase 1: the PR must be merged by a human")
		return &Run{SessionUUID: spec.SessionUUID, ExitCode: 0}, nil
	}
	s := newTestService(db, r, &stubWt{})
	if _, err := s.Start(taskID, "", ""); err != nil {
		t.Fatalf("Start: %v", err)
	}

	got := readDoc(t, doc1)
	if !strings.Contains(got, "- [ ] [LAND] PR merged into main") {
		t.Errorf("criterion not marked [LAND]:\n%s", got)
	}
	if !strings.Contains(got, "- **D-1** (auto: land) — PR merged into main → marked [LAND]") {
		t.Errorf("no (auto: land) decision line:\n%s", got)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM phase_decisions WHERE workspace_task_id=?`, taskID).Scan(&n); err != nil {
		t.Fatalf("count decisions: %v", err)
	}
	if n != 1 {
		t.Errorf("phase_decisions rows = %d, want 1", n)
	}
	if state, runErr := planRunState(t, db, taskID); state != "done" {
		t.Errorf("run_state = %q (run_error %q), want done", state, runErr.String)
	}
	if detail, ok := runEventDetail(db, taskID, "awaiting-operator"); !ok || detail != "1 [LAND], 0 [MANUAL] open" {
		t.Errorf("awaiting-operator = %q (recorded %v), want %q", detail, ok, "1 [LAND], 0 [MANUAL] open")
	}
}

// SC-2: one ordinary open criterion means the doc still holds real work; the
// pass leaves it byte for byte alone and the blocked ending stands.
func TestPlanAutoLand_OrdinaryOpenCriterionLeavesDocUntouched(t *testing.T) {
	db, taskID, planDir := fixture(t)
	doc1 := filepath.Join(planDir, "phase-1-schema.md")
	const body = "# Phase 1 — Schema\n\n- [x] a\n- [ ] b\n- [ ] PR merged into main\n"
	r := &stubRunner{}
	r.runFn = func(spec RunSpec) (*Run, error) {
		mustWrite(t, doc1, body)
		mustWrite(t, filepath.Join(planDir, "phase-2-ui.md"), "# Phase 2 — UI\n\n- [x] c\n")
		seedTranscript(t, db, spec.SessionUUID, "PLAN BLOCKED at phase 1: b needs a schema decision")
		return &Run{SessionUUID: spec.SessionUUID, ExitCode: 0}, nil
	}
	s := newTestService(db, r, &stubWt{})
	if _, err := s.Start(taskID, "", ""); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if got := readDoc(t, doc1); got != body {
		t.Errorf("doc changed:\n%s", got)
	}
	if state, _ := planRunState(t, db, taskID); state != "blocked" {
		t.Errorf("run_state = %q, want blocked", state)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM phase_decisions WHERE workspace_task_id=?`, taskID).Scan(&n); err != nil {
		t.Fatalf("count decisions: %v", err)
	}
	if n != 0 {
		t.Errorf("phase_decisions rows = %d, want 0", n)
	}
}

// SC-2: the pass is plan-level — a doc that qualifies on its own is not marked
// while another phase still has executable work, because the run is not finished
// and the marks would buy it nothing.
func TestPlanAutoLand_OtherPhaseWithOpenWorkLeavesQualifyingDocUntouched(t *testing.T) {
	db, taskID, planDir := fixture(t)
	doc1 := filepath.Join(planDir, "phase-1-schema.md")
	const body = "# Phase 1 — Schema\n\n- [x] a\n- [x] b\n- [ ] PR merged into main\n"
	r := &stubRunner{}
	r.runFn = func(spec RunSpec) (*Run, error) {
		mustWrite(t, doc1, body)
		mustWrite(t, filepath.Join(planDir, "phase-2-ui.md"), "# Phase 2 — UI\n\n- [ ] c\n")
		seedTranscript(t, db, spec.SessionUUID, "PLAN BLOCKED at phase 2: c needs a design decision")
		return &Run{SessionUUID: spec.SessionUUID, ExitCode: 0}, nil
	}
	s := newTestService(db, r, &stubWt{})
	if _, err := s.Start(taskID, "", ""); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if got := readDoc(t, doc1); got != body {
		t.Errorf("doc changed while phase 2 still has work:\n%s", got)
	}
	if state, _ := planRunState(t, db, taskID); state != "blocked" {
		t.Errorf("run_state = %q, want blocked", state)
	}
}

// SC-2: the pass never overrules a kind: stop ending — the question must reach
// the operator, and the doc is left alone.
func TestPlanAutoLand_KindStopEndingLeavesDocUntouched(t *testing.T) {
	db, taskID, planDir := fixture(t)
	doc1 := filepath.Join(planDir, "phase-1-schema.md")
	const body = "# Phase 1 — Schema\n\n- [x] a\n- [x] b\n- [ ] PR merged into main\n"
	r := &stubRunner{}
	r.runFn = func(spec RunSpec) (*Run, error) {
		mustWrite(t, doc1, body)
		mustWrite(t, filepath.Join(planDir, "phase-2-ui.md"), "# Phase 2 — UI\n\n- [x] c\n")
		seedTranscript(t, db, spec.SessionUUID, "```yaml\nkind: stop\ntrigger: protected-path\n"+
			"reason: the merge needs a workflow edit\n```\n\nPLAN BLOCKED at phase 1: protected-path")
		return &Run{SessionUUID: spec.SessionUUID, ExitCode: 0}, nil
	}
	s := newTestService(db, r, &stubWt{})
	if _, err := s.Start(taskID, "", ""); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if got := readDoc(t, doc1); got != body {
		t.Errorf("doc changed under a kind: stop ending:\n%s", got)
	}
	if state, _ := planRunState(t, db, taskID); state != "blocked" {
		t.Errorf("run_state = %q, want blocked", state)
	}
}
