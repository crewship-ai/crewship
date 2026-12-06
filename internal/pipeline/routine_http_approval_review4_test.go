package pipeline

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// Fourth security review, #3: a step approval covers only the origin the
// step's URL names literally. When a template chooses the scheme, host or
// port, a run input or a webhook payload would choose where the credential
// goes, so the approval counts only together with the credential's
// admin-set allowed_hosts.
func TestLiteralURLOrigin(t *testing.T) {
	for _, c := range []struct {
		tmpl, want string
		ok         bool
	}{
		{"https://api.vendor.com/v1/{{ inputs.path }}", "https://api.vendor.com:443", true},
		{"https://API.vendor.com:443/a?x={{ inputs.q }}", "https://api.vendor.com:443", true},
		{"http://10.0.0.5:8080#{{ x }}", "http://10.0.0.5:8080", true},
		{"https://api.vendor.com", "https://api.vendor.com:443", true},
		{"https://{{ inputs.tenant }}.api.vendor.com/v1", "", false},
		{"https://api.vendor.com{{ inputs.rest }}", "", false},
		{"https://api.vendor.com:{{ inputs.port }}/v1", "", false},
		{"https://user{{ inputs.u }}@api.vendor.com/", "", false},
		{"{{ inputs.base_url }}/export", "", false},
		{"{{ event.callback }}", "", false},
		{"/relative/{{ x }}", "", false},
	} {
		got, ok := literalURLOrigin(c.tmpl)
		if got != c.want || ok != c.ok {
			t.Errorf("literalURLOrigin(%q) = (%q, %v), want (%q, %v)", c.tmpl, got, ok, c.want, c.ok)
		}
	}
}

const templatedPartnerURL = "{{ inputs.base_url }}/v1"

func TestPipelineDeliveryGate_TemplatedOriginNeedsAllowedHosts(t *testing.T) {
	sealed := `sensitivity = 'SEALED'`
	// An approved step whose host comes from a template does not release a
	// SEALED credential on its own ...
	got, err, audits := pipelineGateResolveHTTP(t, httpGateCase{set: sealed, approve: templatedPartnerURL, pipeline: "p1", url: templatedPartnerURL})
	assertRefusedReason(t, got, err, creddelivery.ReasonSealedUnapprovedDestination)
	if len(audits) != 1 || audits[0]["templated_destination"] != true {
		t.Fatalf("audits = %v, want the refusal flagged as a templated destination", audits)
	}
	// ... nor do the allowed hosts without the step approval ...
	hosts := `allowed_hosts = '["api.partner.com"]'`
	got, err, _ = pipelineGateResolveHTTP(t, httpGateCase{set: sealed + ", " + hosts, pipeline: "p1", url: templatedPartnerURL})
	assertRefusedReason(t, got, err, creddelivery.ReasonSealedUnapprovedDestination)
	// ... both together do.
	if got, err, _ := pipelineGateResolveHTTP(t, httpGateCase{set: sealed + ", " + hosts, approve: templatedPartnerURL, pipeline: "p1", url: templatedPartnerURL}); err != nil || got != "tok-gate" {
		t.Fatalf("sealed, approved step and allowed host: got (%q, %v), want the value", got, err)
	}

	// Not SEALED, delivery_v2 on: the step approval of a templated host is
	// not an approved destination; the allowed hosts are.
	got, err, _ = pipelineGateResolveHTTP(t, httpGateCase{v2: true, approve: templatedPartnerURL, pipeline: "p1", url: templatedPartnerURL})
	assertRefusedReason(t, got, err, creddelivery.ReasonUnapprovedDestination)
	if got, err, _ := pipelineGateResolveHTTP(t, httpGateCase{v2: true, set: hosts, pipeline: "p1", url: templatedPartnerURL}); err != nil || got != "tok-gate" {
		t.Fatalf("plain, allowed host: got (%q, %v), want the value", got, err)
	}
}

// Fourth security review, #4: the approval names the credential the step
// resolved to when the admin approved it. A newer credential of the same
// type (here a SEALED key) is not covered.
func TestPipelineDeliveryGate_ApprovalBindsTheCredential(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
	db := openPolicyTestDB(t)
	defer db.Close()
	seedCredential(t, db, "c1", "ws_test", "", "API_KEY", "ACTIVE", "tok-vendor", "2026-01-01T00:00:00Z")
	approveRoutineStep(t, db, "p1", "c1", partnerURL)
	resolve := func() (string, error) {
		ctx, target := withCredentialTarget(context.Background(), "api.partner.com")
		target.pipelineID = "p1"
		target.step = HTTPCredentialStep{CredentialRef: "API_KEY", CredentialType: "api_key", URLTemplate: partnerURL}
		target.origin = "https://api.partner.com:443"
		return NewVaultCredentialResolver(db)(ctx, RunScope{WorkspaceID: "ws_test"}, "API_KEY")
	}
	if got, err := resolve(); err != nil || got != "tok-vendor" {
		t.Fatalf("approved credential: got (%q, %v), want the value", got, err)
	}
	seedCredential(t, db, "c2", "ws_test", "", "API_KEY", "ACTIVE", "tok-sealed-anthropic", "2026-06-01T00:00:00Z")
	if _, err := db.Exec(`UPDATE credentials SET sensitivity = 'SEALED' WHERE id = 'c2'`); err != nil {
		t.Fatal(err)
	}
	got, err := resolve()
	assertRefusedFor(t, got, err, "c2", creddelivery.ReasonSealedUnapprovedDestination)
}

// Fourth security review, low #7: the approval is of the step's credential
// definition. A non-admin change of how the credential is injected is a step
// no admin approved.
func TestPipelineDeliveryGate_ApprovalBindsTheInjection(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
	db := openPolicyTestDB(t)
	defer db.Close()
	seedCredential(t, db, "c1", "ws_test", "", "API_KEY", "ACTIVE", "tok-vendor", "2026-01-01T00:00:00Z")
	if _, err := db.Exec(`UPDATE credentials SET sensitivity = 'SEALED' WHERE id = 'c1'`); err != nil {
		t.Fatal(err)
	}
	approveRoutineStep(t, db, "p1", "c1", partnerURL)
	ctx, target := withCredentialTarget(context.Background(), "api.partner.com")
	target.pipelineID = "p1"
	target.step = HTTPCredentialStepOf("call", &HTTPStep{URL: partnerURL,
		CredentialRef: &CredentialRef{Type: "API_KEY", InjectAs: "query", QueryName: "key"}})
	target.origin = "https://api.partner.com:443"
	got, err := NewVaultCredentialResolver(db)(ctx, RunScope{WorkspaceID: "ws_test"}, "API_KEY")
	assertRefusedFor(t, got, err, "c1", creddelivery.ReasonSealedUnapprovedDestination)
}

func assertRefusedFor(t *testing.T, got string, err error, credentialID, reason string) {
	t.Helper()
	var refused *CredentialDeliveryRefusedError
	if got != "" || !errors.As(err, &refused) || refused.CredentialID != credentialID || refused.Reason != reason {
		t.Fatalf("got (%q, %v), want %s refused with %s", got, err, credentialID, reason)
	}
}

// End to end: a templated host is refused with a hint that names the fix,
// and no request leaves.
func TestWiredHTTPStep_TemplatedHostRefusedWithHint(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
	db := openPolicyTestDB(t)
	defer db.Close()
	seedCrew(t, db, "crew_free", "free", "")
	seedCredential(t, db, "c1", "ws_test", "", "API_KEY", "ACTIVE", "vault-token-123", "2026-01-01T00:00:00Z")
	if _, err := db.Exec(`UPDATE credentials SET sensitivity = 'SEALED' WHERE id = 'c1'`); err != nil {
		t.Fatal(err)
	}
	approveRoutineStep(t, db, "p1", "c1", templatedPartnerURL)
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
	}))
	defer srv.Close()
	exec := wiredHTTPExecutor(t, db)
	step := Step{ID: "call", Type: StepHTTP, HTTP: &HTTPStep{Method: "GET", URL: templatedPartnerURL, CredentialRef: &CredentialRef{Type: "API_KEY"}}}
	in := RunInput{WorkspaceID: "ws_test", AuthorCrewID: "crew_free"}
	in.pipeline = &Pipeline{ID: "p1", WorkspaceID: "ws_test"}
	rc := RenderContext{Inputs: map[string]any{"base_url": srv.URL}, EgressTargets: []string{"127.0.0.1"}}
	_, _, _, err := exec.runHTTPStep(context.Background(), step, rc, in)
	if err == nil || !strings.Contains(err.Error(), "takes its host from a template") || strings.Contains(err.Error(), "vault-token-123") {
		t.Fatalf("err = %v, want the templated-host refusal hint and no value", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Fatalf("%d request(s) sent for a refused credential", hits)
	}
}

// Fourth security review, #3, redirects: net/http copies the original
// headers to every redirect hop and drops Authorization only off the
// domain, so 127.0.0.1:A -> 127.0.0.1:B kept it, and a custom header follows
// any redirect. A hop off the approved origin now goes without the
// credential.
func TestWiredHTTPStep_RedirectOffApprovedOriginDropsCredential(t *testing.T) {
	for _, ref := range []*CredentialRef{
		{Type: "API_KEY"},
		{Type: "API_KEY", InjectAs: "header", HeaderName: "X-Api-Key"},
	} {
		t.Run(ref.InjectAs, func(t *testing.T) {
			t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
			db := openPolicyTestDB(t)
			defer db.Close()
			seedCrew(t, db, "crew_free", "free", "")
			seedCredential(t, db, "c1", "ws_test", "", "API_KEY", "ACTIVE", "vault-token-123", "2026-01-01T00:00:00Z")
			var mu sync.Mutex
			var leaked []string
			other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				for _, v := range r.Header {
					if strings.Contains(strings.Join(v, ","), "vault-token-123") {
						leaked = append(leaked, strings.Join(v, ","))
					}
				}
			}))
			defer other.Close()
			var gotFirst string
			approved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				gotFirst = r.Header.Get("Authorization") + r.Header.Get("X-Api-Key")
				mu.Unlock()
				http.Redirect(w, r, other.URL+"/landing", http.StatusFound)
			}))
			defer approved.Close()
			if _, err := db.Exec(`INSERT INTO routine_http_credential_approvals (pipeline_id, workspace_id, credential_id, credential_type, url_template, inject_as, header_name, approved_by, approved_at)
				VALUES ('p1', 'ws_test', 'c1', 'api_key', ?, ?, ?, 'admin-1', '2026-12-05T00:00:00Z')`, approved.URL, ref.InjectAs, ref.HeaderName); err != nil {
				t.Fatal(err)
			}
			exec := wiredHTTPExecutor(t, db)
			step := Step{ID: "call", Type: StepHTTP, HTTP: &HTTPStep{Method: "GET", URL: approved.URL, CredentialRef: ref}}
			in := RunInput{WorkspaceID: "ws_test", AuthorCrewID: "crew_free"}
			in.pipeline = &Pipeline{ID: "p1", WorkspaceID: "ws_test"}
			if _, _, _, err := exec.runHTTPStep(context.Background(), step, RenderContext{EgressTargets: []string{"127.0.0.1"}}, in); err != nil {
				t.Fatalf("runHTTPStep: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !strings.Contains(gotFirst, "vault-token-123") {
				t.Fatalf("approved origin got %q, want the credential", gotFirst)
			}
			if len(leaked) != 0 {
				t.Fatalf("redirect target off the approved origin received the credential: %q", leaked)
			}
		})
	}
}
