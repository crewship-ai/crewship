package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestDatasetEnsureDemoInstanceAdminGrantsOnlyTheDemoOwnerOnce(t *testing.T) {
	admin := map[string]bool{}
	email := map[string]string{"demo": "demo@crewship.ai", "other": "owner@example.test"}
	grants := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/users":
			var rows []map[string]any
			for id, e := range email {
				rows = append(rows, map[string]any{"id": id, "email": e, "instance_admin": admin[id]})
			}
			json.NewEncoder(w).Encode(rows)
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/admin/instance/admins/demo":
			grants++
			admin["demo"] = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := cli.NewClient(srv.URL, "owner", "")
	if row, err := datasetEnsureDemoInstanceAdmin(c, "demo", true); err != nil || row.Status != "PREREQ" || grants != 0 {
		t.Fatalf("published password must not be granted: %+v %v", row, err)
	}
	for _, want := range []string{"CREATED", "EXISTING"} {
		row, err := datasetEnsureDemoInstanceAdmin(c, "demo", false)
		if err != nil || row.Status != want {
			t.Fatalf("want %s, got %+v %v", want, row, err)
		}
	}
	if grants != 1 {
		t.Fatalf("granted %d times", grants)
	}
	if row, err := datasetEnsureDemoInstanceAdmin(c, "other", false); err != nil || row.Status != "PREREQ" {
		t.Fatalf("another account must not be granted: %+v %v", row, err)
	}
	if row, err := datasetEnsureDemoInstanceAdmin(c, "missing", false); err == nil || row.Status != "FAILED" {
		t.Fatalf("unknown owner: %+v %v", row, err)
	}
}
