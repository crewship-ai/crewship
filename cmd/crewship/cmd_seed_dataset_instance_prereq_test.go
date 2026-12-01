package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestVerifyInstanceScenariosArePrerequisiteOnlyForANonAdministratingDemoOwner(t *testing.T) {
	for _, tc := range []struct {
		code int
		want string
	}{{http.StatusForbidden, "PREREQ"}, {http.StatusOK, "MISSING"}, {http.StatusInternalServerError, "MISSING"}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/admin/instance/audit" {
				t.Errorf("unexpected probe %s", r.URL.Path)
			}
			w.WriteHeader(tc.code)
		}))
		v := datasetVerifier{reader: cli.NewClient(server.URL, "x", "")}
		v.scenarioEvidence("inbox.backup_incident", nil, false)
		v.scenarioEvidence("inbox.provider_login", nil, true)
		v.scenarioEvidence("inbox.system_notice", nil, false)
		v.scenarioEvidence("inbox.digest", nil, false)
		v.instanceScenarioPrerequisite()
		server.Close()
		if v.rows[0].status != tc.want || v.rows[2].status != tc.want {
			t.Fatalf("HTTP %d: %+v", tc.code, v.rows)
		}
		if v.rows[1].status != "MISSING" || v.rows[3].status != "MISSING" {
			t.Fatalf("HTTP %d: observed or unrelated rows changed: %+v", tc.code, v.rows)
		}
	}
}

func TestSeedInstanceScenariosArePrerequisiteWithoutTheDemoAdministrator(t *testing.T) {
	results := []datasetStepResult{{Step: "backup_incident", Status: "MISSING"}, {Step: "digest", Status: "MISSING"}, {Step: "system_notice", Status: "CREATED", ID: "x"}}
	applyDatasetInstancePrerequisite(results, true)
	if results[0].Status != "PREREQ" || results[1].Status != "MISSING" || results[2].Status != "CREATED" {
		t.Fatal(results)
	}
}
