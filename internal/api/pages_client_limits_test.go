package api

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// sendingWriter looks at the server while a response is sent.
type sendingWriter struct {
	*httptest.ResponseRecorder
	during    func()
	deadlines []time.Time
}

func (s *sendingWriter) Write(b []byte) (int, error) {
	s.during()
	return s.ResponseRecorder.Write(b)
}

func (s *sendingWriter) SetWriteDeadline(t time.Time) error {
	s.deadlines = append(s.deadlines, t)
	return nil
}

func TestClientDrawingsHeldInMemoryAreLimited(t *testing.T) {
	rig := newClientDrawingRig(t)
	rig.release()
	rig.work()
	if rr := rig.approveWith(1, `"plan.pdf"`); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body)
	}
	jana, petr := rig.invite("jana@example.com", "").signIn(), rig.invite("petr@example.com", "").signIn()
	app := clientAppReply(t, jana.do("GET", "/app", "").Body.Bytes())
	drawing, plan := "/files/"+app.Drawings[0].SHA256, "/files/"+app.Attachments[0].SHA256
	places := rig.f.r.pages.clientPDFs

	// The place is held while the drawing is sent, and that has an end.
	held := 0
	w := &sendingWriter{ResponseRecorder: httptest.NewRecorder(), during: func() { held = places.active }}
	rig.f.r.ServeHTTP(w, jana.request("GET", "/api/v1/client/"+jana.id+drawing, nil))
	if w.Code != 200 || held != 1 || places.active != 0 {
		t.Errorf("%d, %d places while sending, %d after", w.Code, held, places.active)
	}
	if len(w.deadlines) != 2 || w.deadlines[0].IsZero() || !w.deadlines[1].IsZero() {
		t.Errorf("deadlines %v", w.deadlines)
	}

	var release []func()
	take := func(who string, n int) {
		for range n {
			done, ok := places.acquire(who)
			if !ok {
				t.Fatalf("no place for %s", who)
			}
			release = append(release, done)
		}
	}
	take(jana.id, clientDrawingsPerClient)
	rr := jana.do("GET", drawing, "")
	jana.want(rr, 429, "client_limit")
	if rr.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	// Neither other clients nor files read from the disk wait for one client.
	if a, b := petr.do("GET", drawing, "").Code, jana.do("GET", plan, "").Code; a != 200 || b != 200 {
		t.Errorf("another client %d, a file %d", a, b)
	}
	for i := places.active; i < clientDrawingsAtOnce; i++ {
		take(fmt.Sprint("other", i), 1)
	}
	petr.want(petr.do("GET", drawing, ""), 429, "client_limit")
	for _, done := range release {
		done()
	}
	if jana.do("GET", drawing, "").Code != 200 || places.active != 0 {
		t.Errorf("afterwards: %d places taken", places.active)
	}
}

func TestClientFilesStayInNoCache(t *testing.T) {
	rig := newClientDrawingRig(t)
	rig.release()
	rig.work()
	if rr := rig.approveWith(1, `"plan.pdf"`); rr.Code != 200 {
		t.Fatal(rr.Code, rr.Body)
	}
	c := rig.invite("jana@example.com", "").signIn()
	app := clientAppReply(t, c.do("GET", "/app", "").Body.Bytes())
	plan, drawing := app.Attachments[0].SHA256, app.Drawings[0].SHA256
	for _, sha := range []string{plan, drawing} {
		rr := c.do("GET", "/files/"+sha, "")
		if rr.Code != 200 || rr.Header().Get("Cache-Control") != "private, no-store" || rr.Header().Get("Content-Type") != "application/pdf" || !strings.HasPrefix(rr.Header().Get("Content-Disposition"), "inline") {
			t.Errorf("client: %d %v", rr.Code, rr.Header())
		}
	}
	for _, address := range []string{artifactFilesURL + "/" + plan, "/api/v1/pages/matrix/artifact/drawing?path=garden.dxf&pdf=" + drawing} {
		if rr := rig.do("author", "GET", address, ""); rr.Code != 200 || rr.Header().Get("Cache-Control") != "private, no-cache" {
			t.Errorf("member, %s: %d %v", address, rr.Code, rr.Header())
		}
	}
}

func TestAnotherOwnerEndsClientLinks(t *testing.T) {
	// An administrator gives the App to a colleague, or takes it over.
	for _, successor := range []string{"editor", "wsadmin"} {
		t.Run(successor, func(t *testing.T) {
			m := newClientMatrix(t)
			c := m.invite("jana@example.com", "").signIn()
			m.must("wsadmin", "POST", "/api/v1/workspaces/"+rbacWS+"/page-ownership/"+m.page, fmt.Sprintf(`{"expected_owner_user_id":"author","successor_user_id":%q}`, successor), 200)
			if m.count(`SELECT count(*) FROM artifact_client_sessions`) != 0 || m.count(`SELECT count(*) FROM artifact_client_recipients WHERE revoked_at IS NULL OR token_hash IS NOT NULL`) != 0 {
				t.Error("a sign-in or a link is left")
			}
			if n := m.count(`SELECT count(*) FROM journal_entries WHERE entry_type=? AND payload LIKE '%owner_changed%' AND payload LIKE '%"count":1%'`, string(journalArtifactClientAccess)); n != 1 {
				t.Errorf("%d journal entries", n)
			}
			// The links stay ended when the App returns to the first owner, who can
			// send new ones.
			mustExec(t, m.f.db, `UPDATE pages SET owner_user_id='author' WHERE id=?`, m.page)
			c.want(c.do("GET", "/app", ""), 404, "client_link_unavailable")
			c.want(c.open(""), 404, "client_link_unavailable")
			m.must("author", "POST", clientsPath+"/"+c.id+"/renew", `{"code":""}`, 200)
		})
	}
}

// Nobody loses an App by leaving: the workspace has to name its next owner
// first, which ends the links. Until then nothing changes.
func TestTheOwnerOfAnAppCannotLeaveIt(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "").signIn()
	var member string
	if err := m.f.db.QueryRow(`SELECT id FROM workspace_members WHERE user_id='author' AND workspace_id=?`, rbacWS).Scan(&member); err != nil {
		t.Fatal(err)
	}
	rr := m.do("wsowner", "DELETE", "/api/v1/workspaces/"+rbacWS+"/members/"+member, "")
	if rr.Code != 409 || !strings.Contains(rr.Body.String(), "page_ownership_transfer_required") {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	if c.do("GET", "/app", "").Code != 200 || m.count(`SELECT count(*) FROM pages WHERE id=? AND owner_user_id='author'`, m.page) != 1 {
		t.Error("a refused departure changed something")
	}
}

// A new place that changes the owner of a page has to end its client links, as
// TransferPageOwnership does, or be shown never to touch an App, as the
// departure of a member above.
func TestEveryChangeOfAPageOwnerIsKnown(t *testing.T) {
	change := regexp.MustCompile(`(?is)UPDATE\s+pages\s+SET[^` + "`" + `"]*\bowner_(user|crew)_id\s*=[^=` + "`" + `"]*?(,|WHERE)`)
	var found []string
	for _, root := range []string{"../../internal", "../../cmd"} {
		err := filepath.WalkDir(root, func(name string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return err
			}
			raw, err := os.ReadFile(name)
			for _, sql := range change.FindAllString(string(raw), -1) {
				if set, _, _ := strings.Cut(strings.ToUpper(sql)+" WHERE ", "WHERE"); strings.Contains(set, "OWNER_") {
					found = append(found, filepath.Base(name))
				}
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(found)
	if want := []string{"pages_transfer_owner.go", "workspaces_page_ownership.go"}; !slices.Equal(found, want) {
		t.Errorf("the owner of a page changes in %v, want %v", found, want)
	}
}
