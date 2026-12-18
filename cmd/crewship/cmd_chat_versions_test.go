package main

import (
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// Acceptance coverage for the Chat v5 commands: answer-again, edit-last,
// context, start, and chat stop in a restricted chat. Each drives the real
// cobra RunE against a mock server and checks the request it sends.

const versionsAgent = "cagentagentagentagent"

type versionsCall struct {
	method, path, idempotency, contentType string
	body                                   []byte
}

type versionsServer struct {
	mu         sync.Mutex
	calls      []versionsCall
	restricted bool
	stopStatus int
}

func (m *versionsServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.calls = append(m.calls, versionsCall{r.Method, r.URL.Path, r.Header.Get("Idempotency-Key"), r.Header.Get("Content-Type"), raw})
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/agents":
			_, _ = w.Write([]byte(`[{"id":"` + versionsAgent + `","slug":"atlas"}]`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/execution-profile"):
			mode := "trusted"
			if m.restricted {
				mode = "restricted"
			}
			_, _ = w.Write([]byte(`{"mode":"` + mode + `"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/chats/c_abc123/messages":
			_, _ = w.Write([]byte(`{"chat_id":"c_abc123","revision":7,"messages":[` +
				`{"id":"msg-q","role":"user","content":"what colour"},{"id":"msg-a","role":"assistant","content":"red"}],` +
				`"context":{"prompt_tokens":9200,"window_tokens":200000,"history_messages":18,"summarized_messages":40,"dropped_messages":0,"summarized":true,"summary_available":true}}`))
		case strings.HasSuffix(r.URL.Path, "/context-summary"):
			_, _ = w.Write([]byte(`{"available":true,"summary":"They agreed on a red zeppelin.","summarized_messages":40}`))
		case strings.HasSuffix(r.URL.Path, "/answer-again"), strings.HasSuffix(r.URL.Path, "/edit-last"):
			kind := "answer_again"
			if strings.HasSuffix(r.URL.Path, "/edit-last") {
				kind = "edit_last"
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"accepted","kind":"` + kind + `","run_id":"run-2","trigger_message_id":"msg-q","superseded_message_ids":["msg-a"],"revision":8}`))
		case strings.HasSuffix(r.URL.Path, "/chats/start"):
			_, _ = w.Write([]byte(`{"chat_id":"c_new","message_id":"msg-1","state":"sent","replayed":false,"attachments":[]}`))
		case strings.HasSuffix(r.URL.Path, "/restricted-run/stop"):
			if m.stopStatus == http.StatusNotFound {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"no run in progress"}`))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unexpected ` + r.Method + ` ` + r.URL.Path + `"}`))
		}
	}
}

func (m *versionsServer) call(method, suffix string) *versionsCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.calls {
		if m.calls[i].method == method && strings.HasSuffix(m.calls[i].path, suffix) {
			return &m.calls[i]
		}
	}
	return nil
}

func versionsSetup(t *testing.T) *versionsServer {
	t.Helper()
	m := &versionsServer{}
	srv := httptest.NewServer(m.handler())
	t.Cleanup(srv.Close)
	saveCLIState(t)
	t.Setenv("CREWSHIP_SERVER", "")
	cliCfg = &cli.CLIConfig{Token: "fake-token", Workspace: "cabcdefghijklmnopqrs", Server: srv.URL}
	flagFormat = "json"
	return m
}

func setFlag(t *testing.T, cmd *cobra.Command, name, value string) {
	t.Helper()
	if err := cmd.Flags().Set(name, value); err != nil {
		t.Fatalf("set --%s: %v", name, err)
	}
	t.Cleanup(func() {
		if f := cmd.Flags().Lookup(name); f != nil {
			if sv, ok := f.Value.(interface{ Replace([]string) error }); ok {
				_ = sv.Replace(nil)
			} else {
				_ = f.Value.Set(f.DefValue)
			}
			f.Changed = false
		}
	})
}

func jsonBody(t *testing.T, c *versionsCall) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(c.body, &body); err != nil {
		t.Fatalf("body %q: %v", c.body, err)
	}
	return body
}

func TestChatVersionsCmds_Registered(t *testing.T) {
	want := map[string]bool{"answer-again": false, "edit-last": false, "context": false, "start": false, "stop": false}
	for _, c := range chatCmd.Commands() {
		if _, ok := want[c.Name()]; ok {
			want[c.Name()] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("chat %s is not registered", name)
		}
	}
}

func TestChatAnswerAgain_ActsOnTheReadRevision(t *testing.T) {
	m := versionsSetup(t)
	setFlag(t, chatAnswerAgainCmd, "agent", "atlas")
	if err := chatAnswerAgainCmd.RunE(chatAnswerAgainCmd, []string{"c_abc123"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	c := m.call(http.MethodPost, "/answer-again")
	if c == nil || c.path != "/api/v1/agents/"+versionsAgent+"/chats/c_abc123/answer-again" {
		t.Fatalf("answer-again request = %+v", c)
	}
	body := jsonBody(t, c)
	if body["turn_id"] != "msg-a" || body["expected_revision"] != float64(7) {
		t.Fatalf("body = %v", body)
	}
	if !strings.HasPrefix(c.idempotency, "cli-") {
		t.Fatalf("Idempotency-Key = %q", c.idempotency)
	}
}

func TestChatAnswerAgain_KeepsAGivenIdempotencyKey(t *testing.T) {
	m := versionsSetup(t)
	setFlag(t, chatAnswerAgainCmd, "agent", "atlas")
	setFlag(t, chatAnswerAgainCmd, "idempotency-key", "retry-of-mine")
	if err := chatAnswerAgainCmd.RunE(chatAnswerAgainCmd, []string{"c_abc123"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if c := m.call(http.MethodPost, "/answer-again"); c == nil || c.idempotency != "retry-of-mine" {
		t.Fatalf("request = %+v", c)
	}
}

func TestChatEditLast_ReplacesTheLastUserMessage(t *testing.T) {
	m := versionsSetup(t)
	setFlag(t, chatEditLastCmd, "agent", "atlas")
	if err := chatEditLastCmd.RunE(chatEditLastCmd, []string{"c_abc123"}); err == nil || !strings.Contains(err.Error(), "--text") {
		t.Fatalf("edit-last without --text: %v", err)
	}
	setFlag(t, chatEditLastCmd, "text", "what colour is the airship")
	if err := chatEditLastCmd.RunE(chatEditLastCmd, []string{"c_abc123"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	c := m.call(http.MethodPost, "/edit-last")
	if c == nil || c.path != "/api/v1/agents/"+versionsAgent+"/chats/c_abc123/edit-last" || c.idempotency == "" {
		t.Fatalf("edit-last request = %+v", c)
	}
	body := jsonBody(t, c)
	if body["message_id"] != "msg-q" || body["content"] != "what colour is the airship" || body["expected_revision"] != float64(7) {
		t.Fatalf("body = %v", body)
	}
}

func TestChatContext_ReadsReportAndSummary(t *testing.T) {
	m := versionsSetup(t)
	setFlag(t, chatContextCmd, "agent", "atlas")
	if err := chatContextCmd.RunE(chatContextCmd, []string{"c_abc123"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if c := m.call(http.MethodGet, "/context-summary"); c == nil || c.path != "/api/v1/agents/"+versionsAgent+"/chats/c_abc123/context-summary" {
		t.Fatalf("context-summary request = %+v", c)
	}
}

func TestChatStart_JSONAndFiles(t *testing.T) {
	m := versionsSetup(t)
	if err := chatStartCmd.RunE(chatStartCmd, []string{"atlas"}); err == nil {
		t.Fatal("start without --text or --file must be refused")
	}
	setFlag(t, chatStartCmd, "text", "Summarise the Q3 loan book")
	setFlag(t, chatStartCmd, "request-id", "my-q3-start")
	if err := chatStartCmd.RunE(chatStartCmd, []string{"atlas"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	c := m.call(http.MethodPost, "/chats/start")
	if c == nil || c.path != "/api/v1/agents/"+versionsAgent+"/chats/start" {
		t.Fatalf("start request = %+v", c)
	}
	body := jsonBody(t, c)
	if body["client_request_id"] != "my-q3-start" || body["content"] != "Summarise the Q3 loan book" || body["send"] != true {
		t.Fatalf("body = %v", body)
	}

	m.calls = nil
	file := filepath.Join(t.TempDir(), "loans.csv")
	if err := os.WriteFile(file, []byte("id,amount\n1,100\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setFlag(t, chatStartCmd, "file", file)
	if err := chatStartCmd.RunE(chatStartCmd, []string{"atlas"}); err != nil {
		t.Fatalf("RunE with a file: %v", err)
	}
	c = m.call(http.MethodPost, "/chats/start")
	media, params, err := mime.ParseMediaType(c.contentType)
	if err != nil || media != "multipart/form-data" {
		t.Fatalf("content type %q: %v", c.contentType, err)
	}
	form, err := multipart.NewReader(strings.NewReader(string(c.body)), params["boundary"]).ReadForm(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	if form.Value["client_request_id"][0] != "my-q3-start" || form.Value["send"][0] != "true" || len(form.File["file"]) != 1 || form.File["file"][0].Filename != "loans.csv" {
		t.Fatalf("form = %+v / files %+v", form.Value, form.File)
	}
}

func TestChatStop_RestrictedChatStopsOverHTTP(t *testing.T) {
	m := versionsSetup(t)
	m.restricted = true
	if err := chatStopCmd.RunE(chatStopCmd, []string{"c_abc123"}); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if c := m.call(http.MethodPost, "/restricted-run/stop"); c == nil || c.path != "/api/v1/chats/c_abc123/restricted-run/stop" {
		t.Fatalf("stop request = %+v", c)
	}
	m.stopStatus = http.StatusNotFound
	if err := chatStopCmd.RunE(chatStopCmd, []string{"c_abc123"}); err == nil || !strings.Contains(err.Error(), "no run of yours") {
		t.Fatalf("stop without a run: %v", err)
	}
}

// The CLI checks a start's files against the server's ceilings before it
// sends anything: 80 MiB per file, two such files per start.
func TestChatStartForm_FollowsTheUploadCeiling(t *testing.T) {
	dir := t.TempDir()
	sparse := func(name string, size int64) string {
		p := filepath.Join(dir, name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		f.Close()
		return p
	}
	if chatStartFileLimit != 80<<20 || chatStartBatchLimit != 160<<20 {
		t.Fatalf("limits %d/%d", chatStartFileLimit, chatStartBatchLimit)
	}
	over := sparse("over.xlsx", chatStartFileLimit+1)
	if _, _, err := chatStartForm("k", "x", []string{over}, false); err == nil || !strings.Contains(err.Error(), binaryBytes(chatStartFileLimit)) {
		t.Fatalf("over the file ceiling: %v", err)
	}
	big := sparse("big.xlsx", 60<<20)
	if _, _, err := chatStartForm("k", "x", []string{big, big, big}, false); err == nil || !strings.Contains(err.Error(), binaryBytes(chatStartBatchLimit)) {
		t.Fatalf("over the batch ceiling: %v", err)
	}
}

// A multipart upload gets room for a slow link unless the person set a timeout.
func TestUploadHTTPClient_Timeout(t *testing.T) {
	t.Setenv("CREWSHIP_HTTP_TIMEOUT", "")
	client := cli.NewClient("http://example.invalid", "", "")
	if got := uploadHTTPClient(client).Timeout; got != cliUploadTimeout {
		t.Fatalf("default upload timeout %v", got)
	}
	if client.HTTPClient.Timeout == cliUploadTimeout {
		t.Fatal("the shared client was changed")
	}
	t.Setenv("CREWSHIP_HTTP_TIMEOUT", "45")
	client = cli.NewClient("http://example.invalid", "", "")
	if got := uploadHTTPClient(client).Timeout; got.Seconds() != 45 {
		t.Fatalf("explicit timeout %v", got)
	}
}

// chat attach refuses a file over the ceiling before it sends anything.
func TestUploadChatAttachment_RefusesOverCeilingWithoutHTTP(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	p := filepath.Join(t.TempDir(), "over.xlsx")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(chatStartFileLimit + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	_, err = uploadChatAttachment(t.Context(), cli.NewClient(srv.URL, "t", "ws"), "agent", "chat", p)
	if err == nil || !strings.Contains(err.Error(), binaryBytes(chatStartFileLimit)) || hits != 0 {
		t.Fatalf("err %v, %d requests", err, hits)
	}
}

// Files uploads from the CLI get the upload timeout, not the short default:
// a response slower than the ordinary timeout still arrives.
func TestPutBytes_UsesTheUploadClient(t *testing.T) {
	t.Setenv("CREWSHIP_HTTP_TIMEOUT", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	client := cli.NewClient(srv.URL, "t", "ws")
	client.HTTPClient.Timeout = 50 * time.Millisecond
	if err := putBytes(t.Context(), client, "/api/v1/crews/c/files/save", strings.NewReader("x")); err != nil {
		t.Fatalf("slow Files upload: %v", err)
	}
	if client.HTTPClient.Timeout != 50*time.Millisecond {
		t.Fatal("the shared client was changed")
	}
}
