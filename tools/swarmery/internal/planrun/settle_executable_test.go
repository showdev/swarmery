package planrun

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/atretyak1985/swarmery/tools/swarmery/internal/runcore"
)

// ── plan runs settle on executable criteria (SC-2) ──
//
// A `[LAND]` criterion is closed by landing the work and a `[MANUAL]` one only by
// a person; neither is the plan run's to tick. Single-phase runs already measure
// themselves against the executable criteria only (wsingest.CountCriteria); these
// tests hold plan runs — the normal exit path and the adopt path — to the same
// rule.

// run771Ending is run 771's ending as the phase doc quotes it: the controller
// had done all the code work and stopped because the plan's last criteria were
// landing steps it may not take. Reconstructed from the quote — the run's
// snapshot is not lent into the worktree.
const run771Ending = "All code phases are committed on the run branch.\n\n" +
	"PLAN BLOCKED at phase 2: [LAND] needs push, MR and merge into main"

// writeClassOnlyOpen leaves the fixture's docs with every executable criterion
// ticked and one [LAND] (phase 1) and one [MANUAL] (phase 2) still open.
func writeClassOnlyOpen(t *testing.T, planDir string) {
	t.Helper()
	mustWrite(t, filepath.Join(planDir, "phase-1-schema.md"),
		"# Phase 1 — Schema\n\n- [x] a\n- [x] b\n- [ ] [LAND] phase PR merged into main\n")
	mustWrite(t, filepath.Join(planDir, "phase-2-ui.md"),
		"# Phase 2 — UI\n\n- [x] c\n- [ ] [MANUAL] look at the app in production\n")
}

// runEventDetail returns the detail of the first event of kind, and whether
// there was one.
func runEventDetail(db *sql.DB, taskID int64, kind string) (string, bool) {
	for _, e := range runcore.RunEvents(db, Engine, taskID) {
		if e.Kind == kind {
			return e.Detail, true
		}
	}
	return "", false
}

// SC-2: run 771's ending — `PLAN BLOCKED … [LAND] needs push` — over a plan whose
// executable criteria are all ticked is a finished run waiting on the operator,
// not a blocked one.
func TestPlanSettle_OnlyLandAndManualOpenSettlesDoneOverRun771Ending(t *testing.T) {
	db, taskID, planDir := fixture(t)
	r := &stubRunner{}
	r.runFn = func(spec RunSpec) (*Run, error) {
		writeClassOnlyOpen(t, planDir)
		seedTranscript(t, db, spec.SessionUUID, run771Ending)
		return &Run{SessionUUID: spec.SessionUUID, ExitCode: 0}, nil
	}
	s := newTestService(db, r, &stubWt{})
	if _, err := s.Start(taskID, "", ""); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if state, runErr := planRunState(t, db, taskID); state != "done" {
		t.Errorf("run_state = %q (run_error %q), want done", state, runErr.String)
	}
	if n := r.specCount(); n != 1 {
		t.Errorf("spawned %d times, want 1 — nothing executable was left to continue with", n)
	}
	detail, ok := runEventDetail(db, taskID, "awaiting-operator")
	if !ok {
		t.Fatalf("no awaiting-operator run event; events = %v", runEventKinds(t, db, taskID))
	}
	if detail != "1 [LAND], 1 [MANUAL] open" {
		t.Errorf("awaiting-operator detail = %q, want %q", detail, "1 [LAND], 1 [MANUAL] open")
	}
}

// SC-2: a clean `PLAN DONE` ending with classed criteria open is done too, and
// still says what is left for the operator.
func TestPlanSettle_PlanDoneWithClassOpenRecordsAwaitingOperator(t *testing.T) {
	db, taskID, planDir := fixture(t)
	r := &stubRunner{}
	r.runFn = func(spec RunSpec) (*Run, error) {
		writeClassOnlyOpen(t, planDir)
		seedTranscript(t, db, spec.SessionUUID, "Every code phase is done.\n\nPLAN DONE")
		return &Run{SessionUUID: spec.SessionUUID, ExitCode: 0}, nil
	}
	s := newTestService(db, r, &stubWt{})
	if _, err := s.Start(taskID, "", ""); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if state, _ := planRunState(t, db, taskID); state != "done" {
		t.Errorf("run_state = %q, want done", state)
	}
	if n := r.specCount(); n != 1 {
		t.Errorf("spawned %d times, want 1", n)
	}
	if _, ok := runEventDetail(db, taskID, "awaiting-operator"); !ok {
		t.Errorf("no awaiting-operator run event; events = %v", runEventKinds(t, db, taskID))
	}
}

// SC-2: a `kind: stop` block is a structured question for the operator. The run
// stopped for a reason of its own, so the class rule must not settle it away.
func TestPlanSettle_KindStopEndingStillBlocked(t *testing.T) {
	db, taskID, planDir := fixture(t)
	r := &stubRunner{}
	r.runFn = func(spec RunSpec) (*Run, error) {
		writeClassOnlyOpen(t, planDir)
		seedTranscript(t, db, spec.SessionUUID, "Phase 2 needs a call from the operator.\n\n"+
			"```yaml\n"+
			"kind: stop\n"+
			"trigger: criterion-impossible\n"+
			"reason: the design in phase 2 contradicts the schema phase 1 shipped\n"+
			"options:\n"+
			"  - id: keep-schema\n"+
			"    label: keep the shipped schema\n"+
			"    consequence: phase 2 is rewritten against it\n"+
			"  - id: change-schema\n"+
			"    label: change the schema\n"+
			"    consequence: phase 1 is reopened\n"+
			"```\n\n"+
			"PLAN BLOCKED at phase 2: criterion-impossible")
		return &Run{SessionUUID: spec.SessionUUID, ExitCode: 0}, nil
	}
	s := newTestService(db, r, &stubWt{})
	if _, err := s.Start(taskID, "", ""); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if state, _ := planRunState(t, db, taskID); state != "blocked" {
		t.Errorf("run_state = %q, want blocked — a kind: stop ending is the operator's", state)
	}
	if n := r.specCount(); n != 1 {
		t.Errorf("spawned %d times, want 1", n)
	}
	if _, ok := runEventDetail(db, taskID, "awaiting-operator"); ok {
		t.Error("awaiting-operator recorded for a run that stays blocked")
	}
}

// SC-2: a safeguard refusal outranks every tick count, the class rule included.
func TestPlanSettle_RefusalStillBlocked(t *testing.T) {
	db, taskID, planDir := fixture(t)
	r := &stubRunner{}
	r.runFn = func(spec RunSpec) (*Run, error) {
		writeClassOnlyOpen(t, planDir)
		seedTranscript(t, db, spec.SessionUUID, run771Ending)
		if _, err := db.Exec(`UPDATE turns SET stop_reason='refusal'
			WHERE session_id=(SELECT id FROM sessions WHERE session_uuid=?)`, spec.SessionUUID); err != nil {
			t.Fatalf("seed refusal: %v", err)
		}
		return &Run{SessionUUID: spec.SessionUUID, ExitCode: 0}, nil
	}
	s := newTestService(db, r, &stubWt{})
	if _, err := s.Start(taskID, "", ""); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if state, _ := planRunState(t, db, taskID); state != "blocked" {
		t.Errorf("run_state = %q, want blocked — a refused run is blocked whatever the ticks say", state)
	}
}

// SC-2: a continuation names only the criteria the controller can close — one
// built from the full list would send it off to push a branch.
func TestPlanSettle_ContinuationListsOnlyExecutableCriteria(t *testing.T) {
	db, taskID, planDir := fixture(t)
	r := &stubRunner{}
	r.runFn = func(spec RunSpec) (*Run, error) {
		if spec.Resume {
			mustWrite(t, filepath.Join(planDir, "phase-1-schema.md"),
				"# Phase 1 — Schema\n\n- [x] a\n- [x] b\n- [ ] [LAND] push the branch\n")
			seedTranscript(t, db, spec.SessionUUID, "b is done.\n\nPLAN DONE")
			return &Run{SessionUUID: spec.SessionUUID, ExitCode: 0}, nil
		}
		mustWrite(t, filepath.Join(planDir, "phase-1-schema.md"),
			"# Phase 1 — Schema\n\n- [x] a\n- [ ] b\n- [ ] [LAND] push the branch\n")
		mustWrite(t, filepath.Join(planDir, "phase-2-ui.md"),
			"# Phase 2 — UI\n\n- [x] c\n- [ ] [MANUAL] check the console\n")
		seedTranscript(t, db, spec.SessionUUID, "Phase 1 is mostly there. Shall I go on?")
		return &Run{SessionUUID: spec.SessionUUID, ExitCode: 0}, nil
	}
	s := newTestService(db, r, &stubWt{})
	if _, err := s.Start(taskID, "", ""); err != nil {
		t.Fatalf("Start: %v", err)
	}

	r.mu.Lock()
	specs := append([]RunSpec(nil), r.specs...)
	r.mu.Unlock()
	if len(specs) != 2 {
		t.Fatalf("spawned %d times, want 2 (the run and one continuation)", len(specs))
	}
	msg := specs[1].Prompt
	for _, banned := range []string{"[LAND]", "[MANUAL]", "push the branch", "check the console"} {
		if strings.Contains(msg, banned) {
			t.Errorf("continuation names %q, which is not the controller's:\n%s", banned, msg)
		}
	}
	if !strings.Contains(msg, "phase 1 — b") {
		t.Errorf("continuation does not name the open executable criterion:\n%s", msg)
	}
	if !strings.Contains(msg, "1 acceptance criteria are still unticked") {
		t.Errorf("continuation counts more than the executable criteria:\n%s", msg)
	}
	if state, _ := planRunState(t, db, taskID); state != "done" {
		t.Errorf("run_state = %q, want done", state)
	}
}

// SC-2: the adopt path decides from the same evidence by the same rule — an
// orphan that outlived the daemon and ended like run 771 is done, not blocked.
func TestPlanSettleAdopted_OnlyLandAndManualOpenSettlesDone(t *testing.T) {
	db, taskID, planDir := fixture(t)
	writeClassOnlyOpen(t, planDir)
	seedTranscript(t, db, "orphan-uuid", run771Ending)
	s := newTestService(db, &stubRunner{}, &stubWt{})

	state, _ := s.settleAdopted(taskID, "orphan-uuid")
	if state != "done" {
		t.Errorf("adopted state = %q, want done", state)
	}
	if _, ok := runEventDetail(db, taskID, "awaiting-operator"); !ok {
		t.Errorf("no awaiting-operator run event; events = %v", runEventKinds(t, db, taskID))
	}
}

// SC-2: the adopt path keeps a kind: stop ending blocked too.
func TestPlanSettleAdopted_KindStopStillBlocked(t *testing.T) {
	db, taskID, planDir := fixture(t)
	writeClassOnlyOpen(t, planDir)
	seedTranscript(t, db, "orphan-uuid", "```yaml\nkind: stop\ntrigger: access-error\n"+
		"reason: the registry login expired\n```\n\nPLAN BLOCKED at phase 2: access-error")
	s := newTestService(db, &stubRunner{}, &stubWt{})

	if state, _ := s.settleAdopted(taskID, "orphan-uuid"); state != "blocked" {
		t.Errorf("adopted state = %q, want blocked", state)
	}
}

// SC-2: both prompts tell the controller that [LAND] / [MANUAL] criteria are
// not its own and never a reason for PLAN BLOCKED.
func TestPlanPrompts_ClassCriteriaAreNotTheControllers(t *testing.T) {
	prompts := map[string]string{
		"worktree":    BuildPrompt("/ws/plan", "# Epic\n", testPhases(), ModeAuto),
		"orchestrate": BuildOrchestratePrompt(7, "/ws/plan", "# Epic\n", testPhases(), "/bin/swarmery", runcore.Budget{}),
	}
	for name, p := range prompts {
		for _, want := range []string{"[LAND]", "[MANUAL]", "not yours"} {
			if !strings.Contains(p, want) {
				t.Errorf("%s prompt missing %q", name, want)
			}
		}
	}
	if !strings.Contains(prompts["worktree"], "Do NOT push") {
		t.Error("worktree prompt lost the no-push rule")
	}
}
