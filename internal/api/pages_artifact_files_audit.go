package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A page of photos is hundreds of requests for one version, and reading a file
// takes no write transaction. The administrator read audit therefore leaves
// the read itself: the read only notes that a record is due, and the response
// starts after that record is committed. One record covers one administrator,
// artifact and version for artifactReadAuditWindow, listing included.

const artifactReadAuditWindow = 15 * time.Minute

// artifactReadAuditNow is a test seam.
var artifactReadAuditNow = time.Now

type artifactReadAuditKey struct{}

// artifactReadAudit is what recordArtifactAdminRead left for a request that
// carries one. rec stays nil when the read needs no record.
type artifactReadAudit struct {
	rec  *pageRecord
	user string
}

func withArtifactReadAudit(r *http.Request) (*http.Request, *artifactReadAudit) {
	pending := &artifactReadAudit{}
	return r.WithContext(context.WithValue(r.Context(), artifactReadAuditKey{}, pending)), pending
}

// id is the same for every read one record covers. A new owner or audience
// makes a new record, because the record names them.
func (a *artifactReadAudit) id(k artifacts.VersionKey, version int64, now time.Time) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", []string{
		k.WorkspaceID, k.PageID, a.user, a.rec.OwnerUserID, a.rec.OwnerCrewID,
		fmt.Sprint(a.rec.PrivateAudience, version, now.Unix()/int64(artifactReadAuditWindow/time.Second)),
	}))
	return "aar_" + hex.EncodeToString(sum[:16])
}

// commit makes sure the record exists. An error means the content must not be
// served.
func (a *artifactReadAudit) commit(h *PageHandler, r *http.Request, k artifacts.VersionKey, version int64) error {
	if a.rec == nil {
		return nil
	}
	ctx, now := r.Context(), artifactReadAuditNow()
	id := a.id(k, version, now)
	recorded := func(q pageAuthQueryer) (found bool, err error) {
		err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM audit_logs WHERE id=?)`, id).Scan(&found)
		return found, err
	}
	if found, err := recorded(h.db); err != nil || found {
		return err
	}
	// The writer lock is held from here, so of several first reads one records.
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if found, err := recorded(tx); err != nil || found {
		return err
	}
	scope := &designAdminAuditScope{id: id, created: tsformat.Format(now), operation: "read", version: version}
	r = r.WithContext(context.WithValue(context.WithValue(ctx, artifactReadAuditKey{}, nil), designAdminAuditKey{}, scope))
	if err = h.recordArtifactAdminRead(r.Context(), tx, r, k, a.rec, a.user); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	notifyDesignAdminAudit(r)
	return nil
}
