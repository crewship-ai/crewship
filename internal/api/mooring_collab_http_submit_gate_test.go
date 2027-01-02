package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/mooring"
)

// Done is evaluated when the submitter starts waiting for Joined.
type originalGateWait struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (w *originalGateWait) Done() <-chan struct{} {
	w.once.Do(func() { close(w.waiting) })
	return w.Context.Done()
}

func TestMooringOriginalGateDuringCapture(t *testing.T) {
	for _, mode := range []string{"rotated", "denied", "closed", "teardown", "read only", "cancelled", "writer denied"} {
		t.Run(mode, func(t *testing.T) {
			c, _, _ := gateWatchFixture(t, 1, false)
			c.document.ctx = t.Context()
			c.admission.write = true
			c.used = true
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			wait := &originalGateWait{Context: ctx, waiting: make(chan struct{})}
			// A Leave overtook capture. The old gate is still in the connection
			// while the new ticket is in flight, but it cannot accept this group.
			tr := &collaborationGateTransition{ready: make(chan struct{})}
			c.transition, c.participantBinding = tr, nil
			var writes []string
			send := func(g mooring.DeliveryGrant) error {
				if mode == "writer denied" {
					return errCollaborationAuthorChanged
				}
				writes = append(writes, g.GateID)
				return nil
			}
			result := make(chan error, 1)
			go func() { result <- c.withOriginalGate(wait, ctx, c.ensureCurrentGate, send) }()
			select {
			case err := <-result:
				t.Fatalf("sent before Joined: %v, gates=%v", err, writes)
			case <-wait.waiting:
			case <-ctx.Done():
				t.Fatal("submit never reached Joined barrier")
			}
			if !c.deliveryMu.TryLock() {
				t.Fatal("waiting with deliveryMu held")
			}
			if !c.mu.TryLock() {
				t.Fatal("waiting with socket lock held")
			}
			c.joined.gate.GateID = "new"
			c.participantBinding = &mooring.SessionParticipantBinding{}
			c.transition = nil
			switch mode {
			case "denied":
				tr.err = errCollaborationRecipientDenied
			case "teardown":
				c.beginSocketTeardown()
			case "read only":
				c.admission.write = false
			case "closed":
				c.beginSocketTeardown()
				c.closed = true
			case "cancelled":
				cancel()
			}
			close(tr.ready)
			c.mu.Unlock()
			c.deliveryMu.Unlock()
			err := <-result
			if mode == "rotated" {
				if err != nil {
					t.Fatal(err)
				}
				if len(writes) != 1 || writes[0] != "new" {
					t.Fatal(writes)
				}
			} else {
				want := errCollaborationRecipientDenied
				if mode == "cancelled" {
					want = context.Canceled
				}
				if mode == "writer denied" {
					want = errCollaborationAuthorChanged
				}
				if !errors.Is(err, want) || len(writes) != 0 {
					t.Fatalf("err=%v writes=%v", err, writes)
				}
			}
		})
	}
}

func TestMooringOriginalGateSerializesSendWithRotation(t *testing.T) {
	c, _, _ := gateWatchFixture(t, 1, false)
	c.document.ctx = t.Context()
	c.used, c.admission.write = true, true
	c.joined.gate.GateID = "new"
	calls := 0
	err := c.withOriginalGate(t.Context(), t.Context(), c.ensureCurrentGate, func(g mooring.DeliveryGrant) error {
		calls++
		if g.GateID != "new" || c.deliveryMu.TryLock() {
			t.Fatal("send was not bound to the current gate under deliveryMu")
		}
		if !c.mu.TryLock() {
			t.Fatal("socket lock held during send")
		}
		c.mu.Unlock()
		return nil
	})
	if err != nil || calls != 1 || !c.deliveryMu.TryLock() {
		t.Fatal(err, calls)
	}
	c.deliveryMu.Unlock()
}

func TestMooringOriginalGateWriterChecks(t *testing.T) {
	c, clock, db := gateWatchFixture(t, 101, false)
	d := c.document
	d.ctx = t.Context()
	c.admission.participant = "writer"
	d.owner.OwnerID, d.owner.Generation, d.owner.Token = "owner", 1, "token"
	g := mooring.DeliveryGrant{GateID: "gate", OwnerGeneration: 1, PermissionVersion: "1"}
	for _, column := range []string{"participant_ref TEXT", "owner_id TEXT", "owner_generation INTEGER", "owner_token_hash BLOB", "permission_version TEXT"} {
		if _, err := db.Exec("ALTER TABLE mooring_delivery_gates ADD COLUMN " + column); err != nil {
			t.Fatal(err)
		}
	}
	hash := sha256.Sum256([]byte(d.owner.Token))
	if _, err := db.Exec("UPDATE mooring_delivery_gates SET participant_ref='writer',owner_id='owner',owner_generation=1,owner_token_hash=?,permission_version='1'", hash[:]); err != nil {
		t.Fatal(err)
	}
	c.used, c.admission.write = true, true
	for _, mode := range []string{"expired", "revision", "closed", "denied", "send error", "wrong boot", "wrong owner", "missing", "teardown"} {
		t.Run(mode, func(t *testing.T) {
			c.joined.gate = g
			clock.now, clock.boot = 100, "boot"
			permission := "1"
			closed := mode == "closed"
			if _, err := db.Exec("UPDATE mooring_delivery_gates SET id='gate',permission_version='1',closed=?", closed); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "expired":
				clock.now = 101
			case "revision":
				permission = "2"
			case "wrong boot":
				clock.boot = "other"
			case "wrong owner":
				c.joined.gate.OwnerGeneration++
			case "missing":
				c.joined.gate.GateID = "unknown"
			}
			rotations, writes := 0, 0
			ensure := func(ctx context.Context) error {
				rotations++
				if rotations > 1 || !c.deliveryMu.TryLock() || db.Stats().InUse != 0 {
					t.Fatal("rotation blocked or repeated")
				}
				defer c.deliveryMu.Unlock()
				if _, err := db.ExecContext(ctx, "UPDATE mooring_delivery_gates SET id='new',expires_ns=200,permission_version=?,closed=0", permission); err != nil {
					return err
				}
				c.joined.gate.GateID, c.joined.gate.PermissionVersion = "new", permission
				return nil
			}
			sendErr := errors.New("send failed")
			err := c.withOriginalGate(t.Context(), t.Context(), ensure, func(gate mooring.DeliveryGrant) error {
				tx, err := db.Begin()
				if err != nil {
					return err
				}
				defer tx.Rollback()
				if mode == "denied" {
					return errCollaborationAuthorChanged
				}
				if mode == "teardown" {
					c.beginSocketTeardown()
				}
				if err := c.checkOriginalGate(t.Context(), tx, gate, permission); err != nil {
					return err
				}
				writes++
				if mode == "send error" {
					return sendErr
				}
				if gate.GateID != "new" {
					t.Fatal("stale send")
				}
				return nil
			})
			want, moves, sends := errCollaborationRecipientDenied, 0, 0
			switch mode {
			case "expired", "revision", "closed":
				want, moves, sends = nil, 1, 1
			case "denied":
				want = errCollaborationAuthorChanged
			case "send error":
				want, sends = sendErr, 1
			case "missing":
				want = sql.ErrNoRows
			}
			if err != want || rotations != moves || writes != sends {
				t.Fatalf("err=%v rotations=%d writes=%d", err, rotations, writes)
			}
		})
	}
}

// The submission's deadline may pass while a rotation is running. Cancelling the
// rotation then would end the document for every participant.
func TestMooringOriginalGateRotationOutlivesSubmission(t *testing.T) {
	c, _, _ := gateWatchFixture(t, 1, false)
	c.document.ctx = t.Context()
	c.used, c.admission.write = true, true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rotations, sends := 0, 0
	err := c.withOriginalGate(ctx, t.Context(), func(rotation context.Context) error {
		rotations++
		cancel()
		if err := rotation.Err(); err != nil {
			t.Fatalf("rotation cancelled with its submission: %v", err)
		}
		return nil
	}, func(mooring.DeliveryGrant) error {
		sends++
		return errOriginalGateObsolete
	})
	if !errors.Is(err, context.Canceled) || rotations != 1 || sends != 1 {
		t.Fatalf("err=%v rotations=%d sends=%d", err, rotations, sends)
	}
	if c.document.ctx.Err() != nil || !c.deliveryMu.TryLock() {
		t.Fatal("an expired submission affected the shared document")
	}
	c.deliveryMu.Unlock()
}
