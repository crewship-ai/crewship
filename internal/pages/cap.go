package pages

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Bounds for the configurable pages-per-workspace cap. The floor keeps an
// administrator from locking every workspace out with a typo; the ceiling is
// far past what the library UI is built for.
const (
	MinPagesPerWorkspaceLimit = 10
	MaxPagesPerWorkspaceLimit = 10000

	// ChatDocumentsPerPage: a workspace may hold this many times its page cap
	// in documents opened from chats and not shared as an artifact. They are
	// left out of the page cap, because the library does not show them and
	// nobody could delete them to make room; this only stops an agent loop.
	ChatDocumentsPerPage = 10
)

// ErrPageLimitValue marks a rejected cap value (out of range or not set).
var ErrPageLimitValue = errors.New("invalid page limit")

// LimitError is the one error every page-creating path returns (or renders)
// when the workspace is at its cap. Existing and Limit are the numbers the
// message states; for ChatDocuments it states the limit only, and Existing is
// not set.
type LimitError struct {
	Existing int
	Limit    int
	// ChatDocuments: the cap of documents opened from chats, not of pages.
	ChatDocuments bool
}

func (e *LimitError) Error() string {
	if e.ChatDocuments {
		// Without the count: these are other people's private documents too.
		return fmt.Sprintf("This workspace has reached its limit of %d documents opened from chats. Nothing was created. An instance administrator can raise it with the page limit; it is always %d times that", e.Limit, ChatDocumentsPerPage)
	}
	return fmt.Sprintf("this workspace has reached its page limit: it holds %d pages and the limit is %d. Nothing was created. Delete pages you no longer need (archived pages count too), or ask an instance administrator to raise the limit", e.Existing, e.Limit)
}

// Querier is satisfied by *sql.DB, *sql.Tx and *sql.Conn.
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Limit reads the configured cap. A missing row (a database that predates the
// setting) is the default.
func Limit(ctx context.Context, q Querier) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT max_pages_per_workspace FROM instance_page_limits WHERE id=1`).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultMaxPagesPerWorkspace, nil
	}
	return n, err
}

// CheckCap is the single page-cap check. It counts every page of the
// workspace (archived pages included: they still occupy the catalog) except
// the documents opened from chats that were not shared as an artifact
// (CheckChatDocumentCap), and returns a *LimitError when one more page would
// exceed the configured cap.
// Pass the creating transaction as q so the count and the insert agree.
func CheckCap(ctx context.Context, q Querier, workspaceID string) error {
	limit, err := Limit(ctx, q)
	if err != nil {
		return err
	}
	var existing int
	if err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM pages WHERE workspace_id=? AND chat_document_hidden=0`, workspaceID).Scan(&existing); err != nil {
		return err
	}
	if existing >= limit {
		return &LimitError{Existing: existing, Limit: limit}
	}
	return nil
}

// CheckChatDocumentCap is CheckCap for a document opened from a chat's file:
// it counts only those not shared as an artifact, also after their chat is
// gone, against ChatDocumentsPerPage times the configured page cap.
func CheckChatDocumentCap(ctx context.Context, q Querier, workspaceID string) error {
	limit, err := Limit(ctx, q)
	if err != nil {
		return err
	}
	limit *= ChatDocumentsPerPage
	var existing int
	if err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM pages WHERE workspace_id=? AND chat_document_hidden=1`, workspaceID).Scan(&existing); err != nil {
		return err
	}
	if existing >= limit {
		return &LimitError{Limit: limit, ChatDocuments: true}
	}
	return nil
}

// SetLimit changes the cap inside tx and returns the old and new values.
// Lowering it never removes a page; it only refuses new ones.
func SetLimit(ctx context.Context, tx *sql.Tx, value *int) (before, after int, err error) {
	if value == nil {
		return 0, 0, fmt.Errorf("%w: send max_pages_per_workspace", ErrPageLimitValue)
	}
	if *value < MinPagesPerWorkspaceLimit || *value > MaxPagesPerWorkspaceLimit {
		return 0, 0, fmt.Errorf("%w: max_pages_per_workspace must be between %d and %d", ErrPageLimitValue, MinPagesPerWorkspaceLimit, MaxPagesPerWorkspaceLimit)
	}
	if before, err = Limit(ctx, tx); err != nil {
		return 0, 0, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO instance_page_limits(id,max_pages_per_workspace) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET max_pages_per_workspace=excluded.max_pages_per_workspace`, *value); err != nil {
		return 0, 0, err
	}
	return before, *value, nil
}
