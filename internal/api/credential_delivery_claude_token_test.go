package api

// Owner decision D6: a Claude subscription setup-token (the value that goes to
// CLAUDE_CODE_OAUTH_TOKEN) is a long-lived token the agent process receives.
// It is no longer a system exception:
//   - SEALED: never delivered, with delivery_v2 on and off; the run fails
//     before decryption, naming the credential;
//   - not SEALED: needs an admin exception with delivery_v2 on; with it off
//     the value is delivered and the would-be refusal is audited as a warning.
// Codex and Gemini logins keep the system exception.
//
// The run resolve and the chat resolve are both checked (runResolvers), with
// decryption observed (decryptSpy): a refused token is never opened.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// claudeTokenShape is one way a Claude setup-token is stored.
type claudeTokenShape struct {
	name, credType, provider, mode string
}

var claudeTokenShapes = []claudeTokenShape{
	{"provider_login", "PROVIDER_LOGIN", "ANTHROPIC", "subscription"},
	{"provider_login_no_mode", "PROVIDER_LOGIN", "ANTHROPIC", ""},
	{"ai_cli_token", "AI_CLI_TOKEN", "ANTHROPIC", ""},
}

// seedLoginCredential seeds a run credential and, for a provider login, its
// cleartext mode part.
func seedLoginCredential(t *testing.T, h *InternalHandler, wsID, agentID, id, name, envVar, credType, provider, mode, sensitivity, agentDelivery string) {
	t.Helper()
	seedRunCredential(t, h, wsID, agentID, id, name, envVar, credType, provider, sensitivity, false, agentDelivery)
	if mode != "" {
		execOrFatal(t, h.db, `INSERT INTO credential_fields (credential_id, key, value, encrypted_value, is_secret, ordinal)
			VALUES (?, 'mode', ?, NULL, 0, 0)`, id, mode)
	}
}

func TestClaudeSetupToken_SealedRefusedWithFlagOnAndOff(t *testing.T) {
	for name, resolve := range runResolvers {
		for _, shape := range claudeTokenShapes {
			for _, v2 := range []bool{false, true} {
				t.Run(name+"/"+shape.name+"/v2="+map[bool]string{false: "off", true: "on"}[v2], func(t *testing.T) {
					h, wsID, _, agentID := covCfg2Rig(t)
					h.SetCredentialDeliveryV2(v2)
					// A stored exception does not help a SEALED token.
					seedLoginCredential(t, h, wsID, agentID, "cr-claude", "claude-max-seat", "CLAUDE_LOGIN",
						shape.credType, shape.provider, shape.mode, "SEALED", credAgentDeliveryException)
					spy := spyDecrypts(t)
					rr := resolve(t, h, wsID, agentID)
					body := rr.Body.String()
					assertRunRefused(t, rr.Code, body, "claude-max-seat")
					if !strings.Contains(body, "a sealed long-lived Claude token cannot be given to the agent process") {
						t.Errorf("refusal does not say why: %s", body)
					}
					assertNotOpened(t, spy, h.db, "cr-claude")
					rows := deliveryAuditRows(t, h.db, "cr-claude")
					if len(rows) == 0 || rows[0]["outcome"] != "refused" || rows[0]["reason"] != creddelivery.ReasonSealedLongLivedToken {
						t.Errorf("audit = %v, want refused/%s", rows, creddelivery.ReasonSealedLongLivedToken)
					}
				})
			}
		}
	}
}

func TestClaudeSetupToken_UnsealedNeedsExceptionWithFlagOn(t *testing.T) {
	for name, resolve := range runResolvers {
		for _, shape := range claudeTokenShapes {
			t.Run(name+"/"+shape.name+"/no exception", func(t *testing.T) {
				h, wsID, _, agentID := covCfg2Rig(t)
				h.SetCredentialDeliveryV2(true)
				seedLoginCredential(t, h, wsID, agentID, "cr-claude", "claude-max-seat", "CLAUDE_LOGIN",
					shape.credType, shape.provider, shape.mode, "", "")
				spy := spyDecrypts(t)
				rr := resolve(t, h, wsID, agentID)
				body := rr.Body.String()
				assertRunRefused(t, rr.Code, body, "claude-max-seat")
				if !strings.Contains(body, creddelivery.ReasonLongLivedTokenNoException) {
					t.Errorf("refusal does not carry the reason: %s", body)
				}
				assertNotOpened(t, spy, h.db, "cr-claude")
			})
			t.Run(name+"/"+shape.name+"/with exception", func(t *testing.T) {
				h, wsID, _, agentID := covCfg2Rig(t)
				h.SetCredentialDeliveryV2(true)
				seedLoginCredential(t, h, wsID, agentID, "cr-claude", "claude-max-seat", "CLAUDE_LOGIN",
					shape.credType, shape.provider, shape.mode, "", credAgentDeliveryException)
				spy := spyDecrypts(t)
				rr := resolve(t, h, wsID, agentID)
				if rr.Code != http.StatusOK {
					t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
				}
				assertOpened(t, spy, h.db, "cr-claude")
				rows := deliveryAuditRows(t, h.db, "cr-claude")
				if len(rows) == 0 || rows[0]["outcome"] != "exception" || rows[0]["reason"] != creddelivery.ReasonLongLivedTokenException {
					t.Errorf("audit = %v, want exception/%s", rows, creddelivery.ReasonLongLivedTokenException)
				}
			})
		}
	}
}

func TestClaudeSetupToken_UnsealedWarnsWithFlagOff(t *testing.T) {
	for name, resolve := range runResolvers {
		for _, shape := range claudeTokenShapes {
			t.Run(name+"/"+shape.name, func(t *testing.T) {
				h, wsID, _, agentID := covCfg2Rig(t)
				h.SetCredentialDeliveryV2(false)
				seedLoginCredential(t, h, wsID, agentID, "cr-claude", "claude-max-seat", "CLAUDE_LOGIN",
					shape.credType, shape.provider, shape.mode, "", "")
				spy := spyDecrypts(t)
				rr := resolve(t, h, wsID, agentID)
				if rr.Code != http.StatusOK {
					t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
				}
				assertOpened(t, spy, h.db, "cr-claude")
				rows := deliveryAuditRows(t, h.db, "cr-claude")
				if len(rows) == 0 || rows[0]["outcome"] != "warned" || rows[0]["reason"] != creddelivery.ReasonLongLivedTokenNoException {
					t.Errorf("audit = %v, want warned/%s", rows, creddelivery.ReasonLongLivedTokenNoException)
				}
			})
		}
	}
}

// Codex and Gemini logins, and an Anthropic metered key stored as a provider
// login, keep their behaviour: delivered, SEALED or not, flag on or off. The
// Codex and Gemini logins are the system exception (their login file, M-03);
// the api_key login is a metered key the sidecar holds for Claude Code, like
// an API_KEY, so it is PROTECTED and needs no exception at all.
func TestClaudeSetupToken_OtherLoginsUnchanged(t *testing.T) {
	others := []claudeTokenShape{
		{"codex_provider_login", "PROVIDER_LOGIN", "OPENAI", "subscription"},
		{"gemini_provider_login", "PROVIDER_LOGIN", "GOOGLE", "subscription"},
		{"codex_cli_token", "AI_CLI_TOKEN", "OPENAI", ""},
		{"gemini_cli_token", "AI_CLI_TOKEN", "GOOGLE", ""},
		{"anthropic_api_key_login", "PROVIDER_LOGIN", "ANTHROPIC", "api_key"},
	}
	for _, shape := range others {
		for _, sensitivity := range []string{"", "SEALED"} {
			for _, v2 := range []bool{false, true} {
				t.Run(shape.name+"/"+sensitivity+"/v2="+map[bool]string{false: "off", true: "on"}[v2], func(t *testing.T) {
					h, wsID, _, agentID := covCfg2Rig(t)
					h.SetCredentialDeliveryV2(v2)
					seedLoginCredential(t, h, wsID, agentID, "cr-login", "seat", "SEAT_LOGIN",
						shape.credType, shape.provider, shape.mode, sensitivity, "")
					spy := spyDecrypts(t)
					rr := covCfg2Resolve(t, h, agentID)
					if rr.Code != http.StatusOK {
						t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
					}
					assertOpened(t, spy, h.db, "cr-login")
					rows := deliveryAuditRows(t, h.db, "cr-login")
					if shape.mode == "api_key" {
						// PROTECTED (sidecar): no exception, no warning, no row.
						if len(rows) != 0 {
							t.Errorf("audit = %v, want none: an api_key login is held by the sidecar", rows)
						}
						return
					}
					if len(rows) == 0 {
						t.Errorf("no audit row, want exception/%s", creddelivery.ReasonProviderLogin)
					}
					for _, row := range rows {
						if row["outcome"] != "exception" || row["reason"] != creddelivery.ReasonProviderLogin {
							t.Errorf("audit row %v, want exception/%s only", row, creddelivery.ReasonProviderLogin)
						}
					}
				})
			}
		}
	}
}
