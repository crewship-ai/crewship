package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// credentialDeliveryV2 is credentials.delivery_v2 for the routine vault
// resolver. The pipeline package cannot see the server config, so the API
// router sets it once at startup (api.applyCredentialsConfig).
var credentialDeliveryV2 atomic.Bool

// SetCredentialDeliveryV2 arms (or disarms) enforcement of every
// creddelivery refusal for routine credentials. SEALED and handle_only
// refusals are enforced either way.
func SetCredentialDeliveryV2(on bool) { credentialDeliveryV2.Store(on) }

// CredentialDeliveryV2 reports the current setting.
func CredentialDeliveryV2() bool { return credentialDeliveryV2.Load() }

type vaultCredentialMeta struct {
	id, name, credType, provider, sensitivity, agentDelivery string
	handleOnly                                               bool
}

// decidePipelineDelivery runs creddelivery.Decide for a routine credential
// before it is decrypted. A step with a real target host (http step) sends the
// value from the server to that host: server-side use. Anything else (secret
// templates in code/script/notify steps) hands the value to routine code.
//
// A refusal that is not yet enforced (delivery_v2 off) is logged and the
// value is delivered as before. The error names the credential, never its
// value.
func decidePipelineDelivery(ctx context.Context, m vaultCredentialMeta) error {
	consumer := creddelivery.ConsumerPipeline
	if _, ok := credentialTargetFrom(ctx); ok {
		consumer = creddelivery.ConsumerServer
	}
	d := creddelivery.Decide(creddelivery.Input{
		CredentialID:      m.id,
		Type:              m.credType,
		Provider:          m.provider,
		Sensitivity:       m.sensitivity,
		HandleOnly:        m.handleOnly,
		Part:              creddelivery.PartValue,
		Consumer:          consumer,
		Purpose:           "routine_step",
		ExceptionApproved: m.agentDelivery == "exception",
	})
	if d.Allow {
		return nil
	}
	v2 := credentialDeliveryV2.Load()
	if !d.Enforced(v2) {
		slog.Default().Warn("credential delivery would be refused under credentials.delivery_v2; delivered for compatibility",
			"credential_id", m.id, "consumer", string(consumer), "reason", d.Reason)
		return nil
	}
	return fmt.Errorf("credential delivery refused: %q (%s) to %s: %s", m.name, m.id, consumer, d.Reason)
}
