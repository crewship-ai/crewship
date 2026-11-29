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
	if sent, complete := datasetTurnState(rows, turn); !sent || complete {
		t.Fatal("unanswered request must remain pending")
	}
	rows = append(rows, map[string]any{"role": "assistant", "content": "Cena je 2 500 Kč."})
	if sent, complete := datasetTurnState(rows, turn); !sent || !complete {
		t.Fatal("failed to recover persisted reply")
	}
	if chat == datasetChatID("workspace2", "agent", "sheet") {
		t.Fatal("workspace collision")
	}
}

func TestSeedDatasetLiveChatIgnoresUnrelatedReply(t *testing.T) {
	turn := datasetChatTurn{prompt: "read the quote", expected: "2500"}
	rows := []map[string]any{{"role": "user", "content": turn.prompt}, {"role": "assistant", "content": "Unable to read document"}, {"role": "user", "content": "new question"}, {"role": "assistant", "content": "2500"}}
	if _, complete := datasetTurnState(rows, turn); complete {
		t.Fatal("unrelated later answer accepted")
	}
}
