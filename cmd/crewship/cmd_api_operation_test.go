package main

import (
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/apidocs"
	"github.com/crewship-ai/crewship/internal/cli"
)

// Exercise the actual preview printed by the server, including binding every
// parameter. Keep this independent of the CLI's own operation enumeration.
func TestAPIRequestEveryPublishedPreview(t *testing.T) {
	saveCLIState(t)
	flagServer = "http://127.0.0.1:1"
	flagProfile = ""
	flagFormat = "json"
	cliCfg = nil
	spec := api.OpenAPISpecJSON()
	h := apidocs.NewHandler(spec)
	var doc struct {
		Paths map[string]map[string]struct {
			ID       string                `json:"operationId"`
			Security []map[string][]string `json:"security"`
			ReadOnly bool                  `json:"x-crewship-read-only"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	routes := collectAPIRoutes(t)
	count := 0
	for template, item := range doc.Paths {
		for method, op := range item {
			if op.ID == "" {
				t.Fatalf("missing ID for %s %s", method, template)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi/op/"+op.ID, nil))
			_, snippet, ok := strings.Cut(rec.Body.String(), "crewship api schema "+op.ID+"\ncrewship api ")
			if !ok {
				t.Fatalf("%s: missing CLI examples", op.ID)
			}
			snippet, _, ok = strings.Cut(snippet, "</code>")
			if !ok || !strings.HasPrefix(snippet, "request "+op.ID+" --dry-run") || strings.Contains(snippet, "--yes") {
				t.Fatalf("%s: invalid preview", op.ID)
			}
			// All generated placeholders are single words. Multipart media types
			// quote their semicolon for shells. No shell is run by this test.
			args := strings.Fields(html.UnescapeString(snippet))
			for i, arg := range args {
				args[i] = strings.Trim(arg, "'")
			}
			out, err := executeAPITest(t, args...)
			if err != nil {
				t.Fatalf("%s: %v", op.ID, err)
			}
			var plan struct {
				ID                           string `json:"operation_id"`
				Path, Method, Authentication string
				RequiresYes                  bool `json:"requires_yes"`
			}
			if err := json.Unmarshal([]byte(out), &plan); err != nil {
				t.Fatal(err)
			}
			parts := strings.Split(template, "/")
			for i, part := range parts {
				if strings.HasPrefix(part, "{") {
					parts[i] = "VALUE"
				}
			}
			path := strings.Join(parts, "/")
			if strings.Contains(template, "{token}") {
				path = template
			}
			if plan.ID != op.ID || plan.Path != path || plan.Method != strings.ToUpper(method) || plan.RequiresYes != (!op.ReadOnly && apiRequiresYes(plan.Method)) || (plan.Authentication == "anonymous") != (len(op.Security) == 0) {
				t.Fatalf("%s %s: %s", method, template, out)
			}
			key := plan.Method + " " + normalisePath(template)
			if _, registered := routes[key]; !registered {
				t.Errorf("preview for unregistered operation %s", key)
			}
			delete(routes, key)
			count++
		}
	}
	// Match gen-openapi's scope. Browser authentication, internal IPC,
	// port forwarding and e2e fixtures have separate protocols.
	for key, r := range routes {
		if strings.HasPrefix(r.Pattern, "/api/auth/") || strings.HasPrefix(r.Pattern, "/exposed/") || strings.HasPrefix(r.Pattern, "/api/v1/internal/") || strings.HasPrefix(r.Pattern, "/api/v1/e2e/") {
			continue
		}
		t.Errorf("no CLI preview for registered route %s", key)
	}
	t.Logf("verified %d CLI previews", count)
}

func TestAPIRequestByID(t *testing.T) {
	calls := 0
	setupAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		if r.Method != "PATCH" || r.URL.EscapedPath() != "/api/v1/agents/a%20b%3Fc%23d" || r.Header.Get("Authorization") != "Bearer test-cli-token" || strings.Join(r.URL.Query()["tag"], ",") != "a,b" || string(body) != `{"name":"new"}` {
			t.Errorf("wrong request %s %s, body %s", r.Method, r.URL, body)
		}
		io.WriteString(w, `{"ok":true}`)
	})
	const id = "patch_api_v1_agents_agentId"
	for _, args := range [][]string{
		{id}, {id, "--path", "agentId="}, {id, "--path", "agentId"}, {id, "--path", "unknown=a"}, {id, "--path", "agentId=a", "--path", "agentId=b"},
		{id, "--path", "agentId=a", "--path", "extra=b"}, {id, "--path", "agentId=../a"}, {id, "--path", "agentId=a%2Fb"},
		{id, "--path", "agentId=a", "--input", "/does-not-exist"},
		{"get_api_v1_agents_agentId", "--path", "agentId=crews-status"},
		{"GET", "/api/health", "--path", "foo=bar"},
	} {
		out, err := executeAPITest(t, append([]string{"request"}, args...)...)
		if cli.ExitCodeFor(err) != cli.ExitValidation || out != "" {
			t.Fatalf("%q: %q, %v", args, out, err)
		}
	}
	if _, err := executeAPITest(t, "request", "missing_id"); cli.ExitCodeFor(err) != cli.ExitNotFound {
		t.Fatalf("unknown operation: %v", err)
	}
	if calls != 0 {
		t.Fatal("invalid request reached the server")
	}
	cmd := newAPICommand()
	cmd.SetIn(strings.NewReader(`{"name":"new"}`))
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"request", id, "--path", "agentId=a b?c#d", "--input", "-", "--yes", "--query", "tag=a", "--query", "tag=b"})
	if err := cmd.Execute(); err != nil || calls != 1 {
		t.Fatalf("calls=%d, error=%v", calls, err)
	}
}

func TestAPIRequestOperationCompletion(t *testing.T) {
	cmd := newAPIRequestCommand()
	const id = "get_api_v1_agents_agentId_chats_chatId_attachments"
	ids, _ := cmd.ValidArgsFunction(cmd, nil, id)
	if len(ids) == 0 || ids[0] != id {
		t.Fatalf("IDs: %q", ids)
	}
	if err := cmd.Flags().Set("path", "agentId=first"); err != nil {
		t.Fatal(err)
	}
	complete, ok := cmd.GetFlagCompletionFunc("path")
	if !ok {
		t.Fatal("missing --path completion")
	}
	got, directive := complete(cmd, []string{id}, "")
	if strings.Join(got, ",") != "chatId=" || directive&cobra.ShellCompDirectiveNoSpace == 0 {
		t.Fatalf("parameters: %v, %v", got, directive)
	}
}
