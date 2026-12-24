package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// craftPictureApp puts a picture into its document as every application does:
// through craftagent.ReadPictures, when it makes the change and when it is
// compared with the saved bytes.
type craftPictureApp struct{ craftagent.Adapter }

func (a craftPictureApp) picture(ctx context.Context, call craftagent.Call) error {
	var p struct {
		Picture string `json:"picture"`
	}
	if err := json.Unmarshal(call.Params, &p); err != nil {
		return err
	}
	_, err := craftagent.ReadPictures(ctx, []string{p.Picture})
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
			r.refused(t, r.pictureIn(run, page, "attachment:att-logo", "admin"), craftagent.ReasonSource, "A workspace administrator can open the document but not this chat")
			versions(page, 1)
		})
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

// In a workspace with an ADMIN a picture from the chat goes into the document
// the agent made in that chat, also into a copy. Another private document,
// which the ADMIN reads and the chat's file not, does not take it.
func TestAnAdministratorDoesNotBlockTheChatsOwnDocument(t *testing.T) {
	for _, app := range []string{"word", "presentation"} {
		t.Run(app, func(t *testing.T) {
			r := newCraftPictureRig(t, app)
			r.attach(t, "att-logo", r.a.ChatID, r.logo)
			mustExec(t, r.db, `INSERT INTO users(id,email,full_name) VALUES('admin','admin@example.test','Admin')`)
			mustExec(t, r.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin',?,'admin','ADMIN')`, r.a.WorkspaceID)
			reads := func(chat string) bool {
				t.Helper()
				ok, err := chataudience.CanReadInWorkspace(t.Context(), r.db, chat, "admin", r.a.WorkspaceID)
				if err != nil {
					t.Fatal(err)
				}
				return ok
			}
			if !reads(r.a.ChatID) {
				t.Fatal("the ADMIN can't read a chat where nothing was made")
			}
			made := r.create(t, app, "Nabídka", "", "doc").PageID
			if reads(r.a.ChatID) {
				t.Fatal("the ADMIN reads the chat, so this proves nothing")
			}
			if w := r.picture(made, "attachment:att-logo", "made"); w.Code != 200 {
				t.Errorf("the chat's own document: %d %s", w.Code, w.Body)
			}

			// A private document from another chat, shared with this agent.
			mustExec(t, r.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('earlier-chat',?,?,?,'private')`, r.a.WorkspaceID, r.a.AgentID, r.a.HumanUserID)
			other := r.create(t, app, "Smlouva", "", "other").PageID
			mustExec(t, r.db, `UPDATE artifact_project_origins SET chat_id='earlier-chat' WHERE page_id=?`, other)
			r.share(t, other, r.a.AgentID, "write")
			r.next(t, "run-other", "message-other")
			w := r.pictureIn("run-other", other, "attachment:att-logo", "other")
			r.refused(t, w, craftagent.ReasonSource, "A workspace administrator can open the document but not this chat")
			if !strings.Contains(w.Body.String(), "Copy to Crew shared") {
				t.Errorf("does not say what to do: %s", w.Body)
			}
			if w := r.pictureIn("run-other", other, "/crew/shared/logo.png", "other-crew"); w.Code != 200 {
				t.Errorf("from the crew: %d %s", w.Code, w.Body)
			}
			if app != "presentation" {
				return
			}
			// The copy is made in this chat, whatever its original is.
			reg := &craftagent.Registry{}
			if err := reg.Register(craftPictureCopier{craftPictureApp{craftCreateFileApp{app: craftapps.Deck, tool: r.tool}}}); err != nil {
				t.Fatal(err)
			}
			r.m.config.CraftAgents = reg
			w = r.tools("run-other", map[string]any{"op": "call", "doc": other, "tool": r.tool, "params": map[string]any{"picture": "attachment:att-logo"}, "base_version": 2, "request_id": "copy", "copy_as": "Kopie"})
			var out craftagent.Outcome
			if json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Status != craftagent.StatusCopied || !slices.Equal(out.Files, []string{"attachment:att-logo"}) {
				t.Errorf("copy: %d %s", w.Code, w.Body)
			}
		})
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
