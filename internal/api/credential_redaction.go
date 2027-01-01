package api

import (
	"context"
	"database/sql"

	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// CredentialsForRedaction opens the credentials delivered to agentID so that
// output recovered after a restart can be scrubbed of their values. Never hand
// them to a run: no delivery gate has decided on them. A handle-only value never
// reached the agent and stays closed. A value that cannot be opened is left out;
// the capture had already redacted it where it was whole.
func CredentialsForRedaction(ctx context.Context, db *sql.DB, agentID string) ([]orchestrator.Credential, error) {
	delivered, _, err := loadDeliveredCredentials(ctx, db, agentID)
	if err != nil {
		return nil, err
	}
	out := make([]orchestrator.Credential, 0, len(delivered))
	for _, d := range delivered {
		if d.HandleOnly {
			continue
		}
		c := d.orchestratorCredential()
		if value, err := encryption.Decrypt(d.EncryptedValue); err == nil {
			c.PlainValue = value
			// An endpoint object holds the key and the headers inside.
			if token, _, headers, err := providerEndpointFromValue(d.Provider, value); err == nil {
				c.PlainValue, c.Headers = token, headers
			}
		}
		if fields, err := decryptDeliveredFields(d, encryption.Decrypt); err == nil {
			for _, f := range fields {
				c.Fields = append(c.Fields, orchestrator.CredentialField{Key: f.Key, EnvVar: f.EnvVar, Value: f.Value, IsSecret: f.IsSecret})
			}
		}
		out = append(out, c)
	}
	return out, nil
}
