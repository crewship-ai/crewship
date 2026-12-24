package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// craftAgentWordRig binds a Word document to a chat run (adapter registered,
// flag on) and returns the host the generic binding uses.
func craftAgentWordRig(t *testing.T) (*chatRunSheetRig, *craftAgentHost, craftagent.Binding, context.Context) {
	t.Helper()
	r := newChatRunSheetRig(t, true, "word-own")
	reg := &craftagent.Registry{}
	if err := reg.Register(craftAgentStubWord{}); err != nil {
		t.Fatal(err)
	}
	r.m.config.CraftAgents = reg
	db := r.f.rig.db
	writer := journal.NewWriter(db, newTestLogger(), journal.WriterOptions{ChainKey: []byte(artifactRunChainKey), FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	r.m.human.pages.journal = writer
	mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('ffo_cat_word','ff_craft_agent_tools_wordcraft',?,1)`, r.a.WorkspaceID)
	e, err := r.attach(t)
	if err != nil {
		t.Fatal(err)
	}
	app, _ := r.m.documents.application("wordcraft")
	cfg := app.Store
	cfg.Enabled, cfg.Leases, cfg.Authorize = r.m.human.enabled, r.m.human.leases, r.m.human.authorizeNative
	cfg.EngineRevision, cfg.EngineSHA256, cfg.EditorBundle = strings.Repeat("a", 40), strings.Repeat("b", 64), strings.Repeat("c", 64)
	cfg.Validate = func(context.Context, []byte) error { return nil }
	store := mooring.NewNativeStore(db, cfg)
	h := &craftAgentHost{m: r.m, e: e, store: store}
	versions := artifacts.NewVersionStore(db, artifacts.VersionOptions{Enabled: true, ContentType: "wordcraft"})
	if _, err := versions.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: r.a.WorkspaceID, PageID: "word-own"}, artifacts.VersionRequest{EntryPoint: "document.json", Files: map[string]artifacts.VersionFile{"document.json": {MediaType: "application/json", Content: []byte(`{"v":1}`)}}}, func(context.Context, *sql.Tx) (string, error) { return "user:" + r.a.HumanUserID, nil }); err != nil {
		t.Fatal(err)
	}
	b := craftagent.Binding{WorkspaceID: r.a.WorkspaceID, UserID: r.a.HumanUserID, AgentID: r.a.AgentID, RunID: r.a.RunID, ChatID: r.a.ChatID,
		Document: craftagent.Document{WorkspaceID: r.a.WorkspaceID, PageID: "word-own", App: "wordcraft"}, Write: true}
	ctx := context.WithValue(context.WithValue(r.ctx(), craftNativeAgentContextKey{}, &craftNativeAgentCall{r.m, e, sha256.Sum256([]byte("bearer"))}), craftNativeChatRunKey{}, true)
	return r, h, b, ctx
}

func craftAgentSave(t *testing.T, ctx context.Context, h *craftAgentHost, b craftagent.Binding, base int64, body, id string) (craftagent.Saved, error) {
	t.Helper()
	lease, err := h.Acquire(ctx, b, craftagent.HandoffLease)
	if err != nil {
		_, raw := h.m.human.leases.Acquire(ctx, h.e.grant.Scope, craftNativeAgentPrincipal(h.e))
		t.Fatalf("lease: %v (%v)", err, raw)
	}
	defer h.Release(ctx, lease)
	rec := craftagent.AuditRecord{Binding: b, Tool: "replace_text", Class: craftagent.ClassContent, Access: craftagent.AccessWrite, RequestID: id, BaseVersion: base,
		Status: craftagent.StatusSaved, Changes: []craftagent.Change{{Kind: "text", Target: "p1", Count: 1}}, Handoff: craftagent.HandoffLease}
	return h.Save(ctx, b, lease, base, []byte(body), rec)
}

// The generic save writes the version, the craft.agent_tool journal line and
// the ledger's answer in one transaction; without a claim nothing commits.
// The answer replays after a "restart" (a new ledger value), a reused id with
// other params is refused, and the open editor stream announces the version.
func TestCraftAgentSaveRecordsAuditAndLedgerInOneTransaction(t *testing.T) {
	r, h, b, ctx := craftAgentWordRig(t)
	db := r.f.rig.db
	cursor := r.m.human.agentVersionCursor(ctx, mooring.EditLeaseScope{WorkspaceID: b.WorkspaceID, ArtifactID: "word-own"}, mooring.EditLeasePrincipal{})
	wake := cursor.wake()

	if _, err := craftAgentSave(t, ctx, h, b, 1, `{"v":2}`, "unclaimed"); err == nil {
		t.Fatal("saved without a ledger claim")
	}
	var head, journals int64
	craftAgentScan(t, db, &head, `SELECT latest_version FROM artifact_version_heads WHERE page_id='word-own'`)
	if head != 1 {
		t.Fatalf("an unclaimed save committed version %d", head)
	}

	ledger := &craftAgentDBLedger{m: r.m}
	if prior, err := ledger.Claim(ctx, b, "req-1", hashA); prior != nil || err != nil {
		t.Fatalf("claim: %v %v", prior, err)
	}
	if _, err := ledger.Claim(ctx, b, "req-1", hashA); craftagent.AsRefusal(err).Reason != craftagent.ReasonInFlight {
		t.Fatalf("pending claim: %v", err)
	}
	saved, err := craftAgentSave(t, ctx, h, b, 1, `{"v":2}`, "req-1")
	if err != nil || saved.Version != 2 || saved.AuditID == "" {
		t.Fatalf("save: %+v %v", saved, err)
	}
	craftAgentScan(t, db, &journals, `SELECT COUNT(*) FROM journal_entries WHERE entry_type='craft.agent_tool' AND trace_id=?`, b.RunID)
	if journals != 1 {
		t.Fatalf("journal lines %d", journals)
	}
	h.Publish(ctx, b, craftagent.HandoffEvent{})
	select {
	case <-wake:
	default:
		t.Fatal("open stream not woken")
	}
	var events []any
	if !cursor.announce(ctx, func(name string, v any) bool {
		if name != craftAgentVersionEvent {
			t.Fatalf("event %s", name)
		}
		events = append(events, v)
		return true
	}) || len(events) != 1 {
		t.Fatalf("announced %v", events)
	}
	ev := events[0].(*craftagent.HandoffEvent)
	if ev.Type != craftagent.HandoffEventType || ev.Version != "2" || ev.BaseVersion != "1" || ev.Mode != craftagent.HandoffLease || ev.RequestID != "req-1" || ev.ContentHash != saved.ContentHash {
		t.Fatalf("event %+v", ev)
	}
	cursor.announce(ctx, func(string, any) bool { t.Fatal("announced twice"); return true })

	restarted := &craftAgentDBLedger{m: r.m}
	prior, err := restarted.Claim(ctx, b, "req-1", hashA)
	if err != nil || prior == nil || prior.Status != craftagent.StatusSaved || prior.Version != 2 || prior.AuditID != saved.AuditID {
		t.Fatalf("replay after restart: %+v %v", prior, err)
	}
	if _, err := restarted.Claim(ctx, b, "req-1", hashB); craftagent.AsRefusal(err).Reason != craftagent.ReasonRequestReused {
		t.Fatalf("reused id: %v", err)
	}
	if base, ok, err := restarted.AgentVersion(ctx, b, 2); !ok || base != 1 || err != nil {
		t.Fatalf("undo base: %d %v %v", base, ok, err)
	}
	if _, ok, _ := restarted.AgentVersion(ctx, b, 1); ok {
		t.Fatal("a person's version is undoable")
	}
	// Review M3: a late refusal (a claim taken over after its deadline)
	// never replaces the committed answer.
	if err := restarted.Finish(ctx, b, "req-1", craftagent.Outcome{Status: craftagent.StatusRefused, Refusal: craftagent.Refuse(craftagent.ReasonVersionMoved, nil)}); err != nil {
		t.Fatal(err)
	}
	if prior, _ := restarted.Claim(ctx, b, "req-1", hashA); prior == nil || prior.Status != craftagent.StatusSaved {
		t.Fatalf("saved answer replaced: %+v", prior)
	}
	// Review M6: the same agent in another chat neither undoes this version
	// nor keeps a consent standing over it.
	other := b
	other.ChatID = "another-chat"
	if _, ok, _ := restarted.AgentVersion(ctx, other, 2); ok {
		t.Fatal("undoable from another chat")
	}
	if moved, err := h.HumanChangedSince(ctx, b, 1, 2); err != nil || moved {
		t.Fatalf("this chat's own version counted as a person's: %v %v", moved, err)
	}
	if moved, _ := h.HumanChangedSince(ctx, other, 1, 2); !moved {
		t.Fatal("another chat's version kept the consent")
	}
	// Abandon gives back only a pending claim.
	if _, err := restarted.Claim(ctx, b, "req-ask", hashA); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Abandon(ctx, b, "req-ask"); err != nil {
		t.Fatal(err)
	}
	if prior, err := restarted.Claim(ctx, b, "req-ask", hashB); prior != nil || err != nil {
		t.Fatalf("abandoned id not free: %v", err)
	}
	_ = restarted.Abandon(ctx, b, "req-1")
	if prior, _ := restarted.Claim(ctx, b, "req-1", hashA); prior == nil {
		t.Fatal("abandon dropped a finished request")
	}
}

// A pending claim is taken over after its deadline; rows past the retention
// are deleted as new claims come.
func TestCraftAgentLedgerClaimDeadlineAndRetention(t *testing.T) {
	r, _, b, ctx := craftAgentWordRig(t)
	now := time.Unix(1_900_000_000, 0)
	l := &craftAgentDBLedger{m: r.m, now: func() time.Time { return now }}
	if _, err := l.Claim(ctx, b, "old", hashA); err != nil {
		t.Fatal(err)
	}
	now = now.Add(craftAgentClaimTTL + time.Second)
	if prior, err := l.Claim(ctx, b, "old", hashA); prior != nil || err != nil {
		t.Fatalf("expired claim not taken over: %v", err)
	}
	if err := l.Finish(ctx, b, "old", craftagent.Outcome{Status: craftagent.StatusRefused, Tool: "replace_text", Refusal: craftagent.Refuse(craftagent.ReasonVersionMoved, nil)}); err != nil {
		t.Fatal(err)
	}
	if prior, err := l.Claim(ctx, b, "old", hashA); err != nil || prior == nil || prior.Refusal == nil {
		t.Fatalf("refusal not replayed: %+v %v", prior, err)
	}
	now = now.Add(craftAgentRequestRetention + time.Hour)
	if _, err := l.Claim(ctx, b, "new", hashA); err != nil {
		t.Fatal(err)
	}
	var n int
	craftAgentScan(t, r.f.rig.db, &n, `SELECT COUNT(*) FROM craft_agent_requests WHERE request_id='old'`)
	if n != 0 {
		t.Fatal("row past retention kept")
	}
}

var (
	hashA = strings.Repeat("a", 64)
	hashB = strings.Repeat("b", 64)
)

func craftAgentScan(t *testing.T, db *sql.DB, dest any, query string, args ...any) {
	t.Helper()
	if err := db.QueryRow(query, args...).Scan(dest); err != nil {
		t.Fatal(err)
	}
}

// The clean-editor lease rule: an agent write that finds a person's lease
// asks the holder's stream (agent_waiting_for_lease) and takes the lease once
// the clean editor releases it; an editor that keeps the lease answers
// holder_human with detail.asked after the wait.
func TestCraftAgentLeaseAsksThePersonsEditor(t *testing.T) {
	r, h, b, ctx := craftAgentWordRig(t)
	db := r.f.rig.db
	human := mooring.EditLeasePrincipal{ActorID: "user:" + r.a.HumanUserID, SessionID: "human-tab"}
	mustExec(t, db, `INSERT INTO mooring_edit_leases(page_id,workspace_id,actor_id,session_id,generation,boot_id,expires_ns) VALUES('word-own',?,?,?,7,'chatrun',?)`,
		r.a.WorkspaceID, human.ActorID, human.SessionID, int64(time.Hour))
	scope := mooring.EditLeaseScope{WorkspaceID: b.WorkspaceID, ArtifactID: "word-own"}

	holder := r.m.human.agentVersionCursor(context.Background(), scope, human)
	other := r.m.human.agentVersionCursor(context.Background(), scope, mooring.EditLeasePrincipal{ActorID: "user:other", SessionID: "x"})
	got := make(chan craftAgentLeaseWanted, 1)
	announced := make(chan struct{}) // a cursor belongs to one goroutine at a time
	go func() {
		defer close(announced)
		<-holder.wake()
		other.announce(context.Background(), func(name string, _ any) bool { t.Errorf("non-holder got %s", name); return true })
		holder.announce(context.Background(), func(name string, v any) bool {
			if name == craftAgentLeaseWantedEvent {
				got <- v.(craftAgentLeaseWanted)
				// A clean editor releases.
				_, _ = db.Exec(`UPDATE mooring_edit_leases SET expires_ns=0 WHERE page_id='word-own'`)
			}
			return true
		})
	}()
	lease, err := h.Acquire(ctx, b, craftagent.HandoffLease)
	if err != nil {
		t.Fatalf("agent did not get the released lease: %v", err)
	}
	h.Release(ctx, lease)
	select {
	case w := <-got:
		if w.Type != "craft.agent_waiting_for_lease" || w.PageID != "word-own" || w.AgentID != r.a.AgentID || w.RunID == "" || w.Generation != "7" || w.Until == "" {
			t.Fatalf("event %+v", w)
		}
	default:
		t.Fatal("holder was not asked")
	}
	<-announced

	// A dirty editor keeps the lease: the agent gives up after the wait.
	mustExec(t, db, `UPDATE mooring_edit_leases SET actor_id=?, session_id=?, generation=generation+1, boot_id='chatrun', expires_ns=? WHERE page_id='word-own'`, human.ActorID, human.SessionID, int64(time.Hour))
	saved := craftAgentLeaseWait
	craftAgentLeaseWait = 300 * time.Millisecond
	t.Cleanup(func() { craftAgentLeaseWait = saved })
	log := captureLeaseLog(t)
	held := r.m.human.craftLeaseHolder(ctx, scope)
	r.m.human.leaseAges.held(held)
	holder.arm()
	go func() {
		<-holder.wake()
		holder.announce(context.Background(), func(string, any) bool { return true })
		r.m.human.agentWaiting.note(scope, strconv.FormatInt(held.Generation, 10), func(w *craftAgentLeaseWanted) { w.answer = craftLeaseAnswerUnsaved })
	}()
	_, err = h.Acquire(ctx, b, craftagent.HandoffLease)
	ref := craftagent.AsRefusal(err)
	if ref == nil || ref.Reason != craftagent.ReasonHolderHuman || ref.Detail.(map[string]any)["asked"] != true {
		t.Fatalf("kept lease: %v", err)
	}
	if _, waiting := r.m.human.agentWaiting.get(scope); waiting {
		t.Fatal("waiting agent not cleared")
	}
	line := log()
	for _, want := range []string{"page_id=word-own", "reason=lease_held", "holder=person", "held_seconds=0", "editor_connected=false", "asked=true", "request_sent=true", "answer=unsaved", "waited_ms="} {
		if !strings.Contains(line, want) {
			t.Errorf("log lacks %q: %s", want, line)
		}
	}
	for _, private := range []string{r.a.HumanUserID, r.a.AgentID, r.a.RunID, "human-tab"} {
		if strings.Contains(line, private) {
			t.Errorf("log names %q: %s", private, line)
		}
	}

	// Another agent holds it: nobody is asked, and its age is not known.
	mustExec(t, db, `UPDATE mooring_edit_leases SET actor_id='agent:other', session_id='s', generation=generation+1, boot_id='chatrun', expires_ns=? WHERE page_id='word-own'`, int64(time.Hour))
	log = captureLeaseLog(t)
	if _, err = h.Acquire(ctx, b, craftagent.HandoffLease); craftagent.AsRefusal(err) == nil {
		t.Fatal("took another agent's lease")
	}
	if line = log(); !strings.Contains(line, "holder=agent held_seconds=unknown asked=false") || strings.Contains(line, "agent:other") {
		t.Errorf("log: %s", line)
	}
}

// captureLeaseLog collects the default logger's lines until the test ends.
func captureLeaseLog(t *testing.T) func() string {
	t.Helper()
	var buf bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return buf.String
}

// The person's confirmation: only they read and answer it; a confirmed one
// covers exactly its call once; another call, a second use or another run is
// confirmation_invalid.
func TestCraftAgentConfirmationIsThePersonsAndSingleUse(t *testing.T) {
	r, _, b, ctx := craftAgentWordRig(t)
	c := &craftAgentConfirmations{m: r.m}
	tool := craftagent.Tool{Name: "delete_pages", Access: craftagent.AccessWrite, Confirm: true}
	call := craftagent.Call{Tool: "delete_pages", BaseVersion: 1, RequestID: "q"}
	asked, err := c.Ask(ctx, b, tool, call, hashA, "Delete pages 3-5 of Contract.pdf")
	if err != nil || asked.ID == "" {
		t.Fatal(err)
	}
	call.ConfirmationID = asked.ID
	if err := c.Consume(ctx, b, tool, call, hashA); craftagent.AsRefusal(err).Reason != craftagent.ReasonConfirmPending {
		t.Fatalf("pending: %v", err)
	}
	human := &AuthUser{ID: r.a.HumanUserID, SessionID: r.source.ID, OriginalCredential: r.source}
	hctx := auth.WithOriginalCredential(context.WithValue(context.WithValue(context.WithValue(context.Background(), ctxUser, human), ctxAuthKind, AuthKindSession), ctxWorkspaceID, r.a.WorkspaceID), *r.source)
	answer := func(ctx context.Context, method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/x", strings.NewReader(body)).WithContext(ctx)
		req.SetPathValue("agentId", r.a.AgentID)
		req.SetPathValue("chatId", r.a.ChatID)
		req.SetPathValue("confirmationId", asked.ID)
		w := httptest.NewRecorder()
		r.m.confirmation(w, req)
		return w
	}
	if w := answer(hctx, http.MethodGet, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"pending"`) {
		t.Fatalf("get %d %s", w.Code, w.Body)
	}
	other := *human
	other.ID = "someone-else"
	if w := answer(context.WithValue(hctx, ctxUser, &other), http.MethodPost, `{"decision":"confirm"}`); w.Code == 200 {
		t.Fatal("another user answered")
	}
	if w := answer(hctx, http.MethodPost, `{"decision":"maybe"}`); w.Code != 400 {
		t.Fatalf("bad decision %d", w.Code)
	}
	if w := answer(hctx, http.MethodPost, `{"decision":"confirm"}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"confirmed"`) {
		t.Fatalf("confirm %d %s", w.Code, w.Body)
	}
	if w := answer(hctx, http.MethodPost, `{"decision":"cancel"}`); w.Code != 409 {
		t.Fatalf("other answer after confirm %d", w.Code)
	}
	if err := c.Consume(ctx, b, tool, call, hashB); craftagent.AsRefusal(err).Reason != craftagent.ReasonConfirmInvalid {
		t.Fatalf("other params: %v", err)
	}
	otherRun := b
	otherRun.RunID = "another-run"
	if err := c.Consume(ctx, otherRun, tool, call, hashA); craftagent.AsRefusal(err).Reason != craftagent.ReasonConfirmInvalid {
		t.Fatalf("other run: %v", err)
	}
	if err := c.Consume(ctx, b, tool, call, hashA); err != nil {
		t.Fatalf("confirmed: %v", err)
	}
	if err := c.Consume(ctx, b, tool, call, hashA); craftagent.AsRefusal(err).Reason != craftagent.ReasonConfirmInvalid {
		t.Fatalf("second use: %v", err)
	}
	ledger := &craftAgentDBLedger{m: r.m}
	otherCall := call
	otherCall.RequestID = "another"
	for _, attempt := range []craftagent.Call{otherCall, call} {
		if _, err := ledger.Claim(ctx, b, attempt.RequestID, hashA); err != nil {
			t.Fatal(err)
		}
		err := c.Consume(ctx, b, tool, attempt, hashA)
		if attempt.RequestID == call.RequestID && err != nil {
			t.Fatalf("same request retry: %v", err)
		}
		if attempt.RequestID != call.RequestID && (err == nil || craftagent.AsRefusal(err).Reason != craftagent.ReasonConfirmInvalid) {
			t.Fatalf("another request reused approval: %v", err)
		}
	}
}

// "Allow agent edits" on a Word document records the revision the person saw,
// as for a Sheet: another revision is consent_stale.
func TestArtifactRefsRecordConsentRevisionForAnyCraftDocument(t *testing.T) {
	r, _, _, _ := craftAgentWordRig(t)
	if err := r.f.pages.admitArtifactRefs(t.Context(), r.f.receipt, "", []string{"word-own"}, map[string]int64{"word-own": 1}); err != nil {
		t.Fatalf("seen head: %v", err)
	}
	if err := r.f.pages.admitArtifactRefs(t.Context(), r.f.receipt, "", []string{"word-own"}, map[string]int64{"word-own": 2}); !errors.Is(err, errArtifactConsentStale) {
		t.Fatalf("other revision: %v", err)
	}
	// The schema accepts a Word document's latest revision as a consent revision.
	mustExec(t, r.f.rig.db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,author_user_id) VALUES('msg-word-consent',?,?,'user','Fix it',?)`, r.a.ChatID, r.a.AgentID, r.a.HumanUserID)
	mustExec(t, r.f.rig.db, `INSERT INTO artifact_message_refs(message_id,workspace_id,human_user_id,chat_id,page_id,created_at,consent_version) VALUES('msg-word-consent',?,?,?,'word-own','2026-12-18T00:00:00.000Z',1)`,
		r.a.WorkspaceID, r.a.HumanUserID, r.a.ChatID)
}

// The page's import record reaches the agent with the head even after a save
// whose document no longer names it, so the Word adapter keeps refusing to
// write (lost_fidelity) on an engine that drops the field.
func TestCraftAgentHeadCarriesThePagesImportRecord(t *testing.T) {
	r, h, b, ctx := craftAgentWordRig(t)
	mustExec(t, r.f.rig.db, `INSERT INTO craft_native_import_losses(page_id,workspace_id,record_json,created_at) VALUES('word-own',?,'[{"part":"word/document.xml","namespaces":["urn:x-zz"]}]','2026-12-18T00:00:00Z')`, r.a.WorkspaceID)
	if _, err := craftAgentSave(t, ctx, h, b, 1, `{"v":2}`, "carry"); err == nil {
		t.Log("saved v2")
	}
	v, raw, err := h.Head(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	dropped, err := mooring.WordImportDropped(raw)
	if err != nil || len(dropped) != 1 || dropped[0].Namespaces[0] != "urn:x-zz" {
		t.Fatalf("head v%d %s: %+v %v", v, raw, dropped, err)
	}
}
