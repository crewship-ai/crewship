package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func formApp(base int, field string) string {
	app := fmt.Sprintf(`{"schema_version":1,"title":"Visits","screens":[{"id":"home","title":"Home","blocks":[{"id":"visit","type":"form","title":"Visit","collection":"sales","fields":[{"name":%q,"label":"House","kind":"text","required":true},{"name":"people","label":"People","kind":"number"}]}]}]}`, field)
	return fmt.Sprintf(`{"base_version":%d,"entrypoint":"app.json","files":[{"path":"app.json","media_type":"application/json","content":%q},{"path":"dashboard.json","media_type":"application/json","content":"{\"schema_version\":1,\"collections\":[\"sales\"]}"}]}`, base, app)
}

// newFormMatrix: v4 is shared and asks for house, v5 is the latest and asks for
// building, v3 is an earlier version with HTML screens.
func newFormMatrix(t *testing.T) *rbacMatrix {
	t.Helper()
	m := newRBACMatrix(t, true)
	for _, step := range [][2]string{{"versions", formApp(3, "house")}, {"share", `{"base_version":4,"version":4}`}, {"versions", formApp(4, "building")}} {
		if w := m.do("author", "POST", "/api/v1/pages/matrix/artifact/"+step[0], step[1]); w.Code != 200 {
			t.Fatalf("%s: %d %s", step[0], w.Code, w.Body)
		}
	}
	return m
}

const formPath = "/api/v1/pages/matrix/artifact/forms/visit"

func formBody(version int, key, values string) string {
	return fmt.Sprintf(`{"version":%d,"key":%q,"values":%s}`, version, key+strings.Repeat("0", 16), values)
}

func (m *rbacMatrix) count(query string, args ...any) int {
	m.f.t.Helper()
	var n int
	if err := m.f.db.QueryRow(query, args...).Scan(&n); err != nil {
		m.f.t.Fatal(err)
	}
	return n
}

func (m *rbacMatrix) rows() int {
	m.f.t.Helper()
	return m.count(`SELECT count(*) FROM artifact_data_documents WHERE page_id=?`, m.page)
}

type formReply struct {
	ID       string `json:"id"`
	Repeated bool   `json:"repeated"`
	Code     string `json:"code"`
	Problems []struct{ Field, Code string }
}

func (m *rbacMatrix) send(user, body string, code int) (out formReply) {
	m.f.t.Helper()
	rr := m.do(user, "POST", formPath, body)
	if rr.Code != code || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
		m.f.t.Fatalf("%s sends %s: %d, want %d: %s", user, body, rr.Code, code, rr.Body)
	}
	return out
}

func TestArtifactFormIsSentByOwnerAndEditorOnly(t *testing.T) {
	m := newFormMatrix(t)
	before := m.rows()
	for _, user := range []string{"reader", "commenter", "member", "guest", "guestadmin", "wsadmin", "wsowner"} {
		if rr := m.do(user, "POST", formPath, formBody(4, user, `{"house":"Lake"}`)); rr.Code != 403 && rr.Code != 404 {
			t.Errorf("%s: %d %s", user, rr.Code, rr.Body)
		}
	}
	if m.rows() != before {
		t.Fatal("a refused form left a row")
	}
	for _, user := range []string{"author", "editor"} {
		out := m.send(user, formBody(4, user, `{"house":" <b>Lake</b> ","people":4}`), 200)
		var value, by string
		if err := m.f.db.QueryRow(`SELECT value_json,updated_by FROM artifact_data_documents WHERE page_id=? AND collection='sales' AND id=?`, m.page, out.ID).Scan(&value, &by); err != nil {
			t.Fatal(err)
		}
		var row map[string]any
		if json.Unmarshal([]byte(value), &row) != nil || len(row) != 3 || row["house"] != "<b>Lake</b>" || row["people"] != 4.0 || row["sent_at"] == nil || by != user {
			t.Errorf("%s saved %s by %s", user, value, by)
		}
	}
	var details string
	if err := m.f.db.QueryRow(`SELECT group_concat(metadata) FROM audit_logs WHERE action=?`, auditActionArtifactFormSent).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionArtifactFormSent); n != 2 || strings.Contains(details, "Lake") || !strings.Contains(details, "visit") {
		t.Errorf("%d audit entries: %s", n, details)
	}
}

func TestArtifactFormFollowsTheVersionOnScreen(t *testing.T) {
	m := newFormMatrix(t)
	m.send("editor", formBody(4, "shared", `{"house":"Lake"}`), 200)
	m.send("editor", formBody(5, "latest", `{"building":"Lake"}`), 200)
	before := m.rows()
	if out := m.send("editor", formBody(5, "mixed", `{"house":"Lake"}`), 400); out.Code != "form_invalid" || len(out.Problems) != 2 {
		t.Errorf("answers of another version: %+v", out)
	}
	for _, version := range []int{3, 6} {
		if out := m.send("editor", formBody(version, "old", `{"house":"Lake"}`), 409); out.Code != "form_changed" {
			t.Errorf("version %d: %+v", version, out)
		}
	}
	if rr := m.do("author", "POST", "/api/v1/pages/matrix/artifact/forms/other", formBody(5, "other", `{"building":"Lake"}`)); rr.Code != 404 {
		t.Errorf("a form that is not there: %d %s", rr.Code, rr.Body)
	}
	mustExec(t, m.f.db, `DELETE FROM page_grants WHERE page_id=? AND subject_id='editor'`, m.page)
	if rr := m.do("editor", "POST", formPath, formBody(4, "revoked", `{"house":"Lake"}`)); rr.Code != 403 && rr.Code != 404 {
		t.Errorf("after the right was taken away: %d %s", rr.Code, rr.Body)
	}
	if m.rows() != before {
		t.Error("a refused form left a row")
	}
}

func TestArtifactFormIsSavedOnce(t *testing.T) {
	m := newFormMatrix(t)
	body := formBody(4, "same", `{"house":"Lake","people":2}`)
	first := m.send("editor", body, 200)
	before := m.rows()
	again := m.send("editor", body, 200)
	if first.Repeated || !again.Repeated || again.ID != first.ID || m.rows() != before {
		t.Fatalf("first %+v, again %+v", first, again)
	}
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=?`, auditActionArtifactFormSent); n != 1 {
		t.Errorf("%d audit entries", n)
	}
	// Corrected answers, another key and another person are entries of their own.
	for user, body := range map[string]string{"editor": formBody(4, "same", `{"house":"Lake","people":3}`), "author": body} {
		if out := m.send(user, body, 200); out.Repeated || out.ID == first.ID {
			t.Errorf("%s: %+v", user, out)
		}
	}
	if out := m.send("editor", formBody(4, "other", `{"house":"Lake","people":2}`), 200); out.Repeated {
		t.Errorf("another key: %+v", out)
	}
}

func TestArtifactFormRefusals(t *testing.T) {
	m := newFormMatrix(t)
	before := m.rows()
	if out := m.send("author", formBody(4, "all", `{"people":"four","more":1}`), 400); out.Code != "form_invalid" || len(out.Problems) != 3 {
		t.Errorf("every problem at once: %+v", out)
	}
	for _, body := range []string{
		`{"version":4,"key":"short","values":{"house":"Lake"}}`,
		`{"version":0,"key":"aaaaaaaaaaaaaaaa","values":{"house":"Lake"}}`,
		`{"version":4,"key":"aaaaaaaaaaaaaaaa","values":{"house":"Lake"},"collection":"other"}`,
		`{"version":4,"key":"aaaaaaaaaaaaaaaa","values":{"house":"Lake","house":"Forest"}}`,
	} {
		m.send("author", body, 400)
	}
	// A name is the author's own, and null is no answer.
	if out := m.send("author", formBody(4, "names", `{"house":null,"People":1}`), 400); out.Code != "form_invalid" || len(out.Problems) != 2 {
		t.Errorf("a capital letter and null: %+v", out)
	}
	m.send("author", formBody(4, "big", `{"house":"`+strings.Repeat("a", artifactFormMaxBody)+`"}`), 413)
	if m.rows() != before {
		t.Error("a refused form left a row")
	}
}

// Screens of an App's own may hold any app.json: nothing checked it on save.
func TestArtifactFormNeedsAnAppMadeOfBlocks(t *testing.T) {
	m := newFormMatrix(t)
	body := strings.Replace(formApp(5, "house"), `"entrypoint":"app.json","files":[`, `"entrypoint":"index.html","files":[{"path":"index.html","media_type":"text/html","content":"<p id=\"p\">x</p>"},`, 1)
	if w := m.do("author", "POST", "/api/v1/pages/matrix/artifact/versions", body); w.Code != 200 {
		t.Fatalf("publish: %d %s", w.Code, w.Body)
	}
	m.send("author", formBody(6, "html", `{"house":"Lake"}`), 404)
}

func TestArtifactFormTakesAnyFieldName(t *testing.T) {
	m := newFormMatrix(t)
	if w := m.do("author", "POST", "/api/v1/pages/matrix/artifact/versions", formApp(5, "Název domu")); w.Code != 200 {
		t.Fatalf("publish: %d %s", w.Code, w.Body)
	}
	m.send("author", formBody(6, "name", `{"Název domu":"Lake","people":null}`), 200)
}

func TestArtifactFormSendsAreLimited(t *testing.T) {
	m := newFormMatrix(t)
	for i := range artifactFormSendsBurst {
		m.send("editor", formBody(4, fmt.Sprint("k", i), `{"house":"Lake"}`), 200)
	}
	rr := m.do("editor", "POST", formPath, formBody(4, "more", `{"house":"Lake"}`))
	if rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("after the limit: %d %s", rr.Code, rr.Body)
	}
	m.send("author", formBody(4, "more", `{"house":"Lake"}`), 200)
}

func TestArtifactDataRowIsDeletedForGood(t *testing.T) {
	m := newFormMatrix(t)
	id := m.send("editor", formBody(4, "row", `{"house":"Lake"}`), 200).ID
	path := func(id, query string) string {
		return "/api/v1/pages/matrix/artifact/data/sales/" + id + "?" + query
	}
	before := m.rows()
	for _, user := range []string{"reader", "commenter", "member", "guest", "guestadmin", "wsadmin", "wsowner"} {
		if rr := m.do(user, "DELETE", path(id, "version=5&if_version=1"), ""); rr.Code != 403 && rr.Code != 404 {
			t.Errorf("%s: %d %s", user, rr.Code, rr.Body)
		}
	}
	for query, code := range map[string]int{"version=5": 400, "if_version=1": 400, "version=5&if_version=2": 409, "version=4&if_version=1": 409, "version=5&if_version=0": 400} {
		if rr := m.do("author", "DELETE", path(id, query), ""); rr.Code != code {
			t.Errorf("%s: %d, want %d: %s", query, rr.Code, code, rr.Body)
		}
	}
	if m.rows() != before {
		t.Fatal("a refused request deleted a row")
	}

	run := m.do("author", "POST", "/api/v1/pages/matrix/artifact/data/sales/runs", `{"base_version":5,"idempotency_key":"nightly"}`)
	var started struct{ ID string }
	if run.Code != 201 || json.Unmarshal(run.Body.Bytes(), &started) != nil {
		t.Fatalf("run: %d %s", run.Code, run.Body)
	}
	if rr := m.do("editor", "DELETE", path(id, "version=5&if_version=1"), ""); rr.Code != 409 || !strings.Contains(rr.Body.String(), "artifact_data_refreshing") {
		t.Errorf("during a refresh: %d %s", rr.Code, rr.Body)
	}
	if rr := m.do("author", "POST", "/api/v1/pages/matrix/artifact/data/sales/runs/"+started.ID, `{"base_version":5,"state":"failed","reason":"stopped"}`); rr.Code != 200 {
		t.Fatalf("finish the run: %d %s", rr.Code, rr.Body)
	}

	if rr := m.do("editor", "DELETE", path(id, "version=5&if_version=1"), ""); rr.Code != 200 {
		t.Fatalf("editor: %d %s", rr.Code, rr.Body)
	}
	if rr := m.do("editor", "DELETE", path(id, "version=5&if_version=1"), ""); rr.Code != 409 {
		t.Errorf("a second time: %d %s", rr.Code, rr.Body)
	}
	if m.rows() != before-1 || m.count(`SELECT count(*) FROM artifact_data_documents WHERE page_id=? AND id=?`, m.page, id) != 0 {
		t.Error("the row is still there, or another one is not")
	}
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=? AND user_id='editor' AND metadata NOT LIKE '%Lake%'`, auditActionArtifactDataRowDeleted); n != 1 {
		t.Errorf("%d audit entries", n)
	}
}

func TestArtifactDataDeleteTellsNothingAboutAPrivateApp(t *testing.T) {
	m := newRBACMatrix(t, false)
	for _, slug := range []string{"matrix", "absent"} {
		if rr := m.do("member", "DELETE", "/api/v1/pages/"+slug+"/artifact/data/sales/row", ""); rr.Code != 404 {
			t.Errorf("%s: %d %s", slug, rr.Code, rr.Body)
		}
	}
}

func TestAgentRunNeitherSendsFormsNorDeletesRows(t *testing.T) {
	h, ws, owner, page := dashboardEditFixture(t)
	do := func(handler http.HandlerFunc, method, path, body string, agent bool, values ...string) *httptest.ResponseRecorder {
		r := pagesRequest(t, method, path, ws, owner, "OWNER", body)
		// The token dashboardRequest made for the owner.
		r.Header.Set("Authorization", "Bearer crewship_cli_dashboard_"+owner)
		r = r.WithContext(context.WithValue(r.Context(), ctxAuthKind, AuthKindCLIToken))
		r.SetPathValue("slug", "three-screens")
		for i := 0; i < len(values); i += 2 {
			r.SetPathValue(values[i], values[i+1])
		}
		if agent {
			r = r.WithContext(context.WithValue(r.Context(), artifactRunKey{}, &artifactRunAuthority{RunID: "run"}))
		}
		w := httptest.NewRecorder()
		handler(w, r)
		return w
	}
	if w := do(h.PublishArtifactProject, "POST", "/x", formApp(2, "house"), false); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	send := func(agent bool) int {
		return do(h.SendArtifactForm, "POST", "/x", formBody(3, "agent", `{"house":"Lake"}`), agent, "form", "visit").Code
	}
	remove := func(agent bool) int {
		return do(h.DeleteArtifactDataRow, "DELETE", "/x?version=3&if_version=1", "", agent, "collection", "sales", "document", "seed").Code
	}
	before := dashboardDataSnapshot(t, h, page)
	if a, b := send(true), remove(true); a != 403 && a != 404 || b != 403 && b != 404 || dashboardDataSnapshot(t, h, page) != before {
		t.Fatalf("an agent run: form %d, delete %d", a, b)
	}
	// The same requests of the person pass, so it was the run that was refused.
	if a, b := send(false), remove(false); a != 200 || b != 200 {
		t.Fatalf("the owner: form %d, delete %d", a, b)
	}
}
