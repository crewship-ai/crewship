package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const addressPath = "/api/v1/pages/matrix/artifact/address"

func setAddress(m *rbacMatrix, user, slug, name string, reassign bool) (int, map[string]any) {
	m.f.t.Helper()
	rr := m.do(user, "PUT", "/api/v1/pages/"+slug+"/artifact/address", fmt.Sprintf(`{"name":%q,"reassign":%t}`, name, reassign))
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		m.f.t.Fatalf("%s: %v %s", name, err, rr.Body)
	}
	return rr.Code, body
}

// openAddress names no workspace, as a browser does.
func openAddress(m *rbacMatrix, user, name string) (int, string) {
	rr := m.f.do(m.tokens[user], "GET", "/api/v1/artifact-addresses/"+name, "")
	return rr.Code, rr.Body.String()
}

func addressAudits(m *rbacMatrix, action string) int {
	m.f.t.Helper()
	var n int
	if err := m.f.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE action=? AND entity_type='page'`, action).Scan(&n); err != nil {
		m.f.t.Fatal(err)
	}
	return n
}

func secondApp(m *rbacMatrix, slug string) {
	m.f.t.Helper()
	mustExec(m.f.t, m.f.db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id='author'`)
	wantCode(m.f.t, m.do("author", "POST", "/api/v1/pages/artifacts", `{"slug":"`+slug+`","name":"Second",`+strings.TrimPrefix(rbacProjectBody(0, 1), "{")), 201, "second App")
}

func TestArtifactAddressOpensOnlyForReaders(t *testing.T) {
	m := newRBACMatrix(t, true)
	if code, body := setAddress(m, "author", "matrix", "sales-2026", false); code != 200 || body["url"] != "/artifacts/sales-2026" {
		t.Fatalf("set %d %v", code, body)
	}
	mustExec(t, m.f.db, `INSERT INTO users(id,email,full_name) VALUES('outsider','outsider@ex.com','outsider')`)
	m.tokens["outsider"] = mintTokenFor(t, m.f.db, "outsider", "addressoutsider00000000000000")

	want := fmt.Sprintf(`"page_id":%q`, m.page)
	before := m.audits("wsadmin")
	for _, user := range []string{"author", "reader", "commenter", "editor", "guest", "wsadmin", "wsowner"} {
		code, body := openAddress(m, user, "sales-2026")
		if code != 200 || !strings.Contains(body, want) || !strings.Contains(body, `"version":2`) || !strings.Contains(body, rbacWS) {
			t.Errorf("%s: %d %s", user, code, body)
		}
	}
	// What the address leads to opens too, also for an editor with a newer draft.
	for _, user := range []string{"author", "reader", "commenter", "editor", "guest"} {
		wantCode(t, m.do(user, "GET", "/api/v1/pages/@"+m.page+"/artifact?version=2", ""), 200, user+" opens the address")
	}
	// The read that follows is the one an administrator's audit records.
	if m.audits("wsadmin") != before {
		t.Error("looking an address up was recorded as a read")
	}
	_, missing := openAddress(m, "member", "no-such-name")
	for user, name := range map[string]string{"member": "sales-2026", "outsider": "sales-2026", "guest": "no-such-name"} {
		if code, body := openAddress(m, user, name); code != 404 || body != missing {
			t.Errorf("%s: %d %s, want the answer of a missing name %s", user, code, body, missing)
		}
	}
	// A revoked grant closes the address at once.
	wantCode(t, m.do("author", "DELETE", "/api/v1/pages/matrix/grants?subject_type=user&subject=guest", ""), 200, "revoke")
	if code, _ := openAddress(m, "guest", "sales-2026"); code != 404 {
		t.Errorf("revoked guest: %d", code)
	}
}

func TestArtifactAddressOfUnsharedAppIsKnownOnlyToItsOwner(t *testing.T) {
	m := newRBACMatrix(t, false)
	if code, body := setAddress(m, "author", "matrix", "not-shared", false); code != 200 {
		t.Fatalf("set %d %v", code, body)
	}
	if code, body := openAddress(m, "author", "not-shared"); code != 200 || !strings.Contains(body, `"version":0`) {
		t.Errorf("owner: %d %s", code, body)
	}
	for _, user := range []string{"reader", "editor", "guest", "wsadmin", "wsowner"} {
		if code, _ := openAddress(m, user, "not-shared"); code != 404 {
			t.Errorf("%s: %d", user, code)
		}
	}
}

func TestArtifactAddressIsChangedOnlyByWhoMayShare(t *testing.T) {
	m := newRBACMatrix(t, true)
	for _, user := range []string{"member", "reader", "commenter", "editor", "guest", "guestadmin", "wsadmin", "wsowner"} {
		for _, method := range []string{"GET", "PUT", "DELETE"} {
			body := ""
			if method == "PUT" {
				body = `{"name":"taken-over"}`
			}
			if rr := m.do(user, method, addressPath, body); rr.Code != 403 && rr.Code != 404 {
				t.Errorf("%s %s = %d %s", user, method, rr.Code, rr.Body)
			}
		}
	}
	var n int
	if err := m.f.db.QueryRow(`SELECT count(*) FROM artifact_addresses`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("addresses %d %v", n, err)
	}
}

func TestArtifactAddressRenameKeepsTheEarlierOne(t *testing.T) {
	m := newRBACMatrix(t, true)
	for _, name := range []string{"first-name", "second-name"} {
		if code, body := setAddress(m, "author", "matrix", name, false); code != 200 {
			t.Fatalf("%s: %d %v", name, code, body)
		}
	}
	rr := m.do("author", "GET", addressPath, "")
	if rr.Code != 200 || strings.TrimSpace(rr.Body.String()) != `{"name":"second-name","url":"/artifacts/second-name","earlier":["first-name"]}` {
		t.Fatalf("addresses %d %s", rr.Code, rr.Body)
	}
	for _, name := range []string{"first-name", "second-name"} {
		if code, _ := openAddress(m, "reader", name); code != 200 {
			t.Errorf("%s: %d", name, code)
		}
	}
	// The same name again changes nothing and records nothing.
	if code, _ := setAddress(m, "author", "matrix", "second-name", false); code != 200 || addressAudits(m, auditActionArtifactAddressSet) != 2 {
		t.Errorf("repeat %d, audits %d", code, addressAudits(m, auditActionArtifactAddressSet))
	}

	// Given up: nothing opens, and the same App takes it back without an administrator.
	wantCode(t, m.do("author", "DELETE", addressPath, ""), 200, "remove")
	for _, name := range []string{"first-name", "second-name"} {
		if code, _ := openAddress(m, "author", name); code != 404 {
			t.Errorf("removed %s: %d", name, code)
		}
	}
	if code, body := setAddress(m, "author", "matrix", "first-name", false); code != 200 || len(body["earlier"].([]any)) != 0 {
		t.Errorf("take back: %d %v", code, body)
	}
	if code, _ := openAddress(m, "reader", "second-name"); code != 404 {
		t.Error("a name that was not taken back opens again")
	}
	if addressAudits(m, auditActionArtifactAddressRemove) != 1 {
		t.Error("removal is not in the audit log")
	}
}

func TestArtifactAddressRefusals(t *testing.T) {
	m := newRBACMatrix(t, true)
	secondApp(m, "second")
	if code, body := setAddress(m, "author", "matrix", "in-use", false); code != 200 {
		t.Fatalf("set %d %v", code, body)
	}
	mustExec(t, m.f.db, `INSERT INTO artifact_addresses(name,workspace_id,page_id,is_current,created_at) VALUES('foreign-name','ws-new',NULL,1,'2026-01-01T00:00:00Z')`)
	for _, name := range []string{"in-use", "foreign-name", "settings", "matrix", "cmabcdefghijklmnopqrstuv", "0f8fad5b-d9cb-469f-a165-70867728950e"} {
		code, body := setAddress(m, "author", "second", name, true)
		if code != 409 || body["code"] != "artifact_address_taken" {
			t.Errorf("%s: %d %v", name, code, body)
			continue
		}
		suggestion, _ := body["suggestion"].(string)
		if !artifactAddressName.MatchString(suggestion) {
			t.Errorf("%s: suggestion %q", name, suggestion)
		}
	}
	m = newRBACMatrix(t, true)
	for _, name := range []string{"", "ab", "-start", "end-", "Upper", "a b", "a/b", "čeština", strings.Repeat("a", 65)} {
		if code, body := setAddress(m, "author", "matrix", name, false); code != 400 || body["code"] != "artifact_address_invalid" {
			t.Errorf("%q: %d %v", name, code, body)
		}
	}
	// An App may use its own slug, and the suggestion can be used as it is.
	if code, body := setAddress(m, "author", "matrix", "matrix", false); code != 200 {
		t.Errorf("own slug: %d %v", code, body)
	}
	_, body := setAddress(m, "author", "matrix", "settings", false)
	if code, _ := setAddress(m, "author", "matrix", body["suggestion"].(string), false); code != 200 {
		t.Errorf("suggestion %v is not free", body["suggestion"])
	}
}

func TestArtifactAddressOfDeletedAppStaysReserved(t *testing.T) {
	m := newRBACMatrix(t, true)
	if code, body := setAddress(m, "author", "matrix", "kept-name", false); code != 200 {
		t.Fatalf("set %d %v", code, body)
	}
	secondApp(m, "second")
	if rr := m.do("author", "DELETE", "/api/v1/pages/matrix", ""); rr.Code/100 != 2 {
		t.Fatalf("delete App %d %s", rr.Code, rr.Body)
	}
	if code, _ := openAddress(m, "author", "kept-name"); code != 404 {
		t.Errorf("address of a deleted App: %d", code)
	}
	// Whoever is not an owner or admin hears only that it is not free.
	if code, body := setAddress(m, "author", "second", "kept-name", true); code != 409 || body["code"] != "artifact_address_taken" {
		t.Errorf("manager: %d %v", code, body)
	}
	mustExec(t, m.f.db, `UPDATE workspace_members SET role='ADMIN' WHERE user_id='author'`)
	if code, body := setAddress(m, "author", "second", "kept-name", false); code != 409 || body["code"] != "artifact_address_reassign" {
		t.Errorf("admin before the decision: %d %v", code, body)
	}
	if code, body := setAddress(m, "author", "second", "kept-name", true); code != 200 || body["name"] != "kept-name" {
		t.Errorf("admin: %d %v", code, body)
	}
	if addressAudits(m, auditActionArtifactAddressReassign) != 1 {
		t.Error("the reassignment is not in the audit log")
	}
}

func TestArtifactAddressTriesAreLimited(t *testing.T) {
	m := newRBACMatrix(t, true)
	for i := range artifactAddressTriesBurst {
		if code, body := setAddress(m, "author", "matrix", "settings", false); code != 409 {
			t.Fatalf("try %d: %d %v", i, code, body)
		}
	}
	rr := m.do("author", "PUT", addressPath, `{"name":"settings"}`)
	if rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("after the limit: %d %s", rr.Code, rr.Body)
	}
}
