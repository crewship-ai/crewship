package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
)

// The instance-scope authority (#5984, #5985) across the three requests that
// use it: the tail read, the reseal and the signing key rotation.

// instanceAuthorityKeys gives the fixture an app-owned keyring, as a running
// install has, and returns its active key id.
func instanceAuthorityKeys(t *testing.T) string {
	t.Helper()
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("ab", 32))
	t.Setenv("CREWSHIP_ENCRYPTION_KEY_VERSION", "")
	root := t.TempDir()
	t.Setenv("CREWSHIP_HOME", root)
	t.Setenv("CREWSHIP_DATA_DIR", "")
	keys, path, err := journal.EnsureSigningKeys(root, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(journal.SigningKeysPathEnv, path)
	return keys.ActiveID()
}

func scopedInstanceToken(t *testing.T, f *instanceFixture, user, id, scopes string) string {
	t.Helper()
	plaintext := "crewship_cli_" + id
	if _, err := f.db.Exec(`INSERT INTO cli_tokens (id, user_id, name, token_hash, scopes, created_at) VALUES (?, ?, 't', ?, ?, datetime('now'))`,
		"clt-"+id, user, sha256Hex(plaintext), scopes); err != nil {
		t.Fatal(err)
	}
	return plaintext
}

type instanceAuthorityCalls struct {
	f      *instanceFixture
	keyID  string
	reason string
}

func (c instanceAuthorityCalls) head(token string) *httptest.ResponseRecorder {
	return c.f.do(token, "GET", "/api/v1/admin/audit/head?scope=instance", "")
}

func (c instanceAuthorityCalls) reseal(token string) *httptest.ResponseRecorder {
	c.f.t.Helper()
	var tail struct {
		Seq  int64  `json:"tail_seq"`
		Hash string `json:"tail_hash"`
	}
	// Read the tail with an unrestricted path so a refused caller still names
	// a real tail: the refusal must come from the authority, not a stale tail.
	if got := c.f.do(c.f.boss, "GET", "/api/v1/admin/audit/head?scope=instance", ""); got.Code == 200 {
		_ = json.Unmarshal(got.Body.Bytes(), &tail)
	}
	body := fmt.Sprintf(`{"scope":"instance","expected_tail_seq":%d,"expected_tail_hash":%q,"reason":%q}`, tail.Seq, tail.Hash, c.reason)
	return c.f.do(token, "POST", "/api/v1/admin/audit/reseal", body)
}

func (c instanceAuthorityCalls) rotate(token string) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"expected_active_key_id":%q,"reason":%q}`, c.keyID, c.reason)
	return c.f.do(token, "POST", "/api/v1/admin/audit/signing-keys/rotate", body)
}

// With CREWSHIP_OWNER_EMAIL set, the instance administrators do NOT hold the
// instance authority: only the named owner does. This is the regression guard
// for the no-owner rule never leaking into an install that names its owner.
func TestInstanceAuthorityWithConfiguredOwnerRefusesOtherInstanceAdmins(t *testing.T) {
	keyID := instanceAuthorityKeys(t)
	f := newInstanceFixture(t)
	defer f.r.Shutdown()
	calls := instanceAuthorityCalls{f: f, keyID: keyID, reason: "Review of the instance authority"}
	// carol owns the instance; boss stays an instance ADMIN by bootstrap.
	t.Setenv("CREWSHIP_OWNER_EMAIL", "carol@ex.com")
	for name, got := range map[string]*httptest.ResponseRecorder{
		"head":   calls.head(f.boss),
		"reseal": calls.reseal(f.boss),
		"rotate": calls.rotate(f.boss),
		// A token the instance admin narrowed gets the same answer: the
		// authority is missing, not merely the token's scope (review point 2).
		"head, workspace-scoped token": calls.head(scopedInstanceToken(t, f, "boss", "ownerscopedws00000000000", `["workspace:admin"]`)),
	} {
		if got.Code != 403 || !strings.Contains(got.Body.String(), "Current OWNER authority required") {
			t.Errorf("%s by a non-owner instance admin: HTTP%d %s", name, got.Code, got.Body.String())
		}
	}
	carol := mintTokenFor(t, f.db, "carol", "ownercarol00000000000000000")
	if got := calls.head(carol); got.Code != 200 {
		t.Errorf("head by the configured owner: HTTP%d %s", got.Code, got.Body.String())
	}
}

// Without CREWSHIP_OWNER_EMAIL an instance admin rotates the signing key on
// the instance-admin basis, which the record states; a token narrowed to
// workspace scopes is refused for all three requests.
func TestInstanceAuthorityWithoutOwnerRotatesAndRefusesWorkspaceScopedTokens(t *testing.T) {
	keyID := instanceAuthorityKeys(t)
	f := newInstanceFixture(t)
	defer f.r.Shutdown()
	calls := instanceAuthorityCalls{f: f, keyID: keyID, reason: "Review of the instance authority"}

	narrowed := scopedInstanceToken(t, f, "boss", "noownerscopedws000000000", `["workspace:admin","workspace:read"]`)
	for name, got := range map[string]*httptest.ResponseRecorder{
		"head":   calls.head(narrowed),
		"reseal": calls.reseal(narrowed),
		"rotate": calls.rotate(narrowed),
	} {
		if got.Code != 403 || !strings.Contains(got.Body.String(), "instance:admin") {
			t.Errorf("%s with a workspace-scoped token: HTTP%d %s", name, got.Code, got.Body.String())
		}
	}

	got := calls.rotate(f.boss)
	if got.Code != 200 {
		t.Fatalf("rotation by an instance admin without an owner: HTTP%d %s", got.Code, got.Body.String())
	}
	var metadata string
	if err := f.db.QueryRow(`SELECT metadata FROM instance_audit_logs WHERE action=? ORDER BY chain_seq DESC LIMIT 1`, journal.SigningKeyRotatedAction).Scan(&metadata); err != nil {
		t.Fatal(err)
	}
	var recorded struct {
		Authority map[string]string `json:"authority"`
	}
	if err := json.Unmarshal([]byte(metadata), &recorded); err != nil || recorded.Authority["basis"] != "instance_admin" || recorded.Authority["reason"] != "no instance owner configured" {
		t.Errorf("rotation record authority = %+v (%v) in %s", recorded.Authority, err, metadata)
	}
}

// A restricted member is not told the instance tail exists, even when named
// the instance owner (an instance ADMIN role cannot be a restricted member;
// the configured owner's address can). RequireAuth answers 404 before the
// instance-scope answer runs, and the answer itself checks restriction first
// as the handler does (review point 3).
func TestInstanceScopeAnswerHidesTheTailFromRestrictedMembers(t *testing.T) {
	f := newInstanceFixture(t)
	defer f.r.Shutdown()
	seedInstanceUser(t, f.db, "gina", "gina@ex.com", "ws-new", "MEMBER")
	mustExec(t, f.db, `UPDATE workspace_members SET access_mode='restricted' WHERE user_id='gina'`)
	t.Setenv("CREWSHIP_OWNER_EMAIL", "gina@ex.com")
	narrowed := scopedInstanceToken(t, f, "gina", "restrictedscopedws000000", `["workspace:read"]`)
	if got := f.do(narrowed, "GET", "/api/v1/admin/audit/head?scope=instance", ""); got.Code != 404 {
		t.Errorf("restricted instance admin: HTTP%d %s, want 404", got.Code, got.Body.String())
	}
}

// A fresh instance whose admins no earlier request named still finds them:
// the reseal and the rotation (plain authenticated routes, no admin
// middleware) run the same one-time bootstrap as every other instance-admin
// check (review point 5).
func TestInstanceAuthorityNamesAdminsOnAFreshInstance(t *testing.T) {
	keyID := instanceAuthorityKeys(t)
	f := newInstanceFixture(t)
	defer f.r.Shutdown()
	unnamed := func() {
		mustExec(t, f.db, `UPDATE users SET instance_role=NULL`)
		mustExec(t, f.db, `DELETE FROM app_settings WHERE key=?`, instanceAdminBootstrapKey)
	}
	var tail struct {
		Seq  int64  `json:"tail_seq"`
		Hash string `json:"tail_hash"`
	}
	head := f.do(f.boss, "GET", "/api/v1/admin/audit/head?scope=instance", "")
	if head.Code != 200 || json.Unmarshal(head.Body.Bytes(), &tail) != nil {
		t.Fatalf("head: HTTP%d %s", head.Code, head.Body.String())
	}
	unnamed()
	body := fmt.Sprintf(`{"scope":"instance","expected_tail_seq":%d,"expected_tail_hash":%q,"reason":"Fresh instance audit segment"}`, tail.Seq, tail.Hash)
	// The bootstrap records the promotion in the instance trail, so the tail
	// read before it moved: the authority is accepted and the stale tail is
	// refused for review, as for any tail that moved.
	if got := f.do(f.boss, "POST", "/api/v1/admin/audit/reseal", body); got.Code != 409 {
		t.Errorf("reseal on a fresh instance with the tail read before the bootstrap: HTTP%d %s, want 409", got.Code, got.Body.String())
	}
	unnamed()
	head = f.do(f.boss, "GET", "/api/v1/admin/audit/head?scope=instance", "")
	if head.Code != 200 || json.Unmarshal(head.Body.Bytes(), &tail) != nil {
		t.Fatalf("head on a fresh instance: HTTP%d %s", head.Code, head.Body.String())
	}
	body = fmt.Sprintf(`{"scope":"instance","expected_tail_seq":%d,"expected_tail_hash":%q,"reason":"Fresh instance audit segment"}`, tail.Seq, tail.Hash)
	if got := f.do(f.boss, "POST", "/api/v1/admin/audit/reseal", body); got.Code != 200 {
		t.Errorf("reseal after the head on a fresh instance: HTTP%d %s", got.Code, got.Body.String())
	}
	unnamed()
	calls := instanceAuthorityCalls{f: f, keyID: keyID, reason: "Fresh instance key rotation"}
	if got := calls.rotate(f.boss); got.Code != 200 {
		t.Errorf("rotation on a fresh instance: HTTP%d %s", got.Code, got.Body.String())
	}
}

// The other instance reads do not take ?scope=instance: their answer is the
// same with and without it (review point 4).
func TestInstanceReadsIgnoreTheInstanceScopeParameter(t *testing.T) {
	f := newInstanceFixture(t)
	defer f.r.Shutdown()
	narrowed := scopedInstanceToken(t, f, "boss", "otherreadsscopedws000000", `["workspace:admin","workspace:read"]`)
	for _, token := range []string{f.boss, narrowed} {
		for _, path := range []string{"/api/v1/admin/stats", "/api/v1/admin/resource-cleanup"} {
			for _, query := range []string{"", "workspace_id=ws-old"} {
				plain, scoped := path, path+"?scope=instance"
				if query != "" {
					plain, scoped = path+"?"+query, scoped+"&"+query
				}
				a, b := f.do(token, "GET", plain, ""), f.do(token, "GET", scoped, "")
				if a.Code != b.Code {
					t.Errorf("%s: HTTP%d without the scope parameter, HTTP%d with it", scoped, a.Code, b.Code)
				}
			}
		}
	}
}
