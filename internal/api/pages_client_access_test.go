package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// The members' routes of client links decide the right of the caller first:
// an App somebody may not read answers like one that does not exist, whatever
// the body says and whether links are on or off, and only a caller who could
// use the route learns that links are off.
func TestClientRoutesDecideTheRightFirst(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "")
	owner, writers := []string{"author"}, []string{"author", "editor"}
	keepers, readers := []string{"author", "wsadmin", "wsowner"}, []string{"author", "editor", "wsadmin", "wsowner"}
	style := `"values":{"style":"a"}`
	routes := []struct {
		method, path, body string
		may                []string
		whenOff            bool
	}{
		{"GET", "client-release", "", owner, false},
		{"PUT", "client-release", `{"base_release":0,"version":1,"collections":{},"forms":[],"files":[]}`, owner, false},
		{"POST", "client-preview", `{"version":1,"collections":{},"forms":[],"files":[]}`, owner, false},
		{"GET", "client-preview/files/" + strings.Repeat("a", 64) + "?version=1", "", owner, false},
		{"GET", "client-preview/files/" + strings.Repeat("a", 64), "", owner, false},
		{"POST", "client-links", `{"clients":[{"email":"x@example.com"}],"send_email":false}`, owner, false},
		{"PATCH", "client-links/" + c.id, `{"answers_closed":false}`, owner, false},
		{"POST", "client-links/" + c.id + "/renew", `{"send_email":false}`, owner, false},
		{"GET", "client-links/" + c.id + "/messages", "", readers, false},
		{"POST", "client-links/" + c.id + "/messages", `{"key":"aaaaaaaaaaaaaaaa","body":"Hello"}`, writers, false},
		{"GET", "answers", "", readers, false},
		{"GET", "answers/wishes", "", writers, false},
		{"PUT", "answers/wishes", `{"version":1,"revision":0,` + style + `}`, writers, false},
		{"POST", "answers/wishes", `{"version":1,"revision":0,"key":"aaaaaaaaaaaaaaaa",` + style + `}`, writers, false},
		{"GET", "client-links", "", readers, true},
		{"GET", "public-link", "", readers, true},
		{"DELETE", "public-link", "", keepers, true},
		{"PUT", "public-link", `{"release":1}`, owner, false},
		{"DELETE", "client-links/nobody", "", keepers, true},
		{"DELETE", "client-links/nobody/data", "", keepers, true},
	}

	// A second App of the author that was never shared.
	mustExec(t, m.f.db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id='author'`)
	var hidden map[string]any
	if err := json.Unmarshal([]byte(clientApp(0, "Style")), &hidden); err != nil {
		t.Fatal(err)
	}
	delete(hidden, "base_version")
	hidden["slug"], hidden["name"] = "hidden", "Hidden"
	raw, _ := json.Marshal(hidden)
	m.must("author", "POST", "/api/v1/pages/artifacts", string(raw), 201)
	mustExec(t, m.f.db, `UPDATE workspace_members SET role='MEMBER' WHERE user_id='author'`)

	// Tokens of a member that lack a scope say no more than their owner may know.
	for user, scopes := range map[string]string{"member": `["pages:read"]`, "commenter": `["agents:read"]`} {
		name := user + "-token"
		m.tokens[name] = "crewship_cli_clientaccess" + user + "00000000"
		mustExec(t, m.f.db, `INSERT INTO cli_tokens(id,user_id,name,token_hash,scopes,created_at) VALUES(?,?,'t',?,?,datetime('now'))`, name, user, sha256Hex(m.tokens[name]), scopes)
	}
	m.tokens["nobody"] = "crewship_cli_unknown"
	people := []string{"author", "editor", "reader", "commenter", "member", "guest", "guestadmin", "wsadmin", "wsowner", "member-token", "commenter-token", "nobody"}

	answer := func(slug string, rr *httptest.ResponseRecorder) string {
		// A refusal may repeat the address that was asked for.
		body := strings.ReplaceAll(rr.Body.String(), "/pages/"+slug+"/", "/pages/.../")
		return fmt.Sprint(rr.Code, " ", rr.Header().Get("Content-Type"), " ", rr.Header().Get("Cache-Control"), " ", body)
	}
	const off = "client_links_disabled"
	refused := map[string]string{}
	for _, on := range []bool{true, false} {
		if !on {
			mustExec(t, m.f.db, `DELETE FROM feature_flag_overrides`)
		}
		for _, route := range routes {
			bodies := []string{route.body}
			if route.body != "" {
				bodies = append(bodies, `{"unknown":1}`, `{`)
			}
			for _, body := range bodies {
				for _, user := range people {
					// Those who may use the route change things; the switch is what matters for them.
					if on && slices.Contains(route.may, user) {
						continue
					}
					at := func(slug string) string {
						return answer(slug, m.do(user, route.method, "/api/v1/pages/"+slug+"/artifact/"+route.path, body))
					}
					cell := fmt.Sprintf("%s %s %s %q on=%t", user, route.method, route.path, body, on)
					shared, private, missing := at("matrix"), at("hidden"), at("missing")

					mayRead := user == "author" || user == "wsadmin" || user == "wsowner"
					if !mayRead && private != missing {
						t.Errorf("%s: a private App answers %s, a missing one %s", cell, private, missing)
					}
					// Without a grant, and with a token that may not read.
					if slices.Contains([]string{"member", "member-token", "commenter-token", "nobody"}, user) && shared != missing {
						t.Errorf("%s: an App without a grant answers %s, a missing one %s", cell, shared, missing)
					}
					if strings.Contains(missing, off) {
						t.Errorf("%s: a missing App says that links are off: %s", cell, missing)
					}
					may := slices.Contains(route.may, user)
					if told := strings.Contains(shared, off); told != (may && !on && !route.whenOff) {
						t.Errorf("%s: told that links are off: %t: %s", cell, told, shared)
					}
					if user != "editor" && strings.Contains(private, off) != (may && !on && !route.whenOff) {
						t.Errorf("%s: private App: %s", cell, private)
					}
					if may {
						continue
					}
					key := user + route.method + route.path + body
					if on {
						if refused[key] = shared; shared[0] != '4' {
							t.Errorf("%s: not refused: %s", cell, shared)
						}
					} else if refused[key] != shared {
						t.Errorf("%s: answers %s, with links on %s", cell, shared, refused[key])
					}
				}
			}
		}
	}
}
