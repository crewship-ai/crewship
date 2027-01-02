package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// proposalsRig has an entry and, from the agent's run for the owner, a text and
// a photo that wait for another day.
func newProposalsRig(t *testing.T) *entryPhotosRig {
	t.Helper()
	g := newEntryPhotosRig(t)
	g.allow(t)
	contentReply(t, g.add("2026-12-21", "Fence", 0, ""), 200)
	mustExec(t, g.f.rig.db, `UPDATE chats SET client_text_read_at='2026-12-22T10:00:00Z'`)
	contentReply(t, g.add("2026-12-22", "UNSEEN-TEXT", 0, `[{"path":"/crew/shared/beds.jpg","alt":"UNSEEN-PHOTO"}]`), 200)
	return g
}

// What waits is read by the owner of the App, and by the person it came from
// while they may read the App. No other right of reading brings it.
func TestWhoReadsArtifactProposals(t *testing.T) {
	g := newProposalsRig(t)
	db, owner, admin := g.f.rig.db, g.f.a.HumanUserID, g.f.rig.adminID
	all := g.proposals(t, owner)
	if !all.CanDecide || len(all.Proposals) != 2 || all.Proposals[0].Kind != "text" || !strings.Contains(string(all.Proposals[0].Value), "UNSEEN-TEXT") {
		t.Fatalf("the owner: %+v", all)
	}
	photo := all.Proposals[1]
	picture := func(sha string) string { return "proposals/" + photo.ID + "/photos/" + sha + "?version=2" }
	for _, copy := range []string{photo.Photo.Large.SHA256, photo.Photo.Small.SHA256} {
		if w := g.request(owner, "GET", picture(copy), "", true); w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" || w.Body.Len() == 0 {
			t.Errorf("the owner's photo: %d %v", w.Code, w.Header())
		}
	}
	if w := g.request(owner, "GET", picture(strings.Repeat("0", 64)), "", true); w.Code != 404 {
		t.Errorf("a photo that is not in it: %d", w.Code)
	}
	if w := g.request(owner, "GET", "proposals/"+all.Proposals[0].ID+"/photos/"+photo.Photo.Large.SHA256+"?version=2", "", true); w.Code != 404 {
		t.Errorf("the photo through the text: %d", w.Code)
	}

	// A token of the owner, which an agent may hold.
	for _, path := range []string{"proposals?version=2", picture(photo.Photo.Large.SHA256)} {
		if out := contentReply(t, g.request(owner, "GET", path, "", false), 403); out["code"] != "content_needs_session" {
			t.Errorf("a token reads %s: %v", path, out)
		}
	}

	sees := func(name, user string, want int, decides bool) {
		t.Helper()
		got := g.proposals(t, user)
		if len(got.Proposals) != want || got.CanDecide != decides {
			t.Errorf("%s: %+v, want %d", name, got, want)
		}
		for _, p := range got.Proposals {
			if !decides && (p.CanAccept || p.CanShow) {
				t.Errorf("%s is offered a decision", name)
			}
		}
		status := 200
		if want == 0 {
			status = 404
		}
		if w := g.request(user, "GET", picture(photo.Photo.Large.SHA256), "", true); w.Code != status {
			t.Errorf("%s, the photo: %d, want %d", name, w.Code, status)
		}
		if !decides {
			for _, decision := range []string{"accept", "show", "discard"} {
				if w := g.decide(user, photo.ID, decision, true); w.Code/100 != 4 {
					t.Errorf("%s decides %s: %d", name, decision, w.Code)
				}
			}
		}
	}
	mustExec(t, db, `UPDATE pages SET private_audience=0 WHERE id=?`, g.page)
	g.grant(t, g.page, "user", admin, "write")
	sees("somebody with Edit", admin, 0, false)
	// Nor does the App's data say that something waits.
	for _, user := range []string{owner, admin} {
		if body := g.request(user, "GET", "data/diary?version=2", "", true).Body.String(); strings.Contains(body, "UNSEEN") || strings.Contains(body, "2026-12-22") || strings.Contains(body, photo.Photo.Large.SHA256) || !strings.Contains(body, "Fence") {
			t.Errorf("the data: %s", body)
		}
	}
	mustExec(t, db, `DELETE FROM page_grants WHERE subject_id=?`, admin)
	if w := g.request(g.reader(t), "GET", "proposals?version=2", "", true); w.Code != 404 {
		t.Errorf("a member without access: %d", w.Code)
	}

	// The App goes to somebody else. They get all of it; the earlier owner, a
	// plain member now, keeps what came from them, only while they may read.
	mustExec(t, db, `INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,run_id,human_user_id,proposed_at) VALUES('of-another',?,?,'diary','2026-12-19','text',1,'{}','r',?,'2026-12-23T00:00:00Z')`, g.f.a.WorkspaceID, g.page, admin)
	mustExec(t, db, `UPDATE pages SET owner_user_id=? WHERE id=?`, admin, g.page)
	mustExec(t, db, `UPDATE workspace_members SET role='MEMBER' WHERE user_id=?`, owner)
	sees("the new owner", admin, 3, true)
	if w := g.request(owner, "GET", "proposals?version=2", "", true); w.Code != 404 {
		t.Errorf("the earlier owner without access: %d %s", w.Code, w.Body)
	}
	if w := g.request(owner, "GET", picture(photo.Photo.Large.SHA256), "", true); w.Code != 404 {
		t.Errorf("the earlier owner's photo without access: %d", w.Code)
	}
	mustExec(t, db, `UPDATE artifact_version_heads SET shared_version=2 WHERE page_id=?`, g.page)
	g.grant(t, g.page, "user", owner, "read")
	sees("the earlier owner with Read", owner, 2, false)
	if w := g.decide(admin, photo.ID, "discard", true); w.Code != 200 {
		t.Errorf("the new owner decides: %d %s", w.Code, w.Body)
	}
}

// Another chat of the same agent learns nothing of what waits, and cannot take
// its place.
func TestAnAgentKnowsOnlyWhatThisChatProposed(t *testing.T) {
	g := newProposalsRig(t)
	targets := func() string { return g.tool(artifactContentTargets, "", `{}`).Body.String() }
	if body := targets(); !strings.Contains(body, `"waiting":[{"date":"2026-12-22","text":true,"photos":1}]`) {
		t.Errorf("this chat: %s", body)
	}
	mustExec(t, g.f.rig.db, `UPDATE artifact_entry_proposals SET chat_id=NULL`)
	if body := targets(); strings.Contains(body, "waiting") || strings.Contains(body, "2026-12-22") {
		t.Errorf("another chat: %s", body)
	}
	w := g.add("2026-12-22", "Mine", 0, "")
	if out := contentReply(t, w, 409); out["code"] != "entry_of_others" || strings.Contains(w.Body.String(), "UNSEEN") {
		t.Errorf("the day of another chat: %s", w.Body)
	}
}

// Every refusal says what to do instead, and changes nothing.
func TestArtifactProposalDecisions(t *testing.T) {
	g := newProposalsRig(t)
	owner := g.f.a.HumanUserID
	find := func(kind string) string {
		t.Helper()
		for _, p := range g.proposals(t, owner).Proposals {
			if p.Kind == kind {
				return p.ID
			}
		}
		t.Fatalf("no %s waits", kind)
		return ""
	}
	refused := func(name, kind, decision, code string) {
		t.Helper()
		id := find(kind)
		if out := contentReply(t, g.decide(owner, id, decision, true), 409); out["code"] != code {
			t.Errorf("%s: %v", name, out)
		}
		if find(kind) != id {
			t.Errorf("%s: it does not wait any more", name)
		}
	}
	// The team gets the text, clients nothing. When the owner has hidden the
	// entry, showing the photo would bring it back.
	if w := g.decide(owner, find("text"), "accept", true); w.Code != 200 {
		t.Fatalf("accept: %d %s", w.Code, w.Body)
	}
	docs, _ := g.read(t, owner)
	if d := docs["2026-12-22"]; d.PhotosShown == nil || *d.PhotosShown || len(d.Photos) != 0 || d.OlderWaiting {
		t.Fatalf("accepted for the team: %+v", d)
	}
	if w := g.request(owner, "POST", "data/diary/2026-12-22/photos/show", fmt.Sprintf(`{"version":%d,"shown":false}`, g.version(t, "2026-12-22")), true); w.Code != 200 {
		t.Fatalf("hide the entry: %d %s", w.Code, w.Body)
	}
	refused("the entry is hidden", "photo", "show", "proposal_shows_more")
	if w := g.request(owner, "POST", "data/diary/2026-12-22/photos/show", fmt.Sprintf(`{"version":%d}`, g.version(t, "2026-12-22")), true); w.Code != 200 {
		t.Fatalf("show the entry: %d %s", w.Code, w.Body)
	}
	refused("clients see the entry", "photo", "accept", "proposal_hides")
	contentReply(t, g.add("2026-12-22", "Other words", g.version(t, "2026-12-22"), ""), 200)
	body := fmt.Sprintf(`{"base_version":2,"documents":[{"id":"2026-12-22","ifVersion":%d,"value":{"title":"By the owner","date":"2026-12-22"}}]}`, g.version(t, "2026-12-22"))
	if w := g.person(owner, "POST", "/api/v1/pages/garden/artifact/data/diary", body, true, g.router.pages.BatchArtifactData); w.Code != 200 {
		t.Fatalf("the owner writes: %d %s", w.Code, w.Body)
	}
	refused("the owner wrote since", "text", "show", "proposal_stale")
	if w := g.decide(owner, find("text"), "discard", true); w.Code != 200 {
		t.Errorf("discard: %d %s", w.Code, w.Body)
	}
	mustExec(t, g.f.rig.db, `DELETE FROM artifact_client_releases`)
	refused("without clients", "photo", "show", "proposal_no_clients")
	if w := g.decide(owner, find("photo"), "accept", true); w.Code != 200 {
		t.Errorf("accept a photo: %d %s", w.Code, w.Body)
	}
	for action, want := range map[string]int{auditActionArtifactEntryAccepted: 2, auditActionArtifactEntryDiscarded: 1} {
		if n := g.count(t, `SELECT count(*) FROM audit_logs WHERE action=? AND json_extract(metadata,'$.proposal_id') LIKE 'aep_%' AND metadata NOT LIKE '%UNSEEN%'`, action); n != want {
			t.Errorf("%s: %d records, want %d", action, n, want)
		}
	}
}

// The owner removed the collection from the App: what waits for it counts still,
// so they see it and can discard it, and nothing else.
func TestAProposalForARemovedCollectionCanBeDiscarded(t *testing.T) {
	g := newProposalsRig(t)
	owner := g.f.a.HumanUserID
	mustExec(t, g.f.rig.db, `INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,run_id,human_user_id,proposed_at) VALUES('left',?,?,'removed','2026-12-19','text',1,'{"title":"Left"}','r',?,'2026-12-23T00:00:00Z')`, g.f.a.WorkspaceID, g.page, owner)
	find := func() (out *artifactProposal) {
		for _, p := range g.proposals(t, owner).Proposals {
			if p.NoPlace != (p.ID == "left") {
				t.Errorf("no place: %+v", p)
			}
			if p.ID == "left" {
				out = &p
			}
		}
		return out
	}
	if p := find(); p == nil || p.CanAccept || p.CanShow {
		t.Fatalf("the owner's list: %+v", p)
	}
	for _, decision := range []string{"accept", "show"} {
		if out := contentReply(t, g.decide(owner, "left", decision, true), 409); out["code"] != "proposal_no_place" {
			t.Errorf("%s: %v", decision, out)
		}
	}
	if w := g.decide(owner, "left", "discard", true); w.Code != 200 || find() != nil {
		t.Errorf("discard: %d %s", w.Code, w.Body)
	}
}

// Administrators read the audit, and what waits is for the owner alone.
func TestTheAuditDoesNotSayThatSomethingWaits(t *testing.T) {
	g := newProposalsRig(t)
	var waits, not string
	for day, meta := range map[string]*string{"2026-12-22": &waits, "2026-12-21": &not} {
		if err := g.f.rig.db.QueryRow(`SELECT (SELECT group_concat(key) FROM (SELECT key FROM json_each(metadata) WHERE key<>'photos' ORDER BY key)) FROM audit_logs WHERE action=? AND json_extract(metadata,'$.document')=?`, auditActionArtifactEntryAdded, day).Scan(meta); err != nil {
			t.Fatal(err)
		}
	}
	if waits != not || strings.Contains(waits, "wait") {
		t.Errorf("an entry that waits: %s\none that does not: %s", waits, not)
	}
}

// Rows that waited before the reason was kept are counted for the owner alone,
// until the owner has decided about each.
func TestOlderWaitingEntriesAreForTheOwner(t *testing.T) {
	g := newEntryPhotosRig(t)
	g.allow(t)
	owner, editor := g.f.a.HumanUserID, g.f.rig.adminID
	for _, day := range []string{"2026-12-01", "2026-12-02"} {
		contentReply(t, g.add(day, "Old", 0, ""), 200)
	}
	mustExec(t, g.f.rig.db, `UPDATE artifact_data_documents SET awaits_show=1`)
	mustExec(t, g.f.rig.db, `UPDATE pages SET private_audience=0 WHERE id=?`, g.page)
	g.grant(t, g.page, "user", editor, "write")
	older := func(user string) (n int) {
		t.Helper()
		docs, _ := g.read(t, user)
		if len(docs) != 2 {
			t.Fatalf("the team lost entries: %+v", docs)
		}
		for _, d := range docs {
			if d.OlderWaiting {
				n++
			}
		}
		return n
	}
	if older(owner) != 2 || older(editor) != 0 {
		t.Errorf("%d for the owner, %d for somebody with Edit", older(owner), older(editor))
	}
	for i, day := range []string{"2026-12-01", "2026-12-02"} {
		if w := g.request(owner, "POST", "data/diary/"+day+"/photos/show", fmt.Sprintf(`{"version":%d,"shown":%v}`, g.version(t, day), i == 0), true); w.Code != 200 {
			t.Fatalf("decide: %d %s", w.Code, w.Body)
		}
		if n := older(owner); n != 1-i {
			t.Errorf("%d left after %d decisions", n, i+1)
		}
	}
}

// Clients get the photo the owner chose and hear of nothing else.
func TestAClientGetsOnlyTheProposalThatWasShown(t *testing.T) {
	m := newClientMatrix(t)
	seedDataRow(t, m, "diary", "2026-12-20", `{"title":"Beds"}`)
	propose := func(id string) (digests [2]string) {
		const day = "2026-12-20"
		digests = m.photoOn("diary", day, id+" large", id+" small")
		mustExec(t, m.f.db, `INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,sha256,width,height,small_sha256,small_width,small_height,media_type,alt,run_id,proposed_at)
			VALUES(?,?,?,'diary',?,'photo',9,json_object('date',?),?,900,600,?,640,427,'image/jpeg','Alt of '||?,'r','2026-12-23T00:00:00Z')`, id, rbacWS, m.page, day, day, digests[0], digests[1], id)
		mustExec(t, m.f.db, `DELETE FROM artifact_entry_photos`)
		return digests
	}
	chosen, other := propose("chosen"), propose("other")
	m.clientDiary(`,"photos":true`, clientDiaryRelease)
	c := m.invite("jana@example.com", "").signIn()
	look := func() string {
		t.Helper()
		rr := c.do("GET", "/data", "")
		if rr.Code != 200 || strings.Contains(rr.Body.String(), "other") || c.do("GET", "/files/"+other[0], "").Code != 404 {
			t.Fatalf("data: %d %s", rr.Code, rr.Body)
		}
		return rr.Body.String()
	}
	if got := look(); strings.Contains(got, "photos") || c.do("GET", "/files/"+chosen[0], "").Code != 404 {
		t.Errorf("before: %s", got)
	}
	if rr := m.signedIn("author", `{"decision":"show"}`, func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("proposal", "chosen")
		m.f.r.pages.DecideArtifactProposal(w, r)
	}); rr.Code != 200 {
		t.Fatalf("show: %d %s", rr.Code, rr.Body)
	}
	var out struct {
		Collections []struct {
			Documents []struct{ Photos []struct{ Alt string } }
		}
	}
	if err := json.Unmarshal([]byte(look()), &out); err != nil || len(out.Collections[0].Documents) != 1 || len(out.Collections[0].Documents[0].Photos) != 1 || out.Collections[0].Documents[0].Photos[0].Alt != "Alt of chosen" {
		t.Errorf("after: %+v %v", out, err)
	}
	if rr := c.do("GET", "/files/"+chosen[0], ""); rr.Code != 200 || rr.Body.String() != "chosen large" {
		t.Errorf("the photo: %d", rr.Code)
	}
}

// The App of the owner asks again and again; without anything that waits the
// answer comes also while somebody writes.
func TestNoProposalsAreReadBesideAWrite(t *testing.T) {
	g := newProposalsRig(t)
	owner := g.f.a.HumanUserID
	mustExec(t, g.f.rig.db, `DELETE FROM artifact_entry_proposals`)
	contentReply(t, g.request(owner, "GET", "proposals?version=2", "", true), 200) // signs in, which writes
	tx, err := g.f.rig.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`UPDATE document_writer_fence SET seq=seq WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	answered := make(chan artifactProposalsResponse, 1)
	go func() {
		var out artifactProposalsResponse
		r := pagesRequest(t, "GET", "/api/v1/pages/garden/artifact/proposals?version=2", g.f.a.WorkspaceID, owner, "", "")
		r = r.WithContext(context.WithValue(withUser(r.Context(), &AuthUser{ID: owner, SessionID: "session-" + owner}), ctxAuthKind, AuthKindSession))
		r.SetPathValue("slug", "garden")
		w := httptest.NewRecorder()
		g.router.pages.ListArtifactProposals(w, r)
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Errorf("%d %s", w.Code, w.Body)
		}
		answered <- out
	}()
	select {
	case out := <-answered:
		if !out.CanDecide || out.Proposals == nil || len(out.Proposals) != 0 {
			t.Errorf("%+v", out)
		}
	case <-time.After(5 * time.Second):
		t.Error("the read waits for the write")
		_ = tx.Rollback()
		<-answered
	}
	_ = tx.Rollback()
	if w := g.request(owner, "GET", "proposals?version=2", "", false); w.Code != 403 {
		t.Errorf("a token: %d", w.Code)
	}
	if w := g.request(owner, "GET", "proposals?version=99", "", true); w.Code == 200 {
		t.Error("a version that does not exist is answered")
	}
}
