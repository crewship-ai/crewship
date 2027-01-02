package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// session sends a request of a person signed in to the web.
func (m *clientMatrix) session(user, method, path, body string, handler http.HandlerFunc, values ...string) *httptest.ResponseRecorder {
	m.f.t.Helper()
	user = rbacUserID(user)
	id := "session-" + user
	mustExec(m.f.t, m.f.db, `INSERT OR IGNORE INTO user_sessions(id,user_id,expires_at) VALUES(?,?,'2099-01-01T00:00:00Z')`, id, user)
	r := pagesRequest(m.f.t, method, path, rbacWS, user, "MEMBER", body)
	r.SetPathValue("slug", "matrix")
	for i := 0; i < len(values); i += 2 {
		r.SetPathValue(values[i], values[i+1])
	}
	r = r.WithContext(context.WithValue(withUser(r.Context(), &AuthUser{ID: user, SessionID: id}), ctxAuthKind, AuthKindSession))
	rr := httptest.NewRecorder()
	handler(rr, r)
	return rr
}

// everyClientSees compares what a personal link, the public link and the
// owner's preview give of the approved collections, and of one photo.
func (m *clientMatrix) everyClientSees(when, choice string, want []string, photoSHA string, photo int, jana, anyone *testClient) {
	t := m.f.t
	t.Helper()
	preview := m.must("author", "POST", previewPath, fmt.Sprintf(`{"version":%d,%s}`, m.shared, choice), 200).Body.Bytes()
	var data struct{ Data json.RawMessage }
	if err := json.Unmarshal(preview, &data); err != nil {
		t.Fatal(err)
	}
	file := fmt.Sprintf("/api/v1/pages/@%s/artifact/client-preview/files/%s?version=%d&workspace_id=%s", m.page, photoSHA, m.shared, rbacWS)
	for _, reader := range []struct {
		name  string
		data  string
		photo func() int
	}{
		{"a personal link", jana.do("GET", "/data", "").Body.String(), func() int { return jana.do("GET", "/files/"+photoSHA, "").Code }},
		{"the public link", anyone.do("GET", "/data", "").Body.String(), func() int { return anyone.do("GET", "/files/"+photoSHA, "").Code }},
		{"the preview", string(data.Data), func() int { return m.do("author", "GET", file, "").Code }},
	} {
		var got struct {
			Collections []struct {
				Documents []struct{ Value map[string]any }
			}
		}
		if err := json.Unmarshal([]byte(reader.data), &got); err != nil || len(got.Collections) != len(want) {
			t.Fatalf("%s: %v %s", reader.name, err, reader.data)
		}
		var parts []string
		for _, c := range got.Collections {
			list := []string{}
			for _, d := range c.Documents {
				for _, v := range d.Value {
					list = append(list, fmt.Sprint(v))
				}
			}
			parts = append(parts, strings.Join(list, " "))
		}
		if !slices.Equal(parts, want) {
			t.Errorf("%s, %s: %q, want %q", when, reader.name, parts, want)
		}
		if photoSHA != "" && reader.photo() != photo {
			t.Errorf("%s, %s: the photo does not answer %d", when, reader.name, photo)
		}
	}
}

// Whoever reads as a client, by a personal link, by the public one or as the
// owner's preview, gets the same: what was approved last, and what is hidden or
// taken away is gone at once.
func TestEveryClientSeesTheFormApprovedLast(t *testing.T) {
	m := newPublicMatrix(t)
	const day = "2026-12-20"
	seedDataRow(t, m, "diary", day, `{"title":"Beds"}`)
	beds := m.photoOn("diary", day, "beds large", "beds small")
	mustExec(t, m.f.db, `UPDATE artifact_data_documents SET updated_by='agent:a:run' WHERE id=?`, day)
	app := `{"schema_version":1,"title":"Garden","screens":[{"id":"home","title":"Home","blocks":[
		{"id":"d","type":"cards","photos":true,"source":{"collection":"diary"},"fields":{"title":"title"}},
		{"id":"c","type":"chart","title":"Work","kind":"bar","source":{"collection":"sales"},"label":"amount","series":[{"field":"amount","name":"Amount"}]}]}]}`
	raw, _ := json.Marshal(map[string]any{"base_version": m.latest(), "entrypoint": "app.json", "files": []map[string]string{
		{"path": "app.json", "media_type": "application/json", "content": app},
		{"path": "dashboard.json", "media_type": "application/json", "content": `{"schema_version":1,"collections":["diary","sales","internal"]}`}}})
	m.shareVersion(string(raw))
	const choice = `"collections":{"diary":["title"],"sales":["amount"]},"forms":[],"files":[]`
	m.must("author", "PUT", releasePath, fmt.Sprintf(`{"base_release":1,"version":%d,%s}`, m.shared, choice), 200)
	jana, anyone := m.invite("jana@example.com", "").signIn(), m.anyone()

	sees := func(when, diary, sales string, photo int) {
		t.Helper()
		m.everyClientSees(when, choice, []string{diary, sales}, beds[1], photo, jana, anyone)
	}
	version := func(collection, id string) int {
		return m.count(`SELECT version FROM artifact_data_documents WHERE page_id=? AND collection=? AND id=?`, m.page, collection, id)
	}
	// As the owner decided about both before, so a change by a token waits.
	mustExec(t, m.f.db, `UPDATE artifact_data_documents SET shown_at='2026-12-22T00:00:00Z',shown_by_user_id=? WHERE page_id=?`, rbacUserID("author"), m.page)
	job := ""
	if err := m.f.db.QueryRow(`SELECT id FROM artifact_data_documents WHERE page_id=? AND collection='sales'`, m.page).Scan(&job); err != nil {
		t.Fatal(err)
	}
	write := func(collection, id, value string, at int) {
		t.Helper()
		m.must("author", "POST", "/api/v1/pages/matrix/artifact/data/"+collection, fmt.Sprintf(`{"base_version":%d,"documents":[{"id":%q,"ifVersion":%d,"value":%s}]}`, m.latest(), id, at, value), 200)
	}
	sees("before", "Beds", "4242", 200)
	write("diary", day, `{"title":"UNSEEN"}`, version("diary", day))
	write("sales", job, `{"amount":77}`, version("sales", job))
	write("sales", "zz-new", `{"amount":88}`, 0)
	sees("changed", "Beds", "4242", 200)
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=? AND json_extract(metadata,'$.reason')='changed'`, auditActionArtifactEntryHidden); n != 2 {
		t.Errorf("%d records of what waits, want 2: a new row was never seen", n)
	}

	// What an agent wrote is counted as clients see it, also after a person changed it.
	if link := publicLinkOf(t, m.must("author", "GET", publicPath, "", 200)); link.Shows == nil || link.Shows.AgentEntries != 1 {
		t.Errorf("the public link says %+v", link.Shows)
	}
	// A task stays ticked for them the same way.
	mustExec(t, m.f.db, `UPDATE artifact_entry_approved SET value_json=json_set(value_json,'$.done',json('true')) WHERE document_id=?`, day)
	tx, err := m.f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	done, err := clientDone(t.Context(), tx, artifacts.VersionKey{WorkspaceID: rbacWS, PageID: m.page}, []string{"diary"})
	_ = tx.Rollback()
	if err != nil || !done["diary"][day] {
		t.Errorf("tasks clients see: %v %v", done, err)
	}

	read := func(user, collection string) (out artifactDataResponse) {
		t.Helper()
		rr := m.session(user, "GET", fmt.Sprintf("/api/v1/pages/matrix/artifact/data/%s?version=%d", collection, m.shared), "", m.f.r.pages.GetArtifactData, "collection", collection)
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
			t.Fatalf("read: %d %s", rr.Code, rr.Body)
		}
		return out
	}
	if d := read("author", "diary"); d.WaitingSet != nil || !d.Documents[0].EarlierShown || *d.Documents[0].PhotosShown {
		t.Errorf("the owner reads %+v", d)
	}
	set := read("author", "sales").WaitingSet
	if set == nil || set.Waiting != 2 || !set.EarlierShown || set.Hidden || set.Digest == "" {
		t.Fatalf("the owner reads the chart: %+v", set)
	}
	if d := read("wsowner", "sales"); d.WaitingSet != nil {
		t.Errorf("somebody else reads %+v", d.WaitingSet)
	}
	show := func(user, digest string, shown bool) *httptest.ResponseRecorder {
		return m.session(user, "POST", "/api/v1/pages/matrix/artifact/data/sales/show", fmt.Sprintf(`{"digest":%q,"shown":%t}`, digest, shown), m.f.r.pages.ShowArtifactSet, "collection", "sales")
	}
	code := func(what string, rr *httptest.ResponseRecorder, status int, want string) {
		t.Helper()
		if rr.Code != status || !strings.Contains(rr.Body.String(), want) {
			t.Errorf("%s: %d %s, want %d %s", what, rr.Code, rr.Body, status, want)
		}
	}
	code("a token", m.do("author", "POST", "/api/v1/pages/matrix/artifact/data/sales/show", fmt.Sprintf(`{"digest":%q,"shown":true}`, set.Digest)), 403, "content_needs_session")
	if rr := show("wsadmin", set.Digest, true); rr.Code/100 != 4 {
		t.Errorf("an administrator shows a chart: %d %s", rr.Code, rr.Body)
	}
	code("one row of it", m.session("author", "POST", "/", fmt.Sprintf(`{"version":%d}`, version("sales", job)), m.f.r.pages.ShowArtifactEntry, "collection", "sales", "document", job), 409, "entry_in_set")
	code("other data", show("author", strings.Repeat("0", 64), true), 409, "artifact_data_conflict")
	sees("refused", "Beds", "4242", 200)
	code("the owner", show("author", set.Digest, true), 200, `"shown":true`)
	sees("the chart shown", "Beds", "77 88", 200)
	if n := m.count(`SELECT count(*) FROM audit_logs WHERE action=? AND json_extract(metadata,'$.rows')=2`, auditActionArtifactEntryShown); n != 1 {
		t.Errorf("%d records of showing the chart", n)
	}

	// Taken away by somebody with a token: gone everywhere, and nothing else is.
	rr := m.do("author", "DELETE", fmt.Sprintf("/api/v1/pages/matrix/artifact/data/diary/%s/photos/%s?row_version=%d", day, beds[0], version("diary", day)), "")
	if rr.Code != 200 {
		t.Fatalf("remove a photo: %d %s", rr.Code, rr.Body)
	}
	sees("the photo removed", "Beds", "77 88", 404)
	code("hide", m.session("author", "POST", "/", fmt.Sprintf(`{"version":%d,"shown":false}`, version("diary", day)), m.f.r.pages.ShowArtifactEntry, "collection", "diary", "document", day), 200, "")
	sees("the entry hidden", "", "77 88", 404)
	code("hide the chart", show("author", "", false), 200, `"shown":false`)
	sees("the chart hidden", "", "", 404)
}

// Clients never start to see a chart in the middle of a refresh, and a refresh
// that nobody ended does not keep them out.
func TestAChartIsNotOpenedDuringARefresh(t *testing.T) {
	m := newPublicMatrix(t)
	chart := func(name string) {
		app := `{"schema_version":1,"title":"Garden","screens":[{"id":"home","title":"Home","blocks":[
			{"id":"c","type":"chart","title":"Work","kind":"bar","source":{"collection":"` + name + `"},"label":"amount","series":[{"field":"amount","name":"Amount"}]}]}]}`
		raw, _ := json.Marshal(map[string]any{"base_version": m.latest(), "entrypoint": "app.json", "files": []map[string]string{
			{"path": "app.json", "media_type": "application/json", "content": app},
			{"path": "dashboard.json", "media_type": "application/json", "content": `{"schema_version":1,"collections":["sales","internal"]}`}}})
		m.shareVersion(string(raw))
	}
	chart("sales")
	const started = `strftime('%Y-%m-%dT%H:%M:%SZ','now')`
	mustExec(t, m.f.db, `INSERT INTO artifact_data_runs(id,workspace_id,page_id,collection,state,started_by,started_at,code_version,start_generation,idempotency_key) VALUES('run_1',?,?,'sales','running','x',`+started+`,1,1,'k')`, rbacWS, m.page)
	release := func(base int) *httptest.ResponseRecorder {
		return m.do("author", "PUT", releasePath, fmt.Sprintf(`{"base_release":%d,"version":%d,"collections":{"sales":["amount"]},"forms":[],"files":[]}`, base, m.shared))
	}
	public := func() *httptest.ResponseRecorder {
		return m.signedIn("author", fmt.Sprintf(`{"release":%d}`, m.count(`SELECT release FROM artifact_client_releases WHERE page_id=?`, m.page)), m.f.r.pages.TurnOnPublicLink)
	}
	want := func(what string, rr *httptest.ResponseRecorder, status int) {
		t.Helper()
		if rr.Code != status || (status == 409) != strings.Contains(rr.Body.String(), "client_data_refreshing") {
			t.Errorf("%s: %d %s", what, rr.Code, rr.Body)
		}
	}
	want("a version that adds the chart", release(1), 409)
	want("the public link of a version without it", public(), 200)
	mustExec(t, m.f.db, `UPDATE artifact_client_releases SET public_id=NULL,public_at=NULL`)
	mustExec(t, m.f.db, `UPDATE artifact_data_runs SET started_at='2026-01-01T00:00:00Z'`)
	incomplete := func(want bool) {
		t.Helper()
		if out := m.must("author", "GET", publicPath, "", 200).Body.String(); strings.Contains(out, `"incomplete_data":true`) != want {
			t.Errorf("incomplete data %t is not said: %s", want, out)
		}
	}
	want("after a crashed refresh", release(1), 200)
	incomplete(true)
	mustExec(t, m.f.db, `UPDATE artifact_data_collections SET hidden_from_clients=1 WHERE name='sales'`)
	incomplete(false)
	mustExec(t, m.f.db, `UPDATE artifact_data_collections SET hidden_from_clients=0`)
	mustExec(t, m.f.db, `UPDATE artifact_data_runs SET started_at=`+started)
	want("the public link of the chart", public(), 409)
	if n := m.count(`SELECT count(*) FROM artifact_client_releases WHERE public_id IS NOT NULL`); n != 0 {
		t.Error("the link is on")
	}
	want("another version with the chart clients see already", release(2), 200)
	mustExec(t, m.f.db, `UPDATE artifact_data_runs SET state='succeeded',finished_at=started_at,finished_by='x',end_generation=1`)
	incomplete(false)
	want("after the refresh", public(), 200)
}

// A row the owner hid by itself stays with the team when the owner hides the
// whole chart, a refresh writes over it, and the chart is shown again.
func TestARowHiddenByItselfOutlastsItsChart(t *testing.T) {
	m := newPublicMatrix(t)
	raw, _ := json.Marshal(map[string]any{"base_version": m.latest(), "entrypoint": "app.json", "files": []map[string]string{
		{"path": "app.json", "media_type": "application/json", "content": `{"schema_version":1,"title":"Garden","screens":[{"id":"home","title":"Home","blocks":[
			{"id":"c","type":"chart","title":"Work","kind":"bar","source":{"collection":"work"},"label":"n","series":[{"field":"n","name":"N"}]}]}]}`},
		{"path": "dashboard.json", "media_type": "application/json", "content": `{"schema_version":1,"collections":["work","sales","internal"]}`}}})
	m.shareVersion(string(raw))
	const choice = `"collections":{"work":["n"]},"forms":[],"files":[]`
	refresh := func(offset int, ids ...string) {
		t.Helper()
		var documents []string
		for i, id := range ids {
			documents = append(documents, fmt.Sprintf(`{"id":%q,"ifVersion":%d,"value":{"n":%d}}`, id, m.count(`SELECT COALESCE(max(version),0) FROM artifact_data_documents WHERE page_id=? AND collection='work' AND id=?`, m.page, id), offset+i+1))
		}
		m.must("author", "POST", "/api/v1/pages/matrix/artifact/data/work", fmt.Sprintf(`{"base_version":%d,"documents":[%s]}`, m.latest(), strings.Join(documents, ",")), 200)
	}
	refresh(0, "a", "b", "c")
	mustExec(t, m.f.db, `UPDATE artifact_data_documents SET shown_at='2026-12-22T00:00:00Z',shown_by_user_id=? WHERE collection='work'`, rbacUserID("author"))
	m.must("author", "PUT", releasePath, fmt.Sprintf(`{"base_release":1,"version":%d,%s}`, m.shared, choice), 200)
	jana, anyone := m.invite("jana@example.com", "").signIn(), m.anyone()
	sees := func(when, want string) {
		t.Helper()
		m.everyClientSees(when, choice, []string{want}, "", 0, jana, anyone)
	}
	read := func() (out artifactDataResponse, hidden string) {
		t.Helper()
		rr := m.session("author", "GET", fmt.Sprintf("/api/v1/pages/matrix/artifact/data/work?version=%d", m.shared), "", m.f.r.pages.GetArtifactData, "collection", "work")
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
			t.Fatalf("read: %d %s", rr.Code, rr.Body)
		}
		for _, d := range out.Documents {
			if d.KeptHidden {
				hidden += d.ID
			}
		}
		return out, hidden
	}
	show := func(shown bool) {
		t.Helper()
		digest := ""
		if out, _ := read(); out.WaitingSet != nil {
			digest = out.WaitingSet.Digest
		}
		if rr := m.session("author", "POST", "/", fmt.Sprintf(`{"digest":%q,"shown":%t}`, digest, shown), m.f.r.pages.ShowArtifactSet, "collection", "work"); rr.Code != 200 {
			t.Fatalf("show the chart, %t: %d %s", shown, rr.Code, rr.Body)
		}
	}

	sees("before", "1 2 3")
	if rr := m.session("author", "POST", "/", `{"version":1,"shown":false}`, m.f.r.pages.ShowArtifactEntry, "collection", "work", "document", "b"); rr.Code != 200 {
		t.Fatalf("hide one row: %d %s", rr.Code, rr.Body)
	}
	sees("one row hidden", "1 3")
	show(false)
	sees("the chart hidden", "")
	refresh(10, "a", "b", "c", "d")
	sees("refreshed while hidden", "")
	if out, hidden := read(); hidden != "b" || out.WaitingSet == nil || !out.WaitingSet.Hidden || out.WaitingSet.Waiting != 3 {
		t.Errorf("the owner reads that %q is hidden by itself, %+v", hidden, out.WaitingSet)
	}
	show(true)
	sees("the chart shown again", "11 13 14")
	refresh(20, "a", "b", "c", "d")
	sees("the next refresh", "11 13 14")
	if _, hidden := read(); hidden != "b" {
		t.Errorf("hidden by itself: %q", hidden)
	}
	show(true)
	sees("shown", "21 23 24")
}

// The data of a chart that waits stays together when the owner approves a
// version that shows it in another way, and the chart comes back later.
func TestAChartThatWaitsStaysWholeInEveryVersion(t *testing.T) {
	for name, between := range map[string]string{
		"without it": `{"id":"c","type":"table","title":"Sales","source":{"collection":"sales"},"columns":[{"field":"amount","label":"Amount"}]}`,
		"as a table": `{"id":"c","type":"table","title":"Work","source":{"collection":"work"},"columns":[{"field":"n","label":"N"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			m := newPublicMatrix(t)
			releases := 1
			share := func(block string) {
				t.Helper()
				raw, _ := json.Marshal(map[string]any{"base_version": m.latest(), "entrypoint": "app.json", "files": []map[string]string{
					{"path": "app.json", "media_type": "application/json", "content": `{"schema_version":1,"title":"Garden","screens":[{"id":"home","title":"Home","blocks":[` + block + `]}]}`},
					{"path": "dashboard.json", "media_type": "application/json", "content": `{"schema_version":1,"collections":["work","sales","internal"]}`}}})
				m.shareVersion(string(raw))
			}
			approve := func(block, choice string) {
				t.Helper()
				share(block)
				if rr := m.signedIn("author", fmt.Sprintf(`{"base_release":%d,"version":%d,%s}`, releases, m.shared, choice), m.f.r.pages.PutClientRelease); rr.Code != 200 {
					t.Fatalf("approve: %d %s", rr.Code, rr.Body)
				}
				releases++
			}
			write := func(id string, n int) {
				t.Helper()
				m.must("author", "POST", "/api/v1/pages/matrix/artifact/data/work", fmt.Sprintf(`{"base_version":%d,"documents":[{"id":%q,"ifVersion":%d,"value":{"n":%d}}]}`,
					m.latest(), id, m.count(`SELECT COALESCE(max(version),0) FROM artifact_data_documents WHERE page_id=? AND collection='work' AND id=?`, m.page, id), n), 200)
			}
			const chart, choice = `{"id":"c","type":"chart","title":"Work","kind":"bar","source":{"collection":"work"},"label":"n","series":[{"field":"n","name":"N"}]}`, `"collections":{"work":["n"]},"forms":[],"files":[]`
			none := choice
			if name == "without it" {
				none = `"collections":{"sales":["amount"]},"forms":[],"files":[]`
			}
			share(chart)
			write("a", 1)
			write("b", 2)
			approve(chart, choice)
			mustExec(t, m.f.db, `UPDATE artifact_data_documents SET shown_at='2026-12-22T00:00:00Z',shown_by_user_id=? WHERE collection='work'`, rbacUserID("author"))
			write("a", 11)
			jana, anyone := m.invite("jana@example.com", "").signIn(), m.anyone()
			sees := func(when, want string) {
				t.Helper()
				m.everyClientSees(when, choice, []string{want}, "", 0, jana, anyone)
			}
			sees("the chart waits", "1 2")
			approve(between, none)
			write("b", 12)
			write("c", 13)
			if name == "as a table" {
				sees("a table", "1 2")
			}
			approve(chart, choice)
			sees("the chart is back", "1 2")
			rr := m.session("author", "GET", fmt.Sprintf("/api/v1/pages/matrix/artifact/data/work?version=%d", m.shared), "", m.f.r.pages.GetArtifactData, "collection", "work")
			var out artifactDataResponse
			if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil || out.WaitingSet == nil || out.WaitingSet.Waiting != 3 {
				t.Fatalf("the owner reads %d %s", rr.Code, rr.Body)
			}
			if rr := m.session("author", "POST", "/", fmt.Sprintf(`{"digest":%q,"shown":true}`, out.WaitingSet.Digest), m.f.r.pages.ShowArtifactSet, "collection", "work"); rr.Code != 200 {
				t.Fatalf("show: %d %s", rr.Code, rr.Body)
			}
			sees("shown", "11 12 13")
			if n := m.count(`SELECT count(*) FROM artifact_data_collections WHERE waits_as_whole`); n != 0 {
				t.Errorf("%d are kept as a whole after that", n)
			}
		})
	}
}
