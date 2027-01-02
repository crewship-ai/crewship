package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

func TestCrewNetworkWriteAuthority(t *testing.T) {
	const domainPatch = `{"allowed_domains":["docs.example.org"]}`
	for _, tc := range []struct {
		name, role, body string
		want             int
	}{
		{"member with manage", "MEMBER", domainPatch, 403},
		{"revoked before write", "MANAGER", domainPatch, 403},
		{"grant for another crew", "MANAGER", domainPatch, 403},
		{"manager requests open", "MANAGER", `{"network_mode":"free"}`, 403},
		{"manager adds host", "MANAGER", domainPatch, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCrewManageHTTPFixture(t)
			execOrFatal(t, f.db, `UPDATE crews SET network_mode='restricted', allowed_domains=NULL WHERE id=?`, f.crew)
			execOrFatal(t, f.db, `UPDATE workspace_members SET role=? WHERE id=?`, tc.role, f.member)
			target := f.crew
			if tc.name == "grant for another crew" {
				execOrFatal(t, f.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('other',?,'Other','other')`, f.workspace)
				target = "other"
			}
			if rr := f.grant(t, []access.Right{{Kind: "crew", ID: target, Operation: "manage"}}, "trusted"); rr.Code != 200 {
				t.Fatal(rr.Code, rr.Body.String())
			}
			if tc.name == "revoked before write" {
				f.beforeBody = func() { execOrFatal(t, f.db, `DELETE FROM access_grants WHERE member_id=?`, f.member) }
			}
			rr := f.do(f.user, "PATCH", "/api/v1/crews/"+f.crew, tc.body)
			if rr.Code != tc.want {
				t.Fatal(rr.Code, rr.Body.String())
			}
			var mode, domains string
			if err := f.db.QueryRow(`SELECT network_mode,COALESCE(allowed_domains,'') FROM crews WHERE id=?`, f.crew).Scan(&mode, &domains); err != nil {
				t.Fatal(err)
			}
			wantDomains := ""
			if tc.want == 200 {
				wantDomains = `["docs.example.org"]`
			}
			if mode != "restricted" || domains != wantDomains {
				t.Fatalf("stored policy: %s %s", mode, domains)
			}
		})
	}
}

func TestCrewNetworkAddHostFromLog(t *testing.T) {
	f := newCrewManageHTTPFixture(t)
	path := "/api/v1/crews/" + f.crew
	execOrFatal(t, f.db, `UPDATE crews SET network_mode='restricted',allowed_domains='["first.example.org"]' WHERE id=?`, f.crew)
	if rr := f.grant(t, []access.Right{{Kind: "crew", ID: f.crew, Operation: "manage"}}, "trusted"); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	body := `{"add_allowed_domain":"new.example.org"}`
	if rr := f.do(f.user, "PATCH", path, body); rr.Code != 403 {
		t.Fatalf("member: %d %s", rr.Code, rr.Body.String())
	}
	execOrFatal(t, f.db, `UPDATE workspace_members SET role='MANAGER' WHERE id=?`, f.member)
	for range 2 {
		if rr := f.do(f.user, "PATCH", path, body); rr.Code != 200 {
			t.Fatalf("manager: %d %s", rr.Code, rr.Body.String())
		}
	}
	var desired, effective, state string
	var revision int
	if err := f.db.QueryRow(`SELECT allowed_domains,network_runtime_domains,network_apply_state,network_policy_revision FROM crews WHERE id=?`, f.crew).Scan(&desired, &effective, &state, &revision); err != nil {
		t.Fatal(err)
	}
	if desired != `["first.example.org","new.example.org"]` || effective != `["first.example.org"]` || state != "saved" || revision != 1 {
		t.Fatalf("desired=%s effective=%s state=%s revision=%d", desired, effective, state, revision)
	}
}

func TestCrewNetworkNarrowingImmediatelyReportsRecycleFailure(t *testing.T) {
	f := newCrewManageHTTPFixture(t)
	execOrFatal(t, f.db, `UPDATE crews SET network_mode='restricted',allowed_domains='["first.example.org"]' WHERE id=?`, f.crew)
	if rr := f.grant(t, []access.Right{{Kind: "crew", ID: f.crew, Operation: "manage"}}, "trusted"); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	rr := f.do(f.user, "PATCH", "/api/v1/crews/"+f.crew, `{"allowed_domains":[]}`)
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	var state string
	var empty, hasReason bool
	if err := f.db.QueryRow(`SELECT network_apply_state, allowed_domains IS NULL AND network_runtime_domains IS NULL,network_apply_error IS NOT NULL FROM crews WHERE id=?`, f.crew).Scan(&state, &empty, &hasReason); err != nil {
		t.Fatal(err)
	}
	if state != "apply_failed" || !empty || !hasReason {
		t.Fatalf("state=%s revoked=%t reason=%t", state, empty, hasReason)
	}
}

func TestCrewNetworkPrivateEndpointChanges(t *testing.T) {
	f := newCrewManageHTTPFixture(t)
	path := "/api/v1/crews/" + f.crew
	if rr := f.grant(t, []access.Right{{Kind: "crew", ID: f.crew, Operation: "manage"}}, "trusted"); rr.Code != 200 {
		t.Fatal(rr.Code)
	}
	execOrFatal(t, f.db, `UPDATE crews SET network_mode='restricted',allow_private_endpoints=1 WHERE id=?`, f.crew)
	if rr := f.do(f.user, "PATCH", path, `{"allow_private_endpoints":false}`); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if rr := f.do(f.user, "PATCH", path, `{"allow_private_endpoints":true}`); rr.Code != 403 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	var off, retry bool
	if err := f.db.QueryRow(`SELECT NOT allow_private_endpoints,network_recycle_required FROM crews WHERE id=?`, f.crew).Scan(&off, &retry); err != nil || !off || !retry {
		t.Fatalf("off=%t retry=%t err=%v", off, retry, err)
	}
}

func TestCrewNetworkAddHostWithUnchangedEnvironment(t *testing.T) {
	f := newCrewManageHTTPFixture(t)
	if rr := f.grant(t, []access.Right{{Kind: "crew", ID: f.crew, Operation: "manage"}}, "trusted"); rr.Code != 200 {
		t.Fatal(rr.Code)
	}
	execOrFatal(t, f.db, `UPDATE workspace_members SET role='MANAGER' WHERE id=?`, f.member)
	execOrFatal(t, f.db, `UPDATE crews SET network_mode='restricted',services_json=NULL WHERE id=?`, f.crew)
	rr := f.do(f.user, "PATCH", "/api/v1/crews/"+f.crew, `{"allowed_domains":["docs.example.org"],"services_json":"[]","allow_private_endpoints":false}`)
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	var state, domains string
	var retry bool
	if err := f.db.QueryRow(`SELECT network_apply_state,network_runtime_domains,network_recycle_required FROM crews WHERE id=?`, f.crew).Scan(&state, &domains, &retry); err != nil || state != "saved" || domains != "[]" || retry {
		t.Fatalf("state=%s effective=%s retry=%t err=%v", state, domains, retry, err)
	}
}

func TestCrewNetworkRequestApprovalAudit(t *testing.T) {
	for _, source := range []string{"chat", "inbox", "log", "api"} {
		t.Run(source, func(t *testing.T) {
			f := newCrewManageHTTPFixture(t)
			execOrFatal(t, f.db, `UPDATE crews SET network_mode='restricted', allowed_domains=NULL WHERE id=?`, f.crew)
			for _, host := range []string{"docs.example.org", "other.example.org"} {
				execOrFatal(t, f.db, `INSERT INTO crew_network_requests(id,crew_id,host,port,created_at,last_requested_at) VALUES(?,?,?,443,'now','now')`, host, f.crew, host)
			}
			if rr := f.grant(t, []access.Right{{Kind: "crew", ID: f.crew, Operation: "manage"}}, "trusted"); rr.Code != 200 {
				t.Fatal(rr.Code, rr.Body.String())
			}
			path, method, body := "/api/v1/crews/"+f.crew, "PATCH", `{"add_allowed_domain":"docs.example.org","network_change_source":"`+source+`"}`
			if source == "chat" || source == "inbox" {
				path += "/network-requests/docs.example.org/approve"
				method = "POST"
				body = `{"source":"` + source + `"}`
			}
			if rr := f.do(f.user, method, path, body); rr.Code != 403 {
				t.Fatal(rr.Code, rr.Body.String())
			}
			execOrFatal(t, f.db, `UPDATE workspace_members SET role='MANAGER' WHERE id=?`, f.member)
			if rr := f.do(f.user, method, path, body); rr.Code != 200 {
				t.Fatal(rr.Code, rr.Body.String())
			}
			endpoint := "crew_settings"
			if method == "POST" {
				endpoint = "request_approval"
			}
			var count int
			if err := f.db.QueryRow(`SELECT count(*) FROM crew_network_requests WHERE (host='docs.example.org' AND approved_by=? AND approved_role='MANAGER' AND approved_grant IS NOT NULL AND approved_source=? AND client_reported_surface=? AND state='pending_idle') OR (host='other.example.org' AND state='pending_approval' AND approved_by IS NULL)`, f.user, endpoint, source).Scan(&count); err != nil || count != 2 {
				t.Fatalf("matched %d rows: %v", count, err)
			}
		})
	}
}

type internalServiceNetwork struct{ egressFakeProvider }

func (internalServiceNetwork) ServiceNetworkInternal(context.Context, string, string) bool {
	return true
}

func TestCrewServiceNetworkAuthority(t *testing.T) {
	const service = `[{"name":"db","image":"db:1"}]`
	for _, tc := range []struct {
		name, role, method, before, after string
		internal, revoke                  bool
		want                              int
	}{
		{"manager create", "MANAGER", "POST", "", service, false, false, 403},
		{"owner create", "OWNER", "POST", "", service, false, false, 201},
		{"manager create internal", "MANAGER", "POST", "", service, true, false, 201},
		{"member with manage adds", "MEMBER", "PATCH", "", service, false, false, 403},
		{"manager changes image", "MANAGER", "PATCH", service, `[{"name":"db","image":"db:2"}]`, false, false, 403},
		{"manager changes command via PUT", "MANAGER", "PUT", service, `[{"name":"db","image":"db:1","command":["serve"]}]`, false, false, 403},
		{"manager changes environment", "MANAGER", "PATCH", service, `[{"name":"db","image":"db:1","env":{"LANG":"C"}}]`, false, false, 403},
		{"manager changes health command", "MANAGER", "PATCH", service, `[{"name":"db","image":"db:1","healthcheck":{"test":["CMD","probe"]}}]`, false, false, 403},
		{"manager changes command on internal network", "MANAGER", "PATCH", service, `[{"name":"db","image":"db:1","command":["serve"]}]`, true, false, 200},
		{"admin changes env", "ADMIN", "PATCH", service, `[{"name":"db","image":"db:1","env":{"LANG":"C"}}]`, false, false, 200},
		{"manager unchanged", "MANAGER", "PATCH", service, `[{"image":"db:1", "name":"db"}]`, false, false, 200},
		{"manager removes service", "MANAGER", "PATCH", service, "[]", false, false, 200},
		{"manager sets quota", "MANAGER", "PATCH", service, `[{"name":"db","image":"db:1","quota_enforced":true}]`, false, false, 200},
		{"demoted during patch", "ADMIN", "PATCH", service, `[{"name":"db","image":"db:1","ports":["80/tcp"]}]`, false, true, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts []RouterOption
			if tc.internal {
				opts = append(opts, WithKeeperContainer(internalServiceNetwork{}))
			}
			f := newCrewManageHTTPFixture(t, opts...)
			path := "/api/v1/crews"
			body := map[string]string{"services_json": tc.after}
			if tc.method != "POST" {
				if rr := f.grant(t, []access.Right{{Kind: "crew", ID: f.crew, Operation: "manage"}}, "trusted"); rr.Code != 200 {
					t.Fatal(rr.Code, rr.Body.String())
				}
				path += "/" + f.crew
				execOrFatal(t, f.db, `UPDATE crews SET services_json=? WHERE id=?`, tc.before, f.crew)
			} else {
				body["slug"], body["name"] = "new-service", "New service"
			}
			execOrFatal(t, f.db, `UPDATE workspace_members SET role=? WHERE id=?`, tc.role, f.member)
			if tc.revoke {
				execOrFatal(t, f.db, `CREATE TRIGGER demote_after_service_write AFTER UPDATE OF services_json ON crews BEGIN UPDATE workspace_members SET role='MANAGER' WHERE role='ADMIN'; END`)
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			actor := f.user
			if tc.role == "OWNER" {
				actor = f.owner
			}
			rr := f.do(actor, tc.method, path, string(raw))
			if rr.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rr.Code, tc.want, rr.Body.String())
			}
			if rr.Code == 403 {
				if tc.method == "POST" {
					var count int
					if err := f.db.QueryRow(`SELECT count(*) FROM crews WHERE slug='new-service'`).Scan(&count); err != nil || count != 0 {
						t.Fatalf("denied creation: count %d err %v", count, err)
					}
				} else {
					var saved string
					if err := f.db.QueryRow(`SELECT services_json FROM crews WHERE id=?`, f.crew).Scan(&saved); err != nil || saved != tc.before {
						t.Fatalf("denied service mutation changed stored settings: %v", err)
					}
				}
			}
		})
	}
}

type unchangedServiceNetwork struct{ egressFakeProvider }

func (unchangedServiceNetwork) ServiceNetworkUnchangedOnRename(context.Context, string, string, string) bool {
	return true
}

func TestCrewRenameServiceNetworkAuthority(t *testing.T) {
	const service = `[{"name":"db","image":"db:1"}]`
	for _, tc := range []struct {
		name, services string
		container      provider.ContainerProvider
		remove         bool
		want           int
	}{
		{"unknown topology", service, nil, false, 403},
		{"outbound topology change", service, egressFakeProvider{}, false, 403},
		{"internal destination", service, internalServiceNetwork{}, false, 200},
		{"unchanged attachment", service, unchangedServiceNetwork{}, false, 200},
		{"no services", "[]", nil, false, 200},
		{"remove services while renaming", service, nil, true, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCrewManageHTTPFixture(t, WithKeeperContainer(tc.container))
			execOrFatal(t, f.db, `UPDATE crews SET slug='old-crew',services_json=? WHERE id=?`, tc.services, f.crew)
			if rr := f.grant(t, []access.Right{{Kind: "crew", ID: f.crew, Operation: "manage"}}, "trusted"); rr.Code != 200 {
				t.Fatal(rr.Code, rr.Body.String())
			}
			body := `{"slug":"new-crew"}`
			if tc.remove {
				body = `{"slug":"new-crew","services_json":"[]"}`
			}
			rr := f.do(f.user, "PATCH", "/api/v1/crews/"+f.crew, body)
			if rr.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rr.Code, tc.want, rr.Body.String())
			}
			if rr.Code == 403 {
				var slug, stored string
				if err := f.db.QueryRow(`SELECT slug,services_json FROM crews WHERE id=?`, f.crew).Scan(&slug, &stored); err != nil || slug != "old-crew" || stored != tc.services {
					t.Fatalf("denied rename changed persistent settings: %v", err)
				}
			}
		})
	}
}

// Removing a host that was approved but is still waiting for idle takes
// nothing away from the live runtime, so the crew keeps running.
func TestCrewNetworkRemovingPendingHostKeepsRuntime(t *testing.T) {
	f := newCrewManageHTTPFixture(t)
	execOrFatal(t, f.db, `UPDATE crews SET network_mode='restricted',allowed_domains='["first.example.org","new.example.org"]',
		network_runtime_domains='["first.example.org"]',network_apply_state='pending_idle',network_policy_revision=4 WHERE id=?`, f.crew)
	if rr := f.grant(t, []access.Right{{Kind: "crew", ID: f.crew, Operation: "manage"}}, "trusted"); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	rr := f.do(f.user, "PATCH", "/api/v1/crews/"+f.crew, `{"allowed_domains":["first.example.org"]}`)
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	var effective, state string
	var recycle bool
	if err := f.db.QueryRow(`SELECT network_runtime_domains,network_apply_state,network_recycle_required FROM crews WHERE id=?`, f.crew).Scan(&effective, &state, &recycle); err != nil {
		t.Fatal(err)
	}
	if recycle || effective != `["first.example.org"]` || state != "saved" {
		t.Fatalf("recycle=%t effective=%s state=%s; removing a pending host must not stop the crew", recycle, effective, state)
	}
	// Removing a host the runtime does serve still stops it at once.
	if rr := f.do(f.user, "PATCH", "/api/v1/crews/"+f.crew, `{"allowed_domains":[]}`); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if err := f.db.QueryRow(`SELECT network_recycle_required FROM crews WHERE id=?`, f.crew).Scan(&recycle); err != nil || !recycle {
		t.Fatalf("live removal did not ask for a runtime stop: %v", err)
	}
}

// Adding a host while a revocation is still unconfirmed keeps the failure in view.
func TestCrewNetworkDeferredAddKeepsFailedRevocationVisible(t *testing.T) {
	f := newCrewManageHTTPFixture(t)
	execOrFatal(t, f.db, `UPDATE crews SET network_mode='restricted',allowed_domains='["first.example.org"]',network_recycle_required=1,
		network_apply_state='apply_failed',network_apply_error='Could not confirm runtime stop',network_policy_revision=2 WHERE id=?`, f.crew)
	execOrFatal(t, f.db, `UPDATE workspace_members SET role='MANAGER' WHERE id=?`, f.member)
	if rr := f.grant(t, []access.Right{{Kind: "crew", ID: f.crew, Operation: "manage"}}, "trusted"); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	if rr := f.do(f.user, "PATCH", "/api/v1/crews/"+f.crew, `{"add_allowed_domain":"new.example.org"}`); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	var state string
	var reason sql.NullString
	if err := f.db.QueryRow(`SELECT network_apply_state,network_apply_error FROM crews WHERE id=?`, f.crew).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != "apply_failed" || !reason.Valid {
		t.Fatalf("state=%s reason=%v; an unconfirmed revocation was hidden", state, reason)
	}
}

// The approver's queue says how often the agent asked and, once approved, by whom.
func TestCrewNetworkRequestCardDetails(t *testing.T) {
	f := newCrewManageHTTPFixture(t)
	execOrFatal(t, f.db, `UPDATE crews SET network_mode='restricted', allowed_domains=NULL WHERE id=?`, f.crew)
	execOrFatal(t, f.db, `UPDATE users SET full_name='Olga Owner' WHERE id=?`, f.owner)
	execOrFatal(t, f.db, `INSERT INTO crew_network_requests(id,crew_id,host,port,attempts,created_at,last_requested_at) VALUES('waiting',?,'api.example.org',443,3,'2026-12-06T10:00:00Z','2026-12-06T10:12:00Z')`, f.crew)
	execOrFatal(t, f.db, `INSERT INTO crew_network_requests(id,crew_id,host,port,state,created_at,last_requested_at,approved_by,approved_at) VALUES('done',?,'docs.example.org',443,'active','2026-12-06T09:00:00Z','2026-12-06T09:00:00Z',?,'2026-12-06T09:05:00Z')`, f.crew, f.owner)
	rr := f.do(f.owner, "GET", "/api/v1/network-requests", "")
	if rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body.String())
	}
	var cards []networkRequestCard
	if err := json.Unmarshal(rr.Body.Bytes(), &cards); err != nil {
		t.Fatal(err)
	}
	byID := map[string]networkRequestCard{}
	for _, c := range cards {
		byID[c.ID] = c
	}
	w, d := byID["waiting"], byID["done"]
	if w.Attempts != 3 || w.CreatedAt != "2026-12-06T10:00:00Z" || w.LastAt != "2026-12-06T10:12:00Z" || !w.CanApprove || w.ApprovedAt != "" {
		t.Fatalf("waiting card: %+v", w)
	}
	if d.ApprovedBy != "Olga Owner" || d.ApprovedAt != "2026-12-06T09:05:00Z" || d.CanApprove {
		t.Fatalf("approved card: %+v", d)
	}
}

// An agent probing many hosts cannot flood the approvers' queue, but a host
// that already waits keeps counting its attempts.
func TestCrewNetworkRequestQueueIsBounded(t *testing.T) {
	f := newCrewManageHTTPFixture(t)
	recent := tsformat.Format(time.Now().Add(-time.Hour))
	for i := range maxOpenNetworkRequests {
		execOrFatal(t, f.db, `INSERT INTO crew_network_requests(id,crew_id,host,port,created_at,last_requested_at) VALUES(?,?,?,443,?,?)`, fmt.Sprintf("r%d", i), f.crew, fmt.Sprintf("h%d.example.org", i), recent, recent)
	}
	record := func(host string) (string, error) {
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		id, err := recordCrewNetworkRequest(t.Context(), tx, f.workspace, f.crew, host, 443, nil)
		if err == nil {
			err = tx.Commit()
		}
		return id, err
	}
	if _, err := record("new.example.org"); !errors.Is(err, errNetworkRequestLimit) {
		t.Fatalf("new host past the limit: %v", err)
	}
	if id, err := record("h7.example.org"); err != nil || id != "r7" {
		t.Fatalf("waiting host: %q %v", id, err)
	}
	var attempts int
	if err := f.db.QueryRow(`SELECT attempts FROM crew_network_requests WHERE id='r7'`).Scan(&attempts); err != nil || attempts != 2 {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
	// Requests nobody approved stop counting a day after their last attempt.
	stale := tsformat.Format(time.Now().Add(-openNetworkRequestWindow - time.Hour))
	execOrFatal(t, f.db, `UPDATE crew_network_requests SET last_requested_at=? WHERE id='r3'`, stale)
	if id, err := record("new.example.org"); err != nil || id == "" {
		t.Fatalf("new host after a request went stale: %q %v", id, err)
	}
}

func TestCLITelemetryHostsRaiseNoRequest(t *testing.T) {
	for host, want := range map[string]bool{
		"statsig.anthropic.com":              true,
		"http-intake.logs.us5.datadoghq.com": false, "o1.ingest.us.sentry.io": false, "api.statsig.com": false,
		"api.datadoghq.com": false, "example.com": false, "sentry.io": false, "evilstatsig.anthropic.com": false, "statsig.anthropic.com.example.org": false,
	} {
		if got := isCLITelemetryHost(host); got != want {
			t.Errorf("%s: %v, want %v", host, got, want)
		}
	}
}

func TestRunNetworkRequestForHostMatchesTheSiteOfARefusedHost(t *testing.T) {
	f := newCrewManageHTTPFixture(t)
	now := tsformat.Format(time.Now())
	for _, r := range []struct{ id, host, run string }{
		{"www", "www.wikipedia.org", "run-1"},
		{"api", "api.example.com", "run-1"},
		{"exact", "example.com", "run-1"},
		{"other", "docs.python.org", "run-2"},
	} {
		execOrFatal(t, f.db, `INSERT INTO crew_network_requests(id,crew_id,host,port,created_at,last_requested_at) VALUES(?,?,?,443,?,?)`, r.id, f.crew, r.host, now, now)
		execOrFatal(t, f.db, `INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id) VALUES(?,?,'chat','agent')`, r.id, r.run)
	}
	find := func(host string) string {
		tx, err := f.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		id, err := runNetworkRequestForHost(t.Context(), tx, f.crew, "run-1", "agent", host)
		if errors.Is(err, sql.ErrNoRows) {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	for host, want := range map[string]string{
		"www.wikipedia.org": "www",   // exact
		"wikipedia.org":     "www",   // the site of the refused host
		"example.com":       "exact", // exact wins over its subdomain api.example.com
		"api.example.com":   "api",
		"python.org":        "", // refused only in another run
		"ikipedia.org":      "", // a suffix, not a domain
		"org":               "", // a bare top-level name is not a site
	} {
		if got := find(host); got != want {
			t.Errorf("%s: %q, want %q", host, got, want)
		}
	}
}
