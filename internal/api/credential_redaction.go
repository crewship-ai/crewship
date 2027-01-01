package api

import (
	"context"
	"database/sql"

	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// CredentialsForRedaction opens every credential that agentID of workspaceID can
// get now, so that output recovered after a restart can be scrubbed of their
// values. Never hand them to a run: no delivery gate has decided on them. A
// value that cannot be opened is left out. Whether the rest is enough for a
// given run, orchestrator.RunSecretProof decides.
func CredentialsForRedaction(ctx context.Context, db *sql.DB, workspaceID, agentID string) ([]orchestrator.Credential, error) {
	var member bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND workspace_id=?)`, agentID, workspaceID).Scan(&member); err != nil {
		return nil, err
	}
	if workspaceID == "" || !member {
		return nil, nil // nothing is known, so a run with secrets stays withheld
	}
	own, err := workspaceCredentialIDs(ctx, db, workspaceID)
	if err != nil {
		return nil, err
	}
	delivered, _, err := loadDeliveredCredentials(ctx, db, agentID)
	if err != nil {
		return nil, err
	}
	out := make([]orchestrator.Credential, 0, len(delivered))
	for _, d := range delivered {
		// A handle-only value never reached the agent.
		if d.HandleOnly || !own[d.ID] {
			continue
		}
		c := d.orchestratorCredential()
		if value, err := encryption.Decrypt(d.EncryptedValue); err == nil {
			c.PlainValue = value
			// An endpoint object holds the key and the headers inside.
			if token, baseURL, headers, err := providerEndpointFromValue(d.Provider, value); err == nil {
				c.PlainValue, c.Headers = token, headers
				c.GraceToken = deliveredGraceToken(d, baseURL, encryption.Decrypt)
			}
			if d.Type == CredTypeEndpointURL {
				out = appendEndpointSecrets(out, value)
			}
		}
		if fields, err := decryptDeliveredFields(d, encryption.Decrypt); err == nil {
			for _, f := range fields {
				c.Fields = append(c.Fields, orchestrator.CredentialField{Key: f.Key, EnvVar: f.EnvVar, Value: f.Value, IsSecret: f.IsSecret})
			}
		}
		out = append(out, c)
	}
	return appendWorkspaceEndpointSecrets(ctx, db, out, workspaceID, agentID)
}

func workspaceCredentialIDs(ctx context.Context, db *sql.DB, workspaceID string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT id FROM credentials WHERE workspace_id=?`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// appendWorkspaceEndpointSecrets adds the local-model endpoints that reach the
// agent without an assignment (resolveLocalModelEndpoint).
func appendWorkspaceEndpointSecrets(ctx context.Context, db *sql.DB, out []orchestrator.Credential, workspaceID, agentID string) ([]orchestrator.Credential, error) {
	rows, err := db.QueryContext(ctx, `SELECT c.encrypted_value FROM credentials c WHERE `+workspaceDefaultEndpointWhere, workspaceDefaultEndpointArgs(workspaceID, agentID)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var envelope string
		if err := rows.Scan(&envelope); err != nil {
			return nil, err
		}
		if value, err := encryption.Decrypt(envelope); err == nil {
			out = appendEndpointSecrets(out, value)
		}
	}
	return out, rows.Err()
}

func appendEndpointSecrets(out []orchestrator.Credential, value string) []orchestrator.Credential {
	if ep, ok := endpointFromValue(value); ok {
		out = append(out, orchestrator.Credential{PlainValue: ep.APIKey, Headers: ep.Headers})
	}
	return out
}
