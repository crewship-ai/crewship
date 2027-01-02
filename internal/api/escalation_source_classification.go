package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/journal"
)

// credentialOriginInput is the verified run a credential request comes from.
type credentialOriginInput struct{ agentID, runID string }

type sourceClassificationContext struct{ context.Context }

func (sourceClassificationContext) Value(any) any { return nil }

// Only validated direct-human TEXT sources acquire durable classification. The
// existing source row remains authoritative; this marker prevents an absent
// ephemeral source from making retained projections legacy-public after restore.
//
// A routine step's escalation records its step effect in the same transaction
// as the row (#5332); response is what the handler will answer.
func (h *QueryHandler) insertEscalationSource(ctx context.Context, workspace, id string, classified bool, credential *credentialOriginInput, response any, query string, args []any) error {
	stepEffect := routineStepEffectFrom(ctx) != nil
	if !classified && !stepEffect && credential == nil {
		_, err := h.db.ExecContext(ctx, query, args...)
		return err
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, query, args...); err != nil {
		return err
	}
	if credential != nil {
		if err = recordCredentialRequestOrigin(ctx, tx, originEscalation, id, workspace, credential.agentID, credential.runID); err != nil {
			return err
		}
	}
	if err = recordRoutineStepEffectTx(ctx, tx, http.StatusCreated, response); err != nil {
		return err
	}
	if !classified {
		return tx.Commit()
	}
	appendTx := journal.AppendTx
	_, unconfigured := h.journal.(noopEmitter)
	if h.journal != nil && !unconfigured {
		writer, ok := h.journal.(journal.TransactionEmitter)
		if !ok {
			return errors.New("source classification journal cannot write atomically")
		}
		appendTx = writer.AppendTx
	}
	notify, err := appendTx(sourceClassificationContext{ctx}, tx, journal.Entry{WorkspaceID: workspace, Type: journal.EntryEscalationSourceClassified, ActorType: journal.ActorSystem, Summary: "Private question source classified", Payload: map[string]any{}, Refs: map[string]any{"escalation_id": id}})
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if notify != nil {
		notify()
	}
	return nil
}
