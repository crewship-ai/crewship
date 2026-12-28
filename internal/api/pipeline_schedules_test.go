package api

import (
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// scheduleHandlerRig wires a PipelineHandler against the full-migrated
// test DB (setupTestDB) so the production pipeline_schedules schema
// runs, like the smoke fixtures. Also wires
// SetScheduleStore so endpoints don't bail with 503.
func scheduleHandlerRig(t *testing.T) (*PipelineHandler, *sql.DB, string, string) {
	t.Helper()
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	h := NewPipelineHandler(db, logger, nil, nil)
	h.SetScheduleStore(pipeline.NewScheduleStore(db))
	return h, db, userID, wsID
}

// seedPipelineRow inserts a minimal pipelines row so a schedule can
// bind to it. The schedule API only consults id/slug/workspace_id —
// definition_json can be a stub, definition_hash a placeholder.
func seedPipelineRow(t *testing.T, db *sql.DB, wsID, id, slug string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.Exec(`
		INSERT INTO pipelines (id, workspace_id, slug, name, definition_json, definition_hash, created_at, updated_at, last_test_run_at)
		VALUES (?, ?, ?, ?, '{"name":"x","steps":[]}', 'hash', ?, ?, ?)`,
		id, wsID, slug, slug, now, now, now); err != nil {
		t.Fatalf("seed pipeline: %v", err)
	}
}

// ── CreateSchedule ──────────────────────────────────────────────────────

func TestPipelineSchedules_Create_NoBackend_Returns503(t *testing.T) {
	// Construct a handler without wiring SetScheduleStore — the endpoint
	// must announce its dependency-missing state via 503 instead of
	// nil-deref'ing.
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	h := NewPipelineHandler(db, logger, nil, nil) // no SetScheduleStore

	req := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules",
		strings.NewReader(`{"cron_expr":"*/5 * * * *","target_pipeline_slug":"x"}`)),
		userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.CreateSchedule(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rr.Code)
	}
}

func TestPipelineSchedules_Create_BadJSON_Returns400(t *testing.T) {
	h, _, userID, wsID := scheduleHandlerRig(t)
	req := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules",
		strings.NewReader(`{NOT_JSON`)),
		userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.CreateSchedule(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}

func TestPipelineSchedules_Create_MissingCron_Returns400(t *testing.T) {
	h, _, userID, wsID := scheduleHandlerRig(t)
	req := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules",
		strings.NewReader(`{"target_pipeline_slug":"x"}`)),
		userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.CreateSchedule(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}

func TestPipelineSchedules_Create_UnknownPipelineSlug_Returns400(t *testing.T) {
	h, _, userID, wsID := scheduleHandlerRig(t)
	req := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules",
		strings.NewReader(`{"cron_expr":"*/5 * * * *","target_pipeline_slug":"does-not-exist"}`)),
		userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.CreateSchedule(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}

func TestPipelineSchedules_Create_InvalidCron_Returns400(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_x", "ping-hosts")

	// "every 5 seconds" is not a valid cron; the store flags it with the
	// "invalid cron expression" prefix that isUserScheduleError catches.
	req := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules",
		strings.NewReader(`{"cron_expr":"every 5 seconds","target_pipeline_slug":"ping-hosts"}`)),
		userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.CreateSchedule(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rr.Code)
	}
}

func TestPipelineSchedules_Create_HappyPath_Returns201(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_x", "ping-hosts")

	body := `{
		"cron_expr": "*/10 * * * *",
		"target_pipeline_slug": "ping-hosts",
		"timezone": "UTC",
		"inputs": {"hosts": ["1.1.1.1","8.8.8.8"]}
	}`
	req := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules",
		strings.NewReader(body)),
		userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.CreateSchedule(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}

	var resp scheduleResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.WorkspaceID != wsID {
		t.Errorf("workspace echo = %q, want %q", resp.WorkspaceID, wsID)
	}
	if resp.TargetPipelineSlug != "ping-hosts" {
		t.Errorf("slug echo = %q, want ping-hosts", resp.TargetPipelineSlug)
	}
	if resp.CronExpr != "*/10 * * * *" {
		t.Errorf("cron echo = %q", resp.CronExpr)
	}
	if !resp.Enabled {
		t.Errorf("enabled default should be true")
	}
}

// #1422 item 2: catchup_policy round-trips through create, defaults to
// "once", and rejects an unknown value with 400.
func TestPipelineSchedules_Create_CatchupPolicy(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_x", "ping-hosts")

	// Default (field omitted) is "once".
	req := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules",
		strings.NewReader(`{"cron_expr":"0 9 * * *","target_pipeline_slug":"ping-hosts"}`)),
		userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.CreateSchedule(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr.Code, rr.Body.String())
	}
	var resp scheduleResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.CatchupPolicy != "once" {
		t.Errorf("default catchup_policy = %q, want once", resp.CatchupPolicy)
	}

	// Explicit "all" round-trips.
	req2 := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules",
		strings.NewReader(`{"cron_expr":"0 10 * * *","target_pipeline_slug":"ping-hosts","catchup_policy":"all"}`)),
		userID, wsID, "OWNER")
	rr2 := httptest.NewRecorder()
	h.CreateSchedule(rr2, req2)
	if rr2.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rr2.Code, rr2.Body.String())
	}
	var resp2 scheduleResponse
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp2.CatchupPolicy != "all" {
		t.Errorf("catchup_policy = %q, want all", resp2.CatchupPolicy)
	}

	// Invalid value → 400.
	req3 := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules",
		strings.NewReader(`{"cron_expr":"0 11 * * *","target_pipeline_slug":"ping-hosts","catchup_policy":"sometimes"}`)),
		userID, wsID, "OWNER")
	rr3 := httptest.NewRecorder()
	h.CreateSchedule(rr3, req3)
	if rr3.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for invalid catchup_policy; body=%s", rr3.Code, rr3.Body.String())
	}
}

// An update that doesn't mention catchup_policy keeps the existing value —
// same whole-row-replace-with-merge convention as the wake gate / version
// pin fields.
func TestPipelineSchedules_Update_CatchupPolicy_PreservedWhenAbsent(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_x", "ping-hosts")

	createReq := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules",
		strings.NewReader(`{"cron_expr":"0 9 * * *","target_pipeline_slug":"ping-hosts","catchup_policy":"skip"}`)),
		userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.CreateSchedule(rr, createReq)
	var created scheduleResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}

	// Unrelated update (rename) must not reset catchup_policy back to "once".
	updReq := withWorkspaceUser(httptest.NewRequest("PATCH",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/"+created.ID,
		strings.NewReader(`{"name":"renamed"}`)),
		userID, wsID, "OWNER")
	updReq.SetPathValue("scheduleId", created.ID)
	rr2 := httptest.NewRecorder()
	h.UpdateSchedule(rr2, updReq)
	if rr2.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
	}
	var updated scheduleResponse
	if err := json.Unmarshal(rr2.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode update: %v", err)
	}
	if updated.CatchupPolicy != "skip" {
		t.Errorf("catchup_policy after unrelated update = %q, want skip (preserved)", updated.CatchupPolicy)
	}

	// Explicit change is honoured.
	updReq2 := withWorkspaceUser(httptest.NewRequest("PATCH",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/"+created.ID,
		strings.NewReader(`{"catchup_policy":"all"}`)),
		userID, wsID, "OWNER")
	updReq2.SetPathValue("scheduleId", created.ID)
	rr3 := httptest.NewRecorder()
	h.UpdateSchedule(rr3, updReq2)
	if rr3.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr3.Code, rr3.Body.String())
	}
	var updated2 scheduleResponse
	if err := json.Unmarshal(rr3.Body.Bytes(), &updated2); err != nil {
		t.Fatalf("decode update2: %v", err)
	}
	if updated2.CatchupPolicy != "all" {
		t.Errorf("catchup_policy after explicit update = %q, want all", updated2.CatchupPolicy)
	}
}

// ── ListSchedules ───────────────────────────────────────────────────────

func TestPipelineSchedules_List_NoBackend_Returns503(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	h := NewPipelineHandler(db, logger, nil, nil) // no SetScheduleStore

	req := withWorkspaceUser(httptest.NewRequest("GET",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules", nil),
		userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.ListSchedules(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rr.Code)
	}
}

func TestPipelineSchedules_List_Empty_Returns200WithEmptyArray(t *testing.T) {
	h, _, userID, wsID := scheduleHandlerRig(t)
	req := withWorkspaceUser(httptest.NewRequest("GET",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules", nil),
		userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.ListSchedules(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var out []scheduleResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out) != 0 {
		t.Errorf("len(out) = %d, want 0", len(out))
	}
	// Returning a JSON literal "null" instead of "[]" would break
	// every UI list-rendering hook. Make sure the encoder picked the
	// array form by inspecting the raw bytes.
	body := strings.TrimSpace(rr.Body.String())
	if body == "null" {
		t.Errorf("empty schedule list serialised as null — UI expects []")
	}
}

func TestPipelineSchedules_List_Paginates(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_page", "page-target")
	store := pipeline.NewScheduleStore(db)
	for _, name := range []string{"First", "Second"} {
		if _, err := store.Save(t.Context(), pipeline.SaveScheduleInput{
			WorkspaceID: wsID, Name: name, TargetPipelineID: "pln_page",
			CronExpr: "*/15 * * * *", Timezone: "UTC", Enabled: true,
		}); err != nil {
			t.Fatalf("seed schedule %s: %v", name, err)
		}
	}
	page := func(offset string) (*httptest.ResponseRecorder, []scheduleResponse) {
		req := withWorkspaceUser(httptest.NewRequest("GET",
			"/api/v1/workspaces/"+wsID+"/pipeline-schedules?limit=1&offset="+offset, nil),
			userID, wsID, "OWNER")
		rr := httptest.NewRecorder()
		h.ListSchedules(rr, req)
		var out []scheduleResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode schedule page: %v (%s)", err, rr.Body.String())
		}
		return rr, out
	}
	first, firstRows := page("0")
	if first.Code != http.StatusOK || len(firstRows) != 1 || first.Header().Get("X-Next-Offset") != "1" {
		t.Fatalf("first page: status=%d rows=%d next=%q", first.Code, len(firstRows), first.Header().Get("X-Next-Offset"))
	}
	second, secondRows := page(first.Header().Get("X-Next-Offset"))
	if second.Code != http.StatusOK || len(secondRows) != 1 || second.Header().Get("X-Next-Offset") != "2" {
		t.Fatalf("second page: status=%d rows=%d next=%q", second.Code, len(secondRows), second.Header().Get("X-Next-Offset"))
	}
	if firstRows[0].ID == secondRows[0].ID {
		t.Fatalf("pages repeated schedule %q", firstRows[0].ID)
	}
	third, thirdRows := page(second.Header().Get("X-Next-Offset"))
	if third.Code != http.StatusOK || len(thirdRows) != 0 || third.Header().Get("X-Next-Offset") != "" {
		t.Fatalf("terminal page: status=%d rows=%d next=%q", third.Code, len(thirdRows), third.Header().Get("X-Next-Offset"))
	}
}

func TestPipelineSchedules_List_HidesOtherWorkspaces(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_a", "ours")

	// Drop a foreign workspace + its own schedule directly.
	otherWS := "ws_other"
	if _, err := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, 'Other', 'other')`, otherWS); err != nil {
		t.Fatalf("seed other ws: %v", err)
	}
	seedPipelineRow(t, db, otherWS, "pln_b", "theirs")
	if _, err := pipeline.NewScheduleStore(db).Save(t.Context(), pipeline.SaveScheduleInput{
		WorkspaceID:      otherWS,
		Name:             "Theirs",
		TargetPipelineID: "pln_b",
		CronExpr:         "*/15 * * * *",
		Timezone:         "UTC",
		Enabled:          true,
	}); err != nil {
		t.Fatalf("seed foreign schedule: %v", err)
	}
	// And one for our workspace.
	if _, err := pipeline.NewScheduleStore(db).Save(t.Context(), pipeline.SaveScheduleInput{
		WorkspaceID:      wsID,
		Name:             "Ours",
		TargetPipelineID: "pln_a",
		CronExpr:         "*/10 * * * *",
		Timezone:         "UTC",
		Enabled:          true,
	}); err != nil {
		t.Fatalf("seed own schedule: %v", err)
	}

	req := withWorkspaceUser(httptest.NewRequest("GET",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules", nil),
		userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.ListSchedules(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var out []scheduleResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if len(out) != 1 {
		t.Fatalf("len = %d, want exactly 1 (own ws only); got=%v", len(out), out)
	}
	if out[0].Name != "Ours" {
		t.Errorf("tenant leak: got %q, want Ours", out[0].Name)
	}
}

// ── UpdateSchedule ──────────────────────────────────────────────────────

func TestPipelineSchedules_Update_UnknownID_Returns404(t *testing.T) {
	h, _, userID, wsID := scheduleHandlerRig(t)
	req := withWorkspaceUser(httptest.NewRequest("PATCH",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/psched_nope",
		strings.NewReader(`{"cron_expr":"*/30 * * * *"}`)),
		userID, wsID, "OWNER")
	req.SetPathValue("scheduleId", "psched_nope")
	rr := httptest.NewRecorder()
	h.UpdateSchedule(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
}

func TestPipelineSchedules_Update_ToggleEnabled(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_x", "ping-hosts")
	saved, err := pipeline.NewScheduleStore(db).Save(t.Context(), pipeline.SaveScheduleInput{
		WorkspaceID:      wsID,
		Name:             "OG",
		TargetPipelineID: "pln_x",
		CronExpr:         "*/10 * * * *",
		Timezone:         "UTC",
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("seed schedule: %v", err)
	}

	// Disable it. enabled is *bool so omitting it should preserve the
	// existing value; passing false should flip it.
	req := withWorkspaceUser(httptest.NewRequest("PATCH",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/"+saved.ID,
		strings.NewReader(`{"enabled":false}`)),
		userID, wsID, "OWNER")
	req.SetPathValue("scheduleId", saved.ID)
	rr := httptest.NewRecorder()
	h.UpdateSchedule(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp scheduleResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp.Enabled {
		t.Errorf("Enabled = true, want false after disable")
	}
}

// TestPipelineSchedules_Update_CannotEnableADraft is the code-review fix
// for B8 (#2359): PATCH {"enabled":true} on a draft trigger — what an
// OWNER/ADMIN's `routine schedules enable <id>` sends — must be refused,
// not silently flip the schedule live behind the MANAGER-approval gate
// atomic authoring raised for it.
func TestPipelineSchedules_Update_CannotEnableADraft(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_draft", "draft-routine")
	draft, err := pipeline.NewScheduleStore(db).Save(t.Context(), pipeline.SaveScheduleInput{
		WorkspaceID:      wsID,
		Name:             "draft",
		TargetPipelineID: "pln_draft",
		CronExpr:         "0 9 * * *",
		Timezone:         "UTC",
		Activation:       pipeline.TriggerActivationDraft,
	})
	if err != nil {
		t.Fatalf("seed draft schedule: %v", err)
	}
	if draft.Enabled {
		t.Fatalf("precondition: draft schedule must start disabled")
	}

	req := withWorkspaceUser(httptest.NewRequest("PATCH",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/"+draft.ID,
		strings.NewReader(`{"enabled":true}`)),
		userID, wsID, "OWNER")
	req.SetPathValue("scheduleId", draft.ID)
	rr := httptest.NewRecorder()
	h.UpdateSchedule(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rr.Code, rr.Body.String())
	}

	reloaded, err := pipeline.NewScheduleStore(db).GetByID(t.Context(), draft.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Enabled {
		t.Fatalf("draft schedule was enabled through PATCH — the approval gate was bypassed")
	}
}

func TestPipelineSchedules_Update_OtherWorkspaceSchedule_Returns404(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	otherWS := "ws_other"
	if _, err := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, 'Other', 'other')`, otherWS); err != nil {
		t.Fatalf("seed other ws: %v", err)
	}
	seedPipelineRow(t, db, otherWS, "pln_b", "theirs")
	saved, err := pipeline.NewScheduleStore(db).Save(t.Context(), pipeline.SaveScheduleInput{
		WorkspaceID:      otherWS,
		Name:             "Theirs",
		TargetPipelineID: "pln_b",
		CronExpr:         "*/15 * * * *",
		Timezone:         "UTC",
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("seed foreign schedule: %v", err)
	}

	req := withWorkspaceUser(httptest.NewRequest("PATCH",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/"+saved.ID,
		strings.NewReader(`{"enabled":false}`)),
		userID, wsID, "OWNER")
	req.SetPathValue("scheduleId", saved.ID)
	rr := httptest.NewRecorder()
	h.UpdateSchedule(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("cross-workspace UPDATE leaked: status = %d, want 404", rr.Code)
	}
}

// ── DeleteSchedule ──────────────────────────────────────────────────────

func TestPipelineSchedules_Delete_UnknownID_Returns404(t *testing.T) {
	h, _, userID, wsID := scheduleHandlerRig(t)
	req := withWorkspaceUser(httptest.NewRequest("DELETE",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/psched_nope", nil),
		userID, wsID, "OWNER")
	req.SetPathValue("scheduleId", "psched_nope")
	rr := httptest.NewRecorder()
	h.DeleteSchedule(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rr.Code)
	}
}

func TestPipelineSchedules_Delete_HappyPath_Returns204(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	seedPipelineRow(t, db, wsID, "pln_x", "ping-hosts")
	saved, err := pipeline.NewScheduleStore(db).Save(t.Context(), pipeline.SaveScheduleInput{
		WorkspaceID:      wsID,
		Name:             "Doomed",
		TargetPipelineID: "pln_x",
		CronExpr:         "*/10 * * * *",
		Timezone:         "UTC",
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("seed schedule: %v", err)
	}

	req := withWorkspaceUser(httptest.NewRequest("DELETE",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/"+saved.ID, nil),
		userID, wsID, "OWNER")
	req.SetPathValue("scheduleId", saved.ID)
	rr := httptest.NewRecorder()
	h.DeleteSchedule(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}

	// Verify soft-delete: row stays in the table but the next ListSchedules
	// should hide it.
	listReq := withWorkspaceUser(httptest.NewRequest("GET",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules", nil),
		userID, wsID, "OWNER")
	listRR := httptest.NewRecorder()
	h.ListSchedules(listRR, listReq)
	var out []scheduleResponse
	_ = json.Unmarshal(listRR.Body.Bytes(), &out)
	for _, s := range out {
		if s.ID == saved.ID {
			t.Errorf("soft-deleted schedule %s still surfaces in List", saved.ID)
		}
	}
}

func TestPipelineSchedules_Delete_OtherWorkspaceSchedule_Returns404(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	otherWS := "ws_other"
	if _, err := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, 'Other', 'other')`, otherWS); err != nil {
		t.Fatalf("seed other ws: %v", err)
	}
	seedPipelineRow(t, db, otherWS, "pln_b", "theirs")
	saved, err := pipeline.NewScheduleStore(db).Save(t.Context(), pipeline.SaveScheduleInput{
		WorkspaceID:      otherWS,
		Name:             "Theirs",
		TargetPipelineID: "pln_b",
		CronExpr:         "*/15 * * * *",
		Timezone:         "UTC",
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("seed foreign: %v", err)
	}

	req := withWorkspaceUser(httptest.NewRequest("DELETE",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/"+saved.ID, nil),
		userID, wsID, "OWNER")
	req.SetPathValue("scheduleId", saved.ID)
	rr := httptest.NewRecorder()
	h.DeleteSchedule(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("cross-workspace DELETE leaked: status = %d, want 404", rr.Code)
	}
}

// ── RunSchedule (force-fire) ────────────────────────────────────────────

func TestPipelineSchedules_Run_NoRunner_Returns503(t *testing.T) {
	h, _, userID, wsID := scheduleHandlerRig(t) // no runner wired
	req := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/psched_x/run", nil),
		userID, wsID, "OWNER")
	req.SetPathValue("scheduleId", "psched_x")
	rr := httptest.NewRecorder()
	h.RunSchedule(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (runner not wired)", rr.Code)
	}
}

func TestPipelineSchedules_Run_UnknownID_Returns404(t *testing.T) {
	h, _, userID, wsID := scheduleHandlerRig(t)
	h.SetRunner(&stubRunner{output: "ok"})
	req := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/psched_nope/run", nil),
		userID, wsID, "OWNER")
	req.SetPathValue("scheduleId", "psched_nope")
	rr := httptest.NewRecorder()
	h.RunSchedule(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}

// A schedule belonging to another workspace must NOT be fireable — the
// force-fire path enforces the same workspace scoping as delete/update.
func TestPipelineSchedules_Run_OtherWorkspace_Returns404(t *testing.T) {
	h, db, userID, wsID := scheduleHandlerRig(t)
	h.SetRunner(&stubRunner{output: "ok"})
	otherWS := "ws_other_run"
	if _, err := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, 'Other', 'other-run')`, otherWS); err != nil {
		t.Fatalf("seed other ws: %v", err)
	}
	seedPipelineRow(t, db, otherWS, "pln_run_b", "theirs-run")
	saved, err := pipeline.NewScheduleStore(db).Save(t.Context(), pipeline.SaveScheduleInput{
		WorkspaceID:      otherWS,
		Name:             "Theirs",
		TargetPipelineID: "pln_run_b",
		CronExpr:         "*/15 * * * *",
		Timezone:         "UTC",
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("seed foreign: %v", err)
	}
	req := withWorkspaceUser(httptest.NewRequest("POST",
		"/api/v1/workspaces/"+wsID+"/pipeline-schedules/"+saved.ID+"/run", nil),
		userID, wsID, "OWNER")
	req.SetPathValue("scheduleId", saved.ID)
	rr := httptest.NewRecorder()
	h.RunSchedule(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("cross-workspace force-fire leaked: status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}

func TestScheduleCreateKey(t *testing.T) {
	h, db, user, ws := scheduleHandlerRig(t)
	seedPipelineRow(t, db, ws, "pln_x", "ping-hosts")
	create := func(name string, want int, replay string) string {
		t.Helper()
		req := withWorkspaceUser(httptest.NewRequest("POST", "/schedules", strings.NewReader(`{"name":"`+name+`","cron_expr":"0 9 * * *","target_pipeline_slug":"ping-hosts"}`)), user, ws, "OWNER")
		req.Header.Set("Idempotency-Key", "same")
		rr := httptest.NewRecorder()
		h.CreateSchedule(rr, req)
		if got := rr.Header().Get("Idempotency-Replayed"); got != replay {
			t.Errorf("replay header = %q, want %q", got, replay)
		}
		if rr.Code != want {
			t.Fatalf("got %d %s", rr.Code, rr.Body)
		}
		var out scheduleResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.ID
	}
	id := create("first", 201, "")
	if !strings.HasPrefix(id, "psched_c") || id != create("first", 201, "true") {
		t.Fatal("different schedule")
	}
	create("changed", 409, "")
	if err := h.schedules.SoftDelete(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	create("first", 409, "")
}

func TestScheduleNowReservation(t *testing.T) {
	h, db, user, ws, release := queueIfBusyRig(t)
	defer release()
	store := pipeline.NewScheduleStore(db)
	h.SetScheduleStore(store)
	saved, err := store.Save(t.Context(), pipeline.SaveScheduleInput{WorkspaceID: ws, Name: "busy", TargetPipelineID: "serial_pipeline", CronExpr: "0 9 * * *", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	// Hold the first request between LookupOrReserve and the failing Acquire.
	key := pipeline.ScheduledFireIdempotencyKey("schedule-now", saved.ID, user+"\x00same")
	reservations := pipeline.NewIdempotencyStore(db)
	if _, fresh, err := reservations.LookupOrReserve(t.Context(), ws, key, "never-started", "serial_pipeline", time.Hour); err != nil || !fresh {
		t.Fatalf("reserve: %v", err)
	}
	run := func() *httptest.ResponseRecorder {
		r := withWorkspaceUser(httptest.NewRequest("POST", "/run", nil), user, ws, "OWNER")
		r.SetPathValue("scheduleId", saved.ID)
		r.Header.Set("Idempotency-Key", "same")
		w := httptest.NewRecorder()
		h.RunSchedule(w, r)
		return w
	}
	replies := make(chan *httptest.ResponseRecorder, 4)
	for range 4 {
		go func() { replies <- run() }()
	}
	for range 4 {
		w := <-replies
		if w.Code != 429 || w.Header().Get("Retry-After") == "" || strings.Contains(w.Body.String(), "never-started") {
			t.Errorf("unconfirmed reservation returned %d %s", w.Code, w.Body)
		}
	}
	if err := reservations.Forget(t.Context(), ws, "serial_pipeline", key); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		go func() { replies <- run() }()
	}
	for range 4 {
		if w := <-replies; w.Code != 429 || strings.Contains(w.Body.String(), "run_id") {
			t.Errorf("slot full: %d %s", w.Code, w.Body)
		}
	}
}

func TestScheduleNowRetryAfterRetarget(t *testing.T) {
	h, db, user, ws := scheduleHandlerRig(t)
	h.SetRunner(&stubRunner{output: "ok"})
	h.SetRunStore(pipeline.NewRunStore(db))
	seedVersionedPipeline(t, db, ws, "target_a", "alpha")
	seedVersionedPipeline(t, db, ws, "target_b", "beta")
	saved, err := pipeline.NewScheduleStore(db).Save(t.Context(), pipeline.SaveScheduleInput{
		WorkspaceID: ws, Name: "retarget", TargetPipelineID: "target_a", CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	run := func(key string) *httptest.ResponseRecorder {
		r := withWorkspaceUser(httptest.NewRequest("POST", "/schedule/run", nil), user, ws, "OWNER")
		r.SetPathValue("scheduleId", saved.ID)
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		h.RunSchedule(w, r)
		return w
	}
	checkRuns := func(target string, want int) {
		t.Helper()
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM pipeline_runs WHERE pipeline_id=?", target).Scan(&count); err != nil || count != want {
			t.Fatalf("%s runs = %d, want %d: %v", target, count, want, err)
		}
	}
	// The client loses the first receipt. Only the test can see the original ID.
	var first, repeated pipeline.RunResult
	if w := run("K"); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &first) != nil || first.RunID == "" || w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	if w := run("K"); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &repeated) != nil || repeated.RunID != first.RunID || repeated.Status != "DEDUPED" || w.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("replay: %d %s", w.Code, w.Body)
	}
	patch := withWorkspaceUser(httptest.NewRequest("PATCH", "/schedule", strings.NewReader(`{"target_pipeline_id":"target_b"}`)), user, ws, "OWNER")
	patch.SetPathValue("scheduleId", saved.ID)
	w := httptest.NewRecorder()
	h.UpdateSchedule(w, patch)
	if w.Code != 200 {
		t.Fatalf("patch: %d %s", w.Code, w.Body)
	}
	replies := make(chan *httptest.ResponseRecorder, 4)
	for range 4 {
		go func() { replies <- run("K") }()
	}
	for range 4 {
		w := <-replies
		if w.Code != 409 || strings.Contains(w.Body.String(), first.RunID) {
			t.Errorf("retargeted retry: %d %s", w.Code, w.Body)
		}
	}
	checkRuns("target_a", 1)
	checkRuns("target_b", 0)
	if w := run("fresh"); w.Code != 200 {
		t.Fatalf("new key: %d %s", w.Code, w.Body)
	}
	checkRuns("target_b", 1)
}

func TestRunScheduleAuthorsAtAdmission(t *testing.T) {
	for _, edited := range []bool{false, true} {
		h, db, user, ws := scheduleHandlerRig(t)
		h.SetRunner(&markerRunner{})
		h.SetRunStore(pipeline.NewRunStore(db))
		p := seedRoutineForPreset(t, h, ws, "run-now", plainRecipe)
		sched, err := h.schedules.Save(t.Context(), pipeline.SaveScheduleInput{WorkspaceID: ws, Name: "Run now", TargetPipelineID: p.ID, CronExpr: "0 9 * * *", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `INSERT OR REPLACE INTO trigger_authors(kind,trigger_id,workspace_id,founder_user_id,editor_user_id,updated_at)
 VALUES('routine_schedule',?,?,?,?, 'now')`, sched.ID, ws, user, user)
		if edited {
			// Simulate an edit after the handler has loaded the schedule.
			mustExec(t, db, `CREATE TRIGGER edit_before_run BEFORE INSERT ON pipeline_runs BEGIN
 UPDATE pipeline_schedules SET inputs_json='{"changed":true}' WHERE id=NEW.triggered_by_id;
 END`)
		}
		req := withWorkspaceUser(httptest.NewRequest("POST", "/schedule/run", nil), user, ws, "OWNER")
		req.SetPathValue("scheduleId", sched.ID)
		rr := httptest.NewRecorder()
		h.RunSchedule(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("RunSchedule returned %d", rr.Code)
		}
		var founder, editor sql.NullString
		if err := db.QueryRow(`SELECT founder_user_id,editor_user_id FROM run_trigger_authors WHERE run_kind='routine' AND trigger_id=?`, sched.ID).Scan(&founder, &editor); err != nil {
			t.Fatal(err)
		}
		if edited && (founder.Valid || editor.Valid) || !edited && (founder.String != user || editor.String != user) {
			t.Errorf("wrong Run now authors (edited=%t)", edited)
		}
	}
}
