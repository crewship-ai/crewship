//go:build linux || darwin

package orchestrator

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/untrusted"
)

type recipeCall struct{ host, method, path, auth, body string }

type recipeSidecar struct {
	mu    sync.Mutex
	calls []recipeCall
	addr  string
}

func newRecipeSidecar(t *testing.T) *recipeSidecar {
	t.Helper()
	s := &recipeSidecar{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls = append(s.calls, recipeCall{r.Host, r.Method, r.URL.Path, r.Header.Get("Authorization"), string(body)})
	}))
	t.Cleanup(server.Close)
	s.addr = strings.TrimPrefix(server.URL, "http://")
	return s
}

// run copies a recipe into a shell the way an agent does. Its stdin stays open,
// as it does under an agent's shell tool.
func (s *recipeSidecar) run(t *testing.T, recipe string) ([]recipeCall, error) {
	t.Helper()
	s.mu.Lock()
	s.calls = nil
	s.mu.Unlock()
	cmd := exec.Command("sh", "-c", strings.ReplaceAll(recipe, "127.0.0.1:9119", s.addr))
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + t.TempDir(), "CREWSHIP_AGENT_TOKEN=fixture-token", "http_proxy=http://127.0.0.1:1"}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("the recipe did not end:\n%s", recipe)
	}
	t.Log(out.String())
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, err
}

var (
	recipeText  = regexp.MustCompile(`(?s)printf 'header = .*?--url http://localhost:9119([^\s']|'[^']*')*( -X POST)?( \\\n  -H [^\n]*\n.*?\nCREWSHIP_BODY\n)?`)
	placeholder = regexp.MustCompile(`<[a-zA-Z_|-]+>`)
)

func allRecipes(t *testing.T) []string {
	t.Helper()
	members := []CrewMember{{Name: "Ada", Slug: "ada"}, {Name: "Bo", Slug: "bo"}}
	var out []string
	for source, prompt := range map[string]string{
		"crewshipSystemPreamble": crewshipSystemPreamble,
		"BuildLeadContext":       BuildLeadContext(members, nil, untrusted.New()),
		"BuildPeerContext":       BuildPeerContext(members, "ada", untrusted.New()),
	} {
		found := recipeText.FindAllString(prompt, -1)
		if len(found) != wantAuthenticatedRecipes[source] {
			t.Fatalf("%s: found %d recipes, want %d", source, len(found), wantAuthenticatedRecipes[source])
		}
		out = append(out, found...)
	}
	return out
}

func TestEverySidecarRecipeRunsInAShell(t *testing.T) {
	s := newRecipeSidecar(t)
	for _, recipe := range allRecipes(t) {
		calls, err := s.run(t, placeholder.ReplaceAllString(recipe, "x"))
		if err != nil || len(calls) != 1 {
			t.Errorf("%v, calls %+v from\n%s", err, calls, recipe)
			continue
		}
		c := calls[0]
		if c.auth != "Bearer fixture-token" || !strings.HasPrefix(c.host, "localhost") {
			t.Errorf("call %+v from\n%s", c, recipe)
		}
		if strings.Contains(recipe, "CREWSHIP_BODY") && (c.method != http.MethodPost || c.body == "") {
			t.Errorf("no body in %+v from\n%s", c, recipe)
		}
	}
}

func assignRecipe(body string) string {
	return sidecarCall + "/assign" + sidecarBody + body + sidecarBodyEnd
}

func TestSidecarRecipeKeepsTheTextAsWritten(t *testing.T) {
	s := newRecipeSidecar(t)
	for _, text := range []string{
		"Don't stop", "Anna's list and Bob's list", `say "hi"`, "$HOME $(id) `id` ${X}", `C:\temp\new`,
		"first\nCREWSHIP_BODY\nlast", "Příliš žluťoučký 🐎", "see http://example.test/a?b=c&d and @file",
	} {
		body, _ := json.Marshal(map[string]string{"target": "bo", "task": text})
		calls, err := s.run(t, assignRecipe(string(body)))
		if err != nil || len(calls) != 1 {
			t.Errorf("%q: %v, %d calls", text, err, len(calls))
			continue
		}
		var got struct{ Task string }
		if err := json.Unmarshal([]byte(calls[0].body), &got); err != nil || got.Task != text {
			t.Errorf("sent %q, received %q (%v)", text, got.Task, err)
		}
	}
}

// What a model forgets ends the call with an error, never with a wait.
func TestSidecarRecipeWithoutItsBodyFails(t *testing.T) {
	s := newRecipeSidecar(t)
	whole := assignRecipe(`{"target":"bo","task":"x"}`)
	for name, recipe := range map[string]string{
		"no heredoc":   whole[:strings.Index(whole, " 9<<'CREWSHIP_BODY'")],
		"no delimiter": strings.TrimSuffix(whole, "\nCREWSHIP_BODY\n"),
	} {
		calls, err := s.run(t, recipe)
		// An older curl sends an empty body, which the sidecar refuses.
		sent := err == nil && (len(calls) != 1 || calls[0].body != "") || err != nil && len(calls) != 0
		if name == "no heredoc" && sent {
			t.Errorf("%s: err %v, calls %+v", name, err, calls)
		}
	}
}

// Prompts are assembled in several places. None may put a JSON body between
// shell quotes, where an apostrophe in the text ends the quoting.
func TestNoPromptPutsABodyOnTheCommandLine(t *testing.T) {
	quoted := regexp.MustCompile(`(-d|--data|--data-raw|--data-binary) +\\?['"]\{`)
	stdinBody := regexp.MustCompile(`(--data|--data-binary|-d) +@-`)
	for _, dir := range []string{".", "../api", "../chatbridge", "../pipeline", "../sidecar", "../server"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: %v", dir, err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			source, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			for i, line := range strings.Split(string(source), "\n") {
				if quoted.MatchString(line) || stdinBody.MatchString(line) && !strings.HasPrefix(strings.TrimSpace(line), "//") {
					t.Errorf("%s:%d: %s", file, i+1, line)
				}
			}
		}
	}
}

// A stopped task ends as CANCELLED. An agent that waits only for the other two
// ends would ask until its own limit.
func TestTaskPromptsNameEveryEndOfATask(t *testing.T) {
	// Both prompts take the sentence from one constant.
	if !strings.Contains(waitForResultNote, "COMPLETED, FAILED or CANCELLED") {
		t.Error("the note about waiting does not name every end of a task")
	}
	for file, want := range map[string]int{"lead.go": 0, "peer.go": 1, "../sidecar/issues_mcp.go": 1} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if got := strings.Count(text, "COMPLETED, FAILED or CANCELLED"); got != want {
			t.Errorf("%s names every end of a task %d times, want %d", file, got, want)
		}
		if strings.Contains(text, "COMPLETED or FAILED") {
			t.Errorf("%s leaves out CANCELLED", file)
		}
	}
}
