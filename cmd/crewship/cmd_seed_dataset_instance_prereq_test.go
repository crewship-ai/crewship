package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestVerifyInstanceScenariosArePrerequisiteOnlyForANonAdministratingDemoOwner(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  int
		users string
		want  string
	}{
		{"reader is no instance administrator", http.StatusForbidden, "", "PREREQ"},
		{"demo owner without instance administration", http.StatusOK, `[{"email":"owner@example.test","instance_admin":true},{"email":"demo@crewship.ai","instance_admin":false}]`, "PREREQ"},
		{"demo owner administers the instance", http.StatusOK, `[{"email":"demo@crewship.ai","instance_admin":true}]`, "MISSING"},
		{"suspended demo owner", http.StatusOK, `[{"email":"demo@crewship.ai","instance_admin":false,"suspended_at":"2026-12-01T00:00:00Z"}]`, "MISSING"},
		{"people list unavailable", http.StatusOK, "", "MISSING"},
		{"audit unavailable", http.StatusInternalServerError, "", "MISSING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/admin/instance/audit":
					w.WriteHeader(tc.code)
				case "/api/v1/admin/users":
					if tc.users == "" {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.Write([]byte(tc.users))
				default:
					t.Errorf("unexpected probe %s", r.URL.Path)
				}
			}))
			defer server.Close()
			v := datasetVerifier{reader: cli.NewClient(server.URL, "x", "")}
			v.scenarioEvidence("inbox.backup_incident", nil, false)
			v.scenarioEvidence("inbox.provider_login", nil, true)
			v.scenarioEvidence("inbox.system_notice", nil, false)
			v.scenarioEvidence("inbox.digest", nil, false)
			v.instanceScenarioPrerequisite()
			if v.rows[0].status != tc.want || v.rows[2].status != tc.want {
				t.Fatalf("%+v", v.rows)
			}
			if v.rows[1].status != "MISSING" || v.rows[3].status != "MISSING" {
				t.Fatalf("observed or unrelated rows changed: %+v", v.rows)
			}
		})
	}
}

func TestSeedInstanceScenariosArePrerequisiteWithoutTheDemoAdministrator(t *testing.T) {
	results := []datasetStepResult{{Step: "backup_incident", Status: "MISSING"}, {Step: "digest", Status: "MISSING"}, {Step: "system_notice", Status: "CREATED", ID: "x"}}
	applyDatasetInstancePrerequisite(results, true)
	if results[0].Status != "PREREQ" || results[1].Status != "MISSING" || results[2].Status != "CREATED" {
		t.Fatal(results)
	}
}

func TestVerifyInstanceScenariosArePolicyForAnotherReader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected probe %s", r.URL.Path)
	}))
	defer server.Close()
	v := datasetVerifier{reader: cli.NewClient(server.URL, "x", ""), actor: "operator", owner: "demo"}
	v.scenarioEvidence("inbox.backup_incident", nil, false)
	v.scenarioEvidence("inbox.system_notice", nil, false)
	v.instanceScenarioPrerequisite()
	if v.rows[0].status != "POLICY" || v.rows[1].status != "POLICY" {
		t.Fatalf("%+v", v.rows)
	}
}
