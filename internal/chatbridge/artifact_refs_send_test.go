package chatbridge

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/ws"
)

type fakeArtifactRefRecorder struct {
	enabled         bool
	checks, records int
	storedAtCheck   int
	storedAtRecord  int
	countStored     func(context.Context) int
}

func (f *fakeArtifactRefRecorder) ArtifactRefsEnabled(context.Context, string) (bool, error) {
	return f.enabled, nil
}

func (f *fakeArtifactRefRecorder) CheckArtifactRefVersions(ctx context.Context, _ *chataudience.Receipt, _ []string, _ map[string]int64) error {
	f.checks++
	f.storedAtCheck = f.countStored(ctx)
	return nil
}

func (f *fakeArtifactRefRecorder) RecordArtifactRefVersions(ctx context.Context, _ *chataudience.Receipt, _ string, _ []string, _ map[string]int64) error {
	f.records++
	f.storedAtRecord = f.countStored(ctx)
	return nil
}

// #5317: the send path checks references before the human message is stored
// and records them after; with the workspace flag off it ignores the key as
// it did before the flag existed; and it refuses turns that would never bind
// them instead of dropping them.
func TestArtifactRefsSendPath(t *testing.T) {
	refs := []any{map[string]any{"page_id": "page-1"}}
	cases := []struct {
		name        string
		enabled     bool
		metadata    map[string]any
		wantRefused bool
		wantChecks  int
	}{
		{name: "flag off ignores the key", metadata: map[string]any{ArtifactRefsMetadataKey: refs}},
		{name: "flag off ignores even a malformed key", metadata: map[string]any{ArtifactRefsMetadataKey: "nonsense"}},
		{name: "flag on checks then records", enabled: true, metadata: map[string]any{ArtifactRefsMetadataKey: refs}, wantChecks: 1},
		{name: "flag on refuses a malformed key", enabled: true, metadata: map[string]any{ArtifactRefsMetadataKey: []any{map[string]any{"page_id": "a b"}}}, wantRefused: true},
		{name: "flag on refuses alongside page_context", enabled: true, metadata: map[string]any{ArtifactRefsMetadataKey: refs, "page_context": map[string]any{"slug": "x"}}, wantRefused: true},
		{name: "flag on refuses on a Native Craft instruction", enabled: true, metadata: map[string]any{ArtifactRefsMetadataKey: refs, NativeCraftInstructionMetadataKey: true}, wantRefused: true, wantChecks: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, r := documentCreationBridgeFixture(t)
			stored := func(ctx context.Context) int {
				var n int
				if err := r.db.QueryRowContext(ctx, `SELECT count(*) FROM conversation_messages WHERE session_id='creation-chat' AND role='user'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			rec := &fakeArtifactRefRecorder{enabled: tc.enabled, countStored: stored, storedAtCheck: -1, storedAtRecord: -1}
			b.SetArtifactRefRecorder(rec)
			before := stored(t.Context())
			err := b.HandleChatMessage(t.Context(), "creation-human", "creation-chat", "Look at this", func(ws.ChatEvent) {}, ws.ChatMessageOption{Metadata: tc.metadata})
			refused := errors.Is(err, ErrArtifactRefUnavailable)
			if refused != tc.wantRefused {
				t.Fatalf("refused=%v, want %v (err %v)", refused, tc.wantRefused, err)
			}
			if rec.checks != tc.wantChecks {
				t.Fatalf("checks=%d, want %d", rec.checks, tc.wantChecks)
			}
			if tc.wantRefused {
				if got := stored(t.Context()); got != before || rec.records != 0 {
					t.Fatalf("a refused message was stored (%d→%d) or recorded (%d)", before, got, rec.records)
				}
				return
			}
			if tc.wantChecks == 1 && (rec.storedAtCheck != before || rec.records != 1 || rec.storedAtRecord != before+1) {
				t.Fatalf("order: check saw %d stored, record saw %d (before %d, records %d)", rec.storedAtCheck, rec.storedAtRecord, before, rec.records)
			}
			if tc.wantChecks == 0 && rec.records != 0 {
				t.Fatalf("flag off recorded references: %d", rec.records)
			}
		})
	}
}

type staleWordConsentRecorder struct {
	fakeArtifactRefRecorder
	version  int64
	race     bool
	stagedID string
}

func (f *staleWordConsentRecorder) CheckArtifactRefConsent(_ context.Context, _ *chataudience.Receipt, _ []string, _ map[string]int64, wordVersions map[string]int64) error {
	f.version = wordVersions["word-page"]
	if f.race {
		return nil
	}
	return ErrWordArtifactConsentStale
}

func (f *staleWordConsentRecorder) RecordArtifactRefConsentTx(_ context.Context, tx *sql.Tx, _ *chataudience.Receipt, message string, _ []string, _ map[string]int64, _ map[string]int64) error {
	f.records++
	if f.race && f.version == 2 {
		f.stagedID = message
		var rows int
		if err := tx.QueryRow(`SELECT count(*) FROM conversation_messages WHERE id=?`, message).Scan(&rows); err != nil || rows != 1 {
			return errors.New("message must be staged in the reference transaction")
		}
		return ErrWordArtifactConsentStale
	}
	return nil
}

func TestArtifactRefsWordConsentRefusalNamesWord(t *testing.T) {
	bridge, _ := documentCreationBridgeFixture(t)
	recorder := &staleWordConsentRecorder{fakeArtifactRefRecorder: fakeArtifactRefRecorder{enabled: true}}
	bridge.SetArtifactRefRecorder(recorder)
	var response ws.ChatEvent
	err := bridge.HandleChatMessage(t.Context(), "creation-human", "creation-chat", "Append a paragraph",
		func(event ws.ChatEvent) { response = event },
		ws.ChatMessageOption{Metadata: map[string]any{
			ArtifactRefsMetadataKey:  []any{map[string]any{"page_id": "word-page", "word_write_version": "2"}},
			wordWriteSubmissionIDKey: "synthetic-word-request",
		}})
	meta, _ := response.Metadata.(map[string]any)
	if !errors.Is(err, ErrWordArtifactConsentStale) || response.Type != "error" ||
		response.Content != WordArtifactConsentStaleText || meta["reason"] != "word_consent_stale" ||
		recorder.version != 2 || recorder.records != 0 {
		t.Fatalf("unexpected Word consent response: %v %+v", err, response)
	}
}

func TestArtifactRefsWordStaleRaceLeavesNoTurnAndRetryStoresOne(t *testing.T) {
	b, r := documentCreationBridgeFixture(t)
	recorder := &staleWordConsentRecorder{fakeArtifactRefRecorder: fakeArtifactRefRecorder{enabled: true}, race: true}
	b.SetArtifactRefRecorder(recorder)
	const content = "Append safely"
	historyCount := func() int {
		t.Helper()
		history, err := b.convStore.ReadTranscript(t.Context(), "creation-chat")
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, msg := range history {
			if string(msg.Role) == "user" && msg.Content == content {
				count++
			}
		}
		return count
	}
	before := historyCount()
	send := func(version string) (error, []ws.ChatEvent) {
		var events []ws.ChatEvent
		err := b.HandleChatMessage(t.Context(), "creation-human", "creation-chat", content,
			func(event ws.ChatEvent) { events = append(events, event) },
			ws.ChatMessageOption{Metadata: map[string]any{
				ArtifactRefsMetadataKey:  []any{map[string]any{"page_id": "word-page", "word_write_version": version}},
				wordWriteSubmissionIDKey: "synthetic-word-request",
			}})
		return err, events
	}
	err, events := send("2")
	if !errors.Is(err, ErrWordArtifactConsentStale) || recorder.records != 1 || historyCount() != before {
		t.Fatalf("stale Word consent left a saved turn: %v records=%d events=%+v", err, recorder.records, events)
	}
	for _, event := range events {
		if event.Type == "user_message" {
			t.Fatal("stale transaction acknowledged a user turn")
		}
	}
	var count int
	if err := r.db.QueryRow(`SELECT count(*) FROM conversation_messages WHERE session_id='creation-chat' AND role='user' AND content=?`, content).Scan(&count); err != nil || count != 0 {
		t.Fatalf("stale consent persisted the SQL mirror: %d %v", count, err)
	}
	_, events = send("3")
	var acceptedID any
	for _, event := range events {
		if event.Type == "user_message" {
			meta, _ := event.Metadata.(map[string]any)
			acceptedID = meta["message_id"]
		}
	}
	if recorder.stagedID == "" || acceptedID != recorder.stagedID {
		t.Fatalf("retry changed the staged ID %q: %+v", recorder.stagedID, events)
	}
	if recorder.records != 2 || historyCount() != before+1 {
		t.Fatalf("retry did not retain exactly one user turn: records=%d history=%d", recorder.records, historyCount())
	}
	if err := r.db.QueryRow(`SELECT count(*) FROM conversation_messages WHERE session_id='creation-chat' AND role='user' AND content=?`, content).Scan(&count); err != nil || count != 1 {
		t.Fatalf("retry did not persist exactly one SQL row: %d %v", count, err)
	}
	err, events = send("3")
	if err != nil || len(events) != 2 || events[0].Type != "user_message" || events[1].Type != "done" {
		t.Fatalf("exact retry did not confirm acceptance: %v %+v", err, events)
	}
	meta, _ := events[0].Metadata.(map[string]any)
	if meta["message_id"] != acceptedID {
		t.Fatalf("exact retry did not confirm the original ID: %+v", events)
	}
	if recorder.records != 2 || historyCount() != before+1 {
		t.Fatalf("exact retry duplicated acceptance: records=%d history=%d", recorder.records, historyCount())
	}
}

func TestArtifactRefsWordSendAgainUsesSavedConsentWithoutSubmissionID(t *testing.T) {
	b, resolver := documentCreationBridgeFixture(t)
	recorder := &staleWordConsentRecorder{fakeArtifactRefRecorder: fakeArtifactRefRecorder{enabled: true}, race: true}
	b.SetArtifactRefRecorder(recorder)
	if !b.AgentRunLock().TryStart("creation-agent") {
		t.Fatal("could not hold agent in a different chat")
	}
	const chat, user, content = "creation-chat", "creation-human", "Append the record"
	ctx := t.Context()
	err := b.HandleChatMessage(ctx, user, chat, content, func(ws.ChatEvent) {}, ws.ChatMessageOption{Metadata: map[string]any{
		ArtifactRefsMetadataKey:  []any{map[string]any{"page_id": "word-page", "word_write_version": "3"}},
		wordWriteSubmissionIDKey: "synthetic-word-busy",
	}})
	b.AgentRunLock().End("creation-agent")
	var saved *ws.MessageNotRun
	if !errors.As(err, &saved) || !errors.Is(err, ws.ErrAgentBusy) || recorder.records != 1 {
		t.Fatalf("busy Word message not saved: %v records=%d", err, recorder.records)
	}
	// The Send again envelope carries no submission ID. Any references supplied
	// by the caller are superseded by the original saved consent.
	err = b.HandleChatMessage(ctx, user, chat, "unused replacement text", func(ws.ChatEvent) {}, ws.ChatMessageOption{Metadata: map[string]any{
		ResendOfMetadataKey:     saved.MessageID,
		ArtifactRefsMetadataKey: []any{map[string]any{"page_id": "other-page", "word_write_version": "9"}},
	}})
	if !errors.Is(err, errDocumentCreationComponentBoundary) || resolver.runCalls != 1 ||
		resolver.trigger != saved.MessageID || recorder.version != 3 || recorder.records != 1 {
		t.Fatalf("resend used different consent or message: %v calls=%d trigger=%s version=%d records=%d",
			err, resolver.runCalls, resolver.trigger, recorder.version, recorder.records)
	}
	history, err := b.convStore.ReadTranscript(ctx, chat)
	if err != nil {
		t.Fatal(err)
	}
	var userTurns int
	for _, turn := range history {
		if turn.Role == conversation.RoleUser {
			userTurns++
			if turn.ID != saved.MessageID || turn.Content != content {
				t.Fatalf("resend changed the saved user turn: %+v", turn)
			}
		}
	}
	if userTurns != 1 {
		t.Fatalf("resend left %d user turns", userTurns)
	}
}
