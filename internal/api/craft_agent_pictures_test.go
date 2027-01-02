package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// craftPictureApp puts a picture into its document as every application does:
// through craftagent.ReadPictures, when it makes the change and when it is
// compared with the saved bytes.
type craftPictureApp struct{ craftagent.Adapter }

func (a craftPictureApp) picture(ctx context.Context, call craftagent.Call) error {
	var p struct {
		Picture string   `json:"picture"`
		More    []string `json:"more"`
	}
	if err := json.Unmarshal(call.Params, &p); err != nil {
		return err
	}
	_, err := craftagent.ReadPictures(ctx, append([]string{p.Picture}, p.More...))
	return err
}

func (a craftPictureApp) Write(ctx context.Context, doc craftagent.Document, call craftagent.Call, current []byte) (craftagent.Candidate, error) {
	if err := a.picture(ctx, call); err != nil {
		return craftagent.Candidate{}, err
	}
	out, err := a.Adapter.Write(ctx, doc, call, current)
	out.Warnings = append(out.Warnings, "about "+string(call.Params))
	return out, err
}

func (a craftPictureApp) Verify(ctx context.Context, doc craftagent.Document, t craftagent.Tool, call craftagent.Call, base, candidate []byte) error {
	if err := a.picture(ctx, call); err != nil {
		return err
	}
	return a.Adapter.Verify(ctx, doc, t, call, base, candidate)
}

type craftPictureRig struct {
	*craftCreateRig
	app, tool string
	logo      []byte
	own       string // the agent's own file
	crews     map[string]bool
}

func (r *craftPictureRig) picture(page, source, request string) *httptest.ResponseRecorder {
	return r.tools(r.a.RunID, map[string]any{"op": "call", "doc": page, "tool": r.tool, "params": map[string]any{"picture": source}, "base_version": 1, "request_id": request})
}

func (r *craftPictureRig) pictureAt(page, source, request string, base int64) *httptest.ResponseRecorder {
	return r.tools(r.a.RunID, r.pictures(page, request, map[string]any{"base_version": base}, source))
}

// attach stores a file as an attachment of a chat.
func (r *craftCreateRig) attach(t *testing.T, id, chat string, data []byte) {
	t.Helper()
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	file, err := attachmentBlobPath(r.f.pages.storagePath, r.a.WorkspaceID, sha)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	mustExec(t, r.db, `INSERT INTO attachments(id,workspace_id,owner_type,chat_id,filename,content_type,size_bytes,sha256,storage_key,storage,state,uploaded_by_user_id) VALUES(?,?,'chat',?,'logo.png','image/png',?,?,?,?,?,?)`,
		id, r.a.WorkspaceID, chat, len(data), sha, "attachments/"+sha, attachmentStorageBlob, attachmentStateStored, r.a.HumanUserID)
}

func newCraftPictureRig(t *testing.T, app string) *craftPictureRig {
	t.Helper()
	r := &craftPictureRig{craftCreateRig: newCraftCreateRig(t, nil), app: app, tool: "insert_paragraph", crews: map[string]bool{}}
	r.f.pages.storagePath = t.TempDir()
	if app == "word" {
		reg := &craftagent.Registry{}
		if err := reg.Register(craftPictureApp{craftCreateWord{}}); err != nil {
			t.Fatal(err)
		}
		r.m.config.CraftAgents = reg
	} else {
		r.tool = "text.set"
		r.fileApp(t, craftPictureApp{craftCreateFileApp{app: craftapps.Deck, tool: r.tool}})
	}
	var logo bytes.Buffer
	if err := png.Encode(&logo, image.NewGray(image.Rect(0, 0, 4, 3))); err != nil {
		t.Fatal(err)
	}
	r.logo = logo.Bytes()
	r.files["logo.png"], r.files["text.png"] = r.logo, []byte("only text")
	read := r.f.pages.crewFiles
	r.f.pages.crewFiles = func(ctx context.Context, crew, file string) (io.ReadCloser, error) {
		r.crews[crew] = true
		if path.Base(file) == "link.png" { // as openCrewFile answers for a link
			return nil, &artifactSourceError{http.StatusForbidden, "source_link", "", "Links can't be added. Copy the file itself."}
		}
		return read(ctx, crew, file)
	}
	var agent string
	if err := r.db.QueryRow(`SELECT slug FROM agents WHERE id=?`, r.a.AgentID).Scan(&agent); err != nil {
		t.Fatal(err)
	}
	r.own = "/output/" + agent + "/logo.png"
	return r
}

func TestAPictureComesFromTheChatOrTheCrewsFiles(t *testing.T) {
	for _, app := range []string{"word", "presentation"} {
		t.Run(app, func(t *testing.T) {
			t.Parallel()
			r := newCraftPictureRig(t, app)
			r.attach(t, "att-logo", r.a.ChatID, r.logo)
			r.attach(t, "att-text", r.a.ChatID, []byte("only text"))
			seedAgentRow(t, r.db, "other-agent", r.a.WorkspaceID, r.a.CrewID, "Other", "other-agent", "AGENT")
			mustExec(t, r.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('other-chat',?,?,?,'private')`, r.a.WorkspaceID, r.a.AgentID, r.a.HumanUserID)
			r.attach(t, "att-other", "other-chat", r.logo)

			for request, source := range map[string]string{"attached": "attachment:att-logo", "own": r.own, "shared": "/crew/shared/logo.png"} {
				page := r.create(t, app, request, "", request+"-doc").PageID
				for range 2 { // a repeat tells the source as well
					w := r.picture(page, source, request)
					var out craftagent.Outcome
					if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Version != 2 || !slices.Equal(out.Files, []string{source}) {
						t.Errorf("%s: %d %s", source, w.Code, w.Body)
					}
				}
			}
			if len(r.crews) != 1 || !r.crews[r.a.CrewID] {
				t.Errorf("read from the crews %v", r.crews)
			}

			page := r.create(t, app, "Nabídka", "", "doc").PageID
			// A file of another chat answers like one that does not exist.
			answer := func(source, request string) string {
				w := r.picture(page, source, request)
				r.refused(t, w, craftagent.ReasonSource, "not_in_chat")
				return strings.ReplaceAll(w.Body.String(), request, "")
			}
			if other, missing := answer("attachment:att-other", "rq-other"), answer("attachment:no-such", "rq-missing"); other != missing {
				t.Errorf("%s\n%s", other, missing)
			}
			for request, c := range map[string][3]string{
				"colleague": {"/output/other-agent/logo.png", craftagent.ReasonSource, "source_forbidden"},
				"web":       {"https://example.com/logo.png", craftagent.ReasonSource, "source_forbidden"},
				"root":      {"/etc/logo.png", craftagent.ReasonSource, "source_forbidden"},
				"climbs":    {"/crew/shared/../../output/other-agent/logo.png", craftagent.ReasonSource, "source_forbidden"},
				"link":      {"/crew/shared/link.png", craftagent.ReasonSource, "source_link"},
				"no-id":     {"attachment:", craftagent.ReasonSource, "not_in_chat"},
				"gone":      {"/crew/shared/none.png", craftagent.ReasonSource, "source_not_found"},
				"text":      {"attachment:att-text", craftagent.ReasonInvalid, "PNG or JPEG"},
				"text-name": {"/crew/shared/text.png", craftagent.ReasonInvalid, "PNG or JPEG"},
			} {
				r.refused(t, r.picture(page, c[0], "bad-"+request), c[1], c[2])
			}
			if n := r.count(t, `SELECT max(version) FROM artifact_versions WHERE page_id=?`, page); n != 1 {
				t.Errorf("a refused picture saved version %d", n)
			}
		})
	}
}

// The right to a picture ends after it was read and before the document is
// saved: nothing is saved.
func TestAPictureNobodyMayReadAnyMoreIsNotSaved(t *testing.T) {
	for _, app := range []string{"word", "presentation"} {
		for source, lose := range map[string]string{
			"attachment:att-logo":   `DELETE FROM attachments WHERE id='att-logo'`,
			"/crew/shared/logo.png": `UPDATE agents SET crew_id=NULL WHERE id=?`,
			"own":                   `UPDATE agents SET slug='renamed' WHERE id=?`, // its folder is another one now
		} {
			t.Run(app+" "+source, func(t *testing.T) {
				t.Parallel()
				r := newCraftPictureRig(t, app)
				r.attach(t, "att-logo", r.a.ChatID, r.logo)
				page := r.create(t, app, "Nabídka", "", "doc").PageID
				if source == "own" {
					source = r.own
				}
				lost := false
				r.saving = func() {
					if lost {
						return
					}
					lost = true
					if strings.Contains(lose, "?") {
						mustExec(t, r.db, lose, r.a.AgentID)
					} else {
						mustExec(t, r.db, lose)
					}
				}
				w := r.picture(page, source, "lost")
				var out craftagent.Outcome
				if json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Status != craftagent.StatusRefused {
					t.Errorf("%d %s", w.Code, w.Body)
				}
				if strings.HasPrefix(source, "attachment:") {
					r.refused(t, w, craftagent.ReasonSource, "not_in_chat")
				}
				if source == r.own {
					r.refused(t, w, craftagent.ReasonSource, "source_forbidden")
				}
				if !lost {
					t.Fatal("the right did not end during the save, so this proves nothing")
				}
				if n := r.count(t, `SELECT max(version) FROM artifact_versions WHERE page_id=?`, page); n != 1 {
					t.Errorf("saved version %d", n)
				}
			})
		}
	}
}

// sharedDocument is a document outside the person's private space that the
// agent may change, and the run of the person's next message.
func (r *craftPictureRig) sharedDocument(t *testing.T, name string) (page, run string) {
	t.Helper()
	page = r.create(t, r.app, name, "", name+"-doc").PageID
	r.publish(t, page)
	r.share(t, page, r.a.AgentID, "write")
	run = "run-" + name
	r.next(t, run, "message-"+name)
	return page, run
}

func (r *craftPictureRig) pictureIn(run, page, source, request string) *httptest.ResponseRecorder {
	return r.tools(run, map[string]any{"op": "call", "doc": page, "tool": r.tool, "params": map[string]any{"picture": source}, "base_version": 1, "request_id": request})
}

// A file of a private chat never goes into a document that people outside the
// chat can open, also when they were let in while the agent was working.
func TestAChatsPictureStaysWithItsReaders(t *testing.T) {
	for _, app := range []string{"word", "presentation"} {
		t.Run(app, func(t *testing.T) {
			t.Parallel()
			r := newCraftPictureRig(t, app)
			r.attach(t, "att-logo", r.a.ChatID, r.logo)
			mustExec(t, r.db, `INSERT INTO users(id,email,full_name) VALUES('outsider','outsider@example.test','Outsider'),('admin','admin@example.test','Admin')`)
			mustExec(t, r.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-outsider',?,'outsider','MEMBER'),('m-admin',?,'admin','MEMBER')`, r.a.WorkspaceID, r.a.WorkspaceID)
			invite := func(page, kind, subject string) {
				t.Helper()
				if w := r.grant(t, r.a.HumanUserID, AuthKindSession, page, kind, subject, "read"); w.Code != http.StatusOK {
					t.Fatalf("share: %d %s", w.Code, w.Body)
				}
			}
			versions := func(page string, want int) {
				t.Helper()
				if n := r.count(t, `SELECT max(version) FROM artifact_versions WHERE page_id=?`, page); n != want {
					t.Errorf("version %d, want %d", n, want)
				}
			}
			for name, widen := range map[string]func(page string){
				"person":    func(page string) { invite(page, "user", "outsider") },
				"workspace": func(page string) { invite(page, "workspace", r.a.WorkspaceID) },
				// The document is shared with the crew; somebody joins it.
				"crew": func(string) {
					mustExec(t, r.db, `INSERT INTO crew_members(id,crew_id,user_id,role) VALUES('joined',?,'outsider','MEMBER')`, r.a.CrewID)
				},
				"link": func(page string) {
					mustExec(t, r.db, `INSERT INTO page_public_tokens(id,page_id,token_hash,expires_at,created_by_user_id) VALUES(?,?,?,'2999-01-01T00:00:00Z',?)`, "token-"+page, page, "hash-"+page, r.a.HumanUserID)
				},
				"client": func(page string) {
					mustExec(t, r.db, `INSERT INTO artifact_client_recipients(id,workspace_id,page_id,name,email,ttl_days,expires_at,created_at,link_issued_at) VALUES(?,?,?,'Client','client@example.test',30,'2999-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, "client-"+page, r.a.WorkspaceID, page)
				},
			} {
				for _, during := range []bool{false, true} {
					id := name
					if during {
						id += "-during"
					}
					mustExec(t, r.db, `DELETE FROM crew_members WHERE id='joined'`)
					page, run := r.sharedDocument(t, id)
					if name == "crew" {
						invite(page, "crew", r.a.CrewID)
					}
					widened := false
					once := func() {
						if !widened {
							widened = true
							widen(page)
						}
					}
					if during {
						r.saving = once
					} else {
						once()
					}
					w := r.pictureIn(run, page, "attachment:att-logo", id)
					r.saving = nil
					if !widened {
						t.Fatalf("%s: the audience did not grow, so this proves nothing", id)
					}
					if during && strings.Contains(w.Body.String(), craftagent.ReasonNotBound) && (name == "person" || name == "workspace") {
						versions(page, 1) // a new share ends the run's right to change the document first
						continue
					}
					r.refused(t, w, craftagent.ReasonSource, "document_has_more_readers")
					if !strings.Contains(w.Body.String(), "Copy to Crew shared") {
						t.Errorf("%s: does not say what to do: %s", id, w.Body)
					}
					versions(page, 1)
					// The crew's file is the way round it.
					if w := r.pictureIn(run, page, "/crew/shared/logo.png", id+"-crew"); w.Code != 200 {
						t.Errorf("%s: %d %s", id, w.Code, w.Body)
					}
					versions(page, 2)
				}
			}
			page, run := r.sharedDocument(t, "same") // only the person reads it
			if w := r.pictureIn(run, page, "attachment:att-logo", "same"); w.Code != 200 {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			versions(page, 2)
			page, run = r.sharedDocument(t, "admin")
			mustExec(t, r.db, `UPDATE workspace_members SET role='ADMIN' WHERE id='m-admin'`)
			r.refused(t, r.pictureIn(run, page, "attachment:att-logo", "admin"), craftagent.ReasonSource, "A workspace owner or administrator can open the document but not this chat")
			versions(page, 1)
		})
	}
}

// ask is one change that uses pictures of the chat, and the question it is
// answered with; the confirmation is then answered through the person's card.
func (r *craftPictureRig) ask(t *testing.T, run, page, request string, more map[string]any, sources ...string) (*craftConfirmRig, string) {
	t.Helper()
	w := r.tools(run, r.pictures(page, request, more, sources...))
	var out craftagent.Outcome
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Status != craftagent.StatusNeedsConfirmation || out.Confirmation == nil {
		t.Fatalf("not asked: %d %s", w.Code, w.Body)
	}
	return &craftConfirmRig{craftCreateRig: r.craftCreateRig, page: page, id: out.Confirmation.ID}, out.Confirmation.Summary
}

func (r *craftPictureRig) pictures(page, request string, more map[string]any, sources ...string) map[string]any {
	call := map[string]any{"op": "call", "doc": page, "tool": r.tool, "params": map[string]any{"picture": sources[0], "more": sources[1:]}, "base_version": 1, "request_id": request}
	for k, v := range more {
		call[k] = v
	}
	return call
}

func (r *craftPictureRig) ended(t *testing.T, run string) {
	t.Helper()
	mustExec(t, r.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,entry_type,actor_type,summary,trace_id) VALUES(?,?,?,'run.completed','orchestrator','done',?)`, "ended-"+run, r.a.WorkspaceID, r.a.AgentID, run)
}

func (r *craftPictureRig) stopped(t *testing.T) {
	t.Helper()
	mustExec(t, r.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,entry_type,actor_type,summary,trace_id) VALUES('stopped',?,?,'run.cancelled','user','stopped',?)`, r.a.WorkspaceID, r.a.AgentID, r.a.RunID)
}

func (r *craftPictureRig) admin(t *testing.T) {
	t.Helper()
	mustExec(t, r.db, `INSERT INTO users(id,email,full_name) VALUES('admin','admin@example.test','Admin')`)
	mustExec(t, r.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin',?,'admin','ADMIN')`, r.a.WorkspaceID)
}

// craftPictureLosses are the ways a confirmed picture loses its right before
// the change is made; "nothing" is the control.
var craftPictureLosses = map[string]func(*testing.T, *craftPictureRig, string){
	"nothing": func(*testing.T, *craftPictureRig, string) {},
	"membership": func(t *testing.T, r *craftPictureRig, _ string) {
		mustExec(t, r.db, `DELETE FROM workspace_members WHERE user_id=?`, r.a.HumanUserID)
	},
	"the chat": func(t *testing.T, r *craftPictureRig, _ string) {
		mustExec(t, r.db, `DELETE FROM chats WHERE id=?`, r.a.ChatID)
	},
	"the file": func(t *testing.T, r *craftPictureRig, _ string) {
		mustExec(t, r.db, `DELETE FROM attachments`)
	},
	"agent edits": func(t *testing.T, r *craftPictureRig, page string) {
		if w := r.edits(r.person(r.a.HumanUserID, r.source), page, r.a.ChatID, false); w.Code != 200 {
			t.Fatalf("edits off: %d %s", w.Code, w.Body)
		}
	},
}

// An ADMIN reads the person's private documents, but not a chat where the
// agent made one. The person decides about their file: what they confirm is
// made by the server, after the run, and only that.
func TestThePersonDecidesWhetherAdministratorsSeeAChatsPicture(t *testing.T) {
	const ask = " to the original “Offer”? Workspace owners and administrators can open it, but not this chat."
	for _, app := range []string{"word", "presentation"} {
		start := func(t *testing.T) (*craftPictureRig, string) {
			r := newCraftPictureRig(t, app)
			r.admin(t)
			r.attach(t, "att-photo", r.a.ChatID, r.logo)
			mustExec(t, r.db, `UPDATE attachments SET filename='photo.jpg' WHERE id='att-photo'`)
			r.attach(t, "att-logo", r.a.ChatID, r.logo)
			return r, r.create(t, app, "Offer", "", "doc").PageID
		}
		t.Run(app+" confirmed", func(t *testing.T) {
			t.Parallel()
			r, page := start(t)
			q, summary := r.ask(t, r.a.RunID, page, "one", nil, "attachment:att-photo", "attachment:att-logo", "/crew/shared/logo.png")
			if summary != "Add “photo.jpg” and “logo.png”"+ask {
				t.Errorf("asked %q", summary)
			}
			q.check(t, 1, true)
			if again, _ := r.ask(t, r.a.RunID, page, "one", nil, "attachment:att-photo", "attachment:att-logo", "/crew/shared/logo.png"); again.id != q.id {
				t.Error("the same call asks twice")
			}
			r.ended(t, r.a.RunID)
			if code, v := q.answer(r.a.HumanUserID, "confirm"); code != 200 || v.State != "used" || v.Version != 2 {
				t.Fatalf("%d %+v", code, v)
			}
			q.check(t, 2, false)
			// It was for that picture only.
			r.next(t, "run-next", "message-next")
			if _, summary := r.ask(t, "run-next", page, "two", map[string]any{"base_version": 2}, "attachment:att-logo"); summary != "Add “logo.png”"+ask {
				t.Errorf("asked %q", summary)
			}
		})
		t.Run(app+" declined", func(t *testing.T) {
			t.Parallel()
			r, page := start(t)
			q, _ := r.ask(t, r.a.RunID, page, "one", nil, "attachment:att-photo")
			if code, v := q.answer(r.a.HumanUserID, "cancel"); code != 200 || v.State != "declined" {
				t.Fatalf("%d %+v", code, v)
			}
			r.refused(t, r.tools(r.a.RunID, r.pictures(page, "one", map[string]any{"confirmation_id": q.id}, "attachment:att-photo")), craftagent.ReasonConfirmDeclined, "")
			q.check(t, 1, false)
		})
		for name, change := range map[string]string{
			"shared":  `UPDATE pages SET private_audience=0`,
			"renamed": `UPDATE pages SET name='Annual report'`,
			"file":    `UPDATE attachments SET filename='other.jpg' WHERE id='att-photo'`,
		} {
			for _, during := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s confirmed, then %s, during the save %v", app, name, during), func(t *testing.T) {
					t.Parallel()
					r, page := start(t)
					q, _ := r.ask(t, r.a.RunID, page, "one", nil, "attachment:att-photo")
					changed := false
					once := func() {
						if !changed {
							changed = true
							mustExec(t, r.db, change)
						}
					}
					if during {
						r.saving = once
					} else {
						once()
					}
					if _, v := q.answer(r.a.HumanUserID, "confirm"); v.Version != 0 || v.Reason == "" || v.Message == "" {
						t.Errorf("%+v", v)
					}
					if !changed {
						t.Fatal("nothing changed, so this proves nothing")
					}
					if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=?`, page); n != 1 {
						t.Errorf("%d versions", n)
					}
				})
			}
		}
		t.Run(app+" long names", func(t *testing.T) {
			t.Parallel()
			r, page := start(t)
			name := func(middle string) string { return strings.Repeat("a", 70) + middle + strings.Repeat("b", 70) + ".jpg" }
			mustExec(t, r.db, `UPDATE attachments SET filename=? WHERE id='att-photo'`, name("1"))
			mustExec(t, r.db, `UPDATE attachments SET filename=? WHERE id='att-logo'`, name("2"))
			if _, summary := r.ask(t, r.a.RunID, page, "one", nil, "attachment:att-photo", "attachment:att-logo"); summary != "Add “"+name("1")+"” and “"+name("2")+"”"+ask {
				t.Errorf("asked %q", summary)
			}
			mustExec(t, r.db, `UPDATE attachments SET filename=? WHERE id='att-logo'`, strings.Repeat("c", 240)+".jpg")
			r.refused(t, r.tools(r.a.RunID, r.pictures(page, "two", nil, "attachment:att-photo", "attachment:att-logo")), craftagent.ReasonSource, "question_too_long")
			if n := r.count(t, `SELECT count(*) FROM craft_agent_confirmations`); n != 1 {
				t.Errorf("%d questions", n)
			}
		})
		// The person's answer counts after a stopped run, their lost rights too.
		for name, lose := range craftPictureLosses {
			t.Run(app+" stopped run, lost "+name, func(t *testing.T) {
				t.Parallel()
				r, page := start(t)
				q, _ := r.ask(t, r.a.RunID, page, "one", nil, "attachment:att-photo")
				r.stopped(t)
				lose(t, r, page)
				code, v := q.answer(r.a.HumanUserID, "confirm")
				versions := 1
				if name == "nothing" {
					versions = 2
				}
				if saved := code == 200 && v.Version == 2; saved != (name == "nothing") || code == 200 && !saved && v.Reason == "" {
					t.Errorf("%d %+v", code, v)
				}
				if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=?`, page); n != versions {
					t.Errorf("%d versions, want %d", n, versions)
				}
			})
		}
		t.Run(app+" confirmed after the administrator left", func(t *testing.T) {
			t.Parallel()
			r, page := start(t)
			q, _ := r.ask(t, r.a.RunID, page, "one", nil, "attachment:att-photo")
			mustExec(t, r.db, `DELETE FROM workspace_members WHERE id='m-admin'`)
			if code, v := q.answer(r.a.HumanUserID, "confirm"); code != 200 || v.State != "used" || v.Version != 2 {
				t.Fatalf("%d %+v", code, v)
			}
			q.check(t, 2, false)
		})
		t.Run(app+" an administrator comes during the save", func(t *testing.T) {
			t.Parallel()
			r := newCraftPictureRig(t, app)
			r.attach(t, "att-logo", r.a.ChatID, r.logo)
			page := r.create(t, app, "Offer", "", "doc").PageID
			came := false
			r.saving = func() {
				if !came {
					came = true
					r.admin(t)
				}
			}
			r.refused(t, r.picture(page, "attachment:att-logo", "one"), craftagent.ReasonSource, "new request_id")
			if !came {
				t.Fatal("nobody came, so this proves nothing")
			}
			r.ask(t, r.a.RunID, page, "two", nil, "attachment:att-logo")
		})
		t.Run(app+" nobody new", func(t *testing.T) {
			t.Parallel()
			r := newCraftPictureRig(t, app) // no ADMIN
			r.attach(t, "att-logo", r.a.ChatID, r.logo)
			page := r.create(t, app, "Offer", "", "doc").PageID
			if w := r.picture(page, "attachment:att-logo", "one"); w.Code != 200 || !strings.Contains(w.Body.String(), `"saved"`) {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			r.admin(t)
			if w := r.pictureAt(page, "/crew/shared/logo.png", "two", 2); !strings.Contains(w.Body.String(), `"saved"`) {
				t.Errorf("a file of the crew: %d %s", w.Code, w.Body)
			}
		})
	}
}

// A chat nothing was made in is open to an ADMIN too, so nobody is asked.
func TestAnAdministratorWhoReadsTheChatIsNoNewReader(t *testing.T) {
	r := newCraftPictureRig(t, "word")
	r.admin(t)
	r.attach(t, "att-logo", r.a.ChatID, r.logo)
	page := r.create(t, "word", "Offer", "", "doc").PageID
	var trigger string
	if err := r.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='trigger' AND tbl_name='chats' AND sql LIKE '%OF private_artifact_author_user_id%'`).Scan(&trigger); err == nil {
		mustExec(t, r.db, `DROP TRIGGER `+trigger)
	}
	mustExec(t, r.db, `UPDATE chats SET private_artifact_author_user_id=NULL WHERE id=?`, r.a.ChatID)
	if w := r.picture(page, "attachment:att-logo", "one"); !strings.Contains(w.Body.String(), `"saved"`) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// craftPictureCopier can save its change only as a new document.
type craftPictureCopier struct{ craftPictureApp }

func (a craftPictureCopier) Write(ctx context.Context, doc craftagent.Document, call craftagent.Call, current []byte) (craftagent.Candidate, error) {
	out, err := a.craftPictureApp.Write(ctx, doc, call, current)
	out.Losses = []craftagent.Loss{{Part: "Slide 3", Reason: "would lose 1 animation"}}
	return out, err
}

func (a craftPictureCopier) WriteCopy(ctx context.Context, doc craftagent.Document, call craftagent.Call, base []byte) (craftagent.Candidate, error) {
	return a.Write(ctx, doc, call, base)
}

func newCraftPictureCopyRig(t *testing.T) (*craftPictureRig, string) {
	t.Helper()
	r := newCraftPictureRig(t, "presentation")
	reg := &craftagent.Registry{}
	if err := reg.Register(craftPictureCopier{craftPictureApp{craftCreateFileApp{app: craftapps.Deck, tool: r.tool}}}); err != nil {
		t.Fatal(err)
	}
	r.m.config.CraftAgents = reg
	r.admin(t)
	r.attach(t, "att-logo", r.a.ChatID, r.logo)
	page := r.create(t, "presentation", "Offer", "", "doc").PageID
	return r, page
}

// After a stopped run a confirmed copy is made only while every right holds.
func TestAConfirmedCopyNeedsEveryRightAfterAStoppedRun(t *testing.T) {
	for name, lose := range craftPictureLosses {
		t.Run("lost "+name, func(t *testing.T) {
			t.Parallel()
			r, page := newCraftPictureCopyRig(t)
			q, _ := r.ask(t, r.a.RunID, page, "copy", map[string]any{"copy_as": "Offer.pptx"}, "attachment:att-logo")
			before := r.count(t, `SELECT count(*) FROM artifact_versions`)
			r.stopped(t)
			lose(t, r, page)
			code, v := q.answer(r.a.HumanUserID, "confirm")
			want := 0
			if name == "nothing" {
				want = 1
			}
			if made := code == 200 && v.State == "used" && v.Reason == ""; made != (want == 1) || code == 200 && !made && v.Reason == "" {
				t.Errorf("%d %+v", code, v)
			}
			if n := r.count(t, `SELECT count(*) FROM artifact_versions`) - before; n != want {
				t.Errorf("%d new versions, want %d", n, want)
			}
			if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=?`, page); n != 1 {
				t.Errorf("the original has %d versions", n)
			}
		})
	}
}

// A copy is asked about as a new copy, also under the name of the original, and the server makes it once the
// person confirms, also when the run has ended.
func TestACopyWithAChatsPictureIsAskedAbout(t *testing.T) {
	r, page := newCraftPictureCopyRig(t)
	r.refused(t, r.picture(page, "attachment:att-logo", "lossy"), craftagent.ReasonLostFidelity, "copy_as")
	q, summary := r.ask(t, r.a.RunID, page, "copy", map[string]any{"copy_as": "Offer.pptx"}, "attachment:att-logo")
	if !strings.HasPrefix(summary, "Create a new private copy “Offer” with “logo.png”? Workspace owners and administrators") {
		t.Errorf("asked %q", summary)
	}
	if n := r.count(t, `SELECT count(*) FROM craft_agent_created_documents`); n != 1 {
		t.Fatalf("%d documents before the answer", n)
	}
	r.ended(t, r.a.RunID)
	for range 2 {
		if code, v := q.answer(r.a.HumanUserID, "confirm"); code != 200 || v.State != "used" || v.Reason != "" {
			t.Fatalf("%d %+v", code, v)
		}
	}
	if n := r.count(t, `SELECT count(*) FROM pages WHERE name='Offer' AND id<>? AND private_audience=1 AND owner_user_id=?`, page, r.a.HumanUserID); n != 1 {
		t.Errorf("%d copies", n)
	}
	q.check(t, 1, false)
}

func TestAQuestionNamesFilesPlainly(t *testing.T) {
	for in, want := range map[string]string{
		"photo.jpg": "“photo.jpg”", "a”? Yes “b\n.png": "“a\"? Yes \"b .png”", "gpj.\u202eexe": "“gpj.\ufffdexe”",
		strings.Repeat("a", 80) + "konec.png": "“" + strings.Repeat("a", 80) + "konec.png”",
	} {
		if got := craftQuestionName(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// A repeated request answers as before, without the files the run may no
// longer read.
func TestARepeatNamesNoFileTheRunLost(t *testing.T) {
	for _, app := range []string{"word", "presentation"} {
		for source, lose := range map[string]string{
			"attachment:att-logo": `DELETE FROM attachments WHERE id='att-logo'`,
			"own":                 `UPDATE agents SET slug='renamed' WHERE slug<>'renamed'`,
		} {
			t.Run(app+" "+source, func(t *testing.T) {
				t.Parallel()
				r := newCraftPictureRig(t, app)
				r.attach(t, "att-logo", r.a.ChatID, r.logo)
				if source == "own" {
					source = r.own
				}
				page := r.create(t, app, "Nabídka", "", "doc").PageID
				answer := func() (out craftagent.Outcome) {
					t.Helper()
					w := r.picture(page, source, "one")
					if json.Unmarshal(w.Body.Bytes(), &out) != nil || w.Code != 200 || out.Version != 2 {
						t.Fatalf("%d %s", w.Code, w.Body)
					}
					return out
				}
				answer()
				if out := answer(); !out.Replayed || !slices.Equal(out.Files, []string{source}) || len(out.Warnings) != 1 {
					t.Errorf("with the right: %+v", out)
				}
				mustExec(t, r.db, lose)
				if out := answer(); !out.Replayed || len(out.Files) != 0 || len(out.Warnings) != 0 {
					t.Errorf("without the right: %+v", out)
				}
			})
		}
	}
}
