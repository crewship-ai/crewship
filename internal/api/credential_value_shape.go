package api

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// The value-shape marker (credentials.value_shape, security review 3
// finding 2).
//
// The orchestrator writes a value shaped like a Claude subscription setup-token
// (sk-ant-oat…) to CLAUDE_CODE_OAUTH_TOKEN in the agent env whatever the row's
// type says, so an "API key" holding one is the same long-lived token D6 is
// about. This tier decides delivery before it decrypts, so the shape is kept as
// cleartext metadata next to the row and fed to Decide (Input.ValueShape), to
// the run's consumer classification (agentRunConsumerByCredential) and to the
// mode view, which then all agree with what the orchestrator's write gate
// decides from the value itself.
//
// The marker is NULL until classified and the database resets it to NULL when
// the value, type or provider changes (migration credential_value_shape), so
// no write path has to maintain it. It is classified off the delivery path, so
// a refused credential is still never opened to deliver it (M-01):
//
//   - the mode view (ensureCredentialValueShapes) and the server's startup
//     backfill classify unclassified rows in-process; nothing but the marker
//     leaves;
//   - a run's resolve, after the gate allowed a row and opened its value,
//     re-decides it if the value's shape says more than the marker did and
//     records the marker (allowOpenedValue).
//
// An unclassified row is therefore decided by its metadata before decryption,
// and by its shape right after, before anything is delivered; the
// orchestrator's write gate decides from the value again.

// valueShapeColumn selects the marker for credentials aliased as c; NULL (not
// yet classified) reads as nothing special, which is why the loaders run
// ensureCredentialValueShapes first.
const valueShapeColumn = `COALESCE(c.value_shape, '')`

// valueShapeClassified reports whether a value of this type is classified by
// shape: every type, because any value an agent-side consumer (the agent env,
// /secrets, Keeper) can receive may be a Claude setup-token, and D6 is about
// the token, not the type it was stored as (security review 4, finding 5).
// A SECRET or GENERIC_SECRET used to stay unclassified, so Keeper and the mode
// view never saw one holding a setup-token.
func valueShapeClassified(credType string) bool {
	return credType != ""
}

// valueShapeOfStored is the shape of a decrypted stored value: for a provider
// whose endpoint lives in the value (OPENAI_COMPAT), of the token the
// orchestrator receives, as the run's resolve projects it.
func valueShapeOfStored(provider, plain string) string {
	if providerNeedsEndpointValue(provider) {
		if token, _, _, err := providerEndpointFromValue(provider, plain); err == nil {
			plain = token
		}
	}
	return creddelivery.ValueShapeOf(plain)
}

// ensureCredentialValueShapes classifies every credential whose marker is NULL
// (ids narrows the set; nil means all). Rows of a type whose shape does not
// matter get ” without being opened. A value that does not open is left NULL
// and retried next time. Best-effort per row; the error is only a query
// failure.
func ensureCredentialValueShapes(ctx context.Context, db *sql.DB, ids []string) error {
	if db == nil {
		return nil
	}
	q := `SELECT c.id, COALESCE(c.type,''), COALESCE(c.provider,''), COALESCE(c.encrypted_value,'') FROM credentials c WHERE c.value_shape IS NULL`
	var args []any
	if ids != nil {
		if len(ids) == 0 {
			return nil
		}
		q += ` AND c.id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + `)`
		for _, id := range ids {
			args = append(args, id)
		}
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("query unclassified credential values: %w", err)
	}
	type pending struct{ id, typ, provider, enc string }
	var todo []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.typ, &p.provider, &p.enc); err != nil {
			rows.Close()
			return fmt.Errorf("scan unclassified credential value: %w", err)
		}
		todo = append(todo, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, p := range todo {
		shape := ""
		if valueShapeClassified(p.typ) && p.enc != "" {
			plain, err := decryptCredential(p.enc)
			if err != nil {
				continue
			}
			shape = valueShapeOfStored(p.provider, plain)
		}
		// Only if the value is still the one classified: a concurrent rotation
		// leaves the row NULL for the next pass.
		if _, err := db.ExecContext(ctx, `UPDATE credentials SET value_shape = ? WHERE id = ? AND value_shape IS NULL AND COALESCE(encrypted_value,'') = ?`,
			shape, p.id, p.enc); err != nil {
			return fmt.Errorf("store credential value shape: %w", err)
		}
	}
	return nil
}

// claudeSetupTokenShaped reports whether a row of this type and marker is a
// Claude setup-token by shape only: its type is not a login (a login is
// classified by type and mode) and its value looks like one.
//
// Only a sidecar-held type changes consumer by it (the sidecar would otherwise
// keep it); every other type reaches the agent anyway, and Decide applies D6 to
// it through Input.ValueShape.
func claudeSetupTokenShaped(credType, valueShape string) bool {
	return valueShape == creddelivery.ValueShapeClaudeSetupToken && orchestrator.SidecarHeldType(credType)
}

// allowOpenedValue re-decides a row the gate allowed, once its value is open,
// when the value's shape says more than the row's marker did (unclassified or
// stale): a Claude setup-token is decided as what the orchestrator makes of it
// (agent env, D6). It records the marker for the mode view. Server-side uses
// (a consumer override) never reach the agent and are not re-decided.
func (g *credDeliveryGate) allowOpenedValue(ctx context.Context, d deliveredCredential, consumer creddelivery.Consumer, plain string) bool {
	return g.allowOpenedMeta(ctx, d.deliveryMeta(), d.EncryptedValue, consumer, plain)
}

// allowOpenedMeta is allowOpenedValue for any delivery path that opened one
// credential's value: the main resolve, the peer-query and delegation
// hand-overs, Keeper and the workspace local-model endpoint (security review
// 4, finding 6). encrypted is the ciphertext the value came from, used to
// record the marker only while the row still holds it; "" records nothing.
// A false return is a refusal recorded on the gate like any other.
func (g *credDeliveryGate) allowOpenedMeta(ctx context.Context, meta credDeliveryMeta, encrypted string, consumer creddelivery.Consumer, plain string) bool {
	if g == nil || !valueShapeClassified(meta.Type) {
		return true
	}
	shape := valueShapeOfStored(meta.Provider, plain)
	if shape == meta.ValueShape {
		return true
	}
	if g.db != nil && encrypted != "" {
		if _, err := g.db.ExecContext(ctx, `UPDATE credentials SET value_shape = ? WHERE id = ? AND value_shape IS NULL AND COALESCE(encrypted_value,'') = ?`,
			shape, meta.ID, encrypted); err != nil && g.logger != nil {
			g.logger.Warn("store credential value shape", "credential_id", meta.ID, "error", err)
		}
	}
	if g.consumerOverride != "" {
		return true
	}
	meta.ValueShape = shape
	if claudeSetupTokenShaped(meta.Type, shape) && consumer == creddelivery.ConsumerSidecarProxy {
		consumer = creddelivery.ConsumerAgentEnv
	}
	return g.allowDelivery(ctx, meta, creddelivery.PartValue, consumer)
}

// ClassifyCredentialValueShapes classifies every unclassified row at server
// start, off any delivery path. Best-effort: a failure leaves rows for the
// per-run recheck and the mode view.
func (r *Router) ClassifyCredentialValueShapes(ctx context.Context) {
	if err := ensureCredentialValueShapes(ctx, r.db, nil); err != nil && ctx.Err() == nil {
		r.logger.Warn("classify credential value shapes", "error", err)
	}
}
