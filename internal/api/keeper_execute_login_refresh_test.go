package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// Security review 2, finding 9: Keeper never hands a SEALED subscription login,
// nor a login value carrying its refresh token, to a command in the agent's
// container. Synthetic values only.

func assertKeeperRefused(t *testing.T, code int, body string, ctr *mockContainerExec, reason string) {
	t.Helper()
	if code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", code, body)
	}
	if !strings.Contains(body, reason) {
		t.Errorf("body = %s, want reason %s", body, reason)
	}
	if len(ctr.lastExecEnv) != 0 {
		t.Fatalf("command executed with env %v", ctr.lastExecEnv)
	}
}

// An Anthropic login is a Claude setup-token, refused with the long-lived
// token reason (D6); every other SEALED login with the plain SEALED reason.
func TestKeeperExecute_SealedSubscriptionLoginRefused(t *testing.T) {
	for _, tc := range []struct{ typ, provider, reason string }{
		{CredTypeAICLIToken, "ANTHROPIC", creddelivery.ReasonSealedLongLivedToken},
		{CredTypeProviderLogin, "ANTHROPIC", creddelivery.ReasonSealedLongLivedToken},
		{CredTypeProviderLogin, "OPENAI", creddelivery.ReasonSealedAgent},
	} {
		h, ctr, body, credID := keeperGateRig(t, "SEALED", tc.typ)
		execOrFatal(t, h.db, `UPDATE credentials SET provider = ? WHERE id = ?`, tc.provider, credID)
		w := doKeeperExecute(h, body)
		assertKeeperRefused(t, w.Code, w.Body.String(), ctr, tc.reason)
	}
}

// A legacy Codex / Gemini login (AI_CLI_TOKEN whose value is the whole login
// file) is refused before anything is read or decrypted.
func TestKeeperExecute_LegacyLoginFileRefusedBeforeDecrypt(t *testing.T) {
	for _, provider := range []string{"OPENAI", "GOOGLE"} {
		h, ctr, body, credID := keeperGateRig(t, "STANDARD", CredTypeAICLIToken)
		execOrFatal(t, h.db, `UPDATE credentials SET provider = ? WHERE id = ?`, provider, credID)
		h.secrets = &mockSecretGetter{secrets: map[string]string{}} // force the vault path
		spy := spyDecrypts(t)
		w := doKeeperExecute(h, body)
		assertKeeperRefused(t, w.Code, w.Body.String(), ctr, creddelivery.ReasonRefreshMaterial)
		assertNotOpened(t, spy, h.db, credID)
		rows := deliveryAuditRows(t, h.db, credID)
		if len(rows) != 1 || rows[0]["reason"] != creddelivery.ReasonRefreshMaterial {
			t.Errorf("%s: audit = %v, want one refresh_material refusal", provider, rows)
		}
	}
}

// Defence in depth: whatever the provider column says, a login value that
// still names a refresh token is not injected.
func TestKeeperExecute_LoginValueWithRefreshTokenRefused(t *testing.T) {
	h, ctr, body, credID := keeperGateRig(t, "STANDARD", CredTypeAICLIToken)
	execOrFatal(t, h.db, `UPDATE credentials SET provider = 'ANTHROPIC' WHERE id = ?`, credID)
	h.secrets = &mockSecretGetter{secrets: map[string]string{credID: `{"access_token":"at-synthetic","refresh_token":"rt-synthetic"}`}}
	w := doKeeperExecute(h, body)
	assertKeeperRefused(t, w.Code, w.Body.String(), ctr, creddelivery.ReasonRefreshMaterial)

	// A plain setup-token value is still Keeper's to inject.
	h2, ctr2, body2, credID2 := keeperGateRig(t, "STANDARD", CredTypeAICLIToken)
	execOrFatal(t, h2.db, `UPDATE credentials SET provider = 'ANTHROPIC' WHERE id = ?`, credID2)
	if w := doKeeperExecute(h2, body2); w.Code != http.StatusOK || len(ctr2.lastExecEnv) == 0 {
		t.Fatalf("plain setup-token: status = %d, env = %v; body=%s", w.Code, ctr2.lastExecEnv, w.Body.String())
	}
}

// Third security review, #7: Keeper honours D6 and the real delivery_v2 flag.
// A non-SEALED Claude setup-token needs an OWNER/ADMIN exception: without it
// Keeper refuses under delivery_v2 and, with the flag off, delivers with a
// warning in the audit timeline; with the exception it is delivered and
// audited as the long-lived token exception.
func TestKeeperExecute_ClaudeSetupTokenNeedsException(t *testing.T) {
	prev := processCredentialDeliveryV2.Load()
	t.Cleanup(func() { setProcessCredentialDeliveryV2(prev) })
	for _, tc := range []struct {
		name                string
		v2, exception       bool
		wantCode            int
		wantOutcome, reason string
	}{
		{"v2 no exception", true, false, http.StatusForbidden, "refused", creddelivery.ReasonLongLivedTokenNoException},
		{"flag off no exception", false, false, http.StatusOK, "warned", creddelivery.ReasonLongLivedTokenNoException},
		{"v2 with exception", true, true, http.StatusOK, "exception", creddelivery.ReasonLongLivedTokenException},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setProcessCredentialDeliveryV2(tc.v2)
			h, ctr, body, credID := keeperGateRig(t, "STANDARD", CredTypeAICLIToken)
			execOrFatal(t, h.db, `UPDATE credentials SET provider = 'ANTHROPIC' WHERE id = ?`, credID)
			if tc.exception {
				execOrFatal(t, h.db, `UPDATE credentials SET agent_delivery = 'exception' WHERE id = ?`, credID)
			}
			w := doKeeperExecute(h, body)
			if tc.wantCode == http.StatusForbidden {
				assertKeeperRefused(t, w.Code, w.Body.String(), ctr, tc.reason)
			} else if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body=%s", w.Code, tc.wantCode, w.Body.String())
			}
			rows := deliveryAuditRows(t, h.db, credID)
			if len(rows) != 1 || rows[0]["outcome"] != tc.wantOutcome || rows[0]["reason"] != tc.reason {
				t.Errorf("audit = %v, want one %s row with %s", rows, tc.wantOutcome, tc.reason)
			}
		})
	}
}
