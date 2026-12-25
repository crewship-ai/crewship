package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

func TestCraftEditorState(t *testing.T) {
	install := func(context.Context, string, io.Reader) (CraftNativeDocumentProfile, craftapps.Component, error) {
		return CraftNativeDocumentProfile{}, craftapps.Component{}, errors.New("unused")
	}
	for _, c := range []struct {
		name      string
		auto, on  bool
		component craftapps.Component
		want      string
	}{
		{"waiting for its download", true, true, craftapps.Component{Reason: craftapps.ReasonNotInstalled}, craftEditorPreparing},
		{"downloading", true, true, craftapps.Component{Reason: craftapps.ReasonInstalling}, craftEditorPreparing},
		{"downloaded by an administrator", false, true, craftapps.Component{Reason: craftapps.ReasonInstalling}, craftEditorPreparing},
		{"nothing downloads it", false, true, craftapps.Component{Reason: craftapps.ReasonNotInstalled}, craftEditorFailed},
		{"download failed", true, true, craftapps.Component{Reason: craftapps.ReasonInstallFailed}, craftEditorFailed},
		{"package changed on disk", true, true, craftapps.Component{Reason: craftapps.ReasonComponentIntegrity}, craftEditorFailed},
		{"no trusted package", true, true, craftapps.Component{Reason: craftapps.ReasonComponentMissing}, craftEditorFailed},
		{"turned off", true, false, craftapps.Component{Reason: craftapps.ReasonNotInstalled}, craftEditorOff},
	} {
		t.Run(c.name, func(t *testing.T) {
			policy := &craftapps.Policy{DefaultOn: map[string]bool{craftapps.Sheet: c.on}}
			router, h := craftAutoInstallRouter(t, policy, c.auto, install)
			h.setComponent(craftapps.Sheet, c.component)
			gate := router.craftNativeHTTP.apps
			if got := router.craftEditorState(t.Context(), gate, craftapps.Sheet, craftNativeDocumentPin{}); got != c.want {
				t.Fatalf("state = %q, want %q", got, c.want)
			}
			if got := router.craftEditorState(t.Context(), gate, "", craftNativeDocumentPin{}); got != "" {
				t.Fatalf("a page that is not a document = %q", got)
			}
		})
	}
}

// An installation that failed stays failed while the server tries again, so
// the screen does not alternate, and is forgotten once the package is there.
func TestCraftEditorStateStaysFailedThroughARetry(t *testing.T) {
	sheet := testCraftProfile(t, craftapps.Sheet, true)
	attempt, release := 0, make(chan struct{})
	install := func(context.Context, string, io.Reader) (CraftNativeDocumentProfile, craftapps.Component, error) {
		if attempt++; attempt == 1 {
			return CraftNativeDocumentProfile{}, craftapps.Component{}, errors.New("dial tcp: network is unreachable")
		}
		<-release
		return sheet, craftapps.Component{Available: true, EngineSHA256: sheet.Engine.SHA256(), EditorBundle: sheet.EditorBundle}, nil
	}
	policy := &craftapps.Policy{DefaultOn: map[string]bool{craftapps.Sheet: true}}
	router, h := craftAutoInstallRouter(t, policy, true, install)
	state := func() string {
		return router.craftEditorState(t.Context(), router.craftNativeHTTP.apps, craftapps.Sheet, craftNativeDocumentPin{})
	}
	if got := state(); got != craftEditorPreparing {
		t.Fatalf("before the first attempt = %q", got)
	}
	router.StartCraftInstalls()
	waitCraft(t, "the second attempt", func() bool {
		return state() == craftEditorFailed && h.component(craftapps.Sheet).Reason == craftapps.ReasonInstalling
	})
	close(release)
	waitCraft(t, "Sheet installed", func() bool { return h.component(craftapps.Sheet).Available })
	if got := state(); got != "" {
		t.Fatalf("installed = %q", got)
	}
}

// A document is ready with the package it was written with, even while the
// application's current package is still missing.
func TestCraftEditorStateIsReadyWithARetainedWord(t *testing.T) {
	_, _, d, _, _, _, _ := craftNativeDocumentsFixture(t)
	pin := craftNativeDocumentPin{revision: strings.Repeat("7", 40)}
	d.applications = nil
	d.retainedWord = map[craftNativeDocumentPin]qualifiedNativeDocumentProfile{pin: {}}
	r := &Router{craftNativeDocuments: d}
	r.craftNativeHTTPConfig.Components = map[string]craftapps.Component{craftapps.Word: {Reason: craftapps.ReasonInstalling}}
	if got := r.craftEditorState(t.Context(), nil, craftapps.Word, pin); got != "" {
		t.Fatalf("retained = %q", got)
	}
	if got := r.craftEditorState(t.Context(), nil, craftapps.Word, craftNativeDocumentPin{}); got != craftEditorPreparing {
		t.Fatalf("not retained = %q", got)
	}
}

// Everyone who may open the document learns the state, never the cause; a
// person without access learns nothing.
func TestCraftNativeAvailabilityEditorState(t *testing.T) {
	f, h, d, owner, _, _, _ := craftNativeDocumentsFixture(t)
	read := func(ctx context.Context) (string, string) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/availability", nil).WithContext(ctx)
		request.SetPathValue("slug", "native-page")
		w := httptest.NewRecorder()
		h.availability(w, request)
		var got struct {
			State string `json:"editor_state"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
			t.Fatalf("availability %d %s", w.Code, w.Body)
		}
		return got.State, w.Body.String()
	}
	r := &Router{craftNativeDocuments: d}
	h.editorState = r.craftEditorState
	if state, body := read(owner); state != "" || strings.Contains(body, "editor_state") {
		t.Fatalf("ready: %s", body)
	}
	d.applications = nil
	const cause = "open /srv/secret-path: https://mirror.example/pkg sha256 mismatch"
	r.craftNativeHTTPConfig.Components = map[string]craftapps.Component{craftapps.Word: {Reason: craftapps.ReasonInstallFailed, Detail: cause}}
	for _, level := range []string{"read", "comment", "write"} {
		ctx := craftNativePreviewPeer(t, f, level)
		if state, body := read(ctx); state != craftEditorFailed || strings.Contains(body, "secret-path") || strings.Contains(body, "mirror") || strings.Contains(body, "install") {
			t.Fatalf("%s: %s", level, body)
		}
		mustExec(t, f.db, `DELETE FROM page_grants WHERE page_id='native-page' AND subject_id=?`, UserFromContext(ctx).ID)
		if _, body := read(ctx); strings.Contains(body, "editor_state") {
			t.Fatalf("%s without access: %s", level, body)
		}
	}
}

func TestCraftNativeAvailabilityEditorCode(t *testing.T) {
	f, h, d, owner, _, _, _ := craftNativeDocumentsFixture(t)
	check := func(ctx context.Context, want string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/pages/native-page/craft/availability", nil).WithContext(ctx)
		req.SetPathValue("slug", "native-page")
		w := httptest.NewRecorder()
		h.availability(w, req)
		var got craftNativeAvailabilityResponse
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.EditorCode != want {
			t.Fatalf("want editor code %q, got %d %s", want, w.Code, w.Body)
		}
	}
	word := d.applications[craftapps.Word]
	word.EditorCode = "/_editor/b/" + word.Store.EditorBundle + "/word.wasm"
	d.applications[craftapps.Word] = word
	check(owner, word.EditorCode)

	// A new default must never replace the document's pinned editor.
	d.retainedWord[word.documentPin()] = qualifiedNativeDocumentProfile{application: word}
	next := word
	next.Store.EditorBundle = strings.Repeat("d", 64)
	next.EditorCode = "/_editor/b/" + next.Store.EditorBundle + "/word.wasm"
	d.applications[craftapps.Word] = next
	check(owner, word.EditorCode)
	peer := craftNativePreviewPeer(t, f, "read")
	check(peer, "")
	mustExec(t, f.db, `DELETE FROM page_grants WHERE page_id='native-page' AND subject_id=?`, UserFromContext(peer).ID)
	check(peer, "")
	d.retainedWord = nil
	check(owner, "")
}
