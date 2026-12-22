package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// `crewship agent attachment read <id>` asks the local sidecar with the run's
// own token and prints the content to stdout; a refusal is an error, and a
// non-loopback sidecar never receives the token.
func TestAcceptance_AgentAttachmentRead(t *testing.T) {
	t.Setenv("CREWSHIP_AGENT_TOKEN", "verified-run-token")
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer verified-run-token" {
			t.Error("run token omitted")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/attachment/att-1":
			_, _ = w.Write([]byte(`{"id":"att-1","filename":"notes.txt","content_type":"text/plain","size_bytes":5,` +
				`"encoding":"text","content":"<untrusted>hello</untrusted>","truncated":false}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"Attachment not found"}`))
		}
	}))
	defer host.Close()

	out, err := runChatListCLI(t, host.URL, "agent", "attachment", "read", "att-1", "--sidecar", host.URL)
	if err != nil || !strings.Contains(out, "<untrusted>hello</untrusted>") || !strings.Contains(out, "text/plain, 5 bytes, text") {
		t.Fatalf("read: %v %s", err, out)
	}
	out, err = runChatListCLI(t, host.URL, "agent", "attachment", "read", "att-other", "--sidecar", host.URL)
	if err == nil || !strings.Contains(out, "Attachment not found") {
		t.Fatalf("refusal: %v %s", err, out)
	}
	out, err = runChatListCLI(t, host.URL, "agent", "attachment", "read", "att-1", "--sidecar", "https://example.invalid")
	if err == nil || !strings.Contains(out, "loopback") {
		t.Fatalf("remote sidecar: %v %s", err, out)
	}
}

// The content goes to stdout alone, so `> file` captures exactly it; the
// metadata note goes to stderr, and a cut text names the command that fetches
// the whole file.
func TestWriteAgentAttachment_SplitsContentAndNote(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := writeAgentAttachment(&out, &errOut, "text/csv", "text", "a,b", 600000, true, "att-9"); err != nil {
		t.Fatal(err)
	}
	if out.String() != "a,b\n" {
		t.Errorf("stdout = %q", out.String())
	}
	want := "attachment: text/csv, 600000 bytes, text, truncated to the read budget: only the beginning is shown; " +
		"save the whole file with: crewship agent attachment save att-9 <path>\n"
	if errOut.String() != want {
		t.Errorf("stderr = %q", errOut.String())
	}
}

// A binary attachment cut to the read budget is refused: nothing on stdout, a
// non-zero exit, and the save command named. Printing the prefix made
// `read | base64 -d > book.xlsx` exit 0 with a file nothing could open.
func TestAcceptance_AgentAttachmentRead_RefusesTruncatedBinary(t *testing.T) {
	t.Setenv("CREWSHIP_AGENT_TOKEN", "verified-run-token")
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"att-big","filename":"book.xlsx","content_type":"application/octet-stream",` +
			`"size_bytes":2735965,"encoding":"base64","content":"UEsDBBQAAAAIAA==","truncated":true}`))
	}))
	defer host.Close()
	out, err := runChatListCLI(t, host.URL, "agent", "attachment", "read", "att-big", "--sidecar", host.URL)
	if err == nil {
		t.Fatalf("truncated binary read exited 0: %s", out)
	}
	if strings.Contains(out, "UEsDBBQAAAAIAA==") {
		t.Errorf("the prefix was printed: %s", out)
	}
	if !strings.Contains(out, "2735965 bytes") || !strings.Contains(out, "crewship agent attachment save att-big <path>") {
		t.Errorf("refusal does not name the size and the save command: %s", out)
	}
}

// save streams the exact bytes into place, checked against the size and
// digest the server sent; a stream that does not match leaves nothing behind,
// and an existing file or a symbolic link is never replaced without --force.
func TestAcceptance_AgentAttachmentSave(t *testing.T) {
	t.Setenv("CREWSHIP_AGENT_TOKEN", "verified-run-token")
	payload := bytes.Repeat([]byte("PK\x03\x04workbook-bytes-"), 50000) // ~1 MiB, over the read budget
	sum := sha256.Sum256(payload)
	good := hex.EncodeToString(sum[:])
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer verified-run-token" {
			t.Error("run token omitted")
		}
		switch r.URL.Path {
		case "/attachment/att-1/content":
			w.Header().Set("X-Crewship-Attachment-Size", strconv.Itoa(len(payload)))
			w.Header().Set("X-Crewship-Attachment-Sha256", good)
			_, _ = w.Write(payload)
		case "/attachment/att-doubt/content":
			w.Header().Set("X-Crewship-Attachment-Size", strconv.Itoa(len(payload)))
			w.Header().Set("X-Crewship-Attachment-Sha256", good)
			w.Header().Set("X-Crewship-Attachment-Warning", "Crewship%20cannot%20calculate%20Tr%C5%BEby%21B1.%0A")
			_, _ = w.Write(payload)
		case "/attachment/att-short/content":
			w.Header().Set("X-Crewship-Attachment-Size", strconv.Itoa(len(payload)))
			w.Header().Set("X-Crewship-Attachment-Sha256", good)
			_, _ = w.Write(payload[:524288])
		case "/attachment/att-other/content":
			w.Header().Set("X-Crewship-Attachment-Size", strconv.Itoa(len(payload)))
			w.Header().Set("X-Crewship-Attachment-Sha256", strings.Repeat("0", 64))
			_, _ = w.Write(payload)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"Attachment not found"}`))
		}
	}))
	defer host.Close()
	dir := t.TempDir()
	save := func(args ...string) (string, error) {
		return runChatListCLI(t, host.URL, append([]string{"agent", "attachment", "save"}, append(args, "--sidecar", host.URL)...)...)
	}

	target := filepath.Join(dir, "book.xlsx")
	out, err := save("att-1", target)
	if err != nil || !strings.Contains(out, good) {
		t.Fatalf("save: %v %s", err, out)
	}
	if got, _ := os.ReadFile(target); !bytes.Equal(got, payload) {
		t.Fatalf("saved %d bytes, want the attachment's %d", len(got), len(payload))
	}

	if out, err := save("att-1", target); err == nil || !strings.Contains(out, "already exists") {
		t.Fatalf("existing file replaced without --force: %v %s", err, out)
	}
	if out, err := save("att-1", target, "--force"); err != nil {
		t.Fatalf("--force: %v %s", err, out)
	}

	if out, err := save("att-doubt", filepath.Join(dir, "doubt.xlsx")); err != nil || !strings.Contains(out, "warning: Crewship cannot calculate Tržby!B1.") {
		t.Fatalf("warning: %v %s", err, out)
	}

	link := filepath.Join(dir, "link.xlsx")
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), link); err != nil {
		t.Fatal(err)
	}
	if out, err := save("att-1", link, "--force"); err == nil || !strings.Contains(out, "symbolic link") {
		t.Fatalf("symlink target: %v %s", err, out)
	}

	for _, id := range []string{"att-short", "att-other"} {
		bad := filepath.Join(dir, id+".xlsx")
		out, err := save(id, bad)
		if err == nil || !strings.Contains(out, "nothing was saved") {
			t.Fatalf("%s: a mismatched stream was accepted: %v %s", id, err, out)
		}
		if _, err := os.Stat(bad); !os.IsNotExist(err) {
			t.Errorf("%s: a file was left at the target", id)
		}
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dir, ".crewship-attachment-*")); len(leftovers) != 0 {
		t.Errorf("temporary files left behind: %v", leftovers)
	}

	if out, err := save("att-missing", filepath.Join(dir, "x.xlsx")); err == nil || !strings.Contains(out, "Attachment not found") {
		t.Fatalf("refusal: %v %s", err, out)
	}
	if out, err := save("att-1", filepath.Join(dir, "no-such-dir", "x.xlsx")); err == nil || !strings.Contains(out, "does not exist") {
		t.Fatalf("missing directory: %v %s", err, out)
	}
}

// Two saves racing to the same new path: both pass the early check while
// their bytes stream, and exactly one may publish. The loser fails and the
// winner's file is left whole — a replacing rename would silently lose it.
func TestAcceptance_AgentAttachmentSave_ConcurrentSavesNeverReplace(t *testing.T) {
	t.Setenv("CREWSHIP_AGENT_TOKEN", "verified-run-token")
	bodies := map[string][]byte{
		"/attachment/att-a/content": bytes.Repeat([]byte("A"), 300000),
		"/attachment/att-b/content": bytes.Repeat([]byte("B"), 300000),
	}
	release := make(chan struct{})
	var arrived sync.WaitGroup
	arrived.Add(2)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := bodies[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		sum := sha256.Sum256(body)
		w.Header().Set("X-Crewship-Attachment-Size", strconv.Itoa(len(body)))
		w.Header().Set("X-Crewship-Attachment-Sha256", hex.EncodeToString(sum[:]))
		arrived.Done()
		<-release // both commands are past their early check before either gets bytes
		_, _ = w.Write(body)
	}))
	defer host.Close()
	go func() { arrived.Wait(); close(release) }()

	target := filepath.Join(t.TempDir(), "book.xlsx")
	type result struct {
		out string
		err error
	}
	results := make(chan result, 2)
	for _, id := range []string{"att-a", "att-b"} {
		go func(id string) {
			out, err := runChatListCLI(t, host.URL, "agent", "attachment", "save", id, target, "--sidecar", host.URL)
			results <- result{out, err}
		}(id)
	}
	ok := 0
	for range 2 {
		r := <-results
		if r.err == nil {
			ok++
		} else if !strings.Contains(r.out, "already exists") {
			t.Errorf("loser failed for another reason: %s", r.out)
		}
	}
	if ok != 1 {
		t.Fatalf("%d saves succeeded, want exactly 1", ok)
	}
	got, err := os.ReadFile(target)
	if err != nil || len(got) != 300000 || (got[0] != 'A' && got[0] != 'B') || !bytes.Equal(got, bytes.Repeat(got[:1], 300000)) {
		t.Fatalf("target is not one whole attachment: %d bytes, err %v", len(got), err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".crewship-attachment-*")); len(leftovers) != 0 {
		t.Errorf("temporary files left behind: %v", leftovers)
	}
}

// --json is the explicit escape hatch: the server's answer unchanged, with
// truncated=true for a cut binary, and exit 0. A caller of --json reads the
// flag; the default output is what refuses.
func TestAcceptance_AgentAttachmentRead_JSONKeepsTruncatedContract(t *testing.T) {
	t.Setenv("CREWSHIP_AGENT_TOKEN", "verified-run-token")
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"att-big","encoding":"base64","content":"UEsDBA==","size_bytes":2735965,"truncated":true}`))
	}))
	defer host.Close()
	out, err := runChatListCLI(t, host.URL, "agent", "attachment", "read", "att-big", "--json", "--sidecar", host.URL)
	if err != nil || !strings.Contains(out, `"truncated": true`) || !strings.Contains(out, "UEsDBA==") {
		t.Fatalf("--json: %v %s", err, out)
	}
}
