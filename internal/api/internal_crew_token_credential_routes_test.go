package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInternalKeeperGetRequest_CrewTokenSeesOwnCrewOnly(t *testing.T) {
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('kr-a',?,'A','kr-a'),('kr-b',?,'B','kr-b')`, ws, ws)
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('kr-agent',?,'kr-a','A','kr-agent')`, ws)
	execOrFatal(t, db, `INSERT INTO credentials(id,workspace_id,name,type,provider,encrypted_value,created_by) VALUES('kr-cred',?,'KR','API_KEY','NONE','x',?)`, ws, user)
	execOrFatal(t, db, `INSERT INTO keeper_requests(id,requesting_agent_id,requesting_crew_id,credential_id,intent) VALUES('kr-1','kr-agent','kr-a','kr-cred','deploy')`)
	h := &KeeperHandler{db: db, logger: newTestLogger()}
	for crew, want := range map[string]int{"kr-a": 200, "kr-b": 404} {
		req := httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(crewBoundCtx1186(ws, crew))
		req.SetPathValue("requestId", "kr-1")
		rr := httptest.NewRecorder()
		h.GetRequest(rr, req)
		if rr.Code != want {
			t.Errorf("crew %s = %d, want %d: %s", crew, rr.Code, want, rr.Body.String())
		}
	}
}

func TestInternalCredentialStatus_RefusesCrewToken(t *testing.T) {
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('cs-a',?,'A','cs-a')`, ws)
	execOrFatal(t, db, `INSERT INTO credentials(id,workspace_id,name,type,provider,encrypted_value,status,created_by) VALUES('cs-cred',?,'CS','API_KEY','NONE','original','ACTIVE',?)`, ws, user)
	h := NewInternalHandler(db, "tok", newTestLogger())
	req := httptest.NewRequest(http.MethodPatch, "/x?workspace_id="+ws, strings.NewReader(`{"status":"ERROR"}`)).WithContext(crewBoundCtx1186(ws, "cs-a"))
	req.SetPathValue("credentialId", "cs-cred")
	rr := httptest.NewRecorder()
	h.UpdateCredentialStatus(rr, req)
	var status string
	if err := db.QueryRow(`SELECT status FROM credentials WHERE id='cs-cred'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if rr.Code != http.StatusForbidden || status != "ACTIVE" {
		t.Errorf("status = %d, credential %q; want 403 and ACTIVE", rr.Code, status)
	}
}
