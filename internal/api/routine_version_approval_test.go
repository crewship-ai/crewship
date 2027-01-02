package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/policy"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Declared egress needs an approval; the steps need no container.
const (
	riskyVersion = `{"dsl_version":"1.0","name":"r","egress_targets":["a.example.com"],"steps":[{"id":"t","type":"transform","transform":{"input":"\"risky ran\"","expression":"."}}]}`
	safeVersion  = `{"dsl_version":"1.0","name":"r","steps":[{"id":"t","type":"transform","transform":{"input":"\"safe ran\"","expression":"."}}]}`
)

type versionRig struct {
	h                    *PipelineHandler
	owner, ws, crew, rID string
}

// newVersionRig has a live routine r at the safe version 2. An agent proposed
// its risky version 1 and nobody approved it.
func newVersionRig(t *testing.T) *versionRig {
	t.Helper()
	h, owner, ws := newPipelineHandlerForCRUDTest(t)
	h.SetScheduleStore(pipeline.NewScheduleStore(h.db))
	h.SetWebhookStore(pipeline.NewWebhookStore(h.db))
	h.SetRunStore(pipeline.NewRunStore(h.db))
	h.SetRunner(&stubRunner{output: "ok"})
	crew := seedCrewRow(t, h.db, "crew_ver", ws, "Eng", "eng")
	mustExec(t, h.db, `UPDATE crews SET autonomy_level='guided' WHERE id=?`, crew)
	mustExec(t, h.db, `INSERT INTO agents(id,crew_id,workspace_id,name,slug) VALUES('ag_ver',?,?,'A','a')`, crew, ws)
	r := &versionRig{h: h, owner: owner, ws: ws, crew: crew}
	r.agentSaves(t, riskyVersion, "proposed")
	r.agentSaves(t, safeVersion, "active")
	if err := h.db.QueryRow(`SELECT id FROM pipelines WHERE slug='r'`).Scan(&r.rID); err != nil {
		t.Fatal(err)
	}
	return r
}

// approveStoredRoutines approves every version there is, for a test about
// something else.
func approveStoredRoutines(t *testing.T, db *sql.DB) {
	t.Helper()
	mustExec(t, db, `INSERT OR REPLACE INTO routine_version_approvals
		SELECT p.id, p.workspace_id, s.version, s.hash, COALESCE(p.author_crew_id,''), 'approved', 'test-user', '2026-12-25T00:00:00Z'
		FROM pipelines p JOIN (SELECT pipeline_id, version, definition_hash AS hash FROM pipeline_versions
			UNION SELECT id, head_version, definition_hash FROM pipelines) s ON s.pipeline_id = p.id`)
}

func (r *versionRig) agentSaves(t *testing.T, definition, want string) {
	t.Helper()
	if rr := doInternalSave(t, r.h, internalSaveBody(t, r.ws, "r", r.crew, definition)); rr.Code != http.StatusCreated {
		t.Fatalf("save: %d %s", rr.Code, rr.Body)
	}
	if got := routineStatus(t, r.h, r.ws, "r"); got != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
}

// personSaves publishes the safe version over whatever is live.
func (r *versionRig) personSaves(t *testing.T) {
	t.Helper()
	now := time.Now()
	if _, err := r.h.store.Save(t.Context(), pipeline.SaveInput{WorkspaceID: r.ws, Slug: "r", Name: "r", DefinitionJSON: safeVersion,
		LastTestRunAt: &now, LastTestRunPassed: true, Author: pipeline.AuthorMeta{CrewID: r.crew, UserID: r.owner, Via: pipeline.AuthoredViaUser}}); err != nil {
		t.Fatal(err)
	}
}

func (r *versionRig) call(t *testing.T, handler http.HandlerFunc, role, body string, path ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(body)), r.owner, r.ws, role)
	req.SetPathValue("slug", "r")
	for i := 0; i+1 < len(path); i += 2 {
		req.SetPathValue(path[i], path[i+1])
	}
	rr := httptest.NewRecorder()
	handler(rr, req)
	return rr
}

func (r *versionRig) approveV1(t *testing.T, role string) *httptest.ResponseRecorder {
	t.Helper()
	return r.call(t, r.h.Approve, role, `{"version":1,"expected_definition_hash":"`+pipeline.DefinitionHash([]byte(riskyVersion))+`"}`)
}

// approvedBy is who approved the risky version and how, "" for nobody.
func (r *versionRig) approvedBy(t *testing.T) string {
	t.Helper()
	var by string
	err := r.h.db.QueryRow(`SELECT approved_by||' '||decision FROM routine_version_approvals
		WHERE pipeline_id=? AND workspace_id=? AND definition_hash=?`,
		r.rID, r.ws, pipeline.DefinitionHash([]byte(riskyVersion))).Scan(&by)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return by
}

func (r *versionRig) approvals(t *testing.T) (n int) {
	t.Helper()
	if err := r.h.db.QueryRow(`SELECT COUNT(*) FROM routine_version_approvals WHERE pipeline_id=?`, r.rID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// riskyRuns is how often the risky version ran to its end.
func (r *versionRig) riskyRuns(t *testing.T) (n int) {
	t.Helper()
	if err := r.h.db.QueryRow(`SELECT COUNT(*) FROM pipeline_runs WHERE pipeline_id=? AND status='completed' AND output LIKE '%risky ran%'`, r.rID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

// Every way to start a chosen version refuses one nobody approved, and runs it
// after a person approved exactly that version. start returns what it refused.
func TestEverySourceOfARunAsksForTheApprovedVersion(t *testing.T) {
	ctx := context.Background()
	pin := 1
	run := func(r *versionRig, in pipeline.RunInput) string {
		in.PipelineID, in.WorkspaceID, in.Mode, in.PinnedVersion = r.rID, r.ws, pipeline.ModeRun, &pin
		if _, err := r.h.newExecutor().Run(ctx, in); err != nil {
			return err.Error()
		}
		return ""
	}
	sources := map[string]func(t *testing.T, r *versionRig) string{
		"run with a version": func(t *testing.T, r *versionRig) string {
			rr := r.call(t, r.h.Run, "OWNER", `{"pinned_version":1}`)
			if rr.Code == http.StatusOK {
				return ""
			}
			if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "version_not_approved") {
				t.Errorf("run: %d %s", rr.Code, rr.Body)
			}
			return rr.Body.String()
		},
		"executor": func(_ *testing.T, r *versionRig) string { return run(r, pipeline.RunInput{}) },
		"replay": func(t *testing.T, r *versionRig) string {
			mustExec(t, r.h.db, `INSERT OR IGNORE INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at,invoking_user_id) VALUES('run_old',?,?,'r','completed','run','2026-01-01T00:00:00Z',?)`, r.ws, r.rID, r.owner)
			rr := r.call(t, r.h.ReplayRun, "OWNER", `{"pinned_version":1}`, "runId", "run_old")
			if rr.Code == http.StatusOK {
				return ""
			}
			if rr.Code != http.StatusConflict {
				t.Errorf("replay: %d %s", rr.Code, rr.Body)
			}
			return rr.Body.String()
		},
		"schedule that is due": func(t *testing.T, r *versionRig) string {
			mustExec(t, r.h.db, `DELETE FROM pipeline_schedules`)
			mustExec(t, r.h.db, `INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,target_pipeline_version,cron_expr,timezone,enabled,next_run_at) VALUES('sch_old',?,'Old',?,1,'0 8 * * *','UTC',1,?)`,
				r.ws, r.rID, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339))
			s := pipeline.NewPipelineScheduler(pipeline.NewScheduleStore(r.h.db), r.h.store, r.h.newExecutor(), testLogger())
			s.Start(ctx)
			defer s.Stop()
			var status string
			waitFor(t, "schedule", func() bool {
				_ = r.h.db.QueryRow(`SELECT COALESCE(last_status,'') FROM pipeline_schedules WHERE id='sch_old'`).Scan(&status)
				return status != "" && status != "RUNNING"
			})
			if status == "COMPLETED" {
				return ""
			}
			var card string
			waitFor(t, "inbox card", func() bool {
				return r.h.db.QueryRow(`SELECT body_md FROM inbox_items WHERE source_id='routine_approval:schedule:sch_old'`).Scan(&card) == nil
			})
			return card
		},
		"webhook delivery": func(t *testing.T, r *versionRig) string {
			// Made before versions had approvals, so it names the version already.
			hook := seedWebhookRow(t, r.h.db, r.ws, r.rID, "real-secret", true)
			mustExec(t, r.h.db, `UPDATE pipeline_webhooks SET target_pipeline_version=1 WHERE id=?`, hook.ID)
			d := pipeline.NewPendingRunDispatcher(pipeline.NewPendingRunStore(r.h.db), webhookQueuedTestExecutor{r.h}, testLogger())
			d.Start(ctx)
			defer d.Stop()
			rr := httptest.NewRecorder()
			r.h.FireWebhook(rr, goldenSignedRequest(t, hook.Token, "real-secret", fmt.Sprintf(`{"n":%d}`, time.Now().UnixNano()), nil))
			if rr.Code != http.StatusAccepted {
				return rr.Body.String()
			}
			waitPendingWebhookDispatches(t, r.h)
			var reason string
			if err := r.h.db.QueryRow(`SELECT last_error FROM pending_runs WHERE triggered_by_id=?`, hook.ID).Scan(&reason); err != nil {
				t.Fatal(err)
			}
			return reason
		},
		"start that waited": func(t *testing.T, r *versionRig) string {
			id := fmt.Sprintf("pend_%d", time.Now().UnixNano())
			past := tsformat.Format(time.Now().Add(-time.Minute))
			mustExec(t, r.h.db, `INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,pinned_version,fire_at,triggered_via,created_at,updated_at) VALUES(?,?,?,'r',1,?,'schedule',?,?)`,
				id, r.ws, r.rID, past, past, past)
			d := pipeline.NewPendingRunDispatcher(pipeline.NewPendingRunStore(r.h.db), webhookQueuedTestExecutor{r.h}, testLogger())
			before := r.riskyRuns(t) // the dispatcher may start it at once
			d.Start(ctx)
			defer d.Stop()
			var status, reason sql.NullString
			waitFor(t, "pending run", func() bool {
				if err := r.h.db.QueryRow(`SELECT status, last_error FROM pending_runs WHERE id=?`, id).Scan(&status, &reason); err != nil {
					t.Fatal(err)
				}
				return r.riskyRuns(t) > before || (status.String != "pending" && status.String != "fired")
			})
			return reason.String
		},
	}
	for name, start := range sources {
		t.Run(name, func(t *testing.T) {
			r := newVersionRig(t)
			if said := start(t, r); !strings.Contains(said, "needs approval") {
				t.Errorf("refusal says %q", said)
			}
			if n := r.riskyRuns(t); n != 0 {
				t.Fatalf("the version nobody approved ran %d times", n)
			}
			if rr := r.approveV1(t, "OWNER"); rr.Code != http.StatusOK {
				t.Fatalf("approve version: %d %s", rr.Code, rr.Body)
			}
			if said := start(t, r); said != "" {
				t.Errorf("refused after the approval: %s", said)
			}
			if n := r.riskyRuns(t); n != 1 {
				t.Errorf("the approved version ran %d times, want 1", n)
			}
			if got := routineStatus(t, r.h, r.ws, "r"); got != "active" {
				t.Errorf("status = %q", got)
			}
		})
	}
}

// A guided crew's agent may switch its own schedule on, but not pin it to a
// version nobody approved.
func TestAPinToAVersionNobodyApprovedIsRefusedAtOnce(t *testing.T) {
	r := newVersionRig(t)
	agent := func() *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		adapter := NewRoutineInternalAdapter(r.h)
		adapter.SetAutonomyGate(policy.NewResolver(r.h.db), nil)
		adapter.CreateSchedule(rr, boundInternalReq(http.MethodPost, "/?workspace_id="+r.ws,
			`{"cron_expr":"0 * * * *","target_pipeline_slug":"r","target_pipeline_version":1}`, r.ws, r.crew))
		return rr
	}
	webhook := func() *httptest.ResponseRecorder {
		return r.call(t, r.h.CreateWebhook, "OWNER", `{"name":"w","target_pipeline_slug":"r","target_pipeline_version":1}`)
	}
	for name, create := range map[string]func() *httptest.ResponseRecorder{"schedule": agent, "webhook": webhook} {
		if rr := create(); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "version_not_approved") {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body)
		}
	}
	// One that names a refused or a missing version can still be switched off.
	hook := seedWebhookRow(t, r.h.db, r.ws, r.rID, "real-secret", true)
	patch := func(body string) *httptest.ResponseRecorder {
		return r.call(t, r.h.UpdateWebhook, "OWNER", body, "webhookId", hook.ID)
	}
	if rr := patch(`{"target_pipeline_version":99}`); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "version_missing") {
		t.Errorf("a missing version: %d %s", rr.Code, rr.Body)
	}
	for _, version := range []int{1, 99} {
		mustExec(t, r.h.db, `UPDATE pipeline_webhooks SET enabled=1, target_pipeline_version=? WHERE id=?`, version, hook.ID)
		if rr := patch(`{"enabled":false}`); rr.Code != http.StatusOK {
			t.Errorf("switching off version %d: %d %s", version, rr.Code, rr.Body)
		}
		if rr := patch(`{"enabled":true}`); rr.Code != http.StatusConflict {
			t.Errorf("switching on version %d: %d %s", version, rr.Code, rr.Body)
		}
	}
	mustExec(t, r.h.db, `DELETE FROM pipeline_webhooks WHERE id=?`, hook.ID)
	if rr := r.approveV1(t, "OWNER"); rr.Code != http.StatusOK {
		t.Fatalf("approve version: %d %s", rr.Code, rr.Body)
	}
	if rr := agent(); rr.Code/100 != 2 {
		t.Errorf("schedule after the approval: %d %s", rr.Code, rr.Body)
	}
	var enabled bool
	if err := r.h.db.QueryRow(`SELECT enabled FROM pipeline_schedules WHERE target_pipeline_version=1`).Scan(&enabled); err != nil || !enabled {
		t.Errorf("a guided crew's schedule: enabled %v, %v", enabled, err)
	}
	if rr := webhook(); rr.Code/100 != 2 {
		t.Errorf("webhook after the approval: %d %s", rr.Code, rr.Body)
	}
}

// Who may approve a version, and that only the approval counts.
func TestApprovalOfAVersionNeedsAPersonAndItsContent(t *testing.T) {
	r := newVersionRig(t)
	if rr := r.approveV1(t, "MEMBER"); rr.Code != http.StatusForbidden {
		t.Errorf("MEMBER approves: %d", rr.Code)
	}
	if rr := r.call(t, r.h.Approve, "OWNER", `{"version":1}`); rr.Code != http.StatusBadRequest {
		t.Errorf("without the reviewed content: %d %s", rr.Code, rr.Body)
	}
	if rr := r.call(t, r.h.Approve, "OWNER", `{"version":1,"expected_definition_hash":"`+strings.Repeat("0", 64)+`"}`); rr.Code != http.StatusConflict {
		t.Errorf("another content: %d %s", rr.Code, rr.Body)
	}
	if rr := r.call(t, r.h.Rollback, "MANAGER", `{"version":1}`); rr.Code != http.StatusForbidden {
		t.Errorf("MANAGER rolls back: %d", rr.Code)
	}
	hash := pipeline.DefinitionHash([]byte(riskyVersion))
	WriteAuditLog(context.Background(), r.h.db, nil, "routine.version_approved", "PIPELINE", r.rID, r.owner, r.ws, map[string]any{"version": 1, "definition_hash": hash})
	if err := r.h.store.CheckVersionApproved(t.Context(), r.ws, r.rID, 1); !errors.Is(err, pipeline.ErrVersionNotApproved) || r.approvals(t) != 0 {
		t.Errorf("an audit entry approved it: %v, %d rows", err, r.approvals(t))
	}

	// Leaving with the routine: one created again under the same slug starts over.
	if rr := r.approveV1(t, "OWNER"); rr.Code != http.StatusOK || r.approvals(t) != 1 {
		t.Fatalf("approve: %d %s, %d rows", rr.Code, rr.Body, r.approvals(t))
	}
	if err := r.h.store.CheckVersionApproved(t.Context(), r.ws, r.rID, 1); err != nil {
		t.Fatal(err)
	}
	if err := r.h.store.SoftDelete(t.Context(), r.rID); err != nil {
		t.Fatal(err)
	}
	r.agentSaves(t, safeVersion, "active")
	if err := r.h.store.CheckVersionApproved(t.Context(), r.ws, r.rID, 1); err == nil || r.approvals(t) != 0 {
		t.Errorf("the approval survived the deletion: %d rows", r.approvals(t))
	}
}

// Rolling back is OWNER and ADMIN; it makes the version live, and the version
// it leaves stays approved.
func TestRollbackByAnAdministratorApprovesTheVersion(t *testing.T) {
	r := newVersionRig(t)
	if rr := r.call(t, r.h.Rollback, "ADMIN", `{"version":1}`); rr.Code != http.StatusOK {
		t.Fatalf("rollback: %d %s", rr.Code, rr.Body)
	}
	if got := r.approvedBy(t); got != r.owner+" rollback" {
		t.Errorf("approved by %q", got)
	}
	r.personSaves(t)
	if err := r.h.store.CheckVersionApproved(t.Context(), r.ws, r.rID, 1); err != nil {
		t.Errorf("a version an administrator made live: %v", err)
	}
}

// Approving a proposal approves its version for the time after the next save.
func TestApprovedProposalStaysApprovedAfterTheNextSave(t *testing.T) {
	r := newVersionRig(t)
	// An agent cannot propose over a live routine, so it starts a new one.
	if err := r.h.store.SoftDelete(t.Context(), r.rID); err != nil {
		t.Fatal(err)
	}
	r.agentSaves(t, riskyVersion, "proposed")
	if rr := r.call(t, r.h.Approve, "OWNER", `{}`); rr.Code != http.StatusOK || r.approvals(t) != 1 {
		t.Fatalf("approve: %d %s, %d rows", rr.Code, rr.Body, r.approvals(t))
	}
	r.personSaves(t)
	if err := r.h.store.CheckVersionApproved(t.Context(), r.ws, r.rID, 1); err != nil {
		t.Error(err)
	}
}

// The audit log is history: cutting it changes nothing. An administrator can
// list the triggers that will be refused.
func TestApprovalOutlivesTheAuditLogAndGapsAreListed(t *testing.T) {
	r := newVersionRig(t)
	if rr := r.approveV1(t, "OWNER"); rr.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body)
	}
	if rr := r.call(t, r.h.CreateWebhook, "OWNER", `{"name":"Old hook","target_pipeline_slug":"r","target_pipeline_version":1}`); rr.Code/100 != 2 {
		t.Fatalf("webhook: %d %s", rr.Code, rr.Body)
	}
	var history int
	if err := r.h.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='routine.version_approved' AND entity_id=? AND user_id=?`, r.rID, r.owner).Scan(&history); err != nil || history != 1 {
		t.Errorf("history: %d %v", history, err)
	}
	mustExec(t, r.h.db, `UPDATE workspaces SET audit_log_retention_days=30 WHERE id=?`, r.ws)
	mustExec(t, r.h.db, `UPDATE audit_logs SET created_at='2026-01-01T00:00:00.000Z' WHERE entity_id=?`, r.rID)
	if err := SweepAllWorkspacesAuditRetention(t.Context(), r.h.db, testLogger()); err != nil {
		t.Fatal(err)
	}
	if rr := r.call(t, r.h.Run, "OWNER", `{"pinned_version":1}`); rr.Code != http.StatusOK || r.riskyRuns(t) != 1 {
		t.Errorf("after pruning: %d %s", rr.Code, rr.Body)
	}
	if pins, err := pipeline.ApprovalGaps(t.Context(), r.h.db); err != nil || len(pins) != 0 {
		t.Errorf("approved: %+v, %v", pins, err)
	}

	mustExec(t, r.h.db, `DELETE FROM routine_version_approvals`)
	rr := r.call(t, r.h.Run, "OWNER", `{"pinned_version":1}`)
	var said struct{ Error string }
	_ = json.Unmarshal(rr.Body.Bytes(), &said)
	if rr.Code != http.StatusConflict || !strings.Contains(said.Error, "MANAGER") || r.riskyRuns(t) != 1 {
		t.Errorf("without an approval: %d %s", rr.Code, rr.Body)
	}
	if rr := r.call(t, r.h.Run, "OWNER", `{}`); rr.Code != http.StatusOK {
		t.Errorf("the live version: %d %s", rr.Code, rr.Body)
	}
	pins, err := pipeline.ApprovalGaps(t.Context(), r.h.db)
	if err != nil || len(pins) != 1 || pins[0].Kind != "webhook" || pins[0].Routine != "r" || pins[0].Version != 1 || pins[0].Reason != "needs approval" {
		t.Errorf("listed: %+v, %v", pins, err)
	}
}

// An upgrade of a database with data in it: what was live goes on, a pin to an
// older version nobody approved stops, and both are listed for the
// administrator until a person decides.
func TestUpgradeKeepsTheLiveVersionAndListsWhatNobodyApproved(t *testing.T) {
	r := newVersionRig(t)
	// Live the way the old rules allowed it: version 1 was never approved.
	mustExec(t, r.h.db, `UPDATE pipelines SET head_version=1, definition_json=?, definition_hash=? WHERE id=?`, riskyVersion, pipeline.DefinitionHash([]byte(riskyVersion)), r.rID)
	other := strings.Replace(riskyVersion, "risky ran", "older ran", 1)
	mustExec(t, r.h.db, `INSERT INTO pipeline_versions(id,pipeline_id,version,definition_json,definition_hash,author_type,author_id) VALUES('v_old',?,3,?,?,'agent','ag_ver')`, r.rID, other, pipeline.DefinitionHash([]byte(other)))
	hook := seedWebhookRow(t, r.h.db, r.ws, r.rID, "real-secret", true)
	mustExec(t, r.h.db, `UPDATE pipeline_webhooks SET target_pipeline_version=3 WHERE id=?`, hook.ID)
	mustExec(t, r.h.db, `DROP TABLE routine_version_approvals`)
	mustExec(t, r.h.db, `DELETE FROM _migrations WHERE version=(SELECT version FROM _migrations WHERE name LIKE '%routine_version_approvals%')`)
	if err := database.Migrate(t.Context(), r.h.db, testLogger()); err != nil {
		t.Fatal(err)
	}

	if rr := r.call(t, r.h.Run, "OWNER", `{}`); rr.Code != http.StatusOK || r.riskyRuns(t) != 1 {
		t.Errorf("the live version: %d %s", rr.Code, rr.Body)
	}
	if rr := r.call(t, r.h.Run, "OWNER", `{"pinned_version":3}`); rr.Code != http.StatusConflict {
		t.Errorf("an older version: %d %s", rr.Code, rr.Body)
	}
	listed := func() string {
		gaps, err := pipeline.ApprovalGaps(t.Context(), r.h.db)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, g := range gaps {
			out = append(out, fmt.Sprintf("%s %s %d", g.Kind, g.Routine, g.Version))
		}
		return strings.Join(out, ", ")
	}
	if got := listed(); got != "live r 1, webhook r 3" {
		t.Errorf("listed %q", got)
	}
	if rr := r.approveV1(t, "OWNER"); rr.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body)
	}
	if got := listed(); got != "webhook r 3" {
		t.Errorf("after the approval listed %q", got)
	}
}

// An integration the crew loses is a reason for a review, as it is at a save.
func TestAPinnedVersionWhoseIntegrationIsGoneNeedsAnApproval(t *testing.T) {
	r := newVersionRig(t)
	mustExec(t, r.h.db, `INSERT INTO composio_settings(workspace_id,encrypted_api_key,label,default_user_id,default_mcp_server_id) VALUES(?,'k','','u','s')`, r.ws)
	needs := strings.Replace(safeVersion, `"steps"`, `"integrations_required":["github"],"steps"`, 1)
	r.agentSaves(t, needs, "active")
	r.agentSaves(t, safeVersion, "active")
	if err := r.h.store.CheckVersionApproved(t.Context(), r.ws, r.rID, 3); err != nil {
		t.Errorf("with the integration: %v", err)
	}
	mustExec(t, r.h.db, `DELETE FROM composio_settings`)
	if err := r.h.store.CheckVersionApproved(t.Context(), r.ws, r.rID, 3); !errors.Is(err, pipeline.ErrVersionNotApproved) {
		t.Errorf("without it: %v", err)
	}
}

// Publishing a draft and importing a routine make a version live; both name
// the person who did it as the one who approved it.
func TestPublishingAndImportingApproveTheVersion(t *testing.T) {
	r := newVersionRig(t)
	d, err := r.h.store.GetDraft(t.Context(), r.ws, "r")
	if err != nil {
		t.Fatal(err)
	}
	d.Document, _ = json.Marshal(map[string]any{"slug": "r", "name": "r", "author_crew_id": r.crew, "definition": json.RawMessage(riskyVersion)})
	d.UpdatedBy = r.owner
	if d, err = r.h.store.SaveDraft(t.Context(), *d); err != nil {
		t.Fatal(err)
	}
	publish := func(approve bool) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"id": d.ID, "revision": d.Revision, "approve_risk": approve,
			"save_token": signSaveToken([]byte(testSaveTokenSecret1371), r.ws, definitionHashHex([]byte(riskyVersion)), r.owner, time.Now())})
		return r.call(t, r.h.PublishDraft, "OWNER", string(body))
	}
	if rr := publish(false); rr.Code != http.StatusConflict || r.approvedBy(t) != "" {
		t.Errorf("without a decision: %d %s, approved by %q", rr.Code, rr.Body, r.approvedBy(t))
	}
	if rr := publish(true); rr.Code/100 != 2 || r.approvedBy(t) != r.owner+" published" {
		t.Errorf("publish: %d %s, approved by %q", rr.Code, rr.Body, r.approvedBy(t))
	}

	r = newVersionRig(t)
	bundle := `{"format":"crewship-pipeline-bundle/v1","author_crew_id":"` + r.crew + `","pipeline":{"name":"r","slug":"r","definition":` + riskyVersion + `}}`
	if rr := r.call(t, r.h.ImportPipeline, "MEMBER", bundle); rr.Code != http.StatusForbidden || r.approvedBy(t) != "" {
		t.Errorf("MEMBER imports: %d, approved by %q", rr.Code, r.approvedBy(t))
	}
	if rr := r.call(t, r.h.ImportPipeline, "OWNER", bundle); rr.Code != http.StatusCreated || r.approvedBy(t) != r.owner+" published" {
		t.Errorf("import: %d %s, approved by %q", rr.Code, rr.Body, r.approvedBy(t))
	}
}

// movingContext moves the routine when the request looks up its user for the
// nth time.
type movingContext struct {
	context.Context
	left *int
	move func()
}

func (c movingContext) Value(key any) any {
	if key == ctxUser {
		if *c.left--; *c.left == 0 {
			c.move()
		}
	}
	return c.Context.Value(key)
}

// The routine moves to another crew at every point of the approval where the
// request names its user. Either it was approved in the crew the person saw, or
// not at all.
func TestApprovingAVersionWhileTheRoutineMoves(t *testing.T) {
	refused := false
	for n := 1; ; n++ {
		r := newVersionRig(t)
		other := seedCrewRow(t, r.h.db, "crew_moved", r.ws, "Moved", "moved")
		v, err := r.h.store.GetVersion(t.Context(), r.rID, 1)
		if err != nil {
			t.Fatal(err)
		}
		left := n
		req := withWorkspaceUser(httptest.NewRequest("POST", "/x", strings.NewReader(`{"version":1,"expected_definition_hash":"`+v.DefinitionHash+`"}`)), r.owner, r.ws, "OWNER")
		req = req.WithContext(movingContext{req.Context(), &left, func() { mustExec(t, r.h.db, `UPDATE pipelines SET author_crew_id=? WHERE id=?`, other, r.rID) }})
		req.SetPathValue("slug", "r")
		rr := httptest.NewRecorder()
		r.h.Approve(rr, req)
		var inOther, rows int
		if err := r.h.db.QueryRow(`SELECT COALESCE(SUM(author_crew_id=?),0), COUNT(*) FROM routine_version_approvals WHERE version=1`, other).Scan(&inOther, &rows); err != nil {
			t.Fatal(err)
		}
		if inOther != 0 || (rr.Code == http.StatusOK) != (rows == 1) {
			t.Errorf("move at %d: %d %s, %d approvals, %d in the other crew", n, rr.Code, rr.Body, rows, inOther)
		}
		refused = refused || rr.Code == http.StatusConflict && strings.Contains(rr.Body.String(), "routine_changed")
		if left > 0 { // The request ended before the move.
			break
		}
	}
	if !refused {
		t.Error("no move fell between the review and the approval")
	}
}

// An approval that meets another change at the same moment belongs to the
// content the person saw, or it fails.
func TestApprovalBelongsToWhatThePersonSaw(t *testing.T) {
	other := strings.Replace(riskyVersion, "risky ran", "other ran", 1)
	for i := range 15 {
		r := newVersionRig(t)
		if err := r.h.store.SoftDelete(t.Context(), r.rID); err != nil {
			t.Fatal(err)
		}
		r.agentSaves(t, riskyVersion, "proposed")
		seen, err := r.h.store.GetBySlug(t.Context(), r.ws, "r")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		var approveErr error
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				approveErr = r.h.store.ActivateReviewed(context.Background(), seen, r.owner)
				return
			}
			approveErr = r.h.store.ApproveVersion(context.Background(), r.ws, r.rID, 1, seen.DefinitionHash, r.crew, r.owner)
		}()
		var saveCode int
		go func() {
			defer wg.Done()
			saveCode = doInternalSave(t, r.h, internalSaveBody(t, r.ws, "r", r.crew, other)).Code
		}()
		wg.Wait()
		if err := r.h.store.CheckVersionApproved(t.Context(), r.ws, r.rID, 3); err == nil {
			t.Fatalf("content nobody saw: %v (approve %v, save %d)", err, approveErr, saveCode)
		}
		if err := r.h.store.CheckVersionApproved(t.Context(), r.ws, r.rID, 1); (err == nil) != (approveErr == nil) {
			t.Fatalf("content the person saw: %v (approve %v, save %d)", err, approveErr, saveCode)
		}
	}
	r := newVersionRig(t)
	if err := r.h.store.ApproveVersion(t.Context(), r.ws, r.rID, 1, pipeline.DefinitionHash([]byte(other)), r.crew, r.owner); !errors.Is(err, pipeline.ErrRoutineChanged) || r.approvals(t) != 0 {
		t.Errorf("another content under the number: %v, %d rows", err, r.approvals(t))
	}
}
