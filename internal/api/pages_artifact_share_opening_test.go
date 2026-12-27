package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// readArtifactShare turns a plain share of a private artifact into what a
// person does: read who gets in, then confirm that list. A body that says
// dry_run or confirm itself is sent as it is.
func readArtifactShare(body string, send func(string) *httptest.ResponseRecorder) string {
	if strings.Contains(body, `"dry_run"`) || strings.Contains(body, `"confirm"`) || !strings.HasSuffix(body, "}") {
		return body
	}
	var seen artifactShareOpening
	if got := send(strings.TrimSuffix(body, "}") + `,"dry_run":true}`); got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &seen) != nil || !seen.EndsPrivate {
		return body
	}
	return confirmArtifactShare(body, seen)
}

func confirmArtifactShare(body string, seen artifactShareOpening) string {
	body = strings.TrimSuffix(body, "}") + fmt.Sprintf(`,"confirm":true,"review_token":%q`, seen.ReviewToken)
	if seen.KeepPublicLinks {
		body += `,"keep_public_links":true`
	}
	if seen.KeepClientLinks {
		body += `,"keep_client_links":true`
	}
	return body + "}"
}

const shareV1 = `{"base_version":1,"version":1}`

type shareRig struct {
	t     *testing.T
	h     *PageHandler
	ws    string
	owner string
	call  func(user, method, path, body string) *httptest.ResponseRecorder
}

// newShareRig is a private artifact of a MEMBER in the folder Plans, whose crew
// that owner is not in.
func newShareRig(t *testing.T) *shareRig {
	t.Helper()
	h, ws, admin, call := artifactProjectFixture(t)
	s := &shareRig{t: t, h: h, ws: ws, owner: "maker", call: call}
	s.member("maker", "MEMBER")
	if w := call(admin, "POST", "artifacts", `{"slug":"three-screens","name":"Three screens",`+strings.TrimPrefix(artifactProjectBody(0, "One"), "{")); w.Code != 201 {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	s.exec(`INSERT INTO page_folders(id,workspace_id,slug,name,owner_crew_id,created_at,updated_at) VALUES('plans-id',?,'plans','Plans','crew-lookout',datetime('now'),datetime('now'))`, ws)
	s.exec(`UPDATE pages SET owner_user_id='maker',folder_id='plans-id' WHERE slug='three-screens'`)
	return s
}

func (s *shareRig) exec(q string, args ...any) { s.t.Helper(); mustExec(s.t, s.h.db, q, args...) }

func (s *shareRig) member(id, role string) {
	s.t.Helper()
	s.exec(`INSERT INTO users(id,email,full_name) VALUES(?,?,?)`, id, id+"@example.com", id)
	s.exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,?)`, generateCUID(), s.ws, id, role)
}

func (s *shareRig) folderEntry(kind, id string, write int) {
	s.t.Helper()
	s.exec(`INSERT INTO page_folder_acl(folder_id,subject_type,subject_id,can_read,can_write,set_at) VALUES('plans-id',?,?,1,?,datetime('now'))`, kind, id, write)
}

func (s *shareRig) grant(user, level string) {
	s.t.Helper()
	s.exec(`INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) SELECT id,'user',?,?,'maker',datetime('now') FROM pages WHERE slug='three-screens'`, user, level)
}

func (s *shareRig) share(user, body string) *httptest.ResponseRecorder {
	return s.call(user, "POST", "three-screens/artifact/share", body)
}

func (s *shareRig) preview(body string) artifactShareOpening {
	s.t.Helper()
	got := s.share(s.owner, strings.TrimSuffix(body, "}")+`,"dry_run":true}`)
	var out artifactShareOpening
	if err := json.Unmarshal(got.Body.Bytes(), &out); got.Code != 200 || err != nil {
		s.t.Fatalf("preview %d %v %s", got.Code, err, got.Body)
	}
	if strings.Contains(strings.ToLower(got.Body.String()), "lookout") {
		s.t.Fatalf("the hidden crew is named: %s", got.Body)
	}
	return out
}

func (s *shareRig) count(q string, args ...any) (n int) {
	s.t.Helper()
	if err := s.h.db.QueryRow(q, args...).Scan(&n); err != nil {
		s.t.Fatal(err)
	}
	return n
}

// untouched is everything a refused share must leave as it was.
func (s *shareRig) untouched() string {
	s.t.Helper()
	return fmt.Sprint(s.count(`SELECT private_audience FROM pages WHERE slug='three-screens'`), s.count(`SELECT h.shared_version FROM artifact_version_heads h JOIN pages p ON p.id=h.page_id WHERE p.slug='three-screens'`),
		s.count(`SELECT count(*) FROM audit_logs`), s.count(`SELECT count(*) FROM journal_entries`), s.count(`SELECT count(*) FROM page_public_tokens WHERE revoked_at IS NULL`))
}

func (s *shareRig) refused(got *httptest.ResponseRecorder, code, before string) {
	s.t.Helper()
	if got.Code != 409 || !strings.Contains(got.Body.String(), `"`+code+`"`) {
		s.t.Fatalf("want 409 %s, got %d %s", code, got.Code, got.Body)
	}
	if after := s.untouched(); after != before {
		s.t.Fatalf("a refused share wrote: %s, before %s", after, before)
	}
}

// The preview names who can open the artifact afterwards, and nobody else: each
// person is asked for it before and after the share.
func TestArtifactShareOpeningIsWhoReallyGetsIn(t *testing.T) {
	s := newShareRig(t)
	for _, id := range []string{"in-folder", "folder-editor", "granted", "commenter", "grant-editor", "outsider", "left", "suspended"} {
		s.member(id, "MEMBER")
	}
	s.member("guest", "MEMBER")
	s.exec(`UPDATE workspace_members SET access_mode='restricted' WHERE user_id='guest'`)
	s.member("boss", "ADMIN")
	s.folderEntry("user", "in-folder", 0)
	s.folderEntry("user", "folder-editor", 1)
	for user, level := range map[string]string{"granted": "read", "guest": "read", "commenter": "comment", "grant-editor": "write", "left": "read", "suspended": "read"} {
		s.grant(user, level)
	}
	s.exec(`DELETE FROM workspace_members WHERE user_id='left'`)
	s.exec(`UPDATE users SET suspended_at=datetime('now') WHERE id='suspended'`)
	if w := s.call(s.owner, "POST", "three-screens/artifact/versions", artifactProjectBody(1, "Two")); w.Code != 200 {
		t.Fatalf("v2 %d %s", w.Code, w.Body)
	}
	people := []string{"in-folder", "folder-editor", "granted", "guest", "commenter", "grant-editor", "outsider", "left", "suspended"}
	read := func(user string) int { return s.call(user, "GET", "three-screens/artifact", "").Code }
	for _, id := range people {
		if code := read(id); code == 200 {
			t.Fatalf("%s opened a private artifact", id)
		}
	}
	const old = `{"base_version":2,"version":1}`
	got := s.preview(old)
	if !got.EndsPrivate || got.Version != 1 || got.LatestVersion != 2 || got.Folder != "Plans" || got.ReviewToken == "" {
		t.Fatalf("preview %+v", got)
	}
	listed := map[string]artifactShareOpeningSubject{}
	for _, row := range got.Subjects {
		if row.SubjectType == "user" {
			listed[strings.TrimSuffix(row.Label, "@example.com")] = row
		}
	}
	for id, want := range map[string]artifactShareOpeningSubject{
		"in-folder":     {Sees: "shared", ViaFolder: true},
		"folder-editor": {Sees: "latest", CanEdit: true, ViaFolder: true},
		"granted":       {Sees: "shared"},
		"grant-editor":  {Sees: "latest", CanEdit: true},
		"commenter":     {Sees: "shared", CanComment: true},
	} {
		row, ok := listed[id]
		if !ok || row.Sees != want.Sees || row.CanEdit != want.CanEdit || row.ViaFolder != want.ViaFolder || want.CanComment && !row.CanComment {
			t.Errorf("%s: %+v (listed %t), want %+v", id, row, ok, want)
		}
	}
	for _, id := range []string{"boss", "maker"} {
		if _, ok := listed[id]; ok {
			t.Errorf("%s could open it before and is listed as new", id)
		}
	}
	if w := s.share(s.owner, confirmArtifactShare(old, got)); w.Code != 200 {
		t.Fatalf("share %d %s", w.Code, w.Body)
	}
	for _, id := range people {
		row, named := listed[id]
		w := s.call(id, "GET", "three-screens/artifact", "")
		if opens := w.Code == 200; opens != named {
			t.Errorf("%s: opens %t, listed %t (%d)", id, opens, named, w.Code)
		} else if opens {
			var snapshot struct {
				Manifest struct {
					Version int64 `json:"version"`
				} `json:"manifest"`
			}
			want := map[string]int64{"shared": 1, "latest": 2}[row.Sees]
			if err := json.Unmarshal(w.Body.Bytes(), &snapshot); err != nil || snapshot.Manifest.Version != want {
				t.Errorf("%s reads v%d, the preview said %s", id, snapshot.Manifest.Version, row.Sees)
			}
		}
	}
	if again := s.preview(old); again.EndsPrivate || again.ReviewToken != "" || len(again.Subjects) != 0 {
		t.Fatalf("not private any more: %+v", again)
	}
	if w := s.share(s.owner, `{"base_version":2,"version":2,"confirm":false}`); w.Code != 200 {
		t.Fatalf("another version of a shared artifact needs no review: %d %s", w.Code, w.Body)
	}
}

// A crew the owner may not see is said to get in, never by name, with and
// without a panel of its own; the folder's rule for agents is told as it acts.
func TestArtifactShareOpeningTellsOfHiddenCrewsAndFolderAgents(t *testing.T) {
	const panel = `INSERT INTO page_panels(id,page_id,panel_id,schema,owner_crew_id,producer_kind,producer_ref,sla_seconds) SELECT 'hidden-panel',id,'sensor','status.v1','crew-lookout','script','script/watch.sh',60 FROM pages WHERE slug='three-screens'`
	for _, first := range []bool{false, true} {
		s := newShareRig(t)
		if got := s.preview(shareV1); got.WithheldCrews || got.FolderAgents != "none" {
			t.Fatalf("nothing behind it yet: %+v", got)
		}
		if first {
			s.exec(panel)
		}
		s.folderEntry("crew", "crew-lookout", 0)
		if got := s.preview(shareV1); !got.WithheldCrews {
			t.Fatalf("panel %t: the hidden crew gets in untold: %+v", first, got)
		}
	}
	s := newShareRig(t)
	for _, c := range []struct {
		flag         int
		access, want string
	}{{1, "none", "none"}, {1, "read", "read"}, {1, "propose", "propose"}, {0, "propose", "none"}} {
		s.exec(`UPDATE feature_flags SET enabled=? WHERE key='artifact_agent_access_modes'`, c.flag)
		s.exec(`UPDATE page_folders SET agent_access=? WHERE id='plans-id'`, c.access)
		if got := s.preview(shareV1); got.FolderAgents != c.want {
			t.Errorf("flag %d, folder %s: %q, want %q", c.flag, c.access, got.FolderAgents, c.want)
		}
	}
	s.exec(`UPDATE feature_flags SET enabled=1 WHERE key='artifact_agent_access_modes'`)
	s.exec(`UPDATE crews SET deleted_at=datetime('now') WHERE id='crew-lookout'`)
	if got := s.preview(shareV1); got.FolderAgents != "none" {
		t.Errorf("agents of a deleted crew: %q", got.FolderAgents)
	}
}

// Whatever changes who gets in between reading the list and confirming it, also
// among people the owner is not told of, refuses the share and writes nothing.
func TestArtifactShareRefusesAListThatChanged(t *testing.T) {
	link := func(id string) string {
		return `INSERT INTO page_public_tokens(id,page_id,token_hash,expires_at,created_by_user_id) SELECT '` + id + `',id,'hash-` + id + `','2999-01-01T00:00:00Z','maker' FROM pages WHERE slug='three-screens'`
	}
	for name, change := range map[string]func(s *shareRig){
		"a person in the folder": func(s *shareRig) { s.folderEntry("user", "late", 0) },
		"an editor instead":      func(s *shareRig) { s.exec(`UPDATE page_folder_acl SET can_write=1 WHERE subject_id='early'`) },
		"somebody left":          func(s *shareRig) { s.exec(`DELETE FROM workspace_members WHERE user_id='early'`) },
		// The list reads the same: it already said that crews it does not name get in.
		"one more hidden crew": func(s *shareRig) {
			s.exec(`INSERT INTO crews(id,workspace_id,name,slug) SELECT 'crew-lookout-two',workspace_id,'Lookout two','lookout-two' FROM crews WHERE id='crew-lookout'`)
			s.folderEntry("crew", "crew-lookout-two", 0)
		},
		"the folder":          func(s *shareRig) { s.exec(`UPDATE pages SET folder_id=NULL WHERE slug='three-screens'`) },
		"the folder's agents": func(s *shareRig) { s.exec(`UPDATE page_folders SET agent_access='propose' WHERE id='plans-id'`) },
		"another link, the same sum": func(s *shareRig) {
			s.exec(`UPDATE page_public_tokens SET revoked_at=datetime('now') WHERE id='first'`)
			s.exec(link("second"))
		},
		"the password of a link": func(s *shareRig) { s.exec(`UPDATE page_public_tokens SET password_hash='' WHERE id='first'`) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newShareRig(t)
			s.exec(`UPDATE feature_flags SET enabled=1 WHERE key='artifact_agent_access_modes'`)
			s.member("early", "MEMBER")
			s.member("late", "MEMBER")
			s.folderEntry("user", "early", 0)
			s.folderEntry("crew", "crew-lookout", 0)
			s.exec(link("first"))
			s.exec(`UPDATE page_public_tokens SET password_hash='secret' WHERE id='first'`)
			seen := s.preview(shareV1)
			if len(seen.PublicLinks) != 1 {
				t.Fatalf("the link is not listed: %+v", seen)
			}
			change(s)
			before := s.untouched()
			got := s.share("maker", confirmArtifactShare(shareV1, seen))
			s.refused(got, "stale_review", before)
			var out struct {
				Error   string               `json:"error"`
				Preview artifactShareOpening `json:"preview"`
			}
			if err := json.Unmarshal(got.Body.Bytes(), &out); err != nil || out.Preview.ReviewToken == "" || out.Preview.ReviewToken == seen.ReviewToken {
				t.Fatalf("no new list: %v %s", err, got.Body)
			}
			if out.Error != "Who can open this artifact changed. Nothing was shared. Check the list and share again." || strings.Contains(strings.ToLower(got.Body.String()), "lookout") {
				t.Fatalf("the refusal tells why: %s", got.Body)
			}
			if got = s.share("maker", confirmArtifactShare(shareV1, out.Preview)); got.Code != 200 {
				t.Fatalf("the new list: %d %s", got.Code, got.Body)
			}
		})
	}
}

// Who is in a crew the owner may not see cannot be read from the list, not even
// by comparing two of them; the change still refuses the old one.
func TestArtifactShareKeepsHiddenMembershipToItself(t *testing.T) {
	join := func(s *shareRig, id, crew, user string) {
		s.exec(`INSERT INTO crew_members(id,crew_id,user_id) VALUES(?,?,?)`, id, crew, user)
	}
	for name, change := range map[string]func(s *shareRig){
		"somebody new gets in":             func(s *shareRig) { join(s, "in", "crew-lookout", "late") },
		"somebody listed gets more":        func(s *shareRig) { join(s, "in", "crew-lookout", "early") },
		"a member moves to its equal":      func(s *shareRig) { s.exec(`UPDATE crew_members SET crew_id='crew-lookout-two' WHERE id='before'`) },
		"a member of the named crew":       func(s *shareRig) { join(s, "in", "crew-named", "late") },
		"the last member of a crew leaves": func(s *shareRig) { s.exec(`DELETE FROM crew_members WHERE id='before'`) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newShareRig(t)
			for _, id := range []string{"early", "late", "member"} {
				s.member(id, "MEMBER")
			}
			for _, id := range []string{"crew-lookout-two", "crew-named"} {
				s.exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES(?,?,?,?)`, id, s.ws, id, id)
			}
			s.folderEntry("user", "early", 0)
			s.folderEntry("crew", "crew-lookout", 1)
			s.folderEntry("crew", "crew-lookout-two", 1)
			s.exec(`INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) SELECT id,'crew','crew-named','read','maker',datetime('now') FROM pages WHERE slug='three-screens'`)
			join(s, "before", "crew-lookout", "member")
			seen := s.preview(shareV1)
			want := []artifactShareOpeningSubject{{SubjectType: "user", Label: "early@example.com", Sees: "shared", ViaFolder: true}, {SubjectType: "crew", Label: "crew-named"}}
			if !reflect.DeepEqual(seen.Subjects, want) || !seen.WithheldCrews || !seen.WithheldCanEdit {
				t.Fatalf("the list %+v", seen)
			}
			change(s)
			now := s.preview(shareV1)
			before := s.untouched()
			s.refused(s.share("maker", confirmArtifactShare(shareV1, seen)), "stale_review", before)
			if now.ReviewToken == seen.ReviewToken {
				t.Fatal("the token does not notice")
			}
			now.ReviewToken = seen.ReviewToken
			if !reflect.DeepEqual(now, seen) {
				t.Fatalf("the list gives it away:\n%+v\n%+v", seen, now)
			}
		})
	}
}

func TestArtifactShareReviewIsBoundAndCompulsory(t *testing.T) {
	s := newShareRig(t)
	seen := s.preview(shareV1)
	before := s.untouched()
	s.refused(s.share("maker", `{"base_version":1,"version":1,"confirm":false}`), "review_required", before)
	kept := seen
	kept.KeepPublicLinks = true
	s.refused(s.share("maker", confirmArtifactShare(shareV1, kept)), "stale_review", before)
	for _, body := range []string{
		`{"base_version":1,"version":1,"confirm":true}`,
		`{"base_version":1,"version":1,"confirm":false,"review_token":"x"}`,
		`{"base_version":1,"version":1,"dry_run":true,"confirm":true,"review_token":"x"}`,
		`{"base_version":1,"version":1,"confirm":false,"keep_client_links":true}`,
	} {
		if got := s.share("maker", body); got.Code != 400 || s.untouched() != before {
			t.Errorf("%s: %d %s", body, got.Code, got.Body)
		}
	}
	if w := s.call("maker", "POST", "three-screens/artifact/versions", artifactProjectBody(1, "Two")); w.Code != 200 {
		t.Fatalf("v2 %d %s", w.Code, w.Body)
	}
	before = s.untouched()
	s.refused(s.share("maker", confirmArtifactShare(shareV1, seen)), "artifact_version_conflict", before)
	one, two := s.preview(`{"base_version":2,"version":1}`), s.preview(`{"base_version":2,"version":2}`)
	if one.ReviewToken == two.ReviewToken {
		t.Fatal("one token for two versions")
	}
	before = s.untouched()
	s.refused(s.share("maker", confirmArtifactShare(`{"base_version":2,"version":2}`, one)), "stale_review", before)

	// Somebody who may not share any more is told nothing of the list.
	s.member("heir", "MEMBER")
	s.folderEntry("user", "heir", 1)
	s.exec(`UPDATE pages SET owner_user_id='heir' WHERE slug='three-screens'`)
	before = s.untouched()
	for _, body := range []string{confirmArtifactShare(`{"base_version":2,"version":2}`, two), `{"base_version":2,"version":2,"dry_run":true}`} {
		got := s.share("maker", body)
		if got.Code != 404 && got.Code != 403 || strings.Contains(got.Body.String(), "subjects") || strings.Contains(got.Body.String(), "heir") || s.untouched() != before {
			t.Errorf("after losing the right: %d %s", got.Code, got.Body)
		}
	}
	// The heir's own review is not the maker's.
	s.owner = "heir"
	if s.preview(`{"base_version":2,"version":2}`).ReviewToken == two.ReviewToken {
		t.Error("the token is not bound to the person")
	}
}

// A list confirmed before the artifact was shared and made private again is
// spent, even when the same people would get in.
func TestArtifactShareReviewEndsWithItsPrivacy(t *testing.T) {
	s := newShareRig(t)
	s.exec(`UPDATE pages SET folder_id=NULL WHERE slug='three-screens'`)
	first := s.preview(shareV1)
	if w := s.share("maker", confirmArtifactShare(shareV1, first)); w.Code != 200 {
		t.Fatalf("share %d %s", w.Code, w.Body)
	}
	back := func(body string) *httptest.ResponseRecorder {
		req := pagesRequest(t, "POST", "/api/v1/pages/three-screens/return-private", s.ws, "maker", "MEMBER", body)
		req.Header.Set("Authorization", "Bearer crewship_cli_artifact-reader-maker") // minted by the first call
		req = req.WithContext(context.WithValue(req.Context(), ctxAuthKind, AuthKindCLIToken))
		req.SetPathValue("slug", "three-screens")
		w := httptest.NewRecorder()
		s.h.ReturnPageToPrivate(w, req)
		if w.Code != 200 {
			t.Fatalf("return to private %d %s", w.Code, w.Body)
		}
		return w
	}
	version := s.count(`SELECT pages_version FROM pages WHERE slug='three-screens'`)
	var review pageReturnPrivateWire
	if err := json.Unmarshal(back(fmt.Sprintf(`{"pages_version":%d,"dry_run":true}`, version)).Body.Bytes(), &review); err != nil {
		t.Fatal(err)
	}
	back(fmt.Sprintf(`{"pages_version":%d,"confirm":true,"review_token":%q}`, version, review.ReviewToken))
	if s.count(`SELECT private_audience FROM pages WHERE slug='three-screens'`) != 1 {
		t.Fatal("not private")
	}
	second := s.preview(shareV1)
	if !reflect.DeepEqual(first.Subjects, second.Subjects) {
		t.Fatalf("the lists differ, so this proves nothing: %+v %+v", first, second)
	}
	before := s.untouched()
	s.refused(s.share("maker", confirmArtifactShare(shareV1, first)), "stale_review", before)
}

// Without the list there is no share.
func TestArtifactShareStopsWhenTheListFails(t *testing.T) {
	s := newShareRig(t)
	seen := s.preview(shareV1)
	before := s.untouched()
	s.exec(`ALTER TABLE page_folder_acl RENAME TO page_folder_acl_gone`)
	for _, body := range []string{confirmArtifactShare(shareV1, seen), `{"base_version":1,"version":1,"dry_run":true}`} {
		if got := s.share("maker", body); got.Code != 500 || s.untouched() != before {
			t.Errorf("%d %s", got.Code, got.Body)
		}
	}
}

// Links from before are off after the share unless the owner kept exactly
// those, each kind by its own choice; expired and revoked ones never return.
func TestArtifactShareKeepsOnlyTheChosenLinks(t *testing.T) {
	for _, c := range []struct{ public, client bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		t.Run(fmt.Sprintf("public %t, clients %t", c.public, c.client), func(t *testing.T) {
			m := newClientMatrix(t)
			mustExec(t, m.f.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) SELECT 'public-on',id,?,1 FROM feature_flags WHERE key=?`, rbacWS, publicLinksFlag)
			jana := m.invite("jana@example.com", "")
			expired := m.invite("expired@example.com", "")
			mustExec(t, m.f.db, `UPDATE artifact_client_recipients SET expires_at='2020-01-01T00:00:00Z' WHERE id=?`, expired.id)
			mustExec(t, m.f.db, `UPDATE artifact_client_releases SET public_id='publicaddresspublicaddress',public_at=datetime('now') WHERE page_id=?`, m.page)
			for id, at := range map[string]string{"live": "2999-01-01T00:00:00Z", "expired": "2020-01-01T00:00:00Z"} {
				mustExec(t, m.f.db, `INSERT INTO page_public_tokens(id,page_id,token_hash,expires_at,created_by_user_id) VALUES(?,?,?,?,'author')`, id, m.page, "hash-"+id, at)
			}
			mustExec(t, m.f.db, `UPDATE pages SET private_audience=1 WHERE id=?`, m.page)
			body := fmt.Sprintf(`{"base_version":%d,"version":%d}`, m.latest(), m.shared)
			ask := strings.TrimSuffix(body, "}") + fmt.Sprintf(`,"dry_run":true,"keep_public_links":%t,"keep_client_links":%t}`, c.public, c.client)
			var seen artifactShareOpening
			if err := json.Unmarshal(m.must("author", "POST", "/api/v1/pages/matrix/artifact/share", ask, 200).Body.Bytes(), &seen); err != nil {
				t.Fatal(err)
			}
			if len(seen.PublicLinks) != 2 || !reflect.DeepEqual(labelsOf(seen.ClientLinks), []string{"Jana (jana@example.com)"}) {
				t.Fatalf("links %+v %+v", seen.PublicLinks, seen.ClientLinks)
			}
			m.must("author", "POST", "/api/v1/pages/matrix/artifact/share", confirmArtifactShare(body, seen), 200)
			alive := func(q string) bool { t.Helper(); return m.count(q) == 1 }
			if got := alive(`SELECT count(*) FROM page_public_tokens WHERE revoked_at IS NULL`); got != c.public {
				t.Errorf("page link alive %t", got)
			}
			if got := alive(`SELECT count(*) FROM artifact_client_releases WHERE public_id='publicaddresspublicaddress'`); got != c.public {
				t.Errorf("public address alive %t", got)
			}
			if m.count(`SELECT count(*) FROM artifact_client_recipients WHERE id=? AND revoked_at IS NULL`, expired.id) != 0 {
				t.Error("an expired client link was kept")
			}
			want, code := 404, "client_link_unavailable"
			if c.client {
				want, code = 200, ""
			}
			jana.want(jana.open(""), want, code)
			// Off stays off however often the artifact is private and shared again.
			mustExec(t, m.f.db, `UPDATE pages SET private_audience=1 WHERE id=?`, m.page)
			var again artifactShareOpening
			if err := json.Unmarshal(m.must("author", "POST", "/api/v1/pages/matrix/artifact/share", ask, 200).Body.Bytes(), &again); err != nil {
				t.Fatal(err)
			}
			if (len(again.PublicLinks) == 2) != c.public || (len(again.ClientLinks) == 1) != c.client {
				t.Errorf("offered again: %+v %+v", again.PublicLinks, again.ClientLinks)
			}
		})
	}
}

func labelsOf(links []artifactShareLink) []string {
	out := []string{}
	for _, l := range links {
		out = append(out, l.Label)
	}
	return out
}
