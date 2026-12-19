package artifacts

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"modernc.org/sqlite"

	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
	"github.com/crewship-ai/crewship/internal/storageheadroom"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// ErrStorageQuota is the aggregate (workspace or instance) capacity refusal.
// It wraps ErrVersionQuota so every existing 413 mapping keeps working, while
// callers that need to can tell it apart from a single Page's history quota.
var ErrStorageQuota = fmt.Errorf("%w: aggregate artifact storage capacity reached", ErrVersionQuota)

// ErrStorageBusy refuses admission while too many uploads are in flight. It
// is transient: nothing was written and the same request may be retried.
var ErrStorageBusy = errors.New("artifact storage admission busy; retry shortly")

// StorageBudgetError preserves the surrounding HTTP error contract while
// identifying the private SQLite quota-trigger sentinel and the shared
// free-disk refusal as the aggregate storage refusal.
func StorageBudgetError(err error) error {
	if err == nil || errors.Is(err, ErrVersionQuota) || errors.Is(err, ErrStorageBusy) {
		return err
	}
	if errors.Is(err, storageheadroom.ErrInsufficient) {
		return errors.Join(ErrStorageQuota, err)
	}
	var sqliteError *sqlite.Error
	if errors.As(err, &sqliteError) && sqliteError.Code() == 1811 && strings.Contains(sqliteError.Error(), "artifact_storage_quota") {
		return errors.Join(ErrStorageQuota, err)
	}
	return err
}

// AggregateStorageQuota is separate from the immutable document's own budget.
// Pending bytes remain charged until their request commits or releases them.
type AggregateStorageQuota struct {
	WorkspaceUsedBytes     int64 `json:"workspace_used_bytes"`
	WorkspaceReservedBytes int64 `json:"workspace_reserved_bytes"`
	WorkspaceLimitBytes    int64 `json:"workspace_limit_bytes"`
	UsedBytes              int64 `json:"used_bytes"`
	ReservedBytes          int64 `json:"reserved_bytes"`
	LimitBytes             int64 `json:"limit_bytes"`
	OperationReserveBytes  int64 `json:"operation_reserve_bytes"`
}

// Level is the most severe of the workspace and instance capacity levels. It
// is coarse on purpose: any writer may see it, never the byte counts.
func (q AggregateStorageQuota) Level(nearPercent int) string {
	rank := map[string]int{"": 0, QuotaLevelNone: 1, QuotaLevelNear: 2, QuotaLevelCritical: 3, QuotaLevelFull: 4}
	level := quotaLevel(q.WorkspaceUsedBytes+q.WorkspaceReservedBytes, q.WorkspaceLimitBytes, nearPercent)
	if instance := quotaLevel(q.UsedBytes+q.ReservedBytes, q.LimitBytes, nearPercent); rank[instance] > rank[level] {
		level = instance
	}
	return level
}

func storageQuota(ctx context.Context, tx *sql.Tx, workspace string) (AggregateStorageQuota, error) {
	var q AggregateStorageQuota
	err := tx.QueryRowContext(ctx, `SELECT coalesce(w.used_bytes,0),coalesce(w.reserved_bytes,0),coalesce(w.max_bytes,g.workspace_max_bytes),g.used_bytes,g.reserved_bytes,g.max_bytes,g.min_free_bytes FROM artifact_storage_global g LEFT JOIN artifact_storage_workspaces w ON w.workspace_id=? WHERE g.id=1`, workspace).Scan(&q.WorkspaceUsedBytes, &q.WorkspaceReservedBytes, &q.WorkspaceLimitBytes, &q.UsedBytes, &q.ReservedBytes, &q.LimitBytes, &q.OperationReserveBytes)
	return q, err
}

const StorageUploadTTL = 2 * time.Minute
const MaxStorageUploadBytes int64 = 64 << 20

type workbookTransferKey struct{}

// WithWorkbookTransfer marks a raw network upload whose reader enforces
// an idle deadline. Local imports, merges and agent work keep the usual TTL.
func WithWorkbookTransfer(ctx context.Context, bytes int64) context.Context {
	if bytes <= 32<<20 {
		return ctx
	}
	return context.WithValue(ctx, workbookTransferKey{}, true)
}

// MaxWorkbookUploadBytes includes room for the manifest and version metadata.
// Only a GridCraft store configured for workbook versions may reserve this much.
const MaxWorkbookUploadBytes int64 = (ratelimitcfg.MaxWorkbookMiB << 20) + (256 << 10)

func (s *VersionStore) uploadLimit() int64 {
	if s != nil && s.opts.ContentType == "gridcraft" && s.opts.MaxVersionBytes == ratelimitcfg.MaxWorkbookMiB<<20 {
		return MaxWorkbookUploadBytes
	}
	return MaxStorageUploadBytes
}

const maxStorageUploads = 8
const maxWorkspaceStorageUploads = 4

// maxActorStorageUploads bounds one person's (or one agent run's) uploads in progress, so they
// cannot hold every slot of their workspace.
const maxActorStorageUploads = 2

// storageActor is the person behind an authority's actor: "user:<id>" and "<id>" are the same.
func storageActor(actor string) string {
	return strings.TrimPrefix(actor, "user:")
}

type storageUploadContextKey struct{}
type StorageUpload struct {
	db                  *sql.DB
	id, workspace, page string
	expires             time.Time
	owned               bool
}

func (u *StorageUpload) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, storageUploadContextKey{}, u)
}
func (u *StorageUpload) ExpiresAt() time.Time { return u.expires }
func (u *StorageUpload) Close() error {
	if u == nil || !u.owned {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := u.db.ExecContext(ctx, `DELETE FROM artifact_storage_reservations WHERE id=? AND workspace_id=?`, u.id, u.workspace)
	return err
}

// ReserveUpload admits bounded in-progress work before reading/validating its
// payload. A new-Page upload may be workspace-bound; only the trusted callback
// decides whether that principal may start it. It grants no publication rights.
func (s *VersionStore) ReserveUpload(ctx context.Context, k VersionKey, size int64, a VersionAuthorize) (*StorageUpload, error) {
	if size <= 0 || size > s.uploadLimit() {
		return nil, ErrVersionInvalid
	}
	var upload *StorageUpload
	err := s.transactionScope(ctx, k, a, func(tx *sql.Tx, actor string) error {
		if err := expireStorageUploads(ctx, tx); err != nil {
			return err
		}
		if current, _ := ctx.Value(storageUploadContextKey{}).(*StorageUpload); current != nil {
			if err := checkStorageUpload(ctx, tx, current, k); err != nil {
				return err
			}
			copy := *current
			copy.owned = false
			upload = &copy
			return nil
		}
		var total, local int
		if err := tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(CASE WHEN workspace_id=? THEN 1 ELSE 0 END),0) FROM artifact_storage_reservations`, k.WorkspaceID).Scan(&total, &local); err != nil {
			return err
		}
		if total >= maxStorageUploads || local >= maxWorkspaceStorageUploads {
			return ErrStorageBusy
		}
		if err := s.CheckWriteHeadroom(ctx, tx, size); err != nil {
			return err
		}
		random := make([]byte, 16)
		if _, err := rand.Read(random); err != nil {
			return err
		}
		now := time.Now().UTC()
		expiry := now.Add(StorageUploadTTL)
		if s.uploadLimit() == MaxWorkbookUploadBytes && ctx.Value(workbookTransferKey{}) == true {
			expiry = now.Add(15 * time.Minute)
		}
		if deadline, ok := ctx.Deadline(); ok && deadline.Before(expiry) {
			expiry = deadline
		}
		if !expiry.After(now) {
			return context.DeadlineExceeded
		}
		upload = &StorageUpload{db: s.db, id: "asr_" + hex.EncodeToString(random), workspace: k.WorkspaceID, page: k.PageID, expires: expiry, owned: true}
		var page any
		if k.PageID != "" {
			page = k.PageID
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_storage_reservations(id,workspace_id,page_id,bytes,created_at,expires_at,actor) VALUES(?,?,?,?,?,?,?)`, upload.id, k.WorkspaceID, page, size, tsformat.Format(now), tsformat.Format(expiry), storageActor(actor)); err != nil {
			return err
		}
		// Counted after the quota triggers ran, so a full workspace still says "quota".
		var mine int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_storage_reservations WHERE actor=?`, storageActor(actor)).Scan(&mine); err != nil {
			return err
		}
		if mine > maxActorStorageUploads {
			return ErrStorageBusy
		}
		return nil
	}, true, false)
	if err != nil {
		return nil, err
	}
	return upload, nil
}
func expireStorageUploads(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM artifact_storage_reservations WHERE julianday(expires_at)<=julianday(?)`, tsformat.Format(time.Now().UTC()))
	return err
}
func checkStorageUpload(ctx context.Context, tx *sql.Tx, u *StorageUpload, k VersionKey) error {
	if u.workspace != k.WorkspaceID || u.page != "" && u.page != k.PageID {
		return ErrVersionQuota
	}
	var workspace, expiry string
	var page sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT workspace_id,page_id,expires_at FROM artifact_storage_reservations WHERE id=?`, u.id).Scan(&workspace, &page, &expiry)
	if err != nil {
		return errors.Join(ErrVersionQuota, err)
	}
	deadline, err := time.Parse(time.RFC3339Nano, expiry)
	if err != nil || !time.Now().Before(deadline) || workspace != k.WorkspaceID || page.Valid && page.String != k.PageID {
		return ErrVersionQuota
	}
	return nil
}

// ConsumeStorageUpload exchanges pending allowance for the payload charge in
// the same writer transaction. Rollback restores the pending allowance too.
func ConsumeStorageUpload(ctx context.Context, tx *sql.Tx, k VersionKey) error {
	upload, _ := ctx.Value(storageUploadContextKey{}).(*StorageUpload)
	if upload == nil {
		return nil
	}
	if err := checkStorageUpload(ctx, tx, upload, k); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM artifact_storage_reservations WHERE id=?`, upload.id)
	return err
}

// CheckStorageHeadroom is the free-disk admission for artifact writers. It runs
// under the existing database writer fence. Logical admission is enforced by
// SQL capacity charges, never by this probe alone. Legacy document, Slides,
// GridCraft and Mooring writers call storageheadroom.Check directly; StorageBudgetError maps both to
// the same ErrStorageQuota refusal. Reads do not call this guard.
func CheckStorageHeadroom(ctx context.Context, tx *sql.Tx, writeBytes int64) error {
	return checkStorageHeadroom(ctx, tx, writeBytes, MaxStorageUploadBytes)
}

// CheckWriteHeadroom applies the same admission policy to a version and its proposals.
func (s *VersionStore) CheckWriteHeadroom(ctx context.Context, tx *sql.Tx, writeBytes int64) error {
	return checkStorageHeadroom(ctx, tx, writeBytes, s.uploadLimit())
}

func checkStorageHeadroom(ctx context.Context, tx *sql.Tx, writeBytes, limit int64) error {
	if writeBytes < 0 || writeBytes > limit {
		return ErrVersionInvalid
	}
	return StorageBudgetError(storageheadroom.Check(ctx, tx, writeBytes))
}

// WorkspaceStorageUsage is the owner/admin view of one workspace's aggregate
// artifact storage. It never carries the instance's byte counts or any other
// workspace's usage; the instance contributes only a coarse level.
type WorkspaceStorageUsage struct {
	UsedBytes     int64  `json:"used_bytes"`
	ReservedBytes int64  `json:"reserved_bytes"`
	LimitBytes    int64  `json:"limit_bytes"`
	Level         string `json:"level"`
	InstanceLevel string `json:"instance_level"`
	Retention     string `json:"retention"`
}

// WorkspaceStorage reads the accounting rows only. Callers must have already
// established workspace owner/admin authority; it does not consult Pages.
func (s *VersionStore) WorkspaceStorage(ctx context.Context, workspace string) (WorkspaceStorageUsage, error) {
	if s == nil || s.db == nil || !s.opts.Enabled {
		return WorkspaceStorageUsage{}, ErrDisabled
	}
	if workspace == "" {
		return WorkspaceStorageUsage{}, ErrVersionInvalid
	}
	var q AggregateStorageQuota
	err := s.db.QueryRowContext(ctx, `SELECT coalesce(w.used_bytes,0),coalesce(w.reserved_bytes,0),coalesce(w.max_bytes,g.workspace_max_bytes),g.used_bytes,g.reserved_bytes,g.max_bytes,g.min_free_bytes FROM artifact_storage_global g LEFT JOIN artifact_storage_workspaces w ON w.workspace_id=? WHERE g.id=1`, workspace).Scan(&q.WorkspaceUsedBytes, &q.WorkspaceReservedBytes, &q.WorkspaceLimitBytes, &q.UsedBytes, &q.ReservedBytes, &q.LimitBytes, &q.OperationReserveBytes)
	if err != nil {
		return WorkspaceStorageUsage{}, err
	}
	percent := s.opts.WarningPercent
	return WorkspaceStorageUsage{
		UsedBytes:     q.WorkspaceUsedBytes,
		ReservedBytes: q.WorkspaceReservedBytes,
		LimitBytes:    q.WorkspaceLimitBytes,
		Level:         quotaLevel(q.WorkspaceUsedBytes+q.WorkspaceReservedBytes, q.WorkspaceLimitBytes, percent),
		InstanceLevel: quotaLevel(q.UsedBytes+q.ReservedBytes, q.LimitBytes, percent),
		Retention:     "keep-all",
	}, nil
}
