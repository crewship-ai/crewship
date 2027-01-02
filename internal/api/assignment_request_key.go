package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/chatentities"
)

// assignmentRequestHash identifies what a hand-over asks for, so a key reused
// for other work is a conflict and not a repeat.
func assignmentRequestHash(body createAssignmentBody) string {
	encoded, _ := json.Marshal([]string{body.CrewID, body.TargetSlug, body.Task})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// replayAssignment answers a repeated hand-over with the assignment the first
// call created. It reports false when this key is new.
func replayAssignment(w http.ResponseWriter, ctx context.Context, db dbConn, body createAssignmentBody, assignedByID string) (bool, error) {
	if body.RequestKey == "" {
		return false, nil
	}
	var id, status, hash string
	err := db.QueryRowContext(ctx, `SELECT id, status, COALESCE(request_hash,'') FROM assignments
		WHERE workspace_id=? AND assigned_by_id=? AND request_run_id=? AND request_key=?`,
		body.WorkspaceID, assignedByID, body.SourceRunID, body.RequestKey).Scan(&id, &status, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if hash != assignmentRequestHash(body) {
		writeChatIssueError(w, chatentities.ErrKeyConflict)
		return true, nil
	}
	writeJSON(w, http.StatusOK, map[string]any{"assignment_id": id, "status": status, "replayed": true})
	return true, nil
}

// isAssignmentRequestKeyErr reports that another call with the same key was
// admitted first.
func isAssignmentRequestKeyErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "assignments.request_key")
}
