package api

import (
	"context"
	"testing"

	"github.com/crewship-ai/crewship/internal/encryption"
)

func rerenderFixture(t *testing.T, sensitivity string, handleOnly bool) deliveredCredential {
	t.Helper()
	ensureEncryptionKey(t)
	enc := func(s string) string {
		v, err := encryption.Encrypt(s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	return deliveredCredential{
		ID: "cr-login", Name: "codex-login", EnvVar: "OPENAI_API_KEY", Type: "PROVIDER_LOGIN", Provider: "OPENAI",
		Sensitivity: sensitivity, HandleOnly: handleOnly, EncryptedValue: enc("access-tok"),
		Fields: []deliveredCredentialField{
			{Key: "refresh_token", EnvVar: "OPENAI_API_KEY_REFRESH_TOKEN", EncryptedValue: enc("rt-secret"), IsSecret: true},
			{Key: "id_token", EnvVar: "OPENAI_API_KEY_ID_TOKEN", EncryptedValue: enc("id-tok"), IsSecret: true},
		},
	}
}

// The re-rendered login file carries the access value and the id token but
// never the refresh token once it is refused (SEALED login, or delivery_v2):
// the server refreshes, the agent does not need it.
func TestRerenderLoginCredential_RefreshTokenWithheld(t *testing.T) {
	for _, tc := range []struct {
		name        string
		sensitivity string
		v2          bool
	}{
		{"sealed flag off", "SEALED", false},
		{"standard flag on", "STANDARD", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newCredDeliveryGate(nil, newTestLogger(), tc.v2, "", "provider_login_rerender")
			c := rerenderLoginCredential(context.Background(), g, []deliveredCredential{rerenderFixture(t, tc.sensitivity, false)}, "cr-login")
			if c == nil || c.PlainValue != "access-tok" {
				t.Fatalf("login = %+v, want the access value", c)
			}
			keys := map[string]string{}
			for _, f := range c.Fields {
				keys[f.Key] = f.Value
			}
			if _, ok := keys["refresh_token"]; ok {
				t.Fatalf("refresh_token re-rendered into the agent file: %+v", c.Fields)
			}
			if keys["id_token"] != "id-tok" {
				t.Errorf("id_token = %q, want it kept", keys["id_token"])
			}
			if g.err() != nil {
				t.Fatalf("re-render failed a run: %v", g.err())
			}
		})
	}
}

// A handle-only login is never re-rendered.
func TestRerenderLoginCredential_HandleOnlyNotRendered(t *testing.T) {
	g := newCredDeliveryGate(nil, newTestLogger(), false, "", "provider_login_rerender")
	if c := rerenderLoginCredential(context.Background(), g, []deliveredCredential{rerenderFixture(t, "", true)}, "cr-login"); c != nil {
		t.Fatalf("handle-only login rendered: %+v", c)
	}
}
