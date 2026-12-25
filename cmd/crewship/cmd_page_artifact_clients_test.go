package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestPageArtifactClientsSendTheirRequests(t *testing.T) {
	stub := pageStub(t)
	const base = "/api/v1/pages/demo/artifact/"
	answer := func(*http.Request, []byte) (int, []byte, string) { return 200, []byte(`{}`), "application/json" }
	code := filepath.Join(t.TempDir(), "code")
	values := filepath.Join(t.TempDir(), "values.json")
	for name, text := range map[string]string{code: "garden-7\n", values: `{"style":"Natural"}`} {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const key = "aaaaaaaaaaaaaaaa"
	for _, c := range []struct {
		args               []string
		method, path, want string
	}{
		{[]string{"preview", "demo", "--version", "4", "--show", "tasks=title,due", "--form", "wishes", "--file", "a,b.pdf"}, "POST", "client-preview", `{"collections":{"tasks":["title","due"]},"files":["a,b.pdf"],"forms":["wishes"],"version":4}`},
		{[]string{"preview", "demo", "--version", "5"}, "POST", "client-preview", `{"collections":{},"files":[],"forms":[],"version":5}`},
		{[]string{"approve", "demo", "--version", "4", "--show", "tasks=title,due", "--form", "wishes", "--file", "plan.pdf"}, "PUT", "client-release", `{"base_release":0,"collections":{"tasks":["title","due"]},"files":["plan.pdf"],"forms":["wishes"],"version":4}`},
		{[]string{"approve", "demo", "--version", "4", "--base-release", "2", "--file", "a.jpg", "--remove-location"}, "PUT", "client-release", `{"base_release":2,"collections":{},"files":["a.jpg"],"forms":[],"remove_location":true,"version":4}`},
		{[]string{"approve", "demo", "--version", "4", "--file", "a,b.mp4", "--accept-location", "a,b.mp4"}, "PUT", "client-release", `{"accept_location":["a,b.mp4"],"base_release":0,"collections":{},"files":["a,b.mp4"],"forms":[],"version":4}`},
		{[]string{"add", "demo", "jana@example.com", "--name", "Jana", "--code-file", code}, "POST", "client-links", `{"clients":[{"email":"jana@example.com","name":"Jana"}],"code":"garden-7","expires_in_days":30,"send_email":true}`},
		{[]string{"renew", "demo", "c1", "--no-email", "--expires-in-days", "7"}, "POST", "client-links/c1/renew", `{"expires_in_days":7,"send_email":false}`},
		{[]string{"renew", "demo", "c3", "--no-code"}, "POST", "client-links/c3/renew", `{"code":"","expires_in_days":30,"send_email":true}`},
		{[]string{"public-off", "demo"}, "DELETE", "public-link", ``},
		{[]string{"close", "demo", "c1"}, "PATCH", "client-links/c1", `{"answers_closed":true}`},
		{[]string{"revoke", "demo", "c1"}, "DELETE", "client-links/c1", ``},
		{[]string{"erase", "demo", "c1", "--yes"}, "DELETE", "client-links/c1/data", ``},
		{[]string{"message", "demo", "c1", "Hello", "--key", key}, "POST", "client-links/c1/messages", `{"body":"Hello","key":"` + key + `"}`},
		{[]string{"save-draft", "demo", "wishes", "--version", "4", "--file", values}, "PUT", "answers/wishes", `{"revision":0,"values":{"style":"Natural"},"version":4}`},
		{[]string{"send", "demo", "wishes", "--version", "4", "--revision", "1", "--key", key, "--file", values}, "POST", "answers/wishes", `{"key":"` + key + `","revision":1,"values":{"style":"Natural"},"version":4}`},
	} {
		stub.OnPut(base+c.path, answer)
		stub.OnPost(base+c.path, answer)
		stub.OnPatch(base+c.path, answer)
		stub.OnDelete(base+c.path, answer)
		cmd := newPageArtifactCommand()
		cmd.PersistentPreRun = rootCmd.PersistentPreRun
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetArgs(append([]string{"clients"}, c.args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v", c.args, err)
		}
		calls := stub.CallsFor(c.method, base+c.path)
		if len(calls) == 0 {
			t.Fatalf("%v: no call of %s %s", c.args, c.method, c.path)
		}
		if c.want == "" {
			continue
		}
		var got any
		_ = json.Unmarshal(calls[len(calls)-1].Body, &got)
		if raw, _ := json.Marshal(got); string(raw) != c.want {
			t.Errorf("%v sent %s", c.args, raw)
		}
	}
	cmd := newPageArtifactCommand()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"clients", "erase", "demo", "c2"})
	if cmd.Execute() == nil {
		t.Error("a client's data is erased without a confirmation")
	}
}
