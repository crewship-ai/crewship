package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestDatasetEnsureRecoveryRecipientRegistersThePublicKeyOnce(t *testing.T) {
	home := seedStateTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	type rec struct {
		ID        string  `json:"id"`
		Name      string  `json:"name"`
		PublicKey string  `json:"public_key"`
		CreatedBy *string `json:"created_by"`
	}
	var keys []rec
	posts := 0
	self := "admin-1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/auth/cli-token/validate":
			json.NewEncoder(w).Encode(map[string]string{"user_id": self})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/instance/backups/recipients":
			json.NewEncoder(w).Encode(map[string]any{"data": keys})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/admin/instance/backups/recipients":
			posts++
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if body["name"] != datasetRecoveryRecipientName || !strings.HasPrefix(body["public_key"], "age1") {
				t.Errorf("unexpected key body %v", body)
			}
			if strings.Contains(strings.ToUpper(body["public_key"]), "SECRET") {
				t.Errorf("private key sent")
			}
			owner := self
			keys = append(keys, rec{ID: "bkr_1", Name: body["name"], PublicKey: body["public_key"], CreatedBy: &owner})
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(keys[len(keys)-1])
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := cli.NewClient(srv.URL, "admin", "")

	for _, want := range []string{"CREATED", "EXISTING"} {
		row, err := datasetEnsureRecoveryRecipient(c, "ws")
		if err != nil || row.Status != want || row.ID != "bkr_1" {
			t.Fatalf("want %s, got %+v %v", want, row, err)
		}
	}
	if posts != 1 {
		t.Fatalf("registered %d times", posts)
	}

	// The same public key under another administrator is not reused silently.
	self = "admin-2"
	if row, err := datasetEnsureRecoveryRecipient(c, "ws"); err == nil || row.Status != "FAILED" {
		t.Fatalf("foreign registration: %+v %v", row, err)
	}
}
