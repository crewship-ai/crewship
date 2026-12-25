package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/mooring"
	protocol "github.com/crewship-ai/crewship/mooring/protocol/generated/go"
)

func (c *collaborationHTTPConnection) submitOriginal(raw []byte) error {
	if c == nil || c.document == nil || c.document.originals == nil {
		return errCollaborationHTTP
	}
	c.mu.Lock()
	request, valid := c.request, !c.closed && c.used && c.joinedDelivered && c.admission.write
	c.mu.Unlock()
	if !valid || request == nil || c.document.activation.RequireHumanNativePrepare() != nil {
		return errCollaborationHTTP
	}
	ctx, cancel := context.WithTimeout(request.Context(), 5*time.Second)
	defer cancel()
	d := c.document
	group, err := d.originals.capturePublic(ctx, c, raw)
	if err != nil {
		return err
	}
	outer, packet, duplicate, err := d.originals.sendPublicGroup(group)
	if err != nil || duplicate {
		return err
	}
	return c.withOriginalGate(ctx, request.Context(), c.ensureCurrentGate, func(gate mooring.DeliveryGrant) error {
		return d.humans.runHumanOperation(request.Clone(ctx), c.admission.participant, func(bound context.Context) error {
			return d.submissions.withWriter(bound, func(tx *sql.Tx) error {
				if err := d.cell.check(bound, tx); err != nil {
					return err
				}
				permission, err := d.humans.checkCaptured(bound, tx, c.admission, true, 0)
				if err != nil {
					return err
				}
				if err := c.checkOriginalGate(bound, tx, gate, permission); err != nil {
					return err
				}
				return d.cell.runtime.SendParticipantInput(bound, d.activation, protocol.SessionParticipantInput{Type: "session_participant_input", RequestID: outer, ControlProfile: mooring.PrivateSessionProfile, Scope: d.wireScope(), SessionID: protocol.Identifier(d.activation.SessionID()), RuntimeRef: protocol.Identifier(d.cell.runtime.RuntimeRef()), Fence: d.wireFence(), ConnectionRef: protocol.Identifier(c.ref), ParticipantRef: protocol.Identifier(c.admission.participant), GateID: protocol.Identifier(gate.GateID), PermissionVersion: protocol.Counter(gate.PermissionVersion), Message: packet})
			})
		})
	})
}

// The group is sealed once before this point. Only gate selection may repeat.
// Hold deliveryMu through the writer and physical send, never while awaiting Joined.
// A rotation runs on the socket's context: one submission's deadline must not cut
// it off halfway, because a half-finished rotation ends the document for everyone.
func (c *collaborationHTTPConnection) withOriginalGate(ctx, rotation context.Context, ensure func(context.Context) error, send func(mooring.DeliveryGrant) error) error {
	for {
		c.deliveryMu.Lock()
		c.mu.Lock()
		tr := c.transition
		gate := c.joined.gate
		live := !c.closed && !c.tearingDown.Load() && c.used && c.joinedDelivered && c.admission.write
		bound := c.participantBinding != nil && c.joined.delivery != nil && gate.GateID != ""
		c.mu.Unlock()
		if !live || (tr == nil && !bound) {
			c.deliveryMu.Unlock()
			return errCollaborationRecipientDenied
		}
		if tr == nil {
			err := func() error {
				defer c.deliveryMu.Unlock()
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := c.document.ctx.Err(); err != nil {
					return err
				}
				return send(gate)
			}()
			// Only the pre-send SQL check can issue this sentinel. The writer
			// and human operation have both unwound before requalification.
			if err != errOriginalGateObsolete {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := ensure(rotation); err != nil {
				return err
			}
			continue
		}
		c.deliveryMu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.document.ctx.Done():
			return c.document.ctx.Err()
		case <-tr.ready:
			c.mu.Lock()
			err := tr.err
			c.mu.Unlock()
			if err != nil {
				return err
			}
		}
	}
}

var errOriginalGateObsolete = errors.New("original delivery gate needs requalification")

// The writer already holds the original author's current write authorization.
func (c *collaborationHTTPConnection) checkOriginalGate(ctx context.Context, tx *sql.Tx, gate mooring.DeliveryGrant, permission string) error {
	d := c.document
	if gate.OwnerGeneration != d.owner.Generation {
		return errCollaborationRecipientDenied
	}
	tokenHash := sha256.Sum256([]byte(d.owner.Token))
	var boot string
	var expires int64
	var closed bool
	err := tx.QueryRowContext(ctx, `SELECT boot_id,expires_ns,closed FROM mooring_delivery_gates
 WHERE id=? AND page_id=? AND workspace_id=? AND application_id=? AND participant_ref=?
 AND owner_id=? AND owner_generation=? AND owner_token_hash=? AND permission_version=?`,
		gate.GateID, d.key.ArtifactID, d.key.WorkspaceID, d.key.ApplicationID, c.admission.participant,
		d.owner.OwnerID, d.owner.Generation, tokenHash[:], gate.PermissionVersion).Scan(&boot, &expires, &closed)
	if err != nil {
		return err
	}
	current, now, err := d.manager.clock.Now()
	if err != nil || current != boot || now < 0 || c.tearingDown.Load() {
		return errCollaborationRecipientDenied
	}
	if err := d.ctx.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if closed || int64(now) >= expires || gate.PermissionVersion != permission {
		return errOriginalGateObsolete
	}
	return nil
}
