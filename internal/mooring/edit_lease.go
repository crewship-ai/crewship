package mooring

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/crewship-ai/crewship/internal/database/accessreads"
)

var (
	ErrEditLeaseDisabled = errors.New("single-editor leases disabled")
	ErrEditLeaseBusy     = errors.New("document already has an editor")
	ErrEditLeaseStale    = errors.New("stale edit lease")
	ErrEditLeaseDenied   = errors.New("edit lease access denied")
	// ErrEditLeaseExpired is a stale lease that expired and was then taken by another editor
	// (or is asked for by a person): its holder has to acquire the document again.
	ErrEditLeaseExpired = fmt.Errorf("%w: expired and taken since", ErrEditLeaseStale)
)

type EditLeaseScope struct{ WorkspaceID, ArtifactID string }

// EditLeasePrincipal is bound by the trusted host to an authenticated connection.
// SessionID distinguishes tabs; neither field is accepted as request authority.
type EditLeasePrincipal struct{ ActorID, SessionID string }
type EditLease struct {
	Scope      EditLeaseScope
	Holder     EditLeasePrincipal
	Generation int64
	// ExpiresAt is presentation only. The server uses its persisted boot clock.
	ExpiresAt time.Time
	// CoWrite, when set, makes this a co-write grant: Holder writes beside the live lease
	// of CoWrite at Generation, which it never changes. Every check then requires that lease to be
	// held still by CoWrite at Generation, or no live lease at all.
	CoWrite EditLeasePrincipal
}
type EditLeaseAccess struct {
	Scope     EditLeaseScope
	Principal EditLeasePrincipal
	Intent    string
}
type EditLeaseAuthority func(context.Context, *sql.Tx, EditLeaseAccess) error
type EditLeaseConfig struct {
	Enabled   bool
	Clock     OwnerClock
	TTL       time.Duration
	Authority EditLeaseAuthority
}

// EditLeaseStore is default-off. It does not replace the host's authorization,
// version CAS, validation or delivery checks. The authority callback must check
// the current credential/session and Page rights in the supplied transaction.
// Bind the original immutable credential/mandate epoch as well as the principal:
// restoring permissions must not revive a credential that was revoked. Renew
// requires the same live authenticated editor connection, not a claimed actor.
// Revoke intent is a trusted rights-management operation, never a reader grant.
// The callback can run repeatedly, including after SQL and immediately before
// commit; it must be idempotent and validate current original authority each time.
type EditLeaseStore struct {
	db     *sql.DB
	config EditLeaseConfig
}

func NewEditLeaseStore(db *sql.DB, config EditLeaseConfig) *EditLeaseStore {
	return &EditLeaseStore{db: db, config: config}
}
func (s *EditLeaseStore) ready() error {
	if s == nil || !s.config.Enabled {
		return ErrEditLeaseDisabled
	}
	if s.db == nil || s.config.Clock == nil || s.config.Authority == nil || s.config.TTL <= 0 || s.config.TTL > time.Minute {
		return ErrInvalid
	}
	return nil
}
func (s *EditLeaseStore) clock() (string, int64, error) {
	if err := s.ready(); err != nil {
		return "", 0, err
	}
	boot, tick, err := s.config.Clock.Now()
	if err != nil {
		return "", 0, err
	}
	if !ownerIDValid(boot) || tick < 0 || int64(tick) > math.MaxInt64-int64(s.config.TTL) {
		return "", 0, ErrInvalid
	}
	return boot, int64(tick), nil
}
func (s *EditLeaseStore) authorize(ctx context.Context, tx *sql.Tx, scope EditLeaseScope, p EditLeasePrincipal, intent string) error {
	if !ownerIDValid(scope.WorkspaceID) || !ownerIDValid(scope.ArtifactID) || !ownerIDValid(p.ActorID) || !ownerIDValid(p.SessionID) {
		return ErrEditLeaseDenied
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM pages p JOIN workspaces w ON w.id=p.workspace_id WHERE p.id=? AND p.workspace_id=? AND w.deleted_at IS NULL`, scope.ArtifactID, scope.WorkspaceID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEditLeaseDenied
		}
		return err
	}
	return s.config.Authority(ctx, tx, EditLeaseAccess{Scope: scope, Principal: p, Intent: intent})
}
func (s *EditLeaseStore) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	if err := s.ready(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	defer accessreads.Bind(ctx, s.db, tx)()
	if err = ownerFence(ctx, tx); err != nil {
		return err
	}
	if err = editLeaseDurable(ctx, tx); err != nil {
		return err
	}
	if _, _, err = s.clock(); err != nil {
		return err
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Caller-owned transactions must provide the same durable fencing as the store wrapper.
func editLeaseDurable(ctx context.Context, tx *sql.Tx) error {
	var synchronous int
	if err := tx.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		return err
	}
	if synchronous < 2 {
		return ErrInvalid
	}
	return nil
}
func editLeaseRow(ctx context.Context, tx *sql.Tx, scope EditLeaseScope) (l EditLease, boot string, expires int64, err error) {
	l.Scope = scope
	var workspace string
	err = tx.QueryRowContext(ctx, `SELECT workspace_id,actor_id,session_id,generation,boot_id,expires_ns FROM mooring_edit_leases WHERE page_id=?`, scope.ArtifactID).Scan(&workspace, &l.Holder.ActorID, &l.Holder.SessionID, &l.Generation, &boot, &expires)
	if err == nil && workspace != scope.WorkspaceID {
		err = ErrEditLeaseStale
	}
	return
}
func editLeaseLive(l EditLease, boot string, expires int64, currentBoot string, now int64) bool {
	return l.Holder.ActorID != "" && l.Holder.SessionID != "" && boot == currentBoot && now < expires
}
func presentEditLease(l EditLease, expires, now int64) EditLease {
	l.ExpiresAt = time.Now().UTC().Add(time.Duration(expires - now))
	return l
}

// check returns the exact clock snapshot validated against the stored lease.
// Renewal/handoff must use it, rather than resampling a later time as if valid.
func (s *EditLeaseStore) check(ctx context.Context, tx *sql.Tx, l EditLease, intent string) (string, int64, error) {
	if err := s.authorize(ctx, tx, l.Scope, l.Holder, intent); err != nil {
		return "", 0, err
	}
	if l.CoWrite != (EditLeasePrincipal{}) {
		return s.checkCoWrite(ctx, tx, l)
	}
	stored, storedBoot, expires, err := editLeaseRow(ctx, tx, l.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, ErrEditLeaseStale
	}
	if err != nil {
		return "", 0, err
	}
	boot, now, err := s.clock()
	if err != nil {
		return "", 0, err
	}
	if l.Generation < 1 || stored.Generation != l.Generation || stored.Holder != l.Holder || !editLeaseLive(stored, storedBoot, expires, boot, now) {
		return "", 0, ErrEditLeaseStale
	}
	return boot, now, nil
}

// CheckWrite MUST run in the SAME authoritative transaction as native version
// CAS and publication, after engine validation AND again after the final SQL
// publication immediately before commit. Caller must roll back on either error.
// No preflight response, holder label or client-provided deadline substitutes.
func (s *EditLeaseStore) CheckWrite(ctx context.Context, tx *sql.Tx, l EditLease) error {
	if err := s.ready(); err != nil {
		return err
	}
	if tx == nil {
		return ErrInvalid
	}
	if err := ownerFence(ctx, tx); err != nil {
		return err
	}
	if err := editLeaseDurable(ctx, tx); err != nil {
		return err
	}
	_, _, err := s.check(ctx, tx, l, "write")
	return err
}
func (s *EditLeaseStore) install(ctx context.Context, tx *sql.Tx, scope EditLeaseScope, p EditLeasePrincipal, generation int64, boot string, now int64) (EditLease, error) {
	if generation == math.MaxInt64 {
		return EditLease{}, ErrEditLeaseStale
	}
	l := EditLease{Scope: scope, Holder: p, Generation: generation + 1}
	expires := now + int64(s.config.TTL)
	_, err := tx.ExecContext(ctx, `INSERT INTO mooring_edit_leases(page_id,workspace_id,actor_id,session_id,generation,boot_id,expires_ns) VALUES(?,?,?,?,?,?,?) ON CONFLICT(page_id) DO UPDATE SET actor_id=excluded.actor_id,session_id=excluded.session_id,generation=excluded.generation,boot_id=excluded.boot_id,expires_ns=excluded.expires_ns`, scope.ArtifactID, scope.WorkspaceID, p.ActorID, p.SessionID, l.Generation, boot, expires)
	if err == nil {
		_, err = tx.ExecContext(ctx, `DELETE FROM mooring_edit_lease_requests WHERE page_id=?`, scope.ArtifactID)
	}
	return presentEditLease(l, expires, now), err
}
func (s *EditLeaseStore) Acquire(ctx context.Context, scope EditLeaseScope, p EditLeasePrincipal) (EditLease, error) {
	return s.acquire(ctx, scope, p, nil)
}

// AcquireReplacingGone is Acquire that may also take a live lease held by the
// SAME actor in ANOTHER session, but only when gone reports that session
// provably ended (the host knows the session's admission is gone). The same
// person can have two live editors with unsaved work on two machines, so a
// matching actor alone never grants anything. The takeover installs the next
// generation, so every later write, renewal or release of the old session is
// refused as stale. gone runs inside the lease transaction and must not touch
// the database.
func (s *EditLeaseStore) AcquireReplacingGone(ctx context.Context, scope EditLeaseScope, p EditLeasePrincipal, gone func(EditLeasePrincipal) bool) (EditLease, error) {
	return s.acquire(ctx, scope, p, gone)
}

func (s *EditLeaseStore) acquire(ctx context.Context, scope EditLeaseScope, p EditLeasePrincipal, gone func(EditLeasePrincipal) bool) (result EditLease, err error) {
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if e := s.authorize(ctx, tx, scope, p, "acquire"); e != nil {
			return e
		}
		old, oldBoot, expires, e := editLeaseRow(ctx, tx, scope)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		boot, now, err := s.clock()
		if err != nil {
			return err
		}
		if e == nil && editLeaseLive(old, oldBoot, expires, boot, now) {
			if old.Holder != p && !(gone != nil && old.Holder.ActorID == p.ActorID && old.Holder.SessionID != p.SessionID && gone(old.Holder)) {
				return ErrEditLeaseBusy
			}
			if old.Holder != p {
				// The same actor's ended session: the next generation fences it out.
				result, e = s.install(ctx, tx, scope, p, old.Generation, boot, now)
				if e != nil {
					return e
				}
				_, _, e = s.check(ctx, tx, result, "acquire")
				return e
			}
			result = presentEditLease(old, expires, now)
			_, _, e = s.check(ctx, tx, result, "acquire")
			return e
		}
		result, e = s.install(ctx, tx, scope, p, old.Generation, boot, now)
		if e != nil {
			return e
		}
		_, _, e = s.check(ctx, tx, result, "acquire")
		return e
	})
	if err != nil {
		return EditLease{}, err
	}
	return
}

// Renew is called by a live authenticated editor connection, independently of
// typing or tab visibility. A disconnected or revoked session cannot renew.
func (s *EditLeaseStore) Renew(ctx context.Context, l EditLease) (EditLease, error) {
	return s.renew(ctx, l, false)
}

// RenewAgent can reclaim the agent's own expired lease when the generation and
// holder still match and no one has requested handoff. Only the bound agent
// tool path uses it, with the same authorization checks as Renew.
func (s *EditLeaseStore) RenewAgent(ctx context.Context, l EditLease) (EditLease, error) {
	return s.renew(ctx, l, true)
}

func (s *EditLeaseStore) renew(ctx context.Context, l EditLease, reclaimExpired bool) (result EditLease, err error) {
	if l.CoWrite != (EditLeasePrincipal{}) {
		// A co-write grant never renews the person's lease: it is checked again, nothing else.
		err = s.transaction(ctx, func(tx *sql.Tx) error {
			_, _, e := s.check(ctx, tx, l, "renew")
			return e
		})
		if err != nil {
			return EditLease{}, err
		}
		return l, nil
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		_, now, e := s.check(ctx, tx, l, "renew")
		if reclaimExpired && errors.Is(e, ErrEditLeaseStale) {
			now, e = s.revive(ctx, tx, l)
		}
		if e != nil {
			return e
		}
		expires := now + int64(s.config.TTL)
		_, e = tx.ExecContext(ctx, `UPDATE mooring_edit_leases SET expires_ns=? WHERE page_id=?`, expires, l.Scope.ArtifactID)
		result = presentEditLease(l, expires, now)
		if e != nil {
			return e
		}
		_, _, e = s.check(ctx, tx, result, "renew")
		return e
	})
	if err != nil {
		return EditLease{}, err
	}
	return
}

// revive lets RenewAgent take back a lease that only expired: the row still names the same holder and
// generation from this server boot, and no person asked for the document meanwhile. Nothing else
// can have written since, because every write needs the live lease of its generation; a version
// written by the holder itself is checked by the version compare of the next write. A lease taken
// by another editor since answers ErrEditLeaseExpired, anything else stays ErrEditLeaseStale.
func (s *EditLeaseStore) revive(ctx context.Context, tx *sql.Tx, l EditLease) (int64, error) {
	stored, storedBoot, _, err := editLeaseRow(ctx, tx, l.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrEditLeaseStale
	}
	if err != nil {
		return 0, err
	}
	boot, now, err := s.clock()
	if err != nil {
		return 0, err
	}
	switch {
	case l.Generation < 1:
		return 0, ErrEditLeaseStale
	case stored.Generation > l.Generation:
		return 0, ErrEditLeaseExpired
	case stored.Generation != l.Generation || stored.Holder != l.Holder || storedBoot != boot:
		return 0, ErrEditLeaseStale
	}
	var waiting int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM mooring_edit_lease_requests WHERE page_id=?`, l.Scope.ArtifactID).Scan(&waiting); err != nil {
		return 0, err
	}
	if waiting > 0 {
		return 0, ErrEditLeaseExpired
	}
	return now, nil
}

func (s *EditLeaseStore) Release(ctx context.Context, l EditLease) error {
	if l.CoWrite != (EditLeasePrincipal{}) {
		// Releasing a co-write grant leaves the person's lease as it is.
		return s.transaction(ctx, func(tx *sql.Tx) error { return s.authorize(ctx, tx, l.Scope, l.Holder, "release") })
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, _, e := s.check(ctx, tx, l, "release"); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, `UPDATE mooring_edit_leases SET actor_id='',session_id='',expires_ns=0 WHERE page_id=?`, l.Scope.ArtifactID)
		if e == nil {
			_, e = tx.ExecContext(ctx, `DELETE FROM mooring_edit_lease_requests WHERE page_id=?`, l.Scope.ArtifactID)
		}
		if e != nil {
			return e
		}
		return s.authorize(ctx, tx, l.Scope, l.Holder, "release")
	})
}
func (s *EditLeaseStore) RequestHandoff(ctx context.Context, scope EditLeaseScope, p EditLeasePrincipal) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if e := s.authorize(ctx, tx, scope, p, "request"); e != nil {
			return e
		}
		l, storedBoot, expires, e := editLeaseRow(ctx, tx, scope)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrEditLeaseStale
		}
		if e != nil {
			return e
		}
		boot, now, e := s.clock()
		if e != nil {
			return e
		}
		if !editLeaseLive(l, storedBoot, expires, boot, now) || l.Holder == p {
			return ErrEditLeaseStale
		}
		_, e = tx.ExecContext(ctx, `INSERT INTO mooring_edit_lease_requests(page_id,actor_id,session_id,generation) VALUES(?,?,?,?) ON CONFLICT(page_id,actor_id,session_id) DO UPDATE SET generation=excluded.generation`, scope.ArtifactID, p.ActorID, p.SessionID, l.Generation)
		if e != nil {
			return e
		}
		if e = s.authorize(ctx, tx, scope, p, "request"); e != nil {
			return e
		}
		current, currentBoot, currentExpiry, e := editLeaseRow(ctx, tx, scope)
		if e != nil {
			return e
		}
		boot, now, e = s.clock()
		if e != nil {
			return e
		}
		if current.Generation != l.Generation || current.Holder != l.Holder || !editLeaseLive(current, currentBoot, currentExpiry, boot, now) {
			return ErrEditLeaseStale
		}
		return nil
	})
}

// Handoff serializes after any publication and rechecks both participants. The
// host first settles uncertain saves and preserves its local draft, then calls.
func (s *EditLeaseStore) Handoff(ctx context.Context, l EditLease, target EditLeasePrincipal) (result EditLease, err error) {
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if _, _, e := s.check(ctx, tx, l, "handoff"); e != nil {
			return e
		}
		if e := s.authorize(ctx, tx, l.Scope, target, "acquire"); e != nil {
			return e
		}
		var requested int
		e := tx.QueryRowContext(ctx, `SELECT 1 FROM mooring_edit_lease_requests WHERE page_id=? AND actor_id=? AND session_id=? AND generation=?`, l.Scope.ArtifactID, target.ActorID, target.SessionID, l.Generation).Scan(&requested)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrEditLeaseDenied
		}
		if e != nil {
			return e
		}
		// Target authorization may outlive the holder's lease.
		boot, now, e := s.check(ctx, tx, l, "handoff")
		if e != nil {
			return e
		}
		result, e = s.install(ctx, tx, l.Scope, target, l.Generation, boot, now)
		if e != nil {
			return e
		}
		// The old generation has been replaced: recheck its principal authority,
		// then validate the new holder, never check the retired generation again.
		if e = s.authorize(ctx, tx, l.Scope, l.Holder, "handoff"); e != nil {
			return e
		}
		_, _, e = s.check(ctx, tx, result, "acquire")
		return e
	})
	if err != nil {
		return EditLease{}, err
	}
	return
}

// Read rechecks read authority; it neither acquires nor renews a lease. Hosts
// must likewise recheck read rights before every content delivery.
func (s *EditLeaseStore) Read(ctx context.Context, scope EditLeaseScope, p EditLeasePrincipal) (result EditLease, err error) {
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if e := s.authorize(ctx, tx, scope, p, "read"); e != nil {
			return e
		}
		l, storedBoot, expires, e := editLeaseRow(ctx, tx, scope)
		if errors.Is(e, sql.ErrNoRows) {
			result.Scope = scope
			return s.authorize(ctx, tx, scope, p, "read")
		}
		if e != nil {
			return e
		}
		boot, now, e := s.clock()
		if e != nil {
			return e
		}
		if !editLeaseLive(l, storedBoot, expires, boot, now) {
			l.Holder = EditLeasePrincipal{}
			l.ExpiresAt = time.Time{}
			result = l
		} else {
			result = presentEditLease(l, expires, now)
		}
		return s.authorize(ctx, tx, scope, p, "read")
	})
	if err != nil {
		return EditLease{}, err
	}
	return
}

// Revoke invalidates the expected generation in the SAME transaction as the
// host's rights/mandate change. The trusted caller's authority callback must
// authorize the revoke intent. Preserving the generation prevents permission
// restoration from reviving the revoked connection. A stale revocation cannot
// invalidate a later holder. Readers are governed separately by read authority.
func (s *EditLeaseStore) Revoke(ctx context.Context, tx *sql.Tx, scope EditLeaseScope, by EditLeasePrincipal, expectedGeneration int64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if tx == nil || expectedGeneration < 1 {
		return ErrInvalid
	}
	if err := ownerFence(ctx, tx); err != nil {
		return err
	}
	if err := editLeaseDurable(ctx, tx); err != nil {
		return err
	}
	if err := s.authorize(ctx, tx, scope, by, "revoke"); err != nil {
		return err
	}
	l, _, _, err := editLeaseRow(ctx, tx, scope)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrEditLeaseStale
	}
	if err != nil {
		return err
	}
	if l.Generation != expectedGeneration {
		return ErrEditLeaseStale
	}
	if _, err = tx.ExecContext(ctx, `UPDATE mooring_edit_leases SET actor_id='',session_id='',expires_ns=0 WHERE page_id=?`, scope.ArtifactID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM mooring_edit_lease_requests WHERE page_id=?`, scope.ArtifactID)
	if err != nil {
		return err
	}
	return s.authorize(ctx, tx, scope, by, "revoke")
}

// CoWrite grants p a co-write beside the live lease of the person actor:
// the agent whose run that person's own message consented writes while their editor holds the
// Sheet. The person's lease is not changed; the grant names its holder and generation. Another
// holder is ErrEditLeaseBusy; no live lease is ErrEditLeaseStale (acquire normally then).
func (s *EditLeaseStore) CoWrite(ctx context.Context, scope EditLeaseScope, p EditLeasePrincipal, person string) (result EditLease, err error) {
	if person == "" || p.ActorID == person {
		return EditLease{}, ErrInvalid
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if e := s.authorize(ctx, tx, scope, p, "acquire"); e != nil {
			return e
		}
		stored, storedBoot, expires, e := editLeaseRow(ctx, tx, scope)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrEditLeaseStale
		}
		if e != nil {
			return e
		}
		boot, now, e := s.clock()
		if e != nil {
			return e
		}
		if !editLeaseLive(stored, storedBoot, expires, boot, now) {
			return ErrEditLeaseStale
		}
		if stored.Holder.ActorID != person {
			return ErrEditLeaseBusy
		}
		result = presentEditLease(EditLease{Scope: scope, Holder: p, Generation: stored.Generation, CoWrite: stored.Holder}, expires, now)
		return nil
	})
	if err != nil {
		return EditLease{}, err
	}
	return result, nil
}

// checkCoWrite: the person's lease is held still by the grant's person at the grant's generation,
// or nobody holds a live lease. Anyone else is ErrEditLeaseBusy and nothing is written.
func (s *EditLeaseStore) checkCoWrite(ctx context.Context, tx *sql.Tx, l EditLease) (string, int64, error) {
	stored, storedBoot, expires, err := editLeaseRow(ctx, tx, l.Scope)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", 0, err
	}
	boot, now, clockErr := s.clock()
	if clockErr != nil {
		return "", 0, clockErr
	}
	if err == nil && editLeaseLive(stored, storedBoot, expires, boot, now) && (stored.Holder != l.CoWrite || stored.Generation != l.Generation) {
		return "", 0, ErrEditLeaseBusy
	}
	return boot, now, nil
}
