package chataudience

import (
	"fmt"
	"slices"
	"testing"
)

// A marker's escalation_id is JSON and an inbox item's source_id is a TEXT
// column, so SQLite compares them as text whatever the JSON type. A marker that
// is not a string must keep hiding the item it names.
func TestInboxQuestionMarkerComparesEveryJSONTypeAsText(t *testing.T) {
	// hidden is the source_id the marker withholds; "" withholds nothing.
	cases := []struct{ name, refs, hidden string }{
		{"text", `{"escalation_id":"question"}`, "question"},
		{"numeric text", `{"escalation_id":"42"}`, "42"},
		{"padded numeric text", `{"escalation_id":"007"}`, "007"},
		{"integer", `{"escalation_id":42}`, "42"},
		{"negative integer", `{"escalation_id":-7}`, "-7"},
		{"largest integer", `{"escalation_id":9223372036854775807}`, "9223372036854775807"},
		{"integer beyond 64 bits", `{"escalation_id":9223372036854775808}`, "9.2233720368547758e+18"},
		{"real", `{"escalation_id":1.5}`, "1.5"},
		{"whole real", `{"escalation_id":1.0}`, "1.0"},
		{"exponent", `{"escalation_id":1e3}`, "1000.0"},
		{"true", `{"escalation_id":true}`, "1"},
		{"false", `{"escalation_id":false}`, "0"},
		{"object", `{"escalation_id":{"a": 1}}`, `{"a":1}`},
		{"array", `{"escalation_id":[1, 2]}`, `[1,2]`},
		{"null", `{"escalation_id":null}`, ""},
		{"missing key", `{"other":"question"}`, ""},
		{"not an object", `"question"`, ""},
		{"invalid JSON", `{"escalation_id":"question"`, ""},
		{"empty refs", ``, ""},
	}
	// Every case is checked against every spelling, so a conversion that
	// hides an additional item fails as well.
	sources := []string{"null", "NULL", "true", "false", "7", "1", "1000", "1e3", "{}", "[]", `{"a": 1}`, "[1, 2]", "unrelated", "9223372036854775808"}
	for _, tc := range cases {
		if tc.hidden != "" && !slices.Contains(sources, tc.hidden) {
			sources = append(sources, tc.hidden)
		}
	}
	db := audienceDB(t)
	for i, source := range sources {
		audienceExec(t, db, `INSERT INTO inbox_items(id,workspace_id,kind,source_id,title) VALUES(?,'ws','escalation',?,'Question')`, fmt.Sprint("item-", i), source)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			audienceExec(t, db, `DELETE FROM journal_entries`)
			audienceExec(t, db, `INSERT INTO journal_entries(id,workspace_id,entry_type,actor_type,summary,refs) VALUES('marker','ws','escalation.source_classified','system','Marker',?)`, tc.refs)
			for i, source := range sources {
				got, err := CanReadVerifiedEscalationInbox(t.Context(), db, "ws", fmt.Sprint("item-", i), "owner")
				if err != nil {
					t.Fatal(err)
				}
				if want := source != tc.hidden; got != want {
					t.Errorf("refs %s, source_id %q: readable=%v, want %v", tc.refs, source, got, want)
				}
				// The plain comparison, with the column's own conversion.
				var matches bool
				if err := db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM journal_entries marker, inbox_items
					WHERE inbox_items.id=? AND json_valid(marker.refs) AND json_extract(marker.refs,'$.escalation_id')=inbox_items.source_id)`,
					fmt.Sprint("item-", i)).Scan(&matches); err != nil {
					t.Fatal(err)
				}
				if matches == got {
					t.Errorf("refs %s, source_id %q: plain comparison matches=%v but readable=%v", tc.refs, source, matches, got)
				}
			}
		})
	}
}
