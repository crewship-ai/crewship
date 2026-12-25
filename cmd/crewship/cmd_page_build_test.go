package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pages"
)

func TestPageProjectCLIStarterAndBuild(t *testing.T) {
	stub := pageStub(t)
	out, err := runPageCLI(t, "", "page", "project", "init")
	if err != nil {
		t.Fatal(err)
	}
	source, err := pages.ParseSourceProject(strings.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range source.Files {
		if f.Path == "src/main.tsx" && strings.Contains(f.Content, "@crewship/pages") {
			found = true
		}
	}
	if !found {
		t.Fatal("starter does not use the read SDK")
	}
	route := "/api/v1/pages/health/project/build"
	stub.OnPost(route, func(*http.Request, []byte) (int, []byte, string) {
		return 202, []byte(`{"id":"build1","source_revision":4,"state":"running"}`), "application/json"
	})
	out, err = runPageCLI(t, "", "page", "project", "build", "health", "--revision", "4")
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid([]byte(out)) {
		t.Fatal(out)
	}
	calls := stub.CallsFor("POST", route)
	if len(calls) != 1 {
		t.Fatal("missing build request")
	}
	var body map[string]int64
	if err := json.Unmarshal(calls[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["expected_revision"] != 4 {
		t.Fatal("revision lost")
	}
	project := findSubcommand(pageCmd.Commands(), "project")
	build := findSubcommand(project.Commands(), "build")
	_ = build.Flags().Set("revision", "0")
}

func TestPageProjectBuildRetryKey(t *testing.T) {
	stub := pageStub(t)
	keys := make(chan string, 2)
	stub.OnPost("/api/v1/pages/health/project/build", func(r *http.Request, _ []byte) (int, []byte, string) {
		keys <- r.Header.Get("Idempotency-Key")
		if r.Header.Get("Idempotency-Key") == "fixed-request" {
			return 502, []byte(`{"error":"private-body"}`), "application/json"
		}
		return 202, []byte(`{}`), "application/json"
	})
	build := findSubcommand(findSubcommand(pageCmd.Commands(), "project").Commands(), "build")
	defer build.Flags().Set("revision", "0")
	defer build.Flags().Set("idempotency-key", "")
	for _, key := range []string{"", "fixed-request"} {
		_, err := runPageCLI(t, "", "page", "project", "build", "health", "--revision", "4", "--idempotency-key", key)
		select {
		case sent := <-keys:
			if sent == "" || key != "" && sent != key || err == nil || strings.Contains(err.Error(), "private-body") || !strings.Contains(err.Error(), "--idempotency-key "+sent) {
				t.Fatalf("missing retry key: %v", err)
			}
		default:
			t.Fatalf("request missing: %v", err)
		}
	}
}

func TestPageProjectBuildLongDiagnostic(t *testing.T) {
	stub := pageStub(t)
	diagnostic := strings.Repeat("<", 64<<10)
	receipt, err := json.Marshal(map[string]any{"id": "job", "source_revision": 4, "state": "failed", "error": diagnostic})
	if err != nil {
		t.Fatal(err)
	}
	stub.OnPost("/api/v1/pages/health/project/build", func(*http.Request, []byte) (int, []byte, string) {
		return 202, receipt, "application/json"
	})
	build := findSubcommand(findSubcommand(pageCmd.Commands(), "project").Commands(), "build")
	defer build.Flags().Set("revision", "0")
	out, err := runPageCLI(t, "", "page", "project", "build", "health", "--revision", "4")
	var got struct {
		Error string `json:"error"`
	}
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || got.Error != diagnostic {
		t.Fatalf("long receipt lost: %v", err)
	}
}
