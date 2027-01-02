package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// Two workspaces share an App with clients of their own. The owner of the
// second one reaches nothing of the first through the members' routes, and
// their client reaches nothing of the first with a link and a sign-in that work
// at home. Every request is then sent by those it belongs to and succeeds.
func TestClientLinksOfAnotherWorkspace(t *testing.T) {
	m := newPublicMatrix(t)
	const there = "ws-new"
	seedInstanceUser(t, m.f.db, "outsider", "outsider@example.com", there, "OWNER")
	m.tokens["outsider"] = mintTokenFor(t, m.f.db, "outsider", "outsider"+strings.Repeat("0", 30))
	mustExec(t, m.f.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) SELECT 'clients-on-there',id,?,1 FROM feature_flags WHERE key='artifact_client_links'`, there)

	call := func(user, workspace, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		send := func(body string) *httptest.ResponseRecorder {
			sep := "?"
			if strings.Contains(path, "?") {
				sep = "&"
			}
			return m.f.do(m.tokens[user], method, "/api/v1/pages/"+path+sep+"workspace_id="+workspace, body)
		}
		if strings.HasSuffix(path, "/artifact/share") {
			body = readArtifactShare(body, send)
		}
		return send(body)
	}
	ok := func(rr *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		if rr.Code/100 != 2 {
			t.Fatalf("%d %s", rr.Code, rr.Body)
		}
		return rr
	}

	// The second workspace has an App and a client of its own.
	var app map[string]any
	noFile := strings.Replace(clientApp(0, "Style"), `{\"id\":\"plan\",\"type\":\"file\",\"title\":\"Plan\",\"file\":\"plan.pdf\"},`, "", 1)
	if err := json.Unmarshal([]byte(noFile), &app); err != nil || strings.Contains(noFile, "plan.pdf") {
		t.Fatal(err)
	}
	delete(app, "base_version")
	app["slug"], app["name"] = "mine", "Mine"
	raw, _ := json.Marshal(app)
	ok(call("outsider", there, "POST", "artifacts", string(raw)))
	ok(call("outsider", there, "POST", "mine/artifact/share", shareV1))
	ok(call("outsider", there, "PUT", "mine/artifact/client-release", `{"base_release":0,"version":1,"collections":{"sales":["amount"]},"forms":["wishes"],"files":[]}`))
	invited := ok(call("outsider", there, "POST", "mine/artifact/client-links", `{"clients":[{"email":"petr@example.com","name":"Petr"}],"send_email":false}`))
	petr := m.linkIn(invited.Body.String()).signIn()
	jana := m.invite("jana@example.com", "").signIn()

	view := formReplyOf(t, jana.do("PUT", "/forms/wishes", answers(1, 0, "", "WROTE")))
	var shown clientAppResponse
	if rr := jana.do("GET", "/app", ""); rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &shown) != nil || len(shown.Attachments) != 1 {
		t.Fatalf("app: %d %s", rr.Code, rr.Body)
	}
	file := shown.Attachments[0].SHA256
	public := m.anyone() // the owner turns the public link on
	rows := func() string {
		t.Helper()
		var out string
		if err := m.f.db.QueryRow(`SELECT
			(SELECT json_group_array(json_array(id,name,token_hash,next_token_hash,expires_at,answers_closed_at,revoked_at)) FROM artifact_client_recipients WHERE workspace_id=?1)
			||(SELECT json_group_array(json_array(release,version,forms_json,files_json)) FROM artifact_client_releases WHERE page_id=?2)`, rbacWS, m.page).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// The members' side.
	own, client := "matrix/artifact/", "client-links/"+jana.id
	version := fmt.Sprint(m.shared)
	style := `"values":{"style":"a"}`
	before := rows()
	members := []struct{ method, path, body string }{
		{"GET", "client-release", ""},
		{"GET", "public-link", ""},
		{"GET", "client-links", ""},
		{"GET", client + "/messages", ""},
		{"GET", "answers", ""},
		{"GET", "answers/wishes", ""},
		{"GET", "client-preview/files/" + file + "?version=" + version, ""},
		{"POST", "client-preview", `{"version":` + version + `,"collections":{"sales":["amount"]},"forms":["wishes"],"files":["plan.pdf"]}`},
		{"PUT", "client-release", `{"base_release":1,"version":` + version + `,"collections":{"sales":["amount"]},"forms":["wishes"],"files":["plan.pdf"]}`},
		{"POST", "client-links", `{"clients":[{"email":"x@example.com"}],"send_email":false}`},
		{"POST", client + "/messages", `{"key":"aaaaaaaaaaaaaaaa","body":"Hello"}`},
		{"PUT", "answers/wishes", `{"version":` + version + `,"revision":0,` + style + `}`},
		{"POST", "answers/wishes", `{"version":` + version + `,"revision":1,"key":"aaaaaaaaaaaaaaaa",` + style + `}`},
		{"PATCH", client, `{"answers_closed":false}`},
		{"POST", client + "/renew", `{"send_email":false}`},
	}
	// The owner did this above, signed in on the web; a token may not.
	turnOn := struct{ method, path, body string }{"PUT", "public-link", `{"release":1}`}
	last := []struct{ method, path, body string }{
		{"DELETE", client, ""},
		{"DELETE", client + "/data", ""},
		{"DELETE", "public-link", ""},
	}
	refused := func(what string, rr *httptest.ResponseRecorder) {
		t.Helper()
		if rr.Code != 404 && rr.Code != 403 {
			t.Errorf("%s: %d %s", what, rr.Code, rr.Body)
		}
		for _, word := range []string{"WROTE", "Jana", "jana@example.com", clientSecret, "4242"} {
			if strings.Contains(rr.Body.String(), word) {
				t.Errorf("%s says %s: %s", what, word, rr.Body)
			}
		}
	}
	for _, r := range append(append([]struct{ method, path, body string }{turnOn}, members...), last...) {
		for _, workspace := range []string{there, rbacWS} {
			refused(r.method+" "+r.path+" in "+workspace, call("outsider", workspace, r.method, own+r.path, r.body))
		}
		// Their own App in the address, the client of the first workspace after it.
		if strings.Contains(r.path, jana.id) {
			refused(r.method+" mine "+r.path, call("outsider", there, r.method, "mine/artifact/"+r.path, r.body))
		}
	}

	// The clients' side: Petr's sign-in and Petr's link, on Jana's address.
	guest := []struct{ method, path, body string }{
		{"GET", "/app", ""},
		{"GET", "/data", ""},
		{"GET", "/files/" + file, ""},
		{"GET", "/forms/wishes", ""},
		{"GET", "/messages", ""},
		{"PUT", "/forms/wishes", answers(1, int(view.Revision), "", "PETR")},
		{"POST", "/forms/wishes", answers(1, int(view.Revision)+1, "k", "PETR")},
		{"POST", "/messages", `{"key":"bbbbbbbbbbbbbbbb","body":"PETR"}`},
	}
	stolen := &testClient{m: m, id: jana.id, token: petr.token, cookie: petr.cookie}
	for _, r := range guest {
		refused("client "+r.method+" "+r.path, stolen.do(r.method, r.path, r.body))
	}
	refused("client open", (&testClient{m: m, id: jana.id, token: petr.token}).open(""))
	// The digest of a file of the first workspace, asked for at home.
	refused("client file at home", petr.do("GET", "/files/"+file, ""))
	if rr := public.do("GET", "/app", ""); rr.Code != 200 {
		t.Errorf("the public link was turned off: %d %s", rr.Code, rr.Body)
	}
	if after := rows(); after != before {
		t.Errorf("changed\n- %s\n+ %s", before, after)
	}
	if n := m.count(`SELECT count(*) FROM artifact_client_messages WHERE body='PETR' OR body='Hello'`); n != 0 {
		t.Errorf("%d messages were written", n)
	}

	// Petr's device closes Jana's address: it ends no sign-in, not even his own.
	signedIn := func() int { return m.count(`SELECT count(*) FROM artifact_client_sessions`) }
	open := signedIn()
	if rr := stolen.do("POST", "/close", `{}`); rr.Code != 200 || signedIn() != open {
		t.Errorf("close of another client: %d %s, sign-ins %d, before %d", rr.Code, rr.Body, signedIn(), open)
	}

	for _, r := range guest {
		if rr := jana.do(r.method, r.path, strings.ReplaceAll(r.body, "PETR", "JANA")); rr.Code != 200 {
			t.Errorf("own client %s %s: %d %s", r.method, r.path, rr.Code, rr.Body)
		}
	}
	if rr := jana.do("POST", "/close", `{}`); rr.Code != 200 || signedIn() != open-1 {
		t.Errorf("own close: %d %s, sign-ins %d, before %d", rr.Code, rr.Body, signedIn(), open)
	}
	if rr := jana.do("GET", "/app", ""); rr.Code/100 == 2 {
		t.Errorf("a closed sign-in still opens the App: %d", rr.Code)
	}
	if rr := petr.do("GET", "/app", ""); rr.Code != 200 {
		t.Errorf("Petr was signed out with Jana: %d %s", rr.Code, rr.Body)
	}
	for _, r := range append(members, last...) {
		if r.path == "client-release" && r.method == "PUT" { // with a public link on, only on the web
			if rr := m.signedIn("author", r.body, m.f.r.pages.PutClientRelease); rr.Code != 200 {
				t.Errorf("own release on the web: %d %s", rr.Code, rr.Body)
			}
			continue
		}
		if rr := call("author", rbacWS, r.method, own+r.path, r.body); rr.Code/100 != 2 {
			t.Errorf("own member %s %s: %d %s", r.method, r.path, rr.Code, rr.Body)
		}
	}
}
