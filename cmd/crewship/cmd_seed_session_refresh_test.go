package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedSessionTransportRenewsAnExpiredSessionOnce(t *testing.T) {
	logins := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.Header.Get("Authorization") {
		case "Bearer fresh":
			if r.Method == http.MethodPost && string(body) != `{"name":"Harbor Goods"}` {
				t.Errorf("retried body = %q", body)
			}
			w.WriteHeader(http.StatusOK)
		case "Bearer revoked":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"session_revoked"}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"session_expired"}`))
		}
	}))
	defer server.Close()

	client := cli.NewClient(server.URL, "expired", "")
	client.HTTPClient.Transport = newSeedSessionTransport(client.HTTPClient.Transport, "expired", func() (string, error) {
		logins++
		return "fresh", nil
	})
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodGet} {
		var resp *http.Response
		var err error
		if method == http.MethodPost {
			resp, err = client.Post("/api/v1/workspaces", map[string]string{"name": "Harbor Goods"})
		} else {
			resp, err = client.Get("/api/v1/workspaces")
		}
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s after expiry: %v %v", method, err, resp)
		}
		resp.Body.Close()
	}
	if logins != 1 {
		t.Fatalf("signed in %d times, want once", logins)
	}

	revoked := cli.NewClient(server.URL, "revoked", "")
	revoked.HTTPClient.Transport = newSeedSessionTransport(revoked.HTTPClient.Transport, "revoked", func() (string, error) {
		t.Fatal("a revoked session must not sign in again")
		return "", nil
	})
	resp, err := revoked.Get("/api/v1/workspaces")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked session: %v %v", err, resp)
	}
	resp.Body.Close()
}
