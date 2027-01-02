package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/appengine"
)

type workbookShareRig struct {
	*instanceFixture
	t    *testing.T
	ann  string
	path string
}

// newWorkbookShareRig is a private workbook of ann. Bob is about to be its
// editor; dave and the crew Readers hold read grants from before.
func newWorkbookShareRig(t *testing.T) *workbookShareRig {
	t.Helper()
	f := gridcraftInstanceFixture(t)
	for _, u := range []string{"ann", "bob", "dave", "eve"} {
		seedInstanceUser(t, f.db, u, u+"@ex.com", "ws-old", "MEMBER")
	}
	mustExec(t, f.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('readers-id','ws-old','Readers','readers')`)
	mustExec(t, f.db, `INSERT INTO crew_members(id,crew_id,user_id,role) VALUES('cm-ann','readers-id','ann','MEMBER')`)
	wmSeedPage(t, f.db, "ws-old", "review-book-id", "review-book", "Review book", "ann", "")
	mustExec(t, f.db, `UPDATE pages SET private_audience=1 WHERE id='review-book-id'`)
	r := &workbookShareRig{instanceFixture: f, t: t, ann: mintTokenFor(t, f.db, "ann", "workbookann000000000000000"), path: "/api/v1/pages/review-book/workbook/editors?workspace_id=ws-old"}
	f.r.RegisterGridCraft(appengine.Options{Enabled: true}, gridcraftFixtureEngine{})
	wantCode(t, f.do(r.ann, "POST", "/api/v1/pages/review-book/workbook/operations?workspace_id=ws-old", gridcraftImportBody("review-import", 0, 0)), 200, "import")
	r.grant("user", "dave")
	r.grant("crew", "readers-id")
	mustExec(t, f.db, `INSERT INTO page_public_tokens(id,page_id,token_hash,expires_at,created_by_user_id) VALUES('old-link','review-book-id','hash-old','2999-01-01T00:00:00Z','ann')`)
	return r
}

func (r *workbookShareRig) grant(kind, subject string) {
	r.t.Helper()
	mustExec(r.t, r.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) VALUES('review-book-id',?,?,'read','ann',datetime('now'))`, kind, subject)
}

func (r *workbookShareRig) share(body string) *httptest.ResponseRecorder {
	return r.do(r.ann, "POST", r.path, body)
}

func (r *workbookShareRig) read(body string) artifactShareOpening {
	r.t.Helper()
	got := r.share(body)
	wantCode(r.t, got, 200, "dry run")
	var seen artifactShareOpening
	if err := json.Unmarshal(got.Body.Bytes(), &seen); err != nil || !seen.EndsPrivate || seen.ReviewToken == "" {
		r.t.Fatalf("review %v %s", err, got.Body)
	}
	return seen
}

// state is everything a share writes.
func (r *workbookShareRig) state() string {
	n := func(q string) int { return gridcraftCount(r.t, r.instanceFixture, q) }
	return fmt.Sprintf("private=%d editors=%d links=%d audit=%d journal=%d",
		n(`SELECT private_audience FROM pages WHERE id='review-book-id'`), n(`SELECT count(*) FROM page_grants WHERE page_id='review-book-id' AND level='write'`),
		n(`SELECT count(*) FROM page_public_tokens WHERE revoked_at IS NULL`), n(`SELECT count(*) FROM audit_logs`), n(`SELECT count(*) FROM journal_entries`))
}

func (r *workbookShareRig) code(got *httptest.ResponseRecorder) string {
	var body struct{ Code string }
	_ = json.Unmarshal(got.Body.Bytes(), &body)
	return body.Code
}

const (
	workbookShareBob    = `{"editor":"bob@ex.com","publish":true}`
	workbookShareBobDry = `{"editor":"bob@ex.com","publish":true,"dry_run":true}`
)

func TestWorkbookShareListsWhoGetsInBeforeItEndsThePrivacy(t *testing.T) {
	r := newWorkbookShareRig(t)
	before := r.state()

	refused := r.share(workbookShareBob)
	wantCode(t, refused, 409, "publish without a review")
	if r.code(refused) != "review_required" {
		t.Errorf("refusal %s", refused.Body)
	}
	seen := r.read(workbookShareBobDry)
	if again := r.read(workbookShareBobDry); again.ReviewToken != seen.ReviewToken {
		t.Error("the same list has two tokens")
	}
	if after := r.state(); after != before {
		t.Fatalf("a review changed something: %s, before %s", after, before)
	}
	got := map[string]string{}
	for _, s := range seen.Subjects {
		got[s.SubjectType+" "+s.Label] = fmt.Sprintf("%s edit=%t", s.Sees, s.CanEdit)
	}
	want := map[string]string{"user bob@ex.com": "latest edit=true", "user dave@ex.com": "name edit=false", "crew readers": "name edit=false"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the list says %v, want %v", got, want)
	}
	if len(seen.PublicLinks) != 1 {
		t.Errorf("links %+v", seen.PublicLinks)
	}

	wantCode(t, r.share(confirmArtifactShare(workbookShareBob, seen)), 200, "confirmed")
	if n := gridcraftCount(t, r.instanceFixture, `SELECT count(*) FROM pages p JOIN page_grants g ON g.page_id=p.id WHERE p.id='review-book-id' AND p.private_audience=0 AND g.subject_id='bob' AND g.level='write'`); n != 1 {
		t.Error("the confirmed share did not both end the privacy and name the editor")
	}
	if n := gridcraftCount(t, r.instanceFixture, `SELECT count(*) FROM page_public_tokens WHERE revoked_at IS NULL`); n != 0 {
		t.Error("a link from before works again")
	}
	// What the list said is what happens.
	for user, code := range map[string]int{"bob": 200, "dave": 404} {
		token := mintTokenFor(t, r.db, user, "workbook"+user+"0000000000000000")
		wantCode(t, r.do(token, "GET", "/api/v1/pages/review-book/workbook?workspace_id=ws-old", ""), code, user+" reads the contents")
	}
	wantCode(t, r.share(`{"editor":"eve@ex.com"}`), 200, "a published workbook needs no review")
}

func TestWorkbookShareRefusesAListThatChanged(t *testing.T) {
	for name, change := range map[string]func(*workbookShareRig){
		"another reader":  func(r *workbookShareRig) { r.grant("user", "eve") },
		"a reader less":   func(r *workbookShareRig) { mustExec(r.t, r.db, `DELETE FROM page_grants WHERE subject_id='dave'`) },
		"a member leaves": func(r *workbookShareRig) { mustExec(r.t, r.db, `DELETE FROM workspace_members WHERE user_id='dave'`) },
		"a new revision": func(r *workbookShareRig) {
			wantCode(r.t, r.do(r.ann, "POST", "/api/v1/pages/review-book/workbook/operations?workspace_id=ws-old", gridcraftImportBody("review-second", 1, 1)), 200, "second import")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newWorkbookShareRig(t)
			seen := r.read(workbookShareBobDry)
			change(r)
			before := r.state()
			got := r.share(confirmArtifactShare(workbookShareBob, seen))
			wantCode(t, got, 409, name)
			var body struct {
				Code    string
				Preview artifactShareOpening
			}
			if json.Unmarshal(got.Body.Bytes(), &body) != nil || body.Code != "stale_review" || body.Preview.ReviewToken == "" || body.Preview.ReviewToken == seen.ReviewToken {
				t.Fatalf("answer %s", got.Body)
			}
			if after := r.state(); after != before {
				t.Fatalf("a refused share changed something: %s, before %s", after, before)
			}
			wantCode(t, r.share(confirmArtifactShare(workbookShareBob, body.Preview)), 200, "the new list confirmed")
		})
	}
}

func TestWorkbookShareReviewIsForOneEditor(t *testing.T) {
	r := newWorkbookShareRig(t)
	seen := r.read(workbookShareBobDry)
	before := r.state()
	for name, body := range map[string]string{
		"another editor":  confirmArtifactShare(`{"editor":"eve@ex.com","publish":true}`, seen),
		"a made-up token": `{"editor":"bob@ex.com","publish":true,"confirm":true,"review_token":"x"}`,
	} {
		if got := r.share(body); got.Code != 409 || r.code(got) != "stale_review" {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
	wantCode(t, r.share(`{"editor":"bob@ex.com","publish":true,"dry_run":true,"confirm":true,"review_token":"x"}`), 400, "a review and a confirmation at once")
	if after := r.state(); after != before {
		t.Fatalf("refusals changed something: %s, before %s", after, before)
	}
	// Nothing keeps a link from before.
	wantCode(t, r.share(`{"editor":"bob@ex.com","publish":true,"dry_run":true,"keep_public_links":true}`), 400, "links kept")
}

// Two people's worth of confirmations of one private workbook: the second list
// was read while it was still private, so it must not name its editor.
func TestWorkbookShareConfirmsOnceForTwoEditors(t *testing.T) {
	const eve = `{"editor":"eve@ex.com","publish":true}`
	editors := `SELECT count(*) FROM page_grants WHERE page_id='review-book-id' AND level='write'`
	for name, between := range map[string]func(*workbookShareRig){
		"at once": nil,
		"the other one first": func(r *workbookShareRig) {
			wantCode(r.t, r.share(confirmArtifactShare(workbookShareBob, r.read(workbookShareBobDry))), 200, "bob")
		},
		"and a new revision": func(r *workbookShareRig) {
			wantCode(r.t, r.share(confirmArtifactShare(workbookShareBob, r.read(workbookShareBobDry))), 200, "bob")
			wantCode(r.t, r.do(r.ann, "POST", "/api/v1/pages/review-book/workbook/operations?workspace_id=ws-old", gridcraftImportBody("review-second", 1, 1)), 200, "second import")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newWorkbookShareRig(t)
			forEve := confirmArtifactShare(eve, r.read(`{"editor":"eve@ex.com","publish":true,"dry_run":true}`))
			if between == nil {
				forBob := confirmArtifactShare(workbookShareBob, r.read(workbookShareBobDry))
				codes := make([]int, 2)
				var wg sync.WaitGroup
				for i, body := range []string{forBob, forEve} {
					wg.Add(1)
					go func() { defer wg.Done(); codes[i] = r.share(body).Code }()
				}
				wg.Wait()
				if codes[0]+codes[1] != 200+409 || codes[0] != 200 && codes[0] != 409 {
					t.Errorf("answers %v, want one share and one refusal", codes)
				}
			} else {
				between(r)
				before := r.state()
				got := r.share(forEve)
				wantCode(t, got, 409, "eve by the old list")
				if r.code(got) != "stale_review" || r.state() != before {
					t.Errorf("answer %s, %s, before %s", got.Body, r.state(), before)
				}
			}
			if n := gridcraftCount(t, r.instanceFixture, editors); n != 1 {
				t.Errorf("%d editors, want one", n)
			}
		})
	}
}

// An administrator reads the workbook already; that they will also write is new.
func TestWorkbookShareListsAnAdministratorWhoBecomesTheEditor(t *testing.T) {
	r := newWorkbookShareRig(t)
	for _, admin := range []string{"wsadmin@ex.com", "boss@ex.com"} {
		seen := r.read(fmt.Sprintf(`{"editor":%q,"publish":true,"dry_run":true}`, admin))
		var row artifactShareOpeningSubject
		for _, s := range seen.Subjects {
			if s.Label == admin {
				row = s
			}
		}
		if row.Sees != artifactShareSeesLatest || !row.CanEdit {
			t.Errorf("%s is listed as %+v in %+v", admin, row, seen.Subjects)
		}
	}
	for _, s := range r.read(workbookShareBobDry).Subjects {
		if s.Label == "wsadmin@ex.com" || s.Label == "boss@ex.com" {
			t.Errorf("%s gets nothing new and is listed", s.Label)
		}
	}
}
