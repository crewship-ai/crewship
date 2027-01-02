package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func executeAgentCraftCLI(t *testing.T, origin string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("CREWSHIP_AGENT_TOKEN", "test-run")
	cmd := &cobra.Command{Use: "craft", SilenceUsage: true, SilenceErrors: true}
	registerAgentCraftCommands(cmd)
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs(append(args, "--sidecar", origin))
	err := cmd.Execute()
	return buf.String(), err
}

func TestAgentCraftCLIRequests(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		request   string
		status    int
		reply     string
		wantError string
	}{
		{"documents", []string{"documents"}, `{"op":"documents"}`, 200, `{"documents":[{"page_id":"p"}]}`, ""},
		{"tools", []string{"tools", "p", "--search", " chart ", "--withheld", "--limit", "3", "--offset", "6"}, `{"op":"tools","doc":"p","query":"chart","withheld":true,"limit":3,"offset":6}`, 200, `{"tools":[],"withheld":{"needs_newer_engine":1}}`, ""},
		{"schema", []string{"tools", "--tool", "move", "--offset", "0"}, `{"op":"tools","limit":12,"tool":"move"}`, 200, `{"tool":{"name":"move","input_schema":{"type":"object"}}}`, ""},
		{"read", []string{"call", "read_document"}, `{"op":"call","tool":"read_document","params":{}}`, 200, `{"status":"read","result":{"blocks":[]}}`, ""},
		{"confirmation required", []string{"call", "p", "delete_pages", "--params", `{"page":2}`, "--base", "9", "--request-id", "r1"}, `{"op":"call","doc":"p","tool":"delete_pages","params":{"page":2},"base_version":9,"request_id":"r1"}`, 200, `{"status":"needs_confirmation","confirmation":{"id":"c1"}}`, ""},
		{"confirmation supplied", []string{"call", "p", "delete_pages", "--params", `{"page":2}`, "--base", "9", "--request-id", "r1", "--confirmation", "c1"}, `{"op":"call","doc":"p","tool":"delete_pages","params":{"page":2},"base_version":9,"request_id":"r1","confirmation_id":"c1"}`, 200, `{"status":"saved","version":10}`, ""},
		{"copy", []string{"call", "p", "text.set", "--params", `{"id":2}`, "--base", "1", "--request-id", "r2", "--copy-as", "Plan 2"}, `{"op":"call","doc":"p","tool":"text.set","params":{"id":2},"base_version":1,"request_id":"r2","copy_as":"Plan 2"}`, 200, `{"status":"copied","copy":{"page_id":"q"}}`, ""},
		{"undo", []string{"undo", "p", "--version", "10", "--request-id", "u1"}, `{"op":"undo","doc":"p","version":10,"request_id":"u1"}`, 200, `{"status":"saved","version":11}`, ""},
		{"undo refused", []string{"undo", "--version", "2", "--request-id", "u2"}, `{"op":"undo","version":2,"request_id":"u2"}`, 409, `{"status":"refused","refusal":{"reason":"version_moved","hint":"Read again."}}`, "version_moved. Read again."},
		{"disabled", []string{"documents"}, `{"op":"documents"}`, 403, `{"status":"refused","refusal":{"reason":"feature_off","message":"Unavailable."}}`, "feature_off. Unavailable."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.URL.Path != "/craft/agent-tools" || r.Header.Get("Authorization") != "Bearer test-run" || r.Header.Get("Content-Type") != "application/json" {
					t.Error("unexpected sidecar request")
				}
				var got, want map[string]any
				if json.NewDecoder(r.Body).Decode(&got) != nil || json.Unmarshal([]byte(tc.request), &want) != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("got %+v, want %s", got, tc.request)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer server.Close()
			out, err := executeAgentCraftCLI(t, server.URL, tc.args...)
			if (err == nil) != (tc.wantError == "") || err != nil && !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("error %v, want %q", err, tc.wantError)
			}
			var compact bytes.Buffer
			if json.Compact(&compact, []byte(out)) != nil || compact.String() != tc.reply {
				t.Fatalf("reply %q, want %q", out, tc.reply)
			}
		})
	}
}

func TestAgentCraftCLILocalValidation(t *testing.T) {
	for _, args := range [][]string{
		{"tools", "--offset", "-1"}, {"undo", "--version", "1", "--request-id", "x"},
		{"undo", "--version", "2"}, {"undo", "--request-id", "x"}, {"undo", "--version", "2", "--request-id", " "},
	} {
		_, err := executeAgentCraftCLI(t, "http://127.0.0.1:0", args...)
		if err == nil || !strings.HasPrefix(err.Error(), "--") {
			t.Errorf("%v: expected flag validation, got %v", args, err)
		}
	}
}

func TestAgentCraftCLIInterruptedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"status":`)
	}))
	defer server.Close()
	for _, args := range [][]string{{"documents"}, {"tools"}, {"call", "read_document"}, {"call", "move", "--base", "2", "--request-id", "x"}, {"undo", "--version", "2", "--request-id", "u"}} {
		_, err := executeAgentCraftCLI(t, server.URL, args...)
		write := args[0] == "undo" || args[0] == "call" && args[1] == "move"
		if err == nil || strings.Contains(err.Error(), "same --request-id") != write || strings.Contains(err.Error(), "outcome uncertain") != write {
			t.Errorf("%v: incorrect recovery advice %v", args, err)
		}
	}
}
