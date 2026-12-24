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
	return a.Adapter.Write(ctx, doc, call, current)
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
