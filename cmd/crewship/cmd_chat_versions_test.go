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
	"runtime"
	"strconv"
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
		if r.URL.Path == "/api/v1/auth/cli-token/validate" {
			attemptTestIdentity(w, r)
			return
		}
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
	t.Setenv("CREWSHIP_CONFIG", filepath.Join(t.TempDir(), "cli-config.yaml"))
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
// sends anything. Small workbooks count toward the ordinary batch limit.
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
	over := sparse("over.xlsx.pdf", chatStartFileLimit+1)
	if _, _, err := chatStartForm("k", "x", []string{over}, false); err == nil || !strings.Contains(err.Error(), binaryBytes(chatStartFileLimit)) {
		t.Fatalf("over the file ceiling: %v", err)
	}
	big := sparse("big.xlsx", 60<<20)
	if _, _, err := chatStartForm("k", "x", []string{big, big, big}, false); err == nil || !strings.Contains(err.Error(), binaryBytes(chatStartBatchLimit)) {
		t.Fatalf("over the batch ceiling: %v", err)
	}
	large := sparse("large.XLSM", 176<<20)
	normal := sparse("normal.pdf", 80<<20)
	exact, _, err := chatStartForm("k", "x", []string{large, normal}, false)
	if err != nil {
		t.Fatal(err)
	}
	exact.cleanup()
	for _, paths := range [][]string{{large, normal, sparse("one.txt", 1)}, {sparse("huge.xlsx", (256<<20)+1)}} {
		if _, _, err := chatStartForm("k", "x", paths, false); err == nil || !strings.Contains(err.Error(), binaryBytes(256<<20)) {
			t.Fatalf("expected workbook ceiling: %v", err)
		}
	}
	if _, _, err := chatMultipartForm([]string{large}, false, nil); err == nil {
		t.Fatal("non-chat upload allowed a large workbook")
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
	p := filepath.Join(t.TempDir(), "over.pdf")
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

func TestChatMultipartContentLength(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n == 0 || r.ContentLength != n || len(r.TransferEncoding) != 0 {
			t.Errorf("%s: Content-Length %d, received %d, encoding %v, error %v", r.URL.Path, r.ContentLength, n, r.TransferEncoding, err)
		}
		io.WriteString(w, `{"path":"saved"}`)
	}))
	defer srv.Close()
	client := cli.NewClient(srv.URL, "t", covWSCli3)
	file := filepath.Join(t.TempDir(), "přehled.xlsx")
	if err := os.WriteFile(file, []byte("PK\x03\x04"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, workbook := range []bool{false, true} {
		if _, err := uploadChatFile(t.Context(), client, "agent", "chat", file, workbook); err != nil {
			t.Fatal(err)
		}
	}
	paths := []string{file, file}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		_, err = io.WriteString(w, "pipe bytes")
		w.Close()
		if err != nil {
			t.Fatal(err)
		}
		paths[1] = "/dev/fd/" + strconv.Itoa(int(r.Fd()))
	}
	form, ct, err := chatStartForm("request", "Přečti tabulku", paths, true)
	if err != nil {
		t.Fatal(err)
	}
	defer form.cleanup()
	resp, err := postMultipart(t.Context(), client, "/api/v1/agents/agent/chats/start", ct, form)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestChatWorkbookMultipartTransfer(t *testing.T) {
	const size = 81 << 20
	dir := t.TempDir()
	workbook := filepath.Join(dir, "book.XlSx")
	note := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(workbook, []byte("PK\x03\x04"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(workbook, size); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(note, []byte("note"), 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Query().Get("workspace_id") != covWSCli3 {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reader, err := r.MultipartReader()
		if err != nil {
			t.Error(err)
			return
		}
		var files []string
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Error(err)
				return
			}
			if part.FileName() == "" {
				continue
			}
			files = append(files, part.FileName())
			var first [4]byte
			if _, err := io.ReadFull(part, first[:]); err != nil {
				t.Error(err)
				return
			}
			n, err := io.Copy(io.Discard, part)
			if err != nil || part.FormName() != "file" {
				t.Errorf("bad part: %v", err)
			}
			switch part.FileName() {
			case "book.XlSx":
				if string(first[:]) != "PK\x03\x04" || n != size-4 {
					t.Error("changed workbook")
				}
			case "note.txt":
				if string(first[:]) != "note" || n != 0 {
					t.Error("changed note")
				}
			}
		}
		want := "book.XlSx"
		if strings.HasSuffix(r.URL.Path, "/start") {
			want += ",note.txt"
		}
		if strings.Join(files, ",") != want {
			t.Errorf("files %v, want %s", files, want)
		}
		io.WriteString(w, `{"path":"saved"}`)
	}))
	defer srv.Close()
	client := cli.NewClient(srv.URL, "t", covWSCli3)
	if _, err := uploadChatAttachment(t.Context(), client, "agent", "chat", workbook); err != nil {
		t.Fatal(err)
	}
	form, ct, err := chatStartForm("k", "hello", []string{workbook, note}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer form.cleanup()
	resp, err := postMultipart(t.Context(), client, "/api/v1/agents/agent/chats/start", ct, form)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestChatStartFormSizeChanged(t *testing.T) {
	p := filepath.Join(t.TempDir(), "file.xlsx")
	for _, size := range []int64{2, 6} {
		if err := os.WriteFile(p, []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		form, _, err := chatStartForm("k", "hello", []string{p}, false)
		if err != nil {
			t.Fatal(err)
		}
		defer form.cleanup()
		if err := os.Truncate(p, size); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, form); err == nil {
			t.Fatal("sent a file whose size changed")
		}
	}
}

// Observe only this test's temporary uploads, including inside the HTTP stub.
func checkUploadScratch(t *testing.T, pattern string) func(int) {
	t.Helper()
	dir := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, dir)
	}
	return func(want int) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Error(err)
			return
		}
		count := 0
		for _, entry := range entries {
			if match, _ := filepath.Match(pattern, entry.Name()); !match {
				continue
			}
			count++
			info, err := entry.Info()
			if err != nil {
				t.Error(err)
				continue
			}
			if !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
				t.Errorf("upload scratch file mode %v", info.Mode())
			}
		}
		if count != want {
			t.Errorf("found %d upload scratch files, want %d", count, want)
		}
	}
}

func TestChatStartFormTemporaryInput(t *testing.T) {
	checkTemp := checkUploadScratch(t, "crewship-attachment-*")
	// The null device exercises the non-regular input path without a blocking pipe.
	form, _, err := chatStartForm("k", "x", []string{os.DevNull}, false)
	if err != nil {
		t.Fatal(err)
	}
	checkTemp(1)
	_, err = io.Copy(io.Discard, form)
	form.cleanup()
	if err != nil {
		t.Fatal(err)
	}
	checkTemp(0)
	if _, _, err := chatStartForm("k", "x", []string{os.DevNull, filepath.Join(t.TempDir(), "missing")}, false); err == nil {
		t.Fatal("accepted a missing attachment")
	}
	checkTemp(0)
}

func TestChatStartUnconfirmedRequestID(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		data string
		file bool
	}{
		{"sending", 409, `{"code":"in_progress","chat_id":"made","error":"private-body"}`, false},
		{"capacity", 429, `{"code":"server_capacity","chat_id":"made","error":"private-body"}`, true},
		{"missing state", 200, `{"chat_id":"abc"}`, false},
		{"malformed", 200, "{", false},
		{"upload", 502, `{"error":"private-body"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := versionsSetup(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/chats/start") {
					m.handler()(w, r)
					return
				}
				raw, _ := io.ReadAll(r.Body)
				m.mu.Lock()
				m.calls = append(m.calls, versionsCall{method: r.Method, path: r.URL.Path, body: raw})
				m.mu.Unlock()
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.data))
			}))
			defer srv.Close()
			cliCfg.Server = srv.URL
			setFlag(t, chatStartCmd, "text", "private-text")
			if tc.file {
				file := filepath.Join(t.TempDir(), "private-file.csv")
				if err := os.WriteFile(file, []byte("x,y"), 0600); err != nil {
					t.Fatal(err)
				}
				setFlag(t, chatStartCmd, "file", file)
				setFlag(t, chatStartCmd, "request-id", "explicit")
			}
			err := chatStartCmd.RunE(chatStartCmd, []string{"atlas"})
			if tc.code == 409 || tc.code == 429 {
				envelope := cli.NewErrorEnvelope(err).Error
				encoded, _ := json.Marshal(envelope)
				if envelope.Status != tc.code || envelope.Extensions["request_id"] == nil || envelope.Extensions["code"] == nil || strings.Contains(string(encoded), "private-") {
					t.Fatal("unsafe or incomplete structured error")
				}
				want := (&cli.APIError{Status: tc.code}).ExitCode()
				if cli.ExitCodeFor(err) != want {
					t.Fatalf("exit=%d want %d", cli.ExitCodeFor(err), want)
				}
			}
			if err == nil || strings.Contains(err.Error(), "private-") {
				t.Fatalf("err=%v", err)
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			posts := 0
			for _, c := range m.calls {
				if c.method != "POST" {
					continue
				}
				posts++
				key := "explicit"
				if !tc.file {
					key, _ = jsonBody(t, &c)["client_request_id"].(string)
					if !strings.HasPrefix(key, "cli-") {
						t.Fatal("missing generated key")
					}
				}
				if !strings.Contains(string(c.body), key) || !strings.Contains(err.Error(), "--request-id "+key) {
					t.Fatalf("missing original key: %v", err)
				}
			}
			if posts != 1 {
				t.Fatalf("posts=%d", posts)
			}
		})
	}
}

func TestChatRetryUsesOriginalSelection(t *testing.T) {
	for _, cmd := range []*cobra.Command{chatAnswerAgainCmd, chatEditLastCmd} {
		t.Run(cmd.Name(), func(t *testing.T) {
			m := versionsSetup(t)
			original := m.handler()
			var posts, heads int
			var key, body string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/messages") {
					heads++
					if heads > 1 {
						http.Error(w, "changed", 409)
						return
					}
				}
				if r.Method == "POST" {
					posts++
					raw, _ := io.ReadAll(r.Body)
					r.Body = io.NopCloser(strings.NewReader(string(raw)))
					if posts == 1 {
						key, body = r.Header.Get("Idempotency-Key"), string(raw)
						w.Header().Set("Location", "/duplicate")
						http.Error(w, "secret text", 307)
						return
					}
					if key == "" || key != r.Header.Get("Idempotency-Key") || body != string(raw) {
						t.Error("selection or key changed")
					}
				}
				original.ServeHTTP(w, r)
			}))
			defer srv.Close()
			cliCfg.Server = srv.URL
			setFlag(t, cmd, "agent", "atlas")
			if cmd == chatEditLastCmd {
				setFlag(t, cmd, "text", "secret text")
				setFlag(t, cmd, "idempotency-key", "private-key")
			}
			run := func() error { return cmd.RunE(cmd, []string{"c_abc123"}) }
			if err := run(); err == nil || !strings.Contains(err.Error(), "unknown") || strings.Contains(err.Error(), "secret") {
				t.Fatal(err)
			}
			files, _ := filepath.Glob(filepath.Join(filepath.Dir(os.Getenv("CREWSHIP_CONFIG")), "attempts", "*.json"))
			if len(files) != 1 {
				t.Fatal(files)
			}
			record, err := os.ReadFile(files[0])
			if err != nil || strings.Contains(string(record), "secret text") || strings.Contains(string(record), "private-key") || strings.Contains(string(record), "fake-token") {
				t.Fatal("unsafe record")
			}
			if cmd == chatEditLastCmd {
				setFlag(t, cmd, "text", "different")
				if err := run(); err == nil {
					t.Fatal("accepted changed edit")
				}
				setFlag(t, cmd, "text", "secret text")
			}
			if err := run(); err != nil {
				t.Fatal(err)
			}
			if heads != 1 || posts != 2 {
				t.Fatal(heads, posts)
			}
		})
	}
}

func TestChatRetrySerializesThroughCleanup(t *testing.T) {
	m := versionsSetup(t)
	setFlag(t, chatAnswerAgainCmd, "agent", "atlas")
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var first sync.Once
	var mu sync.Mutex
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			mu.Lock()
			keys = append(keys, r.Header.Get("Idempotency-Key"))
			n := len(keys)
			mu.Unlock()
			if n == 1 {
				first.Do(func() { close(entered) })
				<-release
			}
			if n == 2 {
				http.Error(w, "lost", 502)
				return
			}
		}
		m.handler().ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer unblock()
	client := cli.NewClient(srv.URL, "token", "cabcdefghijklmnopqrs")
	run := func() error { return runVersionedChat(chatAnswerAgainCmd, client, "c_abc123", "") }
	done := make(chan error, 1)
	go func() { done <- run() }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("no POST")
	}
	blocked := run()
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if blocked == nil || !strings.Contains(blocked.Error(), "lock") {
		t.Fatalf("concurrent retry reached the server: %v", blocked)
	}
	if err := run(); err == nil {
		t.Fatal("missing uncertainty")
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 3 || keys[0] == keys[1] || keys[1] != keys[2] {
		t.Fatal("lost the next pending attempt")
	}
}

func TestChatRetryUnsafeState(t *testing.T) {
	for _, mode := range []string{"permissions", "broken", "cleanup"} {
		t.Run(mode, func(t *testing.T) {
			m := versionsSetup(t)
			setFlag(t, chatAnswerAgainCmd, "agent", "atlas")
			var path string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" && mode == "cleanup" {
					if err := os.Remove(path); err != nil {
						t.Error(err)
					}
					if err := os.Mkdir(path, 0700); err != nil {
						t.Error(err)
					}
					if err := os.WriteFile(filepath.Join(path, "keep"), nil, 0600); err != nil {
						t.Error(err)
					}
				}
				m.handler().ServeHTTP(w, r)
			}))
			defer srv.Close()
			client := cli.NewClient(srv.URL, "token", "cabcdefghijklmnopqrs")
			var err error
			path, err = commandAttemptPath(client, "chat", "c_abc123", "answer-again", "")
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "permissions":
				if runtime.GOOS == "windows" {
					t.Skip("POSIX mode bits")
				}
				if err := os.Chmod(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
			case "broken":
				if err := os.WriteFile(path, []byte("{secret"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err = runVersionedChat(chatAnswerAgainCmd, client, "c_abc123", "")
			if err == nil || strings.Contains(err.Error(), "secret") || mode == "broken" && !strings.Contains(err.Error(), path) {
				t.Fatalf("missing state error: %v", err)
			}
			if mode != "cleanup" && m.call("POST", "/answer-again") != nil {
				t.Fatal("sent despite unsafe state")
			}
		})
	}
}

func attemptTestIdentity(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" || r.URL.Path != "/api/v1/auth/cli-token/validate" {
		http.NotFound(w, r)
		return
	}
	switch r.Header.Get("Authorization") {
	case "Bearer token-B":
		io.WriteString(w, `{"valid":true,"user_id":"account-B"}`)
	case "Bearer unverified":
		http.Error(w, `{"valid":true,"user_id":"account-A"}`, 503)
	case "Bearer invalid":
		io.WriteString(w, `{"valid":false,"user_id":"account-A"}`)
	default:
		io.WriteString(w, `{"valid":true,"user_id":"account-A"}`)
	}
}

func TestChatRetryAcrossLogin(t *testing.T) {
	for _, cmd := range []*cobra.Command{chatEditLastCmd, chatAnswerAgainCmd} {
		t.Run(cmd.Name(), func(t *testing.T) {
			m := versionsSetup(t)
			setFlag(t, cmd, "agent", "atlas")
			var mu sync.Mutex
			var keys []string
			var heads int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if strings.HasSuffix(r.URL.Path, "/messages") {
					heads++
				}
				if r.Method == "POST" {
					keys = append(keys, r.Header.Get("Idempotency-Key"))
					if len(keys) == 1 {
						http.Error(w, "lost", 502)
						return
					}
				}
				m.handler().ServeHTTP(w, r)
			}))
			defer srv.Close()
			run := func(token string) error {
				c := cli.NewClient(srv.URL, token, "cabcdefghijklmnopqrs")
				return runVersionedChat(cmd, c, "c_abc123", "same edit")
			}
			if err := run("token-A"); err == nil {
				t.Fatal("expected uncertain outcome")
			}
			if err := run("token-B"); err != nil {
				t.Fatal(err)
			}
			for _, token := range []string{"unverified", "invalid"} {
				if err := run(token); err == nil {
					t.Error("unverified account sent a request")
				}
			}
			if err := run("token-A2"); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if heads != 2 || len(keys) != 3 || keys[0] != keys[2] || keys[1] == keys[0] {
				t.Fatalf("expected two selections and three submissions, got %d and %d", heads, len(keys))
			}
		})
	}
}
