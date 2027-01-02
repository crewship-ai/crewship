package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/dispatch"
)

// A Sheet is changed by an agent only in a chat: availability says so instead
// of only leaving the start out, and says nothing when agents are off or when
// the document could be handed over.
func TestCraftNativeAvailabilitySaysASheetIsChatOnly(t *testing.T) {
	s := newSheetITScenario(t)
	h := s.m.human
	s.m.runtime, s.m.dispatcher = &craftNativeAgentRuntime{}, &dispatch.Dispatcher{} // unit-only readiness
	read := func() (got struct {
		CanEdit bool   `json:"can_edit"`
		Agents  bool   `json:"agents_enabled"`
		Refusal string `json:"agents_refusal"`
	}) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/sheet-own/craft/availability", nil).WithContext(s.human)
		r.SetPathValue("slug", "@sheet-own")
		w := httptest.NewRecorder()
		h.availability(w, r)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || !got.CanEdit {
			t.Fatalf("availability %d %s", w.Code, w.Body)
		}
		return got
	}
	if got := read(); got.Agents || got.Refusal != "chat_only" {
		t.Fatalf("Sheet: %+v", got)
	}
	s.m.enabled = false
	if got := read(); got.Agents || got.Refusal != "" {
		t.Fatalf("Sheet with agents off: %+v", got)
	}
	s.m.enabled = true
	app := s.m.documents.applications["gridcraft"]
	app.Store.Format = ""
	s.m.documents.applications["gridcraft"] = app
	if got := read(); !got.Agents || got.Refusal != "" {
		t.Fatalf("a document that can be handed over: %+v", got)
	}
}
