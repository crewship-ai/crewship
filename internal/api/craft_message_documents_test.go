package api

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/ws"
)

func craftMessageWordVersion(t *testing.T, f *artifactPrincipalFixture, body string, base ...int64) {
	t.Helper()
	versions := artifacts.NewVersionStore(f.rig.db, artifacts.VersionOptions{Enabled: true, ContentType: "wordcraft"})
	if _, err := versions.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: f.a.WorkspaceID, PageID: "word-own"}, artifacts.VersionRequest{BaseVersion: append(base, 0)[0], EntryPoint: "document.json", Files: map[string]artifacts.VersionFile{"document.json": {MediaType: "application/json", Content: []byte(body)}}}, func(context.Context, *sql.Tx) (string, error) { return "user:" + f.a.HumanUserID, nil }); err != nil {
		t.Fatal(err)
	}
}

// QA run 2, defect 1: a run whose message had a Craft document open beside
// the chat (or named it) and no "Allow agent edits" reads that document
// through the Craft agent tools, read only, and loses it as soon as it is no
// longer the message's document.
func TestChatRunReadsTheMessagesCraftDocumentWithoutConsent(t *testing.T) {
	t.Run("saved policy", func(t *testing.T) { checkReadOnlyMessage(t, false) })
	t.Run("default install", func(t *testing.T) { checkReadOnlyMessage(t, true) })
}

func checkReadOnlyMessage(t *testing.T, defaults bool) {
	r := newChatRunSheetRigBefore(t, !defaults, func(f *artifactPrincipalFixture) {
		if defaults {
			mustExec(t, f.rig.db, `DELETE FROM workspace_artifact_creation_crews WHERE workspace_id=?`, f.a.WorkspaceID)
			mustExec(t, f.rig.db, `DELETE FROM workspace_artifact_creation_policy WHERE workspace_id=?`, f.a.WorkspaceID)
			enableInstanceAgents(t, f.rig.db, f.pages)
		}
		mustExec(t, f.rig.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('ffo_cat_word','ff_craft_agent_tools_wordcraft',?,1)`, f.a.WorkspaceID)
		craftMessageWordVersion(t, f, `{"v":1}`)
		if err := f.pages.RecordCraftMessageDocument(t.Context(), f.receipt, f.a.MessageID, "word-own", craftMessageDocumentOpen, 1); err != nil {
			t.Fatal(err)
		}
		// Another chat's or an unknown page records nothing.
		if err := f.pages.RecordCraftMessageDocument(t.Context(), f.receipt, f.a.MessageID, "sheet-admins", craftMessageDocumentOpen, 1); err != nil {
			t.Fatal(err)
		}
	})
	reg := &craftagent.Registry{}
	if err := reg.Register(craftAgentStubWord{}); err != nil {
		t.Fatal(err)
	}
	r.m.config.CraftAgents = reg
	e, err := r.attach(t)
	if err != nil {
		t.Fatalf("the message's open document was not bound: %v", err)
	}
	if e.grant.Scope.ArtifactID != "word-own" || !e.chat.messageDocument || !e.chat.viaAgentFiles {
		t.Fatalf("bound %+v message=%v", e.grant.Scope, e.chat.messageDocument)
	}
	check := func() error {
		tx, err := r.f.rig.db.BeginTx(r.ctx(), nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return r.m.checkRun(r.ctx(), tx, e)
	}
	if err = check(); err != nil {
		t.Fatalf("a bound run failed its own check: %v", err)
	}
	if _, b, _, refusal := r.m.bindCraftAgentGeneric(r.ctx(), e, r.a); refusal == nil && (b.Write || b.Source != craftagent.SourceOpen) {
		t.Fatalf("binding write=%v source=%s", b.Write, b.Source)
	}
	mustExec(t, r.f.rig.db, `DELETE FROM craft_agent_message_documents WHERE message_id=?`, r.a.MessageID)
	if err = check(); err == nil {
		t.Fatal("the run kept a document that is no longer its message's")
	}
}

// With the workspace flag off, the run of a message about a Craft document
// records its human only when the instance switch and the application's
// craft_agent_tools flag open it.
func TestPlainRunRecordsHumanForACraftMessageDocument(t *testing.T) {
	r := newChatRunSheetRig(t, false)
	f := r.f
	mustExec(t, f.rig.db, `UPDATE feature_flags SET enabled=0 WHERE key='craft_agent_tools_wordcraft'`)
	h := NewInternalHandler(f.rig.db, "synthetic-chatrun-master", newTestLogger())
	h.instanceAgents = enableInstanceAgents(t, f.rig.db, f.pages)
	craftMessageWordVersion(t, f, `{"v":1}`)
	if ok, err := h.plainChatRunRecordsHuman(t.Context(), "USER", "", f.receipt, f.a.WorkspaceID, f.a.MessageID); err != nil || ok {
		t.Fatalf("a plain message recorded its human: %v %v", ok, err)
	}
	if err := f.pages.RecordCraftMessageDocument(t.Context(), f.receipt, f.a.MessageID, "word-own", craftMessageDocumentOpen, 1); err != nil {
		t.Fatal(err)
	}
	if ok, _ := h.plainChatRunRecordsHuman(t.Context(), "USER", "", f.receipt, f.a.WorkspaceID, f.a.MessageID); ok {
		t.Fatal("recorded while craft_agent_tools_wordcraft is off (nothing should have been recorded either)")
	}
	mustExec(t, f.rig.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('ffo_cat_word','ff_craft_agent_tools_wordcraft',?,1)`, f.a.WorkspaceID)
	if err := f.pages.RecordCraftMessageDocument(t.Context(), f.receipt, f.a.MessageID, "word-own", craftMessageDocumentOpen, 1); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.plainChatRunRecordsHuman(t.Context(), "USER", "", f.receipt, f.a.WorkspaceID, f.a.MessageID); err != nil || !ok {
		t.Fatalf("the open Word document's message did not record its human: %v %v", ok, err)
	}
}

// A filename resolves to the current document version even after a prior edit.
func TestNamedCraftDocumentFollowsHeadForReading(t *testing.T) {
	r := newChatRunSheetRig(t, true)
	f, db, ws := r.f, r.f.rig.db, r.f.a.WorkspaceID
	craftMessageWordVersion(t, f, `{"v":1}`)
	mustExec(t, db, `UPDATE pages SET name='Brief Q4.docx' WHERE id='word-own'`)
	mustExec(t, db, `INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,source_sha256,application,state) VALUES('word-own',?,?,?,'wordcraft','ready')`, ws, f.a.ChatID, strings.Repeat("d", 64))

	if page, _, err := f.pages.NamedCraftDocument(t.Context(), f.receipt, "Fix the title"); err != nil || page != "" {
		t.Fatalf("unnamed: %s %v", page, err)
	}
	mustExec(t, db, `INSERT INTO artifact_message_refs(message_id,workspace_id,human_user_id,chat_id,page_id,created_at,consent_version) VALUES(?,?,?,?,'word-own','2026-12-18T00:00:01.000Z',1)`, f.a.MessageID, ws, f.a.HumanUserID, f.a.ChatID)
	for want := int64(1); want <= 2; want++ {
		if want == 2 {
			craftMessageWordVersion(t, f, `{"v":2}`, 1)
		}
		page, v, err := f.pages.NamedCraftDocument(t.Context(), f.receipt, "In brief q4.docx fix the title")
		if err != nil || page != "word-own" || v != want {
			t.Fatalf("named: %s v%d %v", page, v, err)
		}
	}
}

func TestChatBridgeNamedSheetNeverCarriesConsent(t *testing.T) {
	for name, tc := range map[string]struct {
		off            bool
		open           bool
		bareTitle      bool
		refs, readOnly int
	}{
		"named after granting consent": {readOnly: 1},
		"named after turning it off":   {off: true, readOnly: 1},
		// QA D20: the page is named without the uploaded file's extension;
		// the person names the file as uploaded.
		"named by the uploaded file's name": {readOnly: 1, bareTitle: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newChatRunScenario(t, true)
			db, workspace, a := s.f.rig.db, s.f.a.WorkspaceID, s.f.a
			mustExec(t, db, `UPDATE pages SET name='sales-2026.xlsx' WHERE id='sheet-own'`)
			mustExec(t, db, `INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,source_sha256,application,state) VALUES('sheet-own',?,?,?,'gridcraft','ready')`, workspace, a.ChatID, strings.Repeat("d", 64))
			if tc.bareTitle {
				mustExec(t, db, `UPDATE pages SET name='qa-b-sales-2026' WHERE id='sheet-own'`)
				mustExec(t, db, `INSERT INTO attachments(id,workspace_id,owner_type,chat_id,filename,content_type,size_bytes,sha256,storage_key) VALUES('att-sales',?,'chat',?,'qa-b-sales-2026.xlsx','application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',10,?,'k')`, workspace, a.ChatID, strings.Repeat("d", 64))
				mustExec(t, db, `UPDATE chat_attachment_documents SET attachment_id='att-sales' WHERE page_id='sheet-own'`)
			}
			// An earlier message of the person in this chat allowed agent edits at revision 1.
			mustExec(t, db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,author_user_id) VALUES('msg-earlier',?,?,'user','Fix it',?)`, a.ChatID, a.AgentID, a.HumanUserID)
			mustExec(t, db, `INSERT INTO artifact_message_refs(message_id,workspace_id,human_user_id,chat_id,page_id,created_at,consent_version) VALUES('msg-earlier',?,?,?,'sheet-own','2026-12-18T00:00:01.000Z',1)`, workspace, a.HumanUserID, a.ChatID)
			if tc.off {
				mustExec(t, db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,author_user_id) VALUES('msg-off',?,?,'user','Look',?)`, a.ChatID, a.AgentID, a.HumanUserID)
				mustExec(t, db, `INSERT INTO craft_agent_message_documents(message_id,workspace_id,chat_id,human_user_id,page_id,source,version,created_at) VALUES('msg-off',?,?,?,'sheet-own','open_document',1,'2026-12-18T00:00:02.000Z')`, workspace, a.ChatID, a.HumanUserID)
			}
			var meta map[string]any
			text := "In sales-2026.xlsx set A1 to 30"
			if tc.bareTitle {
				text = "V souboru qa-b-sales-2026.xlsx: do buňky a1 napiš 30"
			}
			if tc.open {
				meta, text = map[string]any{chatbridge.OpenDocumentMetadataKey: map[string]any{"page_id": "sheet-own", "view": "editing"}}, "Set A1 to 30"
			}
			if err := s.bridge.HandleChatMessage(t.Context(), a.HumanUserID, a.ChatID, text, func(ws.ChatEvent) {}, ws.ChatMessageOption{Metadata: meta}); !errors.Is(err, errScenarioModel) {
				t.Fatalf("the message did not reach a run: %v", err)
			}
			var refs, docs int
			_ = db.QueryRow(`SELECT count(*) FROM artifact_message_refs WHERE message_id=?`, s.resolver.messageID).Scan(&refs)
			_ = db.QueryRow(`SELECT count(*) FROM craft_agent_message_documents WHERE message_id=?`, s.resolver.messageID).Scan(&docs)
			if refs != tc.refs || docs != tc.readOnly {
				t.Fatalf("%d references, %d read-only documents; want %d, %d", refs, docs, tc.refs, tc.readOnly)
			}
		})
	}
}

// Review L1: a file is named only as a whole name.
func TestMentionsFileName(t *testing.T) {
	for text, want := range map[string]bool{
		"in offer.docx fix the title": true,
		"fix offer.docx.":             true,
		"(offer.docx)":                true,
		"offer.docx":                  true,
		"fix counteroffer.docx":       false,
		"see offer.docx.bak":          false,
		"see my-offer.docx":           false,
		"offer.docx2":                 false,
		"\"offer.docx\", please":      true,
	} {
		if got := mentionsFileName(text, "offer.docx"); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}

var _ chatbridge.CraftDocumentApplications = (*PageHandler)(nil)

// The bridge names an attached document by its Craft application, only in
// the receipt's workspace (QA D19).
func TestCraftApplicationOf(t *testing.T) {
	r := newChatRunSheetRig(t, true)
	receipt := r.f.receipt
	if got := r.f.pages.CraftApplicationOf(t.Context(), receipt, "word-own"); got != "wordcraft" {
		t.Fatalf("word-own: %q", got)
	}
	other := *receipt
	other.WorkspaceID = "another-workspace"
	if got := r.f.pages.CraftApplicationOf(t.Context(), &other, "word-own"); got != "" {
		t.Fatalf("another workspace saw %q", got)
	}
}

func TestCraftDocumentNamed(t *testing.T) {
	for _, tc := range []struct {
		text, title, filename string
		want                  bool
	}{
		{"v souboru qa-b-sales-2026.xlsx: oprav h2", "qa-b-sales-2026", "qa-b-sales-2026.xlsx", true},
		{"v souboru qa-b-sales-2026.xlsx: oprav h2", "qa-b-sales-2026", "", false},
		{"in qa-b-sales-2026 fix h2", "qa-b-sales-2026", "qa-b-sales-2026.xlsx", true},
		{"in report.xlsx fix h2", "qa-b-sales-2026", "qa-b-sales-2026.xlsx", false},
		{"in qa-b-sales-2026.xlsx.bak fix h2", "qa-b-sales-2026", "qa-b-sales-2026.xlsx", false},
	} {
		if got := craftDocumentNamed(tc.text, tc.title, tc.filename); got != tc.want {
			t.Errorf("%q %q %q: %v", tc.text, tc.title, tc.filename, got)
		}
	}
}
