package pipeline

import (
	"context"
	"errors"
	"maps"
	"sync"
	"testing"
)

func TestStore_Save_Expected(t *testing.T) {
	ctx := context.Background()
	seed := func(t *testing.T) (*Store, *Pipeline) {
		db := openStoreTestDB(t)
		t.Cleanup(func() { db.Close() })
		s := NewStore(db)
		p, err := s.Save(ctx, validSaveInput("p1"))
		if err != nil {
			t.Fatal(err)
		}
		return s, p
	}
	started := func(p *Pipeline) *ExpectedState {
		return &ExpectedState{Name: &p.Name, Description: &p.Description, DefinitionHash: &p.DefinitionHash}
	}

	for field, change := range map[string]func(*SaveInput){
		"name":            func(in *SaveInput) { in.Name = "theirs" },
		"description":     func(in *SaveInput) { in.Description = "theirs" },
		"definition_hash": func(in *SaveInput) { in.DefinitionJSON = `{"name":"p1","steps":[],"max_cost_usd":1}` },
	} {
		t.Run("refuses a changed "+field, func(t *testing.T) {
			s, p := seed(t)
			theirs := validSaveInput("p1")
			change(&theirs)
			changed, err := s.Save(ctx, theirs)
			if err != nil {
				t.Fatal(err)
			}
			mine := validSaveInput("p1")
			mine.Name, mine.Description, mine.DefinitionJSON = "mine", "mine", `{"name":"p1","steps":[],"max_cost_usd":2}`
			mine.Expected = started(p)
			_, err = s.Save(ctx, mine)
			var conflict *ChangedElsewhereError
			if !errors.As(err, &conflict) {
				t.Fatalf("err = %v, want ChangedElsewhereError", err)
			}
			want := map[string]string{field: map[string]string{"name": "theirs", "description": "theirs", "definition_hash": changed.DefinitionHash}[field]}
			if !maps.Equal(conflict.Current, want) {
				t.Errorf("current = %v, want only %v", conflict.Current, want)
			}
			now, err := s.GetBySlug(ctx, "ws_test", "p1")
			if err != nil {
				t.Fatal(err)
			}
			if now.Name != changed.Name || now.Description != changed.Description || now.DefinitionHash != changed.DefinitionHash {
				t.Errorf("a refused save wrote something: %+v", now)
			}
		})
	}

	t.Run("repeating the same save is not a conflict", func(t *testing.T) {
		s, p := seed(t)
		mine := validSaveInput("p1")
		mine.Name, mine.Description, mine.DefinitionJSON = "mine", "mine", `{"name":"p1","steps":[],"max_cost_usd":2}`
		mine.Expected = started(p)
		for i := range 2 {
			if _, err := s.Save(ctx, mine); err != nil {
				t.Fatalf("save %d: %v", i+1, err)
			}
		}
	})

	t.Run("does not bring a deleted or missing routine back", func(t *testing.T) {
		s, p := seed(t)
		if _, err := s.db.Exec(`UPDATE pipelines SET deleted_at = '2026-12-26T00:00:00Z' WHERE id = ?`, p.ID); err != nil {
			t.Fatal(err)
		}
		for _, slug := range []string{"p1", "never-saved"} {
			in := validSaveInput(slug)
			in.Expected = started(p)
			if _, err := s.Save(ctx, in); !errors.Is(err, ErrNotFound) {
				t.Errorf("%s: err = %v, want ErrNotFound", slug, err)
			}
		}
	})

	t.Run("without expected the save is unconditional", func(t *testing.T) {
		s, _ := seed(t)
		for _, name := range []string{"theirs", "mine"} {
			in := validSaveInput("p1")
			in.Name = name
			if p, err := s.Save(ctx, in); err != nil || p.Name != name {
				t.Fatalf("save %q: %v", name, err)
			}
		}
	})

	t.Run("one of several simultaneous saves wins", func(t *testing.T) {
		s, p := seed(t)
		const writers = 6
		errs := make([]error, writers)
		var wg sync.WaitGroup
		for i := range writers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				in := validSaveInput("p1")
				in.Name = "writer-" + string(rune('a'+i))
				in.Expected = &ExpectedState{Name: &p.Name}
				_, errs[i] = s.Save(ctx, in)
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			var conflict *ChangedElsewhereError
			switch {
			case err == nil:
				won++
			case !errors.As(err, &conflict):
				t.Errorf("unexpected error: %v", err)
			}
		}
		if won != 1 {
			t.Errorf("%d saves won, want 1", won)
		}
	})
}
