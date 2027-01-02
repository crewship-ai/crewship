package pipeline

// http_egress_credentials_test.go — pins the PRODUCTION enforcement of
// the http-step security perimeter that the DSL has always promised:
//
//   - egress_targets (routine layer) — declared allowlist enforced at
//     run time, empty list = unrestricted (the backward-compat
//     contract every pre-existing http routine relies on);
//   - crew network policy (crew/workspace layer) — the same
//     crews.network_mode / allowed_domains dial the sidecar proxy
//     enforces for agent_run egress, now applied to direct http steps;
//   - credential_ref — resolved from the workspace vault by TYPE and
//     injected into the outbound request, never anywhere else.
//
// The wired tests build their executor through NewWiredExecutor — the
// ONE production construction path — so they fail if the factory ever
// stops installing the gate/resolver (the exact "validated in the DSL,
// enforced by nobody" gap this file closes).

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// testEncryptionKey matches the convention in runner_llm_test.go.
// Not a real secret — a fixed hex pattern for the test cipher.
const testEncryptionKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" // gitleaks:allow

// openPolicyTestDB layers the crew network-policy columns (migration
// v18) + the credentials table (the two production sources the egress
// gate and credential resolver read) on top of the pipeline store
// schema, whose bare crews FK-target table lacks them. Column subset
// mirrors migrate_consts_v01_init.go + migrate_consts_v16_v25.go.
func openPolicyTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db := openStoreTestDB(t)
	if _, err := db.ExecContext(context.Background(), `
ALTER TABLE crews ADD COLUMN deleted_at TEXT;
ALTER TABLE crews ADD COLUMN network_mode TEXT NOT NULL DEFAULT 'free';
ALTER TABLE crews ADD COLUMN allowed_domains TEXT;
ALTER TABLE crews ADD COLUMN network_runtime_domains TEXT;
CREATE TABLE IF NOT EXISTS credentials (
	id TEXT PRIMARY KEY,
	workspace_id TEXT NOT NULL,
	crew_id TEXT,
	scope TEXT NOT NULL DEFAULT 'WORKSPACE',
	name TEXT NOT NULL,
	encrypted_value TEXT NOT NULL,
	type TEXT NOT NULL DEFAULT 'SECRET',
	provider TEXT NOT NULL DEFAULT 'NONE',
	status TEXT NOT NULL DEFAULT 'ACTIVE',
	deleted_at TEXT,
	allowed_hosts TEXT,
	sensitivity TEXT NOT NULL DEFAULT 'STANDARD',
	handle_only INTEGER NOT NULL DEFAULT 0,
	agent_delivery TEXT,
	created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE credential_crews (credential_id TEXT NOT NULL, crew_id TEXT NOT NULL, PRIMARY KEY (credential_id, crew_id));
CREATE TABLE routine_http_credential_approvals (pipeline_id TEXT NOT NULL, workspace_id TEXT NOT NULL,
	credential_id TEXT NOT NULL DEFAULT '', credential_type TEXT NOT NULL, url_template TEXT NOT NULL,
	inject_as TEXT NOT NULL DEFAULT '', header_name TEXT NOT NULL DEFAULT '', query_name TEXT NOT NULL DEFAULT '',
	step_id TEXT, definition_hash TEXT, approved_by TEXT NOT NULL, approved_at TEXT NOT NULL,
	PRIMARY KEY (pipeline_id, credential_id, credential_type, url_template, inject_as, header_name, query_name));`); err != nil {
		_ = db.Close()
		t.Fatalf("policy schema: %v", err)
	}
	return db
}

// approveRoutineStep records an OWNER/ADMIN approval of routine pipelineID's
// http step sending credential credentialID (type API_KEY, bearer) to url.
func approveRoutineStep(t *testing.T, db *sql.DB, pipelineID, credentialID, url string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO routine_http_credential_approvals (pipeline_id, workspace_id, credential_id, credential_type, url_template, approved_by, approved_at)
		VALUES (?, 'ws_test', ?, 'api_key', ?, 'admin-1', '2026-12-05T00:00:00Z')`, pipelineID, credentialID, url); err != nil {
		t.Fatal(err)
	}
}

func seedCrew(t *testing.T, db *sql.DB, id, mode, domainsJSON string) {
	t.Helper()
	var domains any
	if domainsJSON != "" {
		domains = domainsJSON
	}
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO crews (id, workspace_id, network_mode, allowed_domains) VALUES (?, 'ws_test', ?, ?)`,
		id, mode, domains); err != nil {
		t.Fatalf("seed crew: %v", err)
	}
}

func seedCredential(t *testing.T, db *sql.DB, id, wsID, crewID, credType, status, plainValue, createdAt string) {
	t.Helper()
	enc, err := encryption.Encrypt(plainValue)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	var crew any
	if crewID != "" {
		crew = crewID
		if _, err := db.ExecContext(context.Background(), `INSERT OR IGNORE INTO crews (id, workspace_id) VALUES (?, ?)`, crewID, wsID); err != nil {
			t.Fatalf("seed credential crew: %v", err)
		}
	}
	scope := "WORKSPACE"
	if crewID != "" {
		scope = "CREW"
	}
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO credentials (id, workspace_id, crew_id, scope, name, encrypted_value, type, status, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, wsID, crew, scope, id, enc, credType, status, createdAt); err != nil {
		t.Fatalf("seed credential: %v", err)
	}
	if crewID != "" {
		if _, err := db.ExecContext(context.Background(), `INSERT INTO credential_crews (credential_id, crew_id) VALUES (?, ?)`, id, crewID); err != nil {
			t.Fatalf("seed credential link: %v", err)
		}
	}
}

// seedCredentialWithProvider is seedCredential plus the provider column, which
// stopped being decorative when a provider began deciding how the stored value
// is SHAPED rather than just which brand icon renders next to it.
func seedCredentialWithProvider(t *testing.T, db *sql.DB, id, wsID, crewID, credType, provider, status, plainValue, createdAt string) {
	t.Helper()
	enc, err := encryption.Encrypt(plainValue)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	var crew any
	if crewID != "" {
		crew = crewID
		if _, err := db.ExecContext(context.Background(), `INSERT OR IGNORE INTO crews (id, workspace_id) VALUES (?, ?)`, crewID, wsID); err != nil {
			t.Fatalf("seed credential crew: %v", err)
		}
	}
	scope := "WORKSPACE"
	if crewID != "" {
		scope = "CREW"
	}
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO credentials (id, workspace_id, crew_id, scope, name, encrypted_value, type, provider, status, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, wsID, crew, scope, id, enc, credType, provider, status, createdAt); err != nil {
		t.Fatalf("seed credential: %v", err)
	}
	if crewID != "" {
		if _, err := db.ExecContext(context.Background(), `INSERT INTO credential_crews (credential_id, crew_id) VALUES (?, ?)`, id, crewID); err != nil {
			t.Fatalf("seed credential link: %v", err)
		}
	}
}

// wiredHTTPExecutor builds an executor exactly the way production does
// (NewWiredExecutor with a DB) and opens the private-HTTP test hatch so
// httptest servers on 127.0.0.1 are reachable. The hatch bypasses ONLY
// the SSRF guards — the crew gate and routine egress_targets layers
// stay live, which is precisely what these tests exercise.
func wiredHTTPExecutor(t *testing.T, db *sql.DB) *Executor {
	t.Helper()
	exec := NewWiredExecutor(ExecutorDeps{
		Store:    NewStore(db),
		Resolver: NewResolver(db),
		Runner:   nil,
		DB:       db,
	})
	exec.SetAllowPrivateHTTPForTesting(true)
	return exec
}

// ---------------------------------------------------------------------------
// Crew network policy gate — unit semantics.
// ---------------------------------------------------------------------------

func TestCrewNetworkPolicyGate_Semantics(t *testing.T) {
	db := openPolicyTestDB(t)
	defer db.Close()
	seedCrew(t, db, "crew_free", "free", "")
	seedCrew(t, db, "crew_free_domains", "free", `["partner.example.com"]`)
	seedCrew(t, db, "crew_restricted", "restricted", `["api.partner.com","127.0.0.1"]`)
	seedCrew(t, db, "crew_restricted_bare", "restricted", "")
	seedCrew(t, db, "crew_weird", "yolo", "")
	seedCrew(t, db, "crew_badjson", "restricted", `{not json`)

	gate := NewCrewNetworkPolicyGate(db)
	ctx := context.Background()

	cases := []struct {
		name  string
		crew  string
		host  string
		scope RunScope // WorkspaceID/AuthorCrewID filled in below from crew
		allow bool
	}{
		{"no crew in scope allows", "", "evil.example.com", RunScope{}, true},
		{"missing crew row allows (v18 default free)", "crew_ghost", "evil.example.com", RunScope{}, true},
		// #1416 item 3: 'free' mode no longer allows an arbitrary public
		// host once the crew-policy layer is asked (RunScope's zero-value
		// RoutineDeclaresEgress means "nothing declared") — it now holds to
		// egressallow.DefaultAllowedDomains, the same floor 'restricted'
		// mode enforces before any operator-curated allowed_domains.
		{"free mode + undeclared: arbitrary host now blocked (SSRF floor)", "crew_free", "evil.example.com", RunScope{}, false},
		{"free mode + undeclared: sidecar default domain still allowed", "crew_free", "api.anthropic.com", RunScope{}, true},
		{"free mode + routine declares egress_targets: floor bypassed", "crew_free", "evil.example.com", RunScope{RoutineDeclaresEgress: true}, true},
		// #1416 item 1: a webhook-triggered run is held to 'restricted'
		// regardless of the crew's own mode — the crew's own allowed_domains
		// (if any) still apply, on top of the shared defaults.
		{"webhook-triggered forces restricted floor on a free crew", "crew_free", "evil.example.com", RunScope{WebhookTriggered: true}, false},
		{"webhook-triggered still honours the crew's own allowed_domains", "crew_free_domains", "partner.example.com", RunScope{WebhookTriggered: true}, true},
		{"restricted allows listed host", "crew_restricted", "api.partner.com", RunScope{}, true},
		{"restricted strips port before match", "crew_restricted", "127.0.0.1:8443", RunScope{}, true},
		{"restricted is case-insensitive", "crew_restricted", "API.PARTNER.COM", RunScope{}, true},
		{"restricted blocks unlisted host", "crew_restricted", "evil.example.com", RunScope{}, false},
		{"restricted is exact-match (no subdomains, sidecar parity)", "crew_restricted", "sub.api.partner.com", RunScope{}, false},
		{"restricted keeps sidecar default LLM domains", "crew_restricted_bare", "api.anthropic.com", RunScope{}, true},
		{"restricted with no crew domains blocks the rest", "crew_restricted_bare", "api.partner.com", RunScope{}, false},
		{"unknown mode fails closed", "crew_weird", "api.partner.com", RunScope{}, false},
		{"malformed allowed_domains fails closed", "crew_badjson", "api.anthropic.com", RunScope{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			scope := c.scope
			scope.WorkspaceID = "ws_test"
			scope.AuthorCrewID = c.crew
			err := gate(ctx, scope, c.host)
			if c.allow && err != nil {
				t.Errorf("gate(%q, %q) = %v, want allow", c.crew, c.host, err)
			}
			if !c.allow && err == nil {
				t.Errorf("gate(%q, %q) allowed, want block", c.crew, c.host)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Vault credential resolver — unit semantics.
// ---------------------------------------------------------------------------

func TestVaultCredentialResolver_Semantics(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
	db := openPolicyTestDB(t)
	defer db.Close()

	seedCredential(t, db, "cred_ws", "ws_test", "", "API_KEY", "ACTIVE", "ws-shared-token", "2026-01-01T00:00:00Z")
	seedCredential(t, db, "cred_crew", "ws_test", "crew_a", "API_KEY", "ACTIVE", "crew-a-token", "2026-01-02T00:00:00Z")
	seedCredential(t, db, "cred_other_crew", "ws_test", "crew_b", "GENERIC_SECRET", "ACTIVE", "crew-b-secret", "2026-01-03T00:00:00Z")
	seedCredential(t, db, "cred_pending", "ws_test", "", "SSH_KEY", "PENDING", "placeholder", "2026-01-04T00:00:00Z")
	seedCredential(t, db, "cred_foreign_ws", "ws_other", "", "CLI_TOKEN", "ACTIVE", "foreign-token", "2026-01-05T00:00:00Z")
	seedCredential(t, db, "cred_rotated_old", "ws_test", "", "SECRET", "ACTIVE", "old-secret", "2026-01-01T00:00:00Z")
	seedCredential(t, db, "cred_rotated_new", "ws_test", "", "SECRET", "ACTIVE", "new-secret", "2026-02-01T00:00:00Z")

	resolve := NewVaultCredentialResolver(db)
	ctx := context.Background()
	wsScope := RunScope{WorkspaceID: "ws_test"}
	crewAScope := RunScope{WorkspaceID: "ws_test", AuthorCrewID: "crew_a"}

	t.Run("resolves and decrypts by type", func(t *testing.T) {
		got, err := resolve(ctx, wsScope, "API_KEY")
		if err != nil || got != "ws-shared-token" {
			t.Errorf("got (%q, %v), want ws-shared-token", got, err)
		}
	})
	t.Run("type match is case-insensitive", func(t *testing.T) {
		got, err := resolve(ctx, wsScope, "api_key")
		if err != nil || got != "ws-shared-token" {
			t.Errorf("got (%q, %v), want ws-shared-token", got, err)
		}
	})
	t.Run("author-crew credential wins over workspace-shared", func(t *testing.T) {
		got, err := resolve(ctx, crewAScope, "API_KEY")
		if err != nil || got != "crew-a-token" {
			t.Errorf("got (%q, %v), want crew-a-token", got, err)
		}
	})
	t.Run("another crew's pinned credential is invisible", func(t *testing.T) {
		if got, err := resolve(ctx, crewAScope, "GENERIC_SECRET"); err == nil {
			t.Errorf("crew_b's credential leaked to crew_a scope: %q", got)
		}
	})
	t.Run("PENDING rows never resolve", func(t *testing.T) {
		if got, err := resolve(ctx, wsScope, "SSH_KEY"); err == nil {
			t.Errorf("PENDING placeholder resolved: %q", got)
		}
	})
	t.Run("workspace isolation", func(t *testing.T) {
		if got, err := resolve(ctx, wsScope, "CLI_TOKEN"); err == nil {
			t.Errorf("foreign workspace credential leaked: %q", got)
		}
	})
	t.Run("newest active row wins (rotation)", func(t *testing.T) {
		got, err := resolve(ctx, wsScope, "SECRET")
		if err != nil || got != "new-secret" {
			t.Errorf("got (%q, %v), want new-secret (rotated key must win)", got, err)
		}
	})
	t.Run("no match is an error, not empty success", func(t *testing.T) {
		if _, err := resolve(ctx, wsScope, "CERTIFICATE"); err == nil {
			t.Error("expected error for unmatched type")
		}
	})
	t.Run("missing workspace scope is an error", func(t *testing.T) {
		if _, err := resolve(ctx, RunScope{}, "API_KEY"); err == nil {
			t.Error("expected error for empty workspace scope")
		}
	})
}

func TestVaultCredentialResolver_MultiCrewLinksAndProbeAgree(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
	db := openPolicyTestDB(t)
	defer db.Close()
	seedCredential(t, db, "multi", "ws_test", "crew_a", "API_KEY", "ACTIVE", "shared-crew-secret", "2026-01-02T00:00:00Z")
	seedCredential(t, db, "fallback", "ws_test", "", "API_KEY", "ACTIVE", "workspace-secret", "2026-01-01T00:00:00Z")
	for _, crew := range []string{"crew_b", "crew_c"} {
		if _, err := db.Exec(`INSERT OR IGNORE INTO crews (id, workspace_id) VALUES (?, 'ws_test')`, crew); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO credential_crews (credential_id, crew_id) VALUES ('multi', 'crew_b')`); err != nil {
		t.Fatal(err)
	}
	resolve, probe := NewVaultCredentialResolver(db), NewVaultCredentialProbe(db)
	selectID := NewVaultCredentialIDResolver(db)
	check := func(crew, want string) {
		t.Helper()
		scope := RunScope{WorkspaceID: "ws_test", AuthorCrewID: crew}
		got, err := resolve(context.Background(), scope, "API_KEY")
		if err != nil || got != want {
			t.Fatalf("crew %s: got %q, %v; want %q", crew, got, err, want)
		}
		ok, err := probe(context.Background(), scope, "API_KEY")
		if err != nil || !ok {
			t.Fatalf("crew %s: probe %v, %v", crew, ok, err)
		}
		id, err := selectID(context.Background(), scope, "API_KEY")
		wantID := "fallback"
		if want == "shared-crew-secret" {
			wantID = "multi"
		}
		if err != nil || id != wantID {
			t.Fatalf("crew %s: selected ID %q, %v; want %q", crew, id, err, wantID)
		}
	}
	check("crew_a", "shared-crew-secret")
	check("crew_b", "shared-crew-secret")
	check("crew_c", "workspace-secret")
	if _, err := db.Exec(`DELETE FROM credential_crews WHERE credential_id = 'multi' AND crew_id = 'crew_a'`); err != nil {
		t.Fatal(err)
	}
	check("crew_a", "workspace-secret") // legacy crew_id alone grants nothing
	if _, err := db.Exec(`UPDATE crews SET deleted_at = '2026-01-01' WHERE id = 'crew_b'`); err != nil {
		t.Fatal(err)
	}
	check("crew_b", "workspace-secret")
	if _, err := db.Exec(`DELETE FROM credentials WHERE id = 'fallback'`); err != nil {
		t.Fatal(err)
	}
	for _, crew := range []string{"crew_a", "crew_b", "crew_c"} {
		scope := RunScope{WorkspaceID: "ws_test", AuthorCrewID: crew}
		if got, err := resolve(context.Background(), scope, "API_KEY"); err == nil {
			t.Errorf("crew %s resolved ungranted secret %q", crew, got)
		}
		if ok, err := probe(context.Background(), scope, "API_KEY"); err != nil || ok {
			t.Errorf("crew %s probe: %v, %v", crew, ok, err)
		}
		if id, err := selectID(context.Background(), scope, "API_KEY"); err != nil || id != "" {
			t.Errorf("crew %s selected ID: %q, %v", crew, id, err)
		}
	}
}

// An endpoint-backed credential is stored with type API_KEY, but its value is a
// {baseURL, apiKey, headers} object rather than a bare token. This resolver
// selects by type alone and hands what it finds straight to runHTTPStep's
// Authorization header, so the newest such row would have had the operator's
// gateway URL, custom headers and key posted to whatever third-party endpoint
// the routine dials — a credential the routine author never asked for, leaking
// through a field they cannot see.
//
// The correct answer is the next-newest row that IS a bare token, not the
// apiKey prised out of an object. Both are asserted, plus the probe: the
// resolver's own doc comment promises "declared credential resolves" means
// exactly "the runtime would inject it", and a probe still counting the skipped
// row would satisfy a credentials_required gate with a credential the step
// never receives.
func TestVaultCredentialResolver_SkipsEndpointBackedCredentials(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
	db := openPolicyTestDB(t)
	defer db.Close()

	const endpointObject = `{"baseURL":"https://gateway.acme.example/v1","apiKey":"gw-secret","headers":{"X-Org":"acme"}}`
	seedCredentialWithProvider(t, db, "cred_bare", "ws_test", "", "API_KEY", "OPENAI", "ACTIVE", "real-bare-token", "2026-01-01T00:00:00Z")
	// Newer, so ORDER BY created_at DESC would pick it.
	seedCredentialWithProvider(t, db, "cred_endpoint", "ws_test", "", "API_KEY", "OPENAI_COMPAT", "ACTIVE", endpointObject, "2026-02-01T00:00:00Z")

	resolve := NewVaultCredentialResolver(db)
	probe := NewVaultCredentialProbe(db)
	ctx := context.Background()
	wsScope := RunScope{WorkspaceID: "ws_test"}

	got, err := resolve(ctx, wsScope, "API_KEY")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if strings.Contains(got, "gateway.acme.example") || strings.Contains(got, "gw-secret") || strings.Contains(got, "X-Org") {
		t.Fatalf("the endpoint object was injected as a bearer token: %q", got)
	}
	if got != "real-bare-token" {
		t.Errorf("resolved %q, want real-bare-token — the newest row that actually is a bare token", got)
	}

	// A workspace whose ONLY API_KEY row is endpoint-backed has no bare token,
	// and both halves must agree on that.
	db2 := openPolicyTestDB(t)
	defer db2.Close()
	seedCredentialWithProvider(t, db2, "cred_only", "ws_test", "", "API_KEY", "OPENAI_COMPAT", "ACTIVE", endpointObject, "2026-02-01T00:00:00Z")
	if got, err := NewVaultCredentialResolver(db2)(ctx, wsScope, "API_KEY"); err == nil {
		t.Errorf("resolved %q from an endpoint-only workspace, want an error", got)
	}
	if avail, err := NewVaultCredentialProbe(db2)(ctx, wsScope, "API_KEY"); err != nil || avail {
		t.Errorf("probe = (%v, %v), want (false, nil) — the probe must not promise what the resolver skips", avail, err)
	}

	// And the ordinary case still reports available, so the filter has not
	// simply switched the probe off.
	if avail, err := probe(ctx, wsScope, "API_KEY"); err != nil || !avail {
		t.Errorf("probe = (%v, %v), want (true, nil)", avail, err)
	}
}

// ---------------------------------------------------------------------------
// Factory-wired, end-to-end http step behaviour.
// ---------------------------------------------------------------------------

// TestWiredHTTPStep_CrewPolicy_BlocksAndAllows drives runHTTPStep on a
// factory-built executor: a restricted authoring crew must block an
// http step to an unlisted host BEFORE any bytes leave the process,
// and allow a listed one.
func TestWiredHTTPStep_CrewPolicy_BlocksAndAllows(t *testing.T) {
	db := openPolicyTestDB(t)
	defer db.Close()
	seedCrew(t, db, "crew_locked", "restricted", `["api.partner.com"]`)
	seedCrew(t, db, "crew_open", "restricted", `["127.0.0.1"]`)
	exec := wiredHTTPExecutor(t, db)

	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	step := Step{ID: "call", Type: StepHTTP, HTTP: &HTTPStep{Method: "GET", URL: srv.URL}}

	// Blocked: crew_locked does not list 127.0.0.1.
	_, _, _, err := exec.runHTTPStep(context.Background(), step, RenderContext{},
		RunInput{WorkspaceID: "ws_test", AuthorCrewID: "crew_locked"})
	var blocked *EgressBlockedError
	if err == nil || !errors.As(err, &blocked) {
		t.Fatalf("restricted crew: expected EgressBlockedError, got %v", err)
	}
	if blocked.Rule != EgressRuleCrewNetworkPolicy || blocked.StepID != "call" {
		t.Errorf("blocked error fields: %+v", blocked)
	}
	if hits != 0 {
		t.Errorf("blocked request still reached the server (%d hits)", hits)
	}

	// Allowed: crew_open lists the httptest host.
	out, _, _, err := exec.runHTTPStep(context.Background(), step, RenderContext{},
		RunInput{WorkspaceID: "ws_test", AuthorCrewID: "crew_open"})
	if err != nil || out != "ok" {
		t.Fatalf("allowed crew: got (%q, %v), want ok", out, err)
	}
	if hits != 1 {
		t.Errorf("allowed request should hit the server exactly once, got %d", hits)
	}
}

// TestWiredHTTPStep_RoutineEgressTargets_Contract pins the ROUTINE layer
// end to end on a factory-built executor. It uses a 'restricted' crew that
// already allows the httptest host outright, so these assertions stay
// scoped to hostInEgressTargets' own back-compat contract (empty =
// unrestricted AT THIS LAYER) without being entangled with the crew-layer
// free-mode floor — that floor is pinned separately in
// TestWiredHTTPStep_FreeCrew_UndeclaredEgressRequiresDefaultAllowedDomains
// (#1416 item 3).
func TestWiredHTTPStep_RoutineEgressTargets_Contract(t *testing.T) {
	db := openPolicyTestDB(t)
	defer db.Close()
	seedCrew(t, db, "crew_open", "restricted", `["127.0.0.1"]`)
	exec := wiredHTTPExecutor(t, db)
	in := RunInput{WorkspaceID: "ws_test", AuthorCrewID: "crew_open"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	step := Step{ID: "call", Type: StepHTTP, HTTP: &HTTPStep{Method: "GET", URL: srv.URL}}

	t.Run("undeclared egress_targets stays unrestricted at the routine layer (back-compat)", func(t *testing.T) {
		out, _, _, err := exec.runHTTPStep(context.Background(), step, RenderContext{}, in)
		if err != nil || out != "ok" {
			t.Fatalf("got (%q, %v), want ok — empty egress_targets must not restrict", out, err)
		}
	})
	t.Run("declared list covering the host passes", func(t *testing.T) {
		out, _, _, err := exec.runHTTPStep(context.Background(), step,
			RenderContext{EgressTargets: []string{"127.0.0.1"}}, in)
		if err != nil || out != "ok" {
			t.Fatalf("got (%q, %v), want ok", out, err)
		}
	})
	t.Run("declared list not covering the host blocks with structured error", func(t *testing.T) {
		_, _, _, err := exec.runHTTPStep(context.Background(), step,
			RenderContext{EgressTargets: []string{"api.partner.com"}}, in)
		var blocked *EgressBlockedError
		if err == nil || !errors.As(err, &blocked) {
			t.Fatalf("expected EgressBlockedError, got %v", err)
		}
		if blocked.Rule != EgressRuleRoutineTargets || blocked.Host != "127.0.0.1" {
			t.Errorf("blocked error fields: %+v", blocked)
		}
		if !strings.Contains(err.Error(), "egress_targets") {
			t.Errorf("error should tell the operator which knob to turn: %v", err)
		}
	})
}

// TestWiredHTTPStep_FreeCrew_UndeclaredEgressRequiresDefaultAllowedDomains
// pins #1416 item 3 end to end through the wired (factory-built) executor:
// a routine on a 'free'-network crew that does NOT declare egress_targets
// can no longer reach an arbitrary public/loopback host — only
// egressallow.DefaultAllowedDomains — closing the SSRF gap a create-role
// member (or a webhook payload driving {{ inputs.url }}) previously had.
// Declaring egress_targets remains the escape hatch (bypasses the floor,
// per TestWiredHTTPStep_RoutineEgressTargets_Contract above).
func TestWiredHTTPStep_FreeCrew_UndeclaredEgressRequiresDefaultAllowedDomains(t *testing.T) {
	db := openPolicyTestDB(t)
	defer db.Close()
	seedCrew(t, db, "crew_free", "free", "")
	exec := wiredHTTPExecutor(t, db)
	in := RunInput{WorkspaceID: "ws_test", AuthorCrewID: "crew_free"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	step := Step{ID: "call", Type: StepHTTP, HTTP: &HTTPStep{Method: "GET", URL: srv.URL}}

	t.Run("undeclared egress_targets on a free crew is blocked (SSRF floor)", func(t *testing.T) {
		_, _, _, err := exec.runHTTPStep(context.Background(), step, RenderContext{}, in)
		var blocked *EgressBlockedError
		if err == nil || !errors.As(err, &blocked) {
			t.Fatalf("expected EgressBlockedError, got %v", err)
		}
		if blocked.Rule != EgressRuleCrewNetworkPolicy {
			t.Errorf("blocked error fields: %+v", blocked)
		}
	})
	t.Run("declaring egress_targets bypasses the free-mode floor", func(t *testing.T) {
		out, _, _, err := exec.runHTTPStep(context.Background(), step,
			RenderContext{EgressTargets: []string{"127.0.0.1"}}, in)
		if err != nil || out != "ok" {
			t.Fatalf("got (%q, %v), want ok — declared egress_targets should bypass the floor", out, err)
		}
	})
}

// TestWiredHTTPStep_CredentialInjection pins the vault → header path on
// a factory-built executor: declared credential_ref of a matching type
// injects the decrypted value; no declaration allows a public request;
// an explicit reference with no matching vault row blocks the request.
func TestWiredHTTPStep_CredentialInjection(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
	db := openPolicyTestDB(t)
	defer db.Close()
	seedCrew(t, db, "crew_free", "free", "")
	seedCredential(t, db, "cred_api", "ws_test", "", "API_KEY", "ACTIVE", "vault-token-123", "2026-01-01T00:00:00Z")
	exec := wiredHTTPExecutor(t, db)
	in := RunInput{WorkspaceID: "ws_test", AuthorCrewID: "crew_free"}

	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Run("declared credential_ref injects the vault value", func(t *testing.T) {
		step := Step{ID: "call", Type: StepHTTP, HTTP: &HTTPStep{
			Method: "GET", URL: srv.URL,
			CredentialRef: &CredentialRef{Type: "api_key"},
		}}
		// EgressTargets declares the httptest host so this credential-focused
		// test isn't tripped by the free-mode crew-layer floor (#1416 item
		// 3) — that floor is pinned separately in
		// TestWiredHTTPStep_FreeCrew_UndeclaredEgressRequiresDefaultAllowedDomains.
		if _, _, _, err := exec.runHTTPStep(context.Background(), step, RenderContext{EgressTargets: []string{"127.0.0.1"}}, in); err != nil {
			t.Fatalf("step: %v", err)
		}
		if seenAuth != "Bearer vault-token-123" {
			t.Errorf("Authorization = %q, want the decrypted vault credential", seenAuth)
		}
	})
	t.Run("no credential_ref leaves the request bare", func(t *testing.T) {
		step := Step{ID: "call", Type: StepHTTP, HTTP: &HTTPStep{Method: "GET", URL: srv.URL}}
		// EgressTargets declares the httptest host so this credential-focused
		// test isn't tripped by the free-mode crew-layer floor (#1416 item
		// 3) — that floor is pinned separately in
		// TestWiredHTTPStep_FreeCrew_UndeclaredEgressRequiresDefaultAllowedDomains.
		if _, _, _, err := exec.runHTTPStep(context.Background(), step, RenderContext{EgressTargets: []string{"127.0.0.1"}}, in); err != nil {
			t.Fatalf("step: %v", err)
		}
		if seenAuth != "" {
			t.Errorf("Authorization = %q, want empty (no credential declared)", seenAuth)
		}
	})
	t.Run("unmatched type blocks the request", func(t *testing.T) {
		step := Step{ID: "call", Type: StepHTTP, HTTP: &HTTPStep{
			Method: "GET", URL: srv.URL,
			CredentialRef: &CredentialRef{Type: "CERTIFICATE"},
		}}
		// EgressTargets declares the httptest host so this credential-focused
		// test isn't tripped by the free-mode crew-layer floor (#1416 item
		// 3) — that floor is pinned separately in
		// TestWiredHTTPStep_FreeCrew_UndeclaredEgressRequiresDefaultAllowedDomains.
		seenAuth = "no request"
		if _, _, _, err := exec.runHTTPStep(context.Background(), step, RenderContext{EgressTargets: []string{"127.0.0.1"}}, in); err == nil {
			t.Fatal("unresolved credential must block the request")
		}
		if seenAuth != "no request" {
			t.Errorf("Authorization = %q, want no request (no vault match)", seenAuth)
		}
	})
}
