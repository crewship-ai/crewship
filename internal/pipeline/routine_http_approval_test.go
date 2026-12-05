package pipeline

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Third security review, #5, end to end through the http step: a SEALED
// credential is not sent to a routine step's host until an OWNER/ADMIN
// approved that step; the step error says why and what to do, and no request
// leaves. With the approval the request carries the credential.
func TestWiredHTTPStep_SealedCredentialNeedsApprovedStep(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
	db := openPolicyTestDB(t)
	defer db.Close()
	seedCrew(t, db, "crew_free", "free", "")
	seedCredential(t, db, "c1", "ws_test", "", "API_KEY", "ACTIVE", "vault-token-123", "2026-01-01T00:00:00Z")
	if _, err := db.Exec(`UPDATE credentials SET sensitivity = 'SEALED' WHERE id = 'c1'`); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		auth = append(auth, r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	exec := wiredHTTPExecutor(t, db)
	step := Step{ID: "call", Type: StepHTTP, HTTP: &HTTPStep{Method: "GET", URL: srv.URL, CredentialRef: &CredentialRef{Type: "API_KEY"}}}
	in := RunInput{WorkspaceID: "ws_test", AuthorCrewID: "crew_free"}
	in.pipeline = &Pipeline{ID: "p1", WorkspaceID: "ws_test"}
	run := func() error {
		_, _, _, err := exec.runHTTPStep(context.Background(), step, RenderContext{EgressTargets: []string{"127.0.0.1"}}, in)
		return err
	}

	err := run()
	if err == nil || !strings.Contains(err.Error(), "sealed_unapproved_destination") || !strings.Contains(err.Error(), "owner or admin") ||
		strings.Contains(err.Error(), "vault-token-123") {
		t.Fatalf("unapproved step: err = %v, want the refusal reason and what to do, no value", err)
	}
	mu.Lock()
	sent := len(auth)
	mu.Unlock()
	if sent != 0 {
		t.Fatalf("a request was sent for a refused credential")
	}

	if _, err := db.Exec(`INSERT INTO routine_http_credential_approvals (pipeline_id, workspace_id, credential_type, url_template, approved_by, approved_at)
		VALUES ('p1', 'ws_test', 'api_key', ?, 'admin-1', '2026-12-05T00:00:00Z')`, srv.URL); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatalf("approved step: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(auth) != 1 || auth[0] != "Bearer vault-token-123" {
		t.Fatalf("approved step sent Authorization %q, want the credential", auth)
	}
}
