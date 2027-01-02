package database

import (
	"strings"
	"testing"
)

// Leaving a crew must find the (Page, recipient) pairs by their key. Without it
// every departure would read the pairs of every document of the server.
func TestLeavingACrewFindsPairsByKey(t *testing.T) {
	db := openMigratedTestDB(t)
	for _, trigger := range []string{"mooring_relevant_crew_member_delete", "mooring_relevant_crew_member_old"} {
		var body string
		if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='trigger' AND name=?`, trigger).Scan(&body); err != nil {
			t.Fatal(err)
		}
		body = body[strings.Index(body, "BEGIN")+len("BEGIN") : strings.LastIndex(body, "END")]
		body = strings.NewReplacer("OLD.user_id", "'user'", "OLD.crew_id", "'crew'").Replace(body)
		updates := 0
		for _, statement := range strings.Split(body, ";") {
			if strings.TrimSpace(statement) == "" {
				continue
			}
			updates++
			rows, err := db.Query(`EXPLAIN QUERY PLAN ` + statement)
			if err != nil {
				t.Fatal(err)
			}
			keyed := false
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				t.Log(detail)
				keyed = keyed || strings.HasPrefix(detail, "SEARCH mooring_page_grant_generations USING PRIMARY KEY (workspace_id=? AND page_id=? AND principal_kind=? AND principal_id=?)")
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
			if !keyed {
				t.Errorf("%s, update %d does not use the key", trigger, updates)
			}
		}
		if updates != 2 {
			t.Errorf("%s has %d updates", trigger, updates)
		}
	}
}
