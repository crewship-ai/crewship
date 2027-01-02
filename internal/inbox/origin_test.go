package inbox

import (
	"database/sql"
	"strings"
	"testing"
)

// The origin decides who reads an item. No producer can set it, whatever its
// payload was made of, and new text on a card does not inherit an old one.
func TestWritersLeaveTheRunOriginToRetention(t *testing.T) {
	db := newInboxTestDB(t)
	forged := func() map[string]interface{} {
		return map[string]interface{}{OriginKey: map[string]any{"run": "r1", "shared": true}, "kept": "yes"}
	}
	payload := func(source string) string {
		t.Helper()
		var raw string
		if err := db.QueryRow(`SELECT payload_json FROM inbox_items WHERE source_id=?`, source).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	item := func(source, thread string) Item {
		return Item{WorkspaceID: "ws1", Kind: KindMessage, SourceID: source, Title: "t", ThreadKey: thread, Payload: forged()}
	}
	for source, write := range map[string]func(*sql.DB, Item) error{
		"insert":   func(db *sql.DB, in Item) error { return Insert(t.Context(), db, nil, in) },
		"upsert":   func(db *sql.DB, in Item) error { return Upsert(t.Context(), db, nil, in) },
		"threaded": func(db *sql.DB, in Item) error { return WriteThreaded(t.Context(), db, nil, in) },
	} {
		in := item(source, "thread-"+source)
		if err := write(db, in); err != nil {
			t.Fatal(err)
		}
		if raw := payload(source); strings.Contains(raw, OriginKey) || !strings.Contains(raw, `"kept":"yes"`) {
			t.Errorf("%s stored %s", source, raw)
		}
		if in.Payload[OriginKey] == nil {
			t.Errorf("%s changed the payload of its caller", source)
		}
	}
	if _, err := db.Exec(`UPDATE inbox_items SET payload_json='{"run_origin":{"run":"old","shared":true},"first":1}' WHERE source_id='threaded'`); err != nil {
		t.Fatal(err)
	}
	if err := WriteThreaded(t.Context(), db, nil, item("next", "thread-threaded")); err != nil {
		t.Fatal(err)
	}
	if raw := payload("threaded"); strings.Contains(raw, OriginKey) || !strings.Contains(raw, `"first":1`) {
		t.Errorf("new text inherited the origin: %s", raw)
	}
}
