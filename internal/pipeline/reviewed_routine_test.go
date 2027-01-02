package pipeline

import (
	"context"
	"errors"
	"testing"
)

// The right to a save was checked against one routine. Whatever changed since,
// the write is refused and leaves the routine as it is.
func TestWriteIsRefusedWhenTheReviewedRoutineChanged(t *testing.T) {
	changes := map[string]string{
		"steps":   `UPDATE pipelines SET definition_json='{"name":"other","steps":[]}' WHERE slug='r'`,
		"status":  `UPDATE pipelines SET status='proposed' WHERE slug='r'`,
		"crew":    `UPDATE pipelines SET author_crew_id='crew_b' WHERE slug='r'`,
		"deleted": `UPDATE pipelines SET deleted_at='2026-12-01T00:00:00Z' WHERE slug='r'`,
		"nothing": `UPDATE pipelines SET name='renamed' WHERE slug='r'`,
	}
	for what, change := range changes {
		t.Run(what, func(t *testing.T) {
			db := openStoreTestDB(t)
			defer db.Close()
			store := NewStore(db)
			live, err := store.Save(t.Context(), validSaveInput("r"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(change); err != nil {
				t.Fatal(err)
			}
			read := func() (definition, status string) {
				if err := db.QueryRow(`SELECT definition_json, COALESCE(status,'') FROM pipelines WHERE slug='r'`).Scan(&definition, &status); err != nil {
					t.Fatal(err)
				}
				return definition, status
			}
			beforeDef, beforeStatus := read()
			if err := store.SetReviewedStatus(t.Context(), live, "disabled"); errors.Is(err, ErrRoutineChanged) == (what == "nothing") {
				t.Errorf("status: %v", err)
			}
			if what == "nothing" {
				if err := store.SetStatus(t.Context(), live.ID, "active"); err != nil {
					t.Fatal(err)
				}
			}
			in := validSaveInput("r")
			in.DefinitionJSON, in.Reviewed = `{"name":"new","steps":[]}`, ReviewedAs(live)
			_, err = store.Save(t.Context(), in)
			if what == "nothing" {
				if err != nil {
					t.Errorf("save of the reviewed routine: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrRoutineChanged) {
				t.Errorf("save: %v", err)
			}
			if def, status := read(); def != beforeDef || status != beforeStatus {
				t.Errorf("a refused write changed the routine: %s %s", def, status)
			}
		})
	}

	db := openStoreTestDB(t)
	defer db.Close()
	store := NewStore(db)
	first := validSaveInput("new")
	first.Reviewed = ReviewedAs(nil)
	if _, err := store.Save(t.Context(), first); err != nil {
		t.Fatalf("a routine that did not exist: %v", err)
	}
	if _, err := store.Save(t.Context(), first); !errors.Is(err, ErrRoutineChanged) {
		t.Errorf("a routine that appeared meanwhile: %v", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.GetBySlug(cancelled, "ws_test", "new"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("a failed read is reported as %v", err)
	}
}
