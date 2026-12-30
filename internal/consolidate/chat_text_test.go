package consolidate

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

func seedChatText(t *testing.T, db *sql.DB, kind journal.EntryType, priority string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO chats(id,agent_id,workspace_id,created_by,origin) VALUES('c-person','agent_x','ws_test','u1','MANUAL'),('c-cron','agent_x','ws_test',NULL,'CRON')`); err != nil {
		t.Fatal(err)
	}
	for _, chat := range []string{"c-person", "c-cron"} {
		if _, err := db.Exec(`INSERT INTO journal_entries(id,workspace_id,crew_id,ts,entry_type,severity,priority,actor_type,summary,payload,refs)
			VALUES(?,'ws_test','crew_test',?,?,'info',?,'system',?,json_object('chat_id',?),'{}')`,
			"e-"+chat, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano), string(kind), priority, "said in "+chat, chat); err != nil {
			t.Fatal(err)
		}
	}
}

// The whole crew reads consolidated memory, so a verdict on a run from a
// person's chat, or a question an agent asked there, never reaches the summarizer.
func TestConsolidator_LeavesPersonalChatVerdictsOut(t *testing.T) {
	for _, kind := range []journal.EntryType{journal.EntrySummaryGenerated, journal.EntryPeerEscalation} {
		t.Run(string(kind), func(t *testing.T) { leavesPersonalChatOut(t, kind) })
	}
}

func leavesPersonalChatOut(t *testing.T, kind journal.EntryType) {
	db := openDB(t)
	defer db.Close()
	w := journal.NewWriter(db, quietLogger(), journal.WriterOptions{FlushSize: 1})
	defer w.Close()
	seedChatText(t, db, kind, "normal")

	stub := &stubSummarizer{Reply: "[]"}
	c := &Consolidator{DB: db, Journal: w, Summarizer: stub, Logger: quietLogger()}
	if _, err := c.Run(context.Background(), Config{WorkspaceID: "ws_test", CrewID: "crew_test", Since: time.Hour, MinEntries: 1, OutputDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	prompt := strings.Join(stub.Calls(), "\n")
	if strings.Contains(prompt, "said in c-person") || !strings.Contains(prompt, "said in c-cron") {
		t.Errorf("summarizer prompt = %q", prompt)
	}
}

// Pinning an answer does not widen who may read the chat it was said in.
func TestConsolidator_LeavesPersonalChatTextOutOfPins(t *testing.T) {
	for _, kind := range []journal.EntryType{journal.EntryChatAgentResponse, journal.EntrySummaryGenerated, journal.EntryPeerEscalation} {
		db := openDB(t)
		defer db.Close()
		w := journal.NewWriter(db, quietLogger(), journal.WriterOptions{FlushSize: 1})
		defer w.Close()
		seedChatText(t, db, kind, "pin")
		dir := t.TempDir()
		c := &Consolidator{DB: db, Journal: w, Summarizer: &stubSummarizer{Reply: "[]"}, Logger: quietLogger()}
		if _, err := c.Run(context.Background(), Config{WorkspaceID: "ws_test", CrewID: "crew_test", Since: time.Hour, MinEntries: 1, OutputDir: dir}); err != nil {
			t.Fatal(err)
		}
		pins, err := os.ReadFile(filepath.Join(dir, "pins.md"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(pins), "said in c-person") || !strings.Contains(string(pins), "said in c-cron") {
			t.Errorf("%s: pins.md = %q", kind, pins)
		}
	}
}

// An entry that does not prove where it came from stays out of a crew's memory
// and its pins. Entries that quote nobody need no source.
func TestConsolidator_LeavesUnprovenTextOut(t *testing.T) {
	for _, tc := range []struct{ name, kind, payload, refs string }{
		{"question without a source", "peer.escalation", `{}`, `{}`},
		{"question of a chat that is gone", "peer.escalation", `{}`, `{"chat_id":"c-gone"}`},
		{"question that is gone", "peer.escalation", `{}`, `{"escalation_id":"q-gone"}`},
		{"verdict without a source", "summary.generated", `{}`, `{}`},
		{"verdict on a routine run that is gone", "summary.generated", `{"pipeline_id":"p1","run_id":"r-gone"}`, `{}`},
		{"decision that gives its reason", "keeper.decision", `{"decision":"DENY","reason":"asked in a chat"}`, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openDB(t)
			insert := func(id, kind, priority, payload, refs string) {
				t.Helper()
				if _, err := db.Exec(`INSERT INTO journal_entries(id,workspace_id,crew_id,ts,entry_type,priority,actor_type,summary,payload,refs) VALUES(?,'ws_test','crew_test',?,?,?,'system',?,?,?)`,
					id, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano), kind, priority, "said in "+id, payload, refs); err != nil {
					t.Fatal(err)
				}
			}
			insert("e-unproven", tc.kind, "normal", tc.payload, tc.refs)
			insert("e-unproven-pin", tc.kind, "pin", tc.payload, tc.refs)
			insert("e-open", tc.kind, "normal", tc.payload, `{"chat_id":"`+openChat+`"}`)
			insert("e-open-pin", tc.kind, "pin", tc.payload, `{"chat_id":"`+openChat+`"}`)
			insert("e-fact", "keeper.decision", "normal", `{"decision":"DENY"}`, `{}`)

			dir := t.TempDir()
			stub := &stubSummarizer{Reply: "[]"}
			c := &Consolidator{DB: db, Journal: &noopEmitter{}, Summarizer: stub, Logger: quietLogger()}
			if _, err := c.Run(context.Background(), Config{WorkspaceID: "ws_test", CrewID: "crew_test", Since: time.Hour, MinEntries: 1, OutputDir: dir}); err != nil {
				t.Fatal(err)
			}
			pins, err := os.ReadFile(filepath.Join(dir, "pins.md"))
			if err != nil {
				t.Fatal(err)
			}
			prompt := strings.Join(stub.Calls(), "\n")
			for what, text := range map[string]string{"summarizer prompt": prompt, "pins.md": string(pins)} {
				if strings.Contains(text, "e-unproven") {
					t.Errorf("%s holds text without a proven source: %q", what, text)
				}
			}
			// An entry of the Keeper gives the facts, whatever was written into it.
			const facts = "The Keeper recorded a decision."
			open, pinned := "[e-open] "+tc.kind+": said in e-open", "said in e-open-pin"
			if tc.kind == "keeper.decision" {
				open, pinned = "[e-open] keeper.decision: "+facts, facts
				if strings.Contains(prompt+string(pins), "said in") || strings.Count(string(pins), facts) != 1 {
					t.Errorf("prompt = %q, pins = %q; want only the facts of the open entries", prompt, pins)
				}
			}
			if !strings.Contains(prompt, open) || !strings.Contains(prompt, "[e-fact] keeper.decision: "+facts) || !strings.Contains(string(pins), pinned) {
				t.Errorf("prompt = %q, pins = %q; want the open entries", prompt, pins)
			}
		})
	}
}
