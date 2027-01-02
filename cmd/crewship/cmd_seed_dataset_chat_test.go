package main

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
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
	if sent, complete, _ := datasetTurnState(rows, turn); !sent || complete != "" {
		t.Fatal("unanswered request must remain pending")
	}
	rows = append(rows, map[string]any{"role": "assistant", "content": "Cena je 2500 Kč.", "id": "response"})
	if sent, complete, _ := datasetTurnState(rows, turn); !sent || complete != "response" {
		t.Fatal("failed to recover persisted reply")
	}
	if chat == datasetChatID("workspace2", "agent", "sheet") {
		t.Fatal("workspace collision")
	}
}

func TestSeedDatasetLiveChatIgnoresUnrelatedReply(t *testing.T) {
	turn := datasetChatTurn{prompt: "read the quote", expected: "2500"}
	rows := []map[string]any{{"role": "user", "content": turn.prompt}, {"role": "assistant", "content": "Unable to read document"}, {"role": "user", "content": "new question"}, {"role": "assistant", "content": "2500"}}
	if _, complete, _ := datasetTurnState(rows, turn); complete != "" {
		t.Fatal("unrelated later answer accepted")
	}
}

func TestSeedDatasetLiveChatSheetProof(t *testing.T) {
	turn := datasetChatTurn{scenario: "sheet-quote", turn: "quantity", prompt: "read", expected: "25"}
	user := map[string]any{"role": "user", "content": "read", "metadata": map[string]any{"page_context": map[string]any{"slug": "cenova-nabidka", "page_id": "page", "snapshot_at": "snapshot"}}}
	reply := map[string]any{"role": "assistant", "id": "correct"}
	rows := []map[string]any{user, reply}
	for _, tc := range []struct{ answer, want string }{{"Licence Crewship Team: 2500 kusů", ""}, {"Licence Crewship Team: 25 000 kusů", ""}, {"Licence Crewship Team: -25 kusů", ""}, {"Jiný produkt: 25", ""}, {"Crewship Team license: 25 units", "correct"}, {"Licence Crewship Team: 25 kusů", "correct"}, {"Licence Crewship Team: 25 kusů.", "correct"}, {"Found the file.Row B5 confirms the count.\n\nLicence Crewship Team: 25 kusů.", "correct"}, {"Licence Crewship Team: 25 kusů.\nAlso 30 more later.", ""}, {"Row 5 read.\n\nLicence Crewship Team: 25 kusů.\n\n⛵ alex", "correct"}, {"⛵ alex", ""}} {
		reply["content"] = tc.answer
		if _, id, _ := datasetTurnState(rows, turn); id != tc.want {
			t.Errorf("%s: got %q", tc.answer, id)
		}
	}
	turn.turn = "price"
	for _, tc := range []struct{ answer, want string }{{"Licence Crewship Team: 2500,50 Kč", ""}, {"Licence Crewship Team: 2 500 Kč", "correct"}, {"Crewship Team license: 2,500 CZK", "correct"}} {
		reply["content"] = tc.answer
		if _, id, _ := datasetTurnState(rows, turn); id != tc.want {
			t.Errorf("%s: got %q", tc.answer, id)
		}
	}
	delete(user, "metadata")
	if _, id, _ := datasetTurnState(rows, turn); id != "" {
		t.Fatal("missing page accepted")
	}
	if (datasetSearchHit{ID: "other", SessionID: "chat", Role: "assistant"}).matches("chat", "correct") {
		t.Fatal("unrelated search hit accepted")
	}
}

func TestSeedDatasetLiveChatDocumentSubmission(t *testing.T) {
	// An older run may finish after the current prompt in the same chat.
	r := datasetDocumentResult{Type: "document", Agent: "agent", Owner: "demo", PageID: "id", Slug: "page", Run: "older-run", Revision: new(int), Submission: "older-request"}
	if r.matchesSubmission("current-request", "demo", "agent") {
		t.Fatal("accepted late older result")
	}
	r.Submission = ""
	if r.matchesSubmission("current-request", "demo", "agent") {
		t.Fatal("accepted uncorrelated server result")
	}
	r.Submission = "current-request"
	if !r.matchesSubmission("current-request", "demo", "agent") {
		t.Fatal("rejected persisted receipt")
	}
	*r.Revision = 1
	if r.matchesSubmission("current-request", "demo", "agent") {
		t.Fatal("accepted a non-creation revision")
	}
	r.Revision = nil
	if r.matchesSubmission("current-request", "demo", "agent") {
		t.Fatal("accepted a receipt without a revision")
	}
}

func TestSeedDatasetLiveChatSheetAttachmentPreservesEditedWorkbook(t *testing.T) {
	fixture := seeddata.ShowcaseFile("sheet/nabidka.xlsx")
	if !bytes.HasPrefix(fixture, []byte("PK\x03\x04")) {
		t.Fatal("showcase Sheet fixture is not an xlsx package")
	}
	if !datasetSheetMatches(bytes.Clone(fixture), fixture) {
		t.Fatal("same workbook refused")
	}
	edited := bytes.Clone(fixture)
	edited[len(edited)-1] ^= 1
	if datasetSheetMatches(edited, fixture) {
		t.Fatal("edited workbook allowed")
	}
	if datasetSheetMatches(nil, nil) {
		t.Fatal("accepted an empty workbook")
	}
}

func TestSeedDatasetRecognizesSubmittedLegacyTurn(t *testing.T) {
	turn := datasetChatTurn{prompt: "Create a Shipping document", expected: "Shipping", legacyPrompt: "Připrav dokument Expedice", legacyExpected: "Expedice"}
	rows := []map[string]any{
		{"role": "user", "content": turn.legacyPrompt},
		{"role": "assistant", "id": "saved", "content": "Expedice"},
	}
	sent, id, search := datasetTurnState(rows, turn)
	if !sent || id != "saved" || search != "Expedice" {
		t.Fatalf("legacy transcript: sent=%t id=%q search=%q", sent, id, search)
	}
}
