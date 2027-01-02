package api

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// docStateFor reads the Document's state as the Docs service does for a person.
func (g *kindReachRig) docStateFor(t *testing.T, user, page string) *httptest.ResponseRecorder {
	t.Helper()
	r := pagesRequest(t, "POST", "/", g.f.a.WorkspaceID, user, "MEMBER", `{}`)
	r.Header.Set("Authorization", "Bearer "+g.humanToken(t, user))
	r.SetPathValue("page", page)
	r.SetPathValue("operation", "state")
	w := httptest.NewRecorder()
	g.docs.operation(w, r)
	return w
}

type docState struct {
	Rev        int64  `json:"rev"`
	Generation int64  `json:"generation"`
	Snapshot   []byte `json:"snapshot"`
}

func wantDocState(t *testing.T, who string, w *httptest.ResponseRecorder, want docState) {
	t.Helper()
	wantCode(t, w, 200, who+" reads the Document")
	var got docState
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Rev != want.Rev || got.Generation != want.Generation || !bytes.Equal(got.Snapshot, want.Snapshot) {
		t.Errorf("%s reads %+v, want %+v", who, got, want)
	}
}

// A Doc has one state and no shared version: whoever may only view it reads
// the same head. So the folder's rule opens nothing that its readers do not
// see, also when the run works for the owner; the history stays closed, and a
// private Doc is not in the folder's reach at all.
func TestFolderReach_ReadsADocAsItsViewersDo(t *testing.T) {
	for _, level := range []string{folderAgentAccessRead, folderAgentAccessPropose} {
		t.Run(level, func(t *testing.T) {
			g := newKindReachRig(t)
			g.wordDoc(t, "word-owned", g.f.a.HumanUserID, false)
			g.wordDoc(t, "word-private", g.f.a.HumanUserID, true)
			g.wordDoc(t, "word-viewed", g.f.rig.adminID, false)
			mustExec(t, g.f.rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('word-viewed','user',?,'read',?)`, g.f.a.HumanUserID, g.f.rig.adminID)
			states := map[string]docState{"word-viewed": {Rev: 7, Generation: 2, Snapshot: []byte{0x0A}}, "word-owned": {Rev: 9, Generation: 4, Snapshot: []byte{0x0B}}}
			for page, s := range states {
				mustExec(t, g.f.rig.db, `UPDATE documents SET head_rev=?,snapshot_rev=?,generation=?,snapshot=? WHERE page_id=?`, s.Rev, s.Rev, s.Generation, s.Snapshot, page)
			}
			g.folder(t, "docs", g.f.a.CrewID, level, "word-owned", "word-private", "word-viewed")
			g.start(t)
			wantDocState(t, "a viewer", g.docStateFor(t, g.f.a.HumanUserID, "word-viewed"), states["word-viewed"])
			for page, state := range states {
				wantDocState(t, "the run of "+page, g.docAuthority(t, page, "state", map[string]any{}), state)
				for _, op := range []string{"checkpoints", "checkpoint-read", "comments"} {
					sameRefusal(t, op+" of "+page, g.docAuthorityFor(t, page, op, op, map[string]any{}), g.docAuthorityFor(t, "word-nowhere", op, op, map[string]any{}))
				}
			}
			sameRefusal(t, "a private Doc in the folder", g.docAuthority(t, "word-private", "state", map[string]any{}), g.docAuthority(t, "word-nowhere", "state", map[string]any{}))
		})
	}
}
