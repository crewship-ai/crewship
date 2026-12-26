//go:build real_craft_engines

package wordcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
)

// "Make the heading blue, 20 points, in Arial and centred": the file has it,
// and one undo takes it all back.
func TestTheLookOfAParagraphIsChanged(t *testing.T) {
	h := newHarness(t, "rich.docx")
	_, original := h.head()
	blocks := h.read(t)
	goals, keep := find(blocks, "Goals"), find(blocks, "Keep chat")
	look := map[string]any{"paragraph": goals, "font": "Arial", "size": 20, "color": "#1F4E79", "align": "center"}
	mustSave(t, h.call("format_text", look))
	version, _ := h.head()
	if out := h.call("format_text", look); out.Status != craftagent.StatusUnchanged {
		t.Errorf("asked twice: %s %+v", out.Status, out.Refusal)
	}
	doc := h.docxParts(t)["word/document.xml"]
	end := strings.Index(doc, ">Goals<")
	if end < 0 {
		t.Fatal("the heading is gone")
	}
	heading := doc[strings.LastIndex(doc[:end], "<w:p>")+1 : end]
	for _, want := range []string{`w:val="Heading2"`, `<w:jc w:val="center"/>`, `w:ascii="Arial"`, `<w:sz w:val="40"/>`, `<w:color w:val="1F4E79"/>`} {
		if !strings.Contains(heading, want) {
			t.Errorf("the heading has no %s: %s", want, heading)
		}
	}
	if out := h.svc.Undo(t.Context(), h.a, h.b, version, "undo-look"); out.Status != craftagent.StatusSaved {
		t.Fatalf("undo: %s %+v", out.Status, out.Refusal)
	}
	if _, now := h.head(); !bytes.Equal(now, original) {
		t.Fatal("undo did not bring the document back")
	}

	// Parts of a paragraph, at its start, inside and at its end, over each other.
	for _, params := range []map[string]any{
		{"paragraph": keep, "text": "Keep", "size": 10.5, "bold": true},
		{"paragraph": keep, "text": "chat files", "font": "Times New Roman", "highlight": "yellow"},
		{"paragraph": keep, "text": "files in", "color": "#C00000", "strike": true, "underline": true},
		{"paragraph": keep, "text": "shared.", "size": 8, "italic": true},
		{"paragraph": keep, "font": "Arial", "size": 12, "color": "auto", "bold": false, "italic": false, "strike": false, "underline": false, "highlight": "none", "align": "justify"},
		{"paragraph": keep, "align": "left"},
	} {
		mustSave(t, h.call("format_text", params))
	}
}

// Text that is struck through twice and has fonts for other scripts, as a file
// from another program can: what is asked for is what the file then shows.
func TestTheLookOfTextFromAnotherProgramIsChanged(t *testing.T) {
	h := newHarness(t, "rich.docx")
	keep := find(h.read(t), "Keep chat")
	_, head := h.head()
	var top map[string]json.RawMessage
	var blocks []map[string]json.RawMessage
	if err := json.Unmarshal(head, &top); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(top["body"], &blocks); err != nil {
		t.Fatal(err)
	}
	props := `{"font":"Cambria","fontEaTheme":"minorEastAsia","fontCs":"Courier New","doubleStrike":true,"size":12.0,"sizeCs":15.0}`
	blocks[keep]["runs"] = json.RawMessage(`[{"len":42,"props":` + props + `}]`)
	blocks[keep]["mark"] = json.RawMessage(props)
	top["body"], _ = json.Marshal(blocks)
	changed, _ := json.Marshal(top)
	h.svc, h.store, h.leases, h.note, _ = craftagenttest.Service(App, changed)
	h.a.Load = func(ctx context.Context, _ craftagent.Document) ([]byte, error) {
		_, b, err := h.store.Head(ctx, craftagent.Binding{})
		return b, err
	}
	mustSave(t, h.call("format_text", map[string]any{"paragraph": keep, "text": "chat", "strike": false}))
	mustSave(t, h.call("format_text", map[string]any{"paragraph": keep, "font": "Arial", "size": 14, "bold": false, "strike": false}))
	_, head = h.head()
	m, err := parseModel(head)
	if err != nil {
		t.Fatal(err)
	}
	runs := m.body[keep].Runs
	want := `{"len":42,"props":{"font":"Arial","fontEaTheme":"minorEastAsia","fontCs":"Courier New","strike":false,"doubleStrike":false,"size":14.0,"sizeCs":14.0,"bold":false,"boldCs":false}}`
	if len(runs) != 1 || !equalJSON(runs[0], json.RawMessage(want)) {
		t.Errorf("the text has %s", runs)
	}
}
