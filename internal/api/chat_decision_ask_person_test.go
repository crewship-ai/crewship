package api

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/journal"
)

const askPersonTestMetadata = `{"kind":"ask_person","version":1,"options":[{"label":"Jana Nováková","description":"Owns SME collections","recommended":true},{"label":"Tomáš Krejčí"},{"label":"Split by region"}],"allow_other":false}`

// newAskPersonRig is newDecisionTestRig with the metadata the sidecar's
// ask_person tool writes.
func newAskPersonRig(t *testing.T, metadata string) decisionTestRig {
	t.Helper()
	f := newChatIssueFixture(t)
	h := NewQueryHandler(f.h.db, nil, nil, "decision-test", newTestLogger())
	writer := journal.NewWriter(f.h.db, newTestLogger(), journal.WriterOptions{FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	h.SetJournal(writer)
	req := httptest.NewRequest("POST", "/api/v1/internal/escalations", jsonBody(map[string]string{"workspace_id": f.workspace, "crew_id": f.crew, "chat_id": f.chat, "actor_agent_id": f.agent, "source_run_id": f.run, "reason": "Who should call the 12 SME loans?", "type": "TEXT", "metadata": metadata}))
	req.Header.Set("X-Crewship-Run-Token", internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(h.internalToken, f.workspace, f.crew), f.workspace, f.agent, f.run))
	rr := httptest.NewRecorder()
	h.CreateEscalation(rr, req)
	if rr.Code != 201 {
		t.Fatalf("source create %d %s", rr.Code, rr.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	return decisionTestRig{f: f, router: &Router{db: f.h.db, queryHandler: h, logger: newTestLogger()}, id: created["escalation_id"].(string)}
}

func TestChatDecisionAskPersonProjectsOptionsAndInbox(t *testing.T) {
	d := newAskPersonRig(t, askPersonTestMetadata)
	card := d.get(t)
	if len(card.Decision.Fields) != 1 {
		t.Fatalf("fields %+v", card.Decision.Fields)
	}
	field := card.Decision.Fields[0]
	if field.ID != "answer" || field.Type != "choice" || field.AllowOther || len(field.Options) != 3 {
		t.Fatalf("question with options not projected as a choice: %+v", field)
	}
	if first := field.Options[0]; first.Value != "Jana Nováková" || first.Label != first.Value || first.Description != "Owns SME collections" || !first.Recommended || field.Options[1].Recommended {
		t.Fatalf("option hints lost: %+v", field.Options)
	}
	if !card.Decision.InInbox {
		t.Fatal("the escalation created an Inbox item for this OWNER, but the card does not say so")
	}
	execOrFatal(t, d.f.h.db, `DELETE FROM inbox_items WHERE source_id=?`, d.id)
	if d.get(t).Decision.InInbox {
		t.Fatal("in_inbox claimed without an Inbox item")
	}
}

func TestChatDecisionAskPersonAnswerMustBeAnOfferedOption(t *testing.T) {
	d := newAskPersonRig(t, askPersonTestMetadata)
	version := d.get(t).Decision.Source.Version
	if rr := d.answer(version, "other-key", "Somebody else"); rr.Code != 400 {
		t.Fatalf("free text accepted although allow_other=false: %d %s", rr.Code, rr.Body.String())
	}
	rr := d.answer(version, "choice-key", "Tomáš Krejčí")
	if rr.Code != 200 {
		t.Fatalf("answer %d %s", rr.Code, rr.Body.String())
	}
	after := d.get(t)
	var value string
	if after.Decision.Status != "answered" || json.Unmarshal(after.Decision.Resolution.Values["answer"], &value) != nil || value != "Tomáš Krejčí" || after.Decision.Fields[0].Type != "choice" {
		t.Fatalf("answered card %+v", after.Decision)
	}
}

func TestChatDecisionAskPersonAllowsOtherAndKeepsLegacyRows(t *testing.T) {
	d := newAskPersonRig(t, `{"kind":"ask_person","version":1,"options":[{"label":"A"},{"label":"B"}],"allow_other":true}`)
	card := d.get(t)
	if !card.Decision.Fields[0].AllowOther {
		t.Fatalf("allow_other lost: %+v", card.Decision.Fields[0])
	}
	if rr := d.answer(card.Decision.Source.Version, "other-key", "Neither, wait a week"); rr.Code != 200 {
		t.Fatalf("free text refused although allowed: %d %s", rr.Code, rr.Body.String())
	}
	// A row whose metadata is not a valid ask stays the plain text question.
	for _, metadata := range []string{"", `{"kind":"ask_person","version":2,"options":[{"label":"A"},{"label":"B"}]}`, `{"kind":"ask_person","version":1,"options":[{"label":"A"}]}`} {
		legacy := newAskPersonRig(t, metadata)
		if field := legacy.get(t).Decision.Fields[0]; field.Type != "textarea" {
			t.Fatalf("metadata %q projected %+v", metadata, field)
		}
	}
}

// An answer given in the Inbox (free text) to a closed question must not make
// the chat card invalid; it reads back as the text it is.
func TestChatDecisionAskPersonInboxFreeTextStaysReadable(t *testing.T) {
	d := newAskPersonRig(t, askPersonTestMetadata)
	execOrFatal(t, d.f.h.db, `UPDATE escalations SET status='RESOLVED',action='approve',resolution='Ask Petr',resolved_by='user',resolved_by_user_id=?,resolved_at=? WHERE id=?`, d.f.user, "2026-12-02T10:00:00Z", d.id)
	card := d.get(t)
	if card.Decision.Status != "answered" || card.Decision.Fields[0].Type != "textarea" {
		t.Fatalf("inbox answer projection %+v", card.Decision)
	}
}

func TestParseAskPersonMetadataBounds(t *testing.T) {
	for name, raw := range map[string]string{
		"two recommended": `{"kind":"ask_person","version":1,"options":[{"label":"A","recommended":true},{"label":"B","recommended":true}]}`,
		"duplicate":       `{"kind":"ask_person","version":1,"options":[{"label":"A"},{"label":"A"}]}`,
		"padded label":    `{"kind":"ask_person","version":1,"options":[{"label":" A"},{"label":"B"}]}`,
		"other kind":      `{"kind":"evidence","version":1,"options":[{"label":"A"},{"label":"B"}]}`,
		"not json":        `options: A, B`,
	} {
		if _, ok := parseAskPersonMetadata(raw); ok {
			t.Errorf("%s accepted", name)
		}
	}
	spec, ok := parseAskPersonMetadata(askPersonTestMetadata)
	if !ok || !spec.accepts("Split by region") || spec.accepts("split by region") || spec.accepts("") {
		t.Fatalf("spec %+v ok=%v", spec, ok)
	}
}
