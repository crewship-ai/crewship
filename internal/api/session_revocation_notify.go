package api

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

func (s *notifyingSessionStore) CreateTx(ctx context.Context, tx *sql.Tx, userID, userAgent, ip string, ttl time.Duration) (*sessions.Session, error) {
	store, ok := s.Store.(sessions.TransactionCreator)
	if !ok {
		return nil, errors.New("session store does not support atomic creation")
	}
	return store.CreateTx(ctx, tx, userID, userAgent, ip, ttl)
}

func (s *notifyingSessionStore) RevokeOthersTx(ctx context.Context, tx *sql.Tx, userID, keepID, reason string) ([]string, func(), error) {
	store, ok := s.Store.(sessions.TransactionRevoker)
	if !ok {
		return nil, nil, errors.New("session store does not support atomic revocation")
	}
	ids, notify, err := store.RevokeOthersTx(ctx, tx, userID, keepID, reason)
	if err != nil {
		return nil, nil, err
	}
	return ids, func() {
		if notify != nil {
			notify()
		}
		for _, id := range ids {
			for _, n := range s.notifiers {
				n.NotifySessionRevoked(id)
			}
		}
	}, nil
}

// SessionRevocationNotifier receives an immediate, in-process signal when
// a user session is revoked, so live transports (the WS hub's chat/event
// sockets, the terminal handler's container shells) can tear the
// corresponding connections down in milliseconds instead of waiting for
// their periodic 30s backstop sweep. *ws.Hub and *terminal.Handler both
// implement it.
type SessionRevocationNotifier interface {
	// NotifySessionRevoked is called after a single session (by
	// user_sessions ID) has been successfully revoked.
	NotifySessionRevoked(sessionID string)
	// NotifyUserRevoked is called after ALL of a user's sessions have
	// been revoked at once (password change, forced re-auth).
	NotifyUserRevoked(userID string)
}

// notifyingSessionStore decorates a sessions.Store so that every
// successful Revoke / RevokeAllForUser — wherever it is called from
// (logout, admin revoke, password change, refresh-token-reuse detection,
// forced Google re-auth, and any revoke site added later) — fans out to
// the registered notifiers. Decorating the store is the chokepoint: no
// handler has to remember to notify, and a future revoke call site gets
// the push behaviour for free.
//
// Notification is deliberately post-commit and best-effort: the DB row is
// already flipped when the notifiers run, so a notifier that finds no
// matching live connection is a no-op, and the transports' periodic
// sweeps remain as the backstop for anything that bypasses this store.
type notifyingSessionStore struct {
	sessions.Store
	notifiers []SessionRevocationNotifier
}

// newNotifyingSessionStore wraps inner so successful revocations notify
// every non-nil notifier. Returns inner unchanged when no notifiers are
// supplied.
func newNotifyingSessionStore(inner sessions.Store, notifiers ...SessionRevocationNotifier) sessions.Store {
	live := make([]SessionRevocationNotifier, 0, len(notifiers))
	for _, n := range notifiers {
		if n != nil {
			live = append(live, n)
		}
	}
	if len(live) == 0 {
		return inner
	}
	return &notifyingSessionStore{Store: inner, notifiers: live}
}

func (s *notifyingSessionStore) Revoke(ctx context.Context, id, reason string) error {
	changed := true
	var err error
	if store, ok := s.Store.(interface {
		RevokeWithChange(context.Context, string, string) (bool, error)
	}); ok {
		changed, err = store.RevokeWithChange(ctx, id, reason)
	} else {
		// Custom stores retain their existing success notification contract.
		err = s.Store.Revoke(ctx, id, reason)
	}
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	for _, n := range s.notifiers {
		n.NotifySessionRevoked(id)
	}
	return nil
}

func (s *notifyingSessionStore) RevokeAllForUser(ctx context.Context, userID, reason string) (int64, error) {
	count, err := s.Store.RevokeAllForUser(ctx, userID, reason)
	if err != nil {
		return count, err
	}
	if count == 0 {
		return 0, nil
	}
	for _, n := range s.notifiers {
		n.NotifyUserRevoked(userID)
	}
	return count, nil
}

func (s *notifyingSessionStore) RevokeSessionTx(ctx context.Context, tx *sql.Tx, user, id, reason string) (bool, func(), error) {
	store, ok := s.Store.(sessions.SingleTransactionRevoker)
	if !ok {
		return false, nil, errors.New("session store does not support atomic revocation")
	}
	changed, notify, err := store.RevokeSessionTx(ctx, tx, user, id, reason)
	if err != nil {
		return false, nil, err
	}
	return changed, func() {
		if notify != nil {
			notify()
		}
		if changed {
			for _, n := range s.notifiers {
				n.NotifySessionRevoked(id)
			}
		}
	}, nil
}

// RotateRefreshJtiGrace forwards the refresh reuse grace to the wrapped store,
// which the embedded interface alone would hide from sessions.RotateRefresh.
func (s *notifyingSessionStore) RotateRefreshJtiGrace(ctx context.Context, sessionID, expectedJti, newJti, client string) (sessions.RotateOutcome, error) {
	return sessions.RotateRefresh(ctx, s.Store, sessionID, expectedJti, newJti, client)
}
