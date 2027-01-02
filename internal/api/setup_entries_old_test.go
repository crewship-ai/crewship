package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

// Entries an earlier version wrote quote the setup command, its output and the end
// of the build log. No reader gets them in any way the server answers with
// entries, and neither a search nor its count confirms a guess about them.
func TestOldSetupEntriesAreNotReadable(t *testing.T) {
	h, userID, wsID, _ := newJournalHandlerTest(t)
	crewID := seedTestCrew(t, h.db, wsID)
	prov := newTestProvisioningHandler(t)
	prov.db = h.db
	const raw = `provision: postCreateCommand "setup --key MARKCOMMAND" exited with code 1: MARKOUTPUT`
	ids := []string{"old-step", "old-build", "old-failed"}
	for i, kind := range []journal.EntryType{journal.EntryProvisioningStep, journal.EntryProvisioningBuildFailed, journal.EntryProvisioningFailed} {
		payload, _ := json.Marshal(map[string]any{"crew_id": crewID, "error": raw, "detail": "MARKOUTPUT"})
		if kind == journal.EntryProvisioningStep {
			payload, _ = json.Marshal(map[string]any{"crew_id": crewID, "error": raw})
		}
		summary := "provision failed (failed)"
		if kind == journal.EntryProvisioningFailed {
			summary = "provisioning failed for crew " + crewID + ": " + raw
		}
		execOrFatal(t, h.db, `INSERT INTO journal_entries (id,workspace_id,crew_id,ts,entry_type,severity,actor_type,summary,payload) VALUES (?,?,?,?,?,'error','system',?,?)`,
			ids[i], wsID, crewID, time.Now().UTC().Add(time.Duration(i-3)*time.Minute).Format("2006-01-02T15:04:05.000Z"), string(kind), summary, string(payload))
	}
	reader := NewJournalHandler(auditedReaderDB(t, h.db), h.logger, h.journal)
	call := func(role, path string, pathValues map[string]string, serve http.HandlerFunc) string {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := withWorkspaceUser(httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil), userID, wsID, role)
		for k, v := range pathValues {
			req.SetPathValue(k, v)
		}
		rr := httptest.NewRecorder()
		serve(&authorityStreamWriter{ResponseRecorder: rr, afterFlush: cancel}, req)
		if body := rr.Body.String(); rr.Code != http.StatusOK || strings.Contains(body, "MARK") {
			t.Errorf("%s %s: %d %s", role, path, rr.Code, body)
		}
		return rr.Body.String()
	}
	for _, role := range []string{"VIEWER", "MEMBER", "MANAGER", "ADMIN", "OWNER"} {
		execOrFatal(t, h.db, `UPDATE workspace_members SET role=? WHERE user_id=? AND workspace_id=?`, role, userID, wsID)
		for name, body := range map[string]string{
			"list":   call(role, "/api/v1/journal", nil, reader.List),
			"stream": call(role, "/api/v1/journal/stream", nil, reader.Stream),
		} {
			for _, id := range ids {
				if !strings.Contains(body, id) {
					t.Errorf("%s %s: %s is missing, so nothing was checked", role, name, id)
				}
			}
		}
		for _, id := range ids {
			call(role, "/api/v1/journal/"+id, map[string]string{"entryId": id, "id": id}, reader.Get)
		}
		for _, word := range []string{"MARKCOMMAND", "MARKOUTPUT", "postCreateCommand", "exited"} {
			if body := call(role, "/api/v1/journal?q="+word, nil, reader.List); strings.Contains(body, "old-") {
				t.Errorf("%s: a search for %s finds %s", role, word, body)
			}
			var count struct{ Total int }
			if err := json.Unmarshal([]byte(call(role, "/api/v1/journal/count?q="+word, nil, reader.Count)), &count); err != nil || count.Total != 0 {
				t.Errorf("%s: the count for %s is %d %v", role, word, count.Total, err)
			}
		}
		for path, serve := range map[string]http.HandlerFunc{"/provisioning-summary": prov.ProvisionSummary, "/provision": prov.ProvisionStatus} {
			if body := call(role, path, map[string]string{"crewId": crewID}, serve); !strings.Contains(body, "environment setup failed") {
				t.Errorf("%s %s does not say that the setup failed: %s", role, path, body)
			}
		}
	}
}
