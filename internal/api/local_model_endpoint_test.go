package api

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/encryption"
)

// #955 — the local-model endpoint is resolved from the vault as an
// ENDPOINT_URL credential with precedence: per-agent assigned override →
// workspace default → "" (orchestrator then applies the deprecated env
// fallback).

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestResolveLocalModelEndpoint_Precedence(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	logger := discardLogger()

	const wsID = "ws-lm"
	mustExec(t, db, `INSERT INTO users (id, email) VALUES ('u1', 'u1@ex.com')`)
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?, 'LM', 'lm')`, wsID)

	wsURL := "http://workspace-default:11434/v1"
	enc, err := encryption.Encrypt(wsURL)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by)
		VALUES ('cr-ws-endpoint', ?, 'ollama-ws', ?, 'ENDPOINT_URL', 'OLLAMA', 'ACTIVE', 'u1')`,
		wsID, enc)

	agentOverride := []mcpCredEntry{
		{ID: "cr-agent", EnvVar: "OLLAMA_BASE_URL", Value: "http://agent-override:11434/v1", Type: CredTypeEndpointURL},
	}

	tests := []struct {
		name     string
		assigned []mcpCredEntry
		want     string
	}{
		{"per-agent override wins over workspace default", agentOverride, "http://agent-override:11434/v1"},
		{"workspace default used when no assigned endpoint", nil, wsURL},
		{"non-endpoint assigned creds ignored, falls to workspace", []mcpCredEntry{{Type: "SECRET", Value: "s"}}, wsURL},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveLocalModelEndpoint(context.Background(), db, logger, "", wsID, tc.assigned, nil, creddelivery.ConsumerSidecarProxy)
			if got.BaseURL != tc.want {
				t.Errorf("resolveLocalModelEndpoint.BaseURL = %q, want %q", got.BaseURL, tc.want)
			}
		})
	}
}

func TestResolveLocalModelEndpoint_NoneConfigured(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	logger := discardLogger()

	const wsID = "ws-empty"
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?, 'E', 'e')`, wsID)

	if got := resolveLocalModelEndpoint(context.Background(), db, logger, "", wsID, nil, nil, creddelivery.ConsumerSidecarProxy); got.BaseURL != "" {
		t.Errorf("expected empty (env fallback), got %q", got.BaseURL)
	}
}

func TestResolveLocalModelEndpoint_SkipsMalformedStored(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	logger := discardLogger()

	const wsID = "ws-bad"
	mustExec(t, db, `INSERT INTO users (id, email) VALUES ('u1', 'u1@ex.com')`)
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?, 'B', 'b')`, wsID)

	// A row that somehow stored a non-URL must not reach OpenCode's config.
	enc, err := encryption.Encrypt("not a url")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by)
		VALUES ('cr-bad', ?, 'bad', ?, 'ENDPOINT_URL', 'OLLAMA', 'ACTIVE', 'u1')`,
		wsID, enc)

	if got := resolveLocalModelEndpoint(context.Background(), db, logger, "", wsID, nil, nil, creddelivery.ConsumerSidecarProxy); got.BaseURL != "" {
		t.Errorf("expected malformed stored URL skipped, got %q", got.BaseURL)
	}
}

// decryptEndpointURLForRead echoes an ENDPOINT_URL value on read but never a
// secret type's value.
func TestDecryptEndpointURLForRead(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	logger := discardLogger()

	url := "http://host:11434/v1"
	enc, err := encryption.Encrypt(url)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	if got := decryptEndpointURLForRead(CredTypeEndpointURL, enc, logger); got == nil || *got != url {
		t.Errorf("ENDPOINT_URL should echo %q, got %v", url, got)
	}
	if got := decryptEndpointURLForRead("SECRET", enc, logger); got != nil {
		t.Errorf("SECRET value must never be echoed on read, got %v", *got)
	}
	if got := decryptEndpointURLForRead(CredTypeEndpointURL, "", logger); got != nil {
		t.Errorf("empty value → nil, got %v", *got)
	}
}

// #5045: the workspace-default branch reads the vault directly, so it must
// ask the host gate itself. A host-bound ENDPOINT_URL the crew boundary does
// not satisfy must not reach a run, neither as the base URL nor as the key.
func TestResolveLocalModelEndpoint_WorkspaceDefaultHonoursHostGate(t *testing.T) {
	for _, tc := range hostBoundCases {
		t.Run(tc.name, func(t *testing.T) {
			db, wsID, _ := seedHostBoundRig(t, tc.mode, tc.domains, tc.hosts)
			execOrFatal(t, db, `DELETE FROM agent_credentials`)
			execOrFatal(t, db, `UPDATE credentials SET type = 'ENDPOINT_URL', encrypted_value = ? WHERE id = 'hb-cred'`,
				mustEncrypt(t, `{"baseURL":"https://ep.example.com/v1","apiKey":"sk-endpoint-key"}`))
			got := resolveLocalModelEndpoint(t.Context(), db, discardLogger(), "hb-agent", wsID, nil, nil, creddelivery.ConsumerSidecarProxy)
			if has := got.BaseURL != "" && got.APIKey == "sk-endpoint-key"; has != tc.deliver {
				t.Fatalf("workspace-default endpoint delivered = %v, want %v (%+v)", has, tc.deliver, got)
			}
			if !tc.deliver && (got.BaseURL != "" || got.APIKey != "") {
				t.Fatalf("withheld endpoint leaked: %+v", got)
			}
		})
	}
}
