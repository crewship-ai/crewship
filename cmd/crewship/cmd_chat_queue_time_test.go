package main

import (
	"encoding/json"
	"testing"
)

func TestChatQueueRows_ReceivedTimeIsHumanOnly(t *testing.T) {
	const payload = `{"chat_id":"c","items":[
		{"id":"a","created_at":"2026-12-12T00:02:03.456789123+01:00"},
		{"id":"old"},
		{"id":"bad","created_at":"2026-02-30T12:00:00Z"},
		{"id":"offset","created_at":"2026-12-12T10:00:00+24:00"},
		{"id":"zero","created_at":"0001-01-01T00:00:00Z"}
	]}`
	var q chatQueueState
	if err := json.Unmarshal([]byte(payload), &q); err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	rows := chatQueueRows(q)
	for i, want := range []string{"2026-12-11 23:02:03", "-", "-", "-", "-"} {
		if got := rows[i][3]; got != want {
			t.Errorf("received for %s = %q, want %q", rows[i][0], got, want)
		}
	}
	if after, err := json.Marshal(q); err != nil || string(after) != string(before) {
		t.Fatalf("formatting the table changed the machine output: %s (%v)", after, err)
	}
}
