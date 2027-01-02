package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth"
)

// The web puts this in front of the links people send to others. Without it a
// link copied by somebody signed in over an internal address opens for nobody
// outside.
func TestSession_CarriesThePublicAddress(t *testing.T) {
	h, v, store, userID := newIdentityHandler(t)
	sess, err := store.Create(t.Context(), userID, "test", "127.0.0.1", auth.RefreshTokenTTL)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	tok, err := v.IssueAccessToken(userID, sess.ID, "Test User", "test@example.com")
	if err != nil {
		t.Fatalf("issue access: %v", err)
	}

	for _, tc := range []struct{ name, env, want string }{
		{"set", "https://crew.example.com/", "https://crew.example.com"},
		{"unset", "", ""},
		{"not an http address", "crew.example.com", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_PUBLIC_URL", tc.env)
			req := httptest.NewRequest("GET", "http://10.0.0.5:8080/api/auth/session", nil)
			req.AddCookie(&http.Cookie{Name: "authjs.session-token", Value: tok})
			rr := httptest.NewRecorder()
			h.Session(rr, req)
			var body map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got, ok := body["public_url"].(string); !ok || got != tc.want {
				t.Fatalf("public_url = %v, want %q", body["public_url"], tc.want)
			}
		})
	}

	t.Run("nobody signed in learns nothing", func(t *testing.T) {
		t.Setenv("CREWSHIP_PUBLIC_URL", "https://crew.example.com")
		rr := httptest.NewRecorder()
		h.Session(rr, httptest.NewRequest("GET", "/api/auth/session", nil))
		if got := rr.Body.String(); got != "{}\n" && got != "{}" {
			t.Fatalf("body = %q, want {}", got)
		}
	})
}
