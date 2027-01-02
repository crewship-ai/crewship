package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ExpectedState holds the values an editor started from. A nil field is not
// compared.
type ExpectedState struct {
	Name           *string `json:"name,omitempty"`
	Description    *string `json:"description,omitempty"`
	DefinitionHash *string `json:"definition_hash,omitempty"`
}

// ChangedElsewhereError reports that the routine changed since the editor
// loaded it. Current holds only the fields that differ, under their JSON
// names. A changed recipe is reported by its hash, never by its content.
type ChangedElsewhereError struct {
	Current map[string]string
}

func (e *ChangedElsewhereError) Error() string {
	return "routine changed elsewhere; reload before saving"
}

// checkExpectedTx compares in.Expected with the stored routine. It runs in the
// save's own transaction, so no other writer fits between the comparison and
// the write. A field that already holds what this save writes is not a
// conflict: that is a repeat of a save whose answer was lost.
func checkExpectedTx(ctx context.Context, tx *sql.Tx, in SaveInput, id, newHash string) error {
	if in.Expected == nil {
		return nil
	}
	var name, description, hash string
	var deletedAt sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT name, COALESCE(description, ''), definition_hash, deleted_at FROM pipelines WHERE id = ?`, id,
	).Scan(&name, &description, &hash, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && deletedAt.Valid) {
		// An edit of a deleted routine must not bring it back.
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("pipeline: read expected state: %w", err)
	}
	current := map[string]string{}
	differs := func(field, stored string, expected *string, writes string) {
		if expected != nil && stored != *expected && stored != writes {
			current[field] = stored
		}
	}
	newDescription := in.Description
	if in.PreserveDescription {
		newDescription = description
	}
	differs("name", name, in.Expected.Name, in.Name)
	differs("description", description, in.Expected.Description, newDescription)
	differs("definition_hash", hash, in.Expected.DefinitionHash, newHash)
	if len(current) > 0 {
		return &ChangedElsewhereError{Current: current}
	}
	return nil
}
