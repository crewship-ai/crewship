package main

import (
	"path/filepath"
	"testing"
)

func TestSeedDatasetLiveChatRetainsUncertainSubmission(t *testing.T) {
	dir := t.TempDir()
	chat := datasetChatID("workspace", "agent", "sheet")
	path := filepath.Join(dir, chat+"-first.submitted")
	for _, want := range []bool{true, false} {
		reserved, err := reserveDatasetTurn(path)
		if err != nil || reserved != want {
			t.Fatalf("reserve = %v, %v", reserved, err)
		}
	}
	turn := datasetChatTurn{prompt: "read the quote", expected: "2500"}
	rows := []map[string]any{{"role": "user", "content": turn.prompt}}
	if sent, complete := datasetTurnState(rows, turn); !sent || complete != "" {
		t.Fatal("unanswered request must remain pending")
	}
	rows = append(rows, map[string]any{"role": "assistant", "content": "Cena je 2500 Kč.", "id": "response"})
	if sent, complete := datasetTurnState(rows, turn); !sent || complete != "response" {
		t.Fatal("failed to recover persisted reply")
	}
	if chat == datasetChatID("workspace2", "agent", "sheet") {
		t.Fatal("workspace collision")
	}
}

func TestSeedDatasetLiveChatIgnoresUnrelatedReply(t *testing.T) {
	turn := datasetChatTurn{prompt: "read the quote", expected: "2500"}
	rows := []map[string]any{{"role": "user", "content": turn.prompt}, {"role": "assistant", "content": "Unable to read document"}, {"role": "user", "content": "new question"}, {"role": "assistant", "content": "2500"}}
	if _, complete := datasetTurnState(rows, turn); complete != "" {
		t.Fatal("unrelated later answer accepted")
	}
}

func TestSeedDatasetLiveChatSheetProof(t *testing.T) {
	turn := datasetChatTurn{scenario: "sheet-quote", turn: "quantity", prompt: "read", expected: "25"}
	user := map[string]any{"role": "user", "content": "read", "metadata": map[string]any{"page_context": map[string]any{"slug": "cenova-nabidka", "page_id": "page", "snapshot_at": "snapshot"}}}
	reply := map[string]any{"role": "assistant", "id": "correct"}
	rows := []map[string]any{user, reply}
	for _, tc := range []struct{ answer, want string }{{"Licence Crewship Team: 2500 kusů", ""}, {"Licence Crewship Team: 25 000 kusů", ""}, {"Licence Crewship Team: -25 kusů", ""}, {"Jiný produkt: 25", ""}, {"Licence Crewship Team: 25 kusů", "correct"}} {
		reply["content"] = tc.answer
		if _, id := datasetTurnState(rows, turn); id != tc.want {
			t.Errorf("%s: got %q", tc.answer, id)
		}
	}
	turn.turn = "price"
	for _, tc := range []struct{ answer, want string }{{"Licence Crewship Team: 2500,50 Kč", ""}, {"Licence Crewship Team: 2 500 Kč", "correct"}} {
		reply["content"] = tc.answer
		if _, id := datasetTurnState(rows, turn); id != tc.want {
			t.Errorf("%s: got %q", tc.answer, id)
		}
	}
	delete(user, "metadata")
	if _, id := datasetTurnState(rows, turn); id != "" {
		t.Fatal("missing page accepted")
	}
	if (datasetSearchHit{ID: "other", SessionID: "chat", Role: "assistant"}).matches("chat", "correct") {
		t.Fatal("unrelated search hit accepted")
	}
}

func TestSeedDatasetLiveChatDocumentRun(t *testing.T) {
	user := func(submission string) map[string]any {
		return map[string]any{"role": "user", "author_user_id": "demo", "metadata": map[string]any{"document_creation": map[string]any{"submission_id": submission, "drafting": true}}}
	}
	rows := []map[string]any{user("other"), {"role": "assistant", "run_id": "created-older-doc"}, user("seed"), {"role": "assistant", "run_id": "current-run"}}
	if id := datasetDocumentRun(rows, "seed", "demo"); id != "current-run" {
		t.Fatal(id)
	}
	if id := datasetDocumentRun(rows[:3], "seed", "demo"); id != "" {
		t.Fatal("unanswered request attributed to older document")
	}
}
