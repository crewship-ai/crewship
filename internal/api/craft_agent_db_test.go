package api

import (
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// Concurrent identical requests: exactly one claims, the others answer
// in_flight (never a raw database error); once the save commits, every
// repeat replays the same saved answer and a second save under the same id
// commits nothing. The saved version is attributed to the agent.
func TestCraftAgentLedgerConcurrentClaimsAndDoubleWrite(t *testing.T) {
	r, h, b, ctx := craftAgentWordRig(t)
	db := r.f.rig.db
	l := &craftAgentDBLedger{m: r.m}

	const n = 8
	// The test database opens with synchronous=NORMAL; production opens FULL
	// (database.Open default) and the writer refuses anything less. Make
	// every pooled connection FULL so the race is between SQLite writers.
	db.SetMaxOpenConns(n)
	db.SetMaxIdleConns(n)
	var conns []*sql.Conn
	for i := 0; i < n; i++ {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.ExecContext(ctx, `PRAGMA synchronous=FULL`); err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		_ = c.Close()
	}
	var (
		wg               sync.WaitGroup
		mu               sync.Mutex
		won, flight, bad int
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			prior, err := l.Claim(ctx, b, "same", hashA)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && prior == nil:
				won++
			case craftagent.AsRefusal(err) != nil && craftagent.AsRefusal(err).Reason == craftagent.ReasonInFlight:
				flight++
			default:
				bad++
				t.Errorf("claim: %+v %v", prior, err)
			}
		}()
	}
	wg.Wait()
	if won != 1 || flight != n-1 || bad != 0 {
		t.Fatalf("won=%d in_flight=%d other=%d", won, flight, bad)
	}

	saved, err := craftAgentSave(t, ctx, h, b, 1, `{"v":2}`, "same")
	if err != nil || saved.Version != 2 {
		t.Fatalf("save: %+v %v", saved, err)
	}
	// The response is lost before Finish: the repeat replays the committed answer.
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			prior, err := l.Claim(ctx, b, "same", hashA)
			if err != nil || prior == nil || prior.Status != craftagent.StatusSaved || prior.Version != 2 || prior.AuditID != saved.AuditID {
				t.Errorf("replay: %+v %v", prior, err)
			}
		}()
	}
	wg.Wait()
	if _, err := craftAgentSave(t, ctx, h, b, 2, `{"v":3}`, "same"); err == nil {
		t.Fatal("a done request id saved again")
	}
	var head int64
	craftAgentScan(t, db, &head, `SELECT latest_version FROM artifact_version_heads WHERE page_id='word-own'`)
	if head != 2 {
		t.Fatalf("head %d after a repeated request id", head)
	}
	var actor string
	craftAgentScan(t, db, &actor, `SELECT actor FROM artifact_versions WHERE page_id='word-own' AND version=2`)
	if actor != "agent:"+b.AgentID {
		t.Fatalf("agent version attributed to %q", actor)
	}
	craftAgentScan(t, db, &actor, `SELECT actor FROM artifact_versions WHERE page_id='word-own' AND version=1`)
	if actor != "user:"+b.UserID {
		t.Fatalf("person's version attributed to %q", actor)
	}
	var rows int
	craftAgentScan(t, db, &rows, `SELECT COUNT(*) FROM craft_agent_requests WHERE request_id='same' AND state='done' AND version=2 AND base_version=1 AND agent_id=?`, b.AgentID)
	if rows != 1 {
		t.Fatalf("ledger rows %d", rows)
	}
}

func TestCraftAgentConfirmationRetriesKeepOneQuestion(t *testing.T) {
	r, _, b, ctx := craftAgentWordRig(t)
	now := time.Unix(1_900_000_000, 0)
	c := &craftAgentConfirmations{m: r.m, now: func() time.Time { return now }}
	tool := craftagent.Tool{Name: "delete_pages", Access: craftagent.AccessWrite, Confirm: true}
	call := craftagent.Call{Tool: tool.Name, BaseVersion: 1, RequestID: "retry"}
	ask := func(call craftagent.Call, hash, summary string) craftagent.Confirmation {
		t.Helper()
		question, err := c.Ask(ctx, b, tool, call, hash, summary)
		if err != nil {
			t.Fatal(err)
		}
		return question
	}
	first := ask(call, hashA, "Delete pages 3-5")
	now = now.Add(time.Minute)
	for _, state := range []string{"pending", "confirmed", "used"} {
		mustExec(t, r.f.rig.db, "UPDATE craft_agent_confirmations SET state=? WHERE id=?", state, first.ID)
		if got := ask(call, hashA, "regenerated summary"); got != first {
			t.Fatalf("%s retry changed question: %+v", state, got)
		}
	}
	other := call
	other.RequestID = "other"
	if ask(other, hashA, "another request").ID == first.ID || ask(call, hashB, "other pages").ID == first.ID {
		t.Fatal("question crossed request or parameters")
	}
	now = now.Add(craftAgentConfirmTTL)
	if ask(call, hashA, "fresh decision").ID == first.ID {
		t.Fatal("reused expired question")
	}
}

// A confirmation covers exactly its document, run, person, tool, params and
// base; it lapses after its TTL, a declined one stays declined, and expired
// rows are pruned a day later as new questions come.
func TestCraftAgentConfirmationBindingTTLAndRetention(t *testing.T) {
	r, _, b, ctx := craftAgentWordRig(t)
	db := r.f.rig.db
	now := time.Unix(1_900_000_000, 0)
	c := &craftAgentConfirmations{m: r.m, now: func() time.Time { return now }}
	tool := craftagent.Tool{Name: "delete_pages", Access: craftagent.AccessWrite, Confirm: true}
	call := craftagent.Call{Tool: "delete_pages", BaseVersion: 1, RequestID: "q"}
	ask := func() craftagent.Call {
		t.Helper()
		got, err := c.Ask(ctx, b, tool, call, hashA, "Delete pages 3-5")
		if err != nil {
			t.Fatal(err)
		}
		if want := now.Add(craftAgentConfirmTTL).UTC().Format(time.RFC3339); got.ExpiresAt != want {
			t.Fatalf("expires %s want %s", got.ExpiresAt, want)
		}
		cc := call
		cc.ConfirmationID = got.ID
		return cc
	}
	reason := func(err error) string {
		if ref := craftagent.AsRefusal(err); ref != nil {
			return ref.Reason
		}
		t.Fatalf("not a refusal: %v", err)
		return ""
	}

	confirmed := ask()
	mustExec(t, db, `UPDATE craft_agent_confirmations SET state='confirmed' WHERE id=?`, confirmed.ConfirmationID)
	for name, mutate := range map[string]func(*craftagent.Binding, *craftagent.Tool, *craftagent.Call){
		"page":  func(b *craftagent.Binding, _ *craftagent.Tool, _ *craftagent.Call) { b.Document.PageID = "other" },
		"user":  func(b *craftagent.Binding, _ *craftagent.Tool, _ *craftagent.Call) { b.UserID = "other" },
		"tool":  func(_ *craftagent.Binding, t *craftagent.Tool, _ *craftagent.Call) { t.Name = "rotate_pages" },
		"base":  func(_ *craftagent.Binding, _ *craftagent.Tool, c *craftagent.Call) { c.BaseVersion = 2 },
		"ws":    func(b *craftagent.Binding, _ *craftagent.Tool, _ *craftagent.Call) { b.WorkspaceID = "other" },
		"no id": func(_ *craftagent.Binding, _ *craftagent.Tool, c *craftagent.Call) { c.ConfirmationID = "cfm_missing" },
	} {
		bb, tt, cc := b, tool, confirmed
		mutate(&bb, &tt, &cc)
		if got := reason(c.Consume(ctx, bb, tt, cc, hashA)); got != craftagent.ReasonConfirmInvalid {
			t.Fatalf("other %s: %s", name, got)
		}
	}
	// Past its TTL even a confirmed question is invalid.
	now = now.Add(craftAgentConfirmTTL)
	err := c.Consume(ctx, b, tool, confirmed, hashA)
	if ref := craftagent.AsRefusal(err); ref == nil || ref.Reason != craftagent.ReasonConfirmInvalid || ref.Detail.(map[string]string)["expired"] != "true" {
		t.Fatalf("expired: %v", err)
	}

	declined := ask()
	mustExec(t, db, `UPDATE craft_agent_confirmations SET state='declined' WHERE id=?`, declined.ConfirmationID)
	if got := reason(c.Consume(ctx, b, tool, declined, hashA)); got != craftagent.ReasonConfirmDeclined {
		t.Fatalf("declined: %s", got)
	}

	now = now.Add(craftAgentConfirmRetention + craftAgentConfirmTTL + time.Second)
	ask()
	var left int
	craftAgentScan(t, db, &left, `SELECT COUNT(*) FROM craft_agent_confirmations WHERE id IN (?,?)`, confirmed.ConfirmationID, declined.ConfirmationID)
	if left != 0 {
		t.Fatalf("%d expired questions kept past the retention", left)
	}
}

// The global flag (the application's tools exist for the workspace) and the
// person's per-message "Allow agent edits" are separate gates: the flag off
// closes a Word document even with consent; the flag on admits it only as
// the person consents to it.
func TestCraftAgentFlagIsNotConsent(t *testing.T) {
	r, _, _, _ := craftAgentWordRig(t)
	db := r.f.rig.db
	ws := r.a.WorkspaceID
	agents := &craftapps.Policy{DefaultOn: map[string]bool{craftapps.Agents: true}}
	open := func() bool {
		return chatSheetAgentsOpen(t.Context(), db, agents, ws, "word-own")
	}
	if !open() {
		t.Fatal("flag on: Word document not open to the switch")
	}
	if err := r.f.pages.admitArtifactRefs(t.Context(), r.f.receipt, "", []string{"word-own"}, map[string]int64{"word-own": 1}); err != nil {
		t.Fatalf("flag on with consent: %v", err)
	}
	mustExec(t, db, `UPDATE feature_flag_overrides SET enabled=0 WHERE flag_id='ff_craft_agent_tools_wordcraft' AND workspace_id=?`, ws)
	if open() {
		t.Fatal("flag off: Word document still open")
	}
	if !chatSheetAgentsOpen(t.Context(), db, agents, ws, "sheet-own") {
		t.Fatal("the Word flag closed a Sheet")
	}
	var global int
	craftAgentScan(t, db, &global, `SELECT enabled FROM feature_flags WHERE id='ff_craft_agent_tools_wordcraft'`)
	if global != 1 {
		t.Fatal("workspace opt-out changed the fresh instance default")
	}
}
