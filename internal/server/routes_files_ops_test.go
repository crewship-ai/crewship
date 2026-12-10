package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/stagedupload"
)

type opsClient struct {
	t *testing.T
	s *Server
}

func (c opsClient) do(method, target string, body string, headers map[string]string) *httptest.ResponseRecorder {
	c.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.SetPathValue("id", "crewX")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	c.s.ipcMux.ServeHTTP(rr, req)
	return rr
}

func (c opsClient) save(p, body string, headers map[string]string) *httptest.ResponseRecorder {
	return c.do("PUT", "/crews/crewX/files/save?path="+url.QueryEscape(p), body, headers)
}

func (c opsClient) move(from, to string, copy bool) *httptest.ResponseRecorder {
	q := "/crews/crewX/files/move?from=" + url.QueryEscape(from) + "&to=" + url.QueryEscape(to)
	if copy {
		q += "&copy=true"
	}
	return c.do("POST", q, "", nil)
}

func (c opsClient) read(key string) string {
	c.t.Helper()
	r, err := c.s.storage.Read(c.t.Context(), key)
	if err != nil {
		return "<missing>"
	}
	defer r.Close()
	b, _ := io.ReadAll(r)
	return string(b)
}

func (c opsClient) stat(p string) (string, int) {
	rr := c.do("GET", "/crews/crewX/files/stat?path="+url.QueryEscape(p), "", nil)
	var body struct {
		ETag string `json:"etag"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	return body.ETag, rr.Code
}

func TestCrewFileOps_MkdirMoveCopyAndVersions(t *testing.T) {
	s, _ := newFileServer(t)
	c := opsClient{t, s}
	if rr := c.save("crewX/alex/notes/a.md", "one", nil); rr.Code != http.StatusOK {
		t.Fatalf("seed: %d %s", rr.Code, rr.Body.String())
	}
	if rr := c.save("shared/brief.md", "brief", nil); rr.Code != http.StatusOK {
		t.Fatalf("seed shared: %d", rr.Code)
	}

	// mkdir, and a taken name is 409.
	if rr := c.do("POST", "/crews/crewX/files/mkdir?path="+url.QueryEscape("crewX/alex/reports"), "", nil); rr.Code != http.StatusOK {
		t.Fatalf("mkdir: %d %s", rr.Code, rr.Body.String())
	}
	if rr := c.do("POST", "/crews/crewX/files/mkdir?path="+url.QueryEscape("crewX/alex/reports"), "", nil); rr.Code != http.StatusConflict {
		t.Errorf("mkdir again: %d, want 409", rr.Code)
	}

	// Rename within a folder, move across folders and across trees.
	if rr := c.move("crewX/alex/notes/a.md", "crewX/alex/notes/b.md", false); rr.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", rr.Code, rr.Body.String())
	}
	if got := c.read("crewX/alex/notes/b.md"); got != "one" {
		t.Errorf("renamed content = %q", got)
	}
	if got := c.read("crewX/alex/notes/a.md"); got != "<missing>" {
		t.Errorf("old name still there: %q", got)
	}
	if rr := c.move("crewX/alex/notes/b.md", "shared/inbox/b.md", false); rr.Code != http.StatusOK {
		t.Fatalf("move to shared: %d %s", rr.Code, rr.Body.String())
	}
	if got := c.read("crews/crewX/shared/inbox/b.md"); got != "one" {
		t.Errorf("moved to shared = %q", got)
	}
	// Copy leaves the source; a copy onto a taken name is 409.
	if rr := c.move("shared/inbox/b.md", "crewX/alex/b-copy.md", true); rr.Code != http.StatusOK {
		t.Fatalf("copy: %d %s", rr.Code, rr.Body.String())
	}
	if c.read("crews/crewX/shared/inbox/b.md") != "one" || c.read("crewX/alex/b-copy.md") != "one" {
		t.Errorf("copy lost a side")
	}
	if rr := c.move("shared/brief.md", "shared/inbox/b.md", false); rr.Code != http.StatusConflict {
		t.Errorf("move onto a taken name: %d, want 409", rr.Code)
	}
	// Folder copy and move, never into itself.
	if rr := c.move("crewX/alex/notes", "crewX/alex/notes/inner", false); rr.Code != http.StatusBadRequest {
		t.Errorf("move into itself: %d", rr.Code)
	}
	c.save("crewX/alex/reports/q1/x.md", "x", nil)
	if rr := c.move("crewX/alex/reports", "shared/reports", true); rr.Code != http.StatusOK {
		t.Fatalf("copy folder: %d %s", rr.Code, rr.Body.String())
	}
	if got := c.read("crews/crewX/shared/reports/q1/x.md"); got != "x" {
		t.Errorf("folder copy = %q", got)
	}

	// Layout: run records and place roots are not moved, nothing lands in runs.
	if err := s.storage.Write(t.Context(), "crewX/alex/runs/r1/out.txt", strings.NewReader("run")); err != nil {
		t.Fatal(err)
	}
	for _, m := range [][2]string{
		{"crewX/alex/runs/r1/out.txt", "crewX/alex/out.txt"},
		{"crewX/alex/b-copy.md", "crewX/alex/runs/r1/b.md"},
		{"crewX/alex", "crewX/bob"},
		{"crewX/alex/attachments", "crewX/alex/att"},
		{"shared", "crewX/alex/shared"},
	} {
		if rr := c.move(m[0], m[1], false); rr.Code != http.StatusForbidden {
			t.Errorf("move %s → %s: %d, want 403", m[0], m[1], rr.Code)
		}
	}
	// A run record may be copied out (Copy to <agent>'s home).
	if rr := c.move("crewX/alex/runs/r1/out.txt", "crewX/alex/from-run.txt", true); rr.Code != http.StatusOK {
		t.Errorf("copy out of a run: %d %s", rr.Code, rr.Body.String())
	}

	// Versions: a Replace with the tag seen goes; a stale tag is 412; a new
	// file onto a taken name is 409.
	tag, code := c.stat("crewX/alex/b-copy.md")
	if code != http.StatusOK || tag == "" {
		t.Fatalf("stat: %d %q", code, tag)
	}
	if rr := c.save("crewX/alex/b-copy.md", "two", map[string]string{"If-Match": tag}); rr.Code != http.StatusOK {
		t.Fatalf("replace with the seen version: %d %s", rr.Code, rr.Body.String())
	}
	if rr := c.save("crewX/alex/b-copy.md", "three", map[string]string{"If-Match": tag}); rr.Code != http.StatusPreconditionFailed {
		t.Errorf("replace with a stale version: %d, want 412", rr.Code)
	}
	if got := c.read("crewX/alex/b-copy.md"); got != "two" {
		t.Errorf("stale replace wrote: %q", got)
	}
	if rr := c.save("crewX/alex/b-copy.md", "new", map[string]string{"If-None-Match": "*"}); rr.Code != http.StatusConflict {
		t.Errorf("new file on a taken name: %d, want 409", rr.Code)
	}
	if rr := c.save("crewX/alex/fresh.md", "new", map[string]string{"If-None-Match": "*"}); rr.Code != http.StatusOK {
		t.Errorf("new file on a free name: %d", rr.Code)
	}

	// The trash folders are not listed and not written to directly.
	if rr := c.move("crewX/alex/fresh.md", "crewX/.trash/t1/fresh.md", false); rr.Code != http.StatusOK {
		t.Fatalf("move to trash: %d %s", rr.Code, rr.Body.String())
	}
	if rr := c.save("crewX/.trash/t1/other.md", "x", nil); rr.Code != http.StatusForbidden {
		t.Errorf("save into the trash: %d", rr.Code)
	}
	rr := c.do("GET", "/crews/crewX/files?recursive=true", "", nil)
	if strings.Contains(rr.Body.String(), ".trash") {
		t.Errorf("listing shows the trash: %s", rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"etag":"`) {
		t.Errorf("listing has no version tags: %s", rr.Body.String())
	}
}

// A file accepted while the crew was idle waits in staging. Deleting it
// before the crew starts moves it to the server's own trash (the crew's
// trash folders belong to the agent user), the agent never receives it, and
// it can be restored as pending or deleted for good.
func TestCrewFileOps_TrashPendingUpload(t *testing.T) {
	s, _ := newFileServer(t)
	c := opsClient{t, s}
	for _, tc := range []struct{ key, from, trash, trashDir string }{
		{"crewX/alex/draft.md", "crewX/alex/draft.md", "crewX/.trash/t1/draft.md", "crewX/.trash/t1"},
		{"crews/crewX/shared/plan.md", "shared/plan.md", "shared/.trash/t2/plan.md", "shared/.trash/t2"},
	} {
		staged, ok := stagedupload.Key("crewX", tc.key)
		if !ok {
			t.Fatalf("%s is not stageable", tc.key)
		}
		if err := s.storage.Write(t.Context(), staged, strings.NewReader("pending")); err != nil {
			t.Fatal(err)
		}
		trashKey, _ := resolveCrewFileKey("crewX", tc.trash)
		if rr := c.move(tc.from, tc.trash, false); rr.Code != http.StatusOK {
			t.Fatalf("trash a pending %s: %d %s", tc.key, rr.Code, rr.Body.String())
		}
		if got := c.read(pendingTrashKey(trashKey)); got != "pending" {
			t.Errorf("the server's trash holds %q for %s, want the pending bytes", got, tc.key)
		}
		if got := c.read(staged); got != "<missing>" {
			t.Errorf("%s still waits for the agent: %q", tc.key, got)
		}
		if got := c.read(trashKey); got != "<missing>" {
			t.Errorf("%s was written into the crew's own trash: %q", tc.key, got)
		}

		// Restore: pending again, under the name it is restored to.
		rr := c.move(tc.trash, tc.from, false)
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"pending":true`) {
			t.Fatalf("restore a pending %s: %d %s", tc.key, rr.Code, rr.Body.String())
		}
		if got := c.read(staged); got != "pending" {
			t.Errorf("restored %s waits with %q", tc.key, got)
		}
		if got := c.read(pendingTrashKey(trashKey)); got != "<missing>" {
			t.Errorf("restored %s is still in the trash", tc.key)
		}

		// Trash again, then Delete forever.
		if rr := c.move(tc.from, tc.trash, false); rr.Code != http.StatusOK {
			t.Fatalf("trash again: %d %s", rr.Code, rr.Body.String())
		}
		if rr := c.do("DELETE", "/crews/crewX/files/delete?path="+url.QueryEscape(tc.trashDir), "", nil); rr.Code != http.StatusOK {
			t.Fatalf("delete forever: %d %s", rr.Code, rr.Body.String())
		}
		if got := c.read(pendingTrashKey(trashKey)); got != "<missing>" {
			t.Errorf("%s survived Delete forever: %q", tc.key, got)
		}
	}
}

// The in-container half: every path stays in its tree, nothing lands on a
// taken name, and a link planted by an agent does not carry a move out.
func TestCrewFileOpScript(t *testing.T) {
	requireShellTools(t)
	tmp := t.TempDir()
	out, shared, outside := filepath.Join(tmp, "output"), filepath.Join(tmp, "shared"), filepath.Join(tmp, "outside")
	for _, d := range []string{filepath.Join(out, "alex"), shared, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(out, "alex", "a.md"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(out, "alex", "escape")); err != nil {
		t.Fatal(err)
	}
	run := func(env ...string) int {
		cmd := exec.Command("sh", "-c", crewFileOpScript) // #nosec G204 — the script under test
		cmd.Env = append(os.Environ(), env...)
		if err := cmd.Run(); err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return ee.ExitCode()
			}
			t.Fatal(err)
		}
		return 0
	}
	move := func(op, src, dest string) int {
		return run("OP="+op, "SRC="+src, "SRC_FENCE="+out, "DEST="+dest, "DEST_FENCE="+shared)
	}
	if code := move("copy", filepath.Join(out, "alex", "a.md"), filepath.Join(shared, "in", "a.md")); code != 0 {
		t.Fatalf("copy across trees: exit %d", code)
	}
	if code := move("move", filepath.Join(out, "alex", "a.md"), filepath.Join(shared, "in", "a.md")); code != 6 {
		t.Errorf("move onto a taken name: exit %d, want 6", code)
	}
	if code := move("move", filepath.Join(out, "alex", "missing.md"), filepath.Join(shared, "m.md")); code != 5 {
		t.Errorf("move of a missing file: exit %d, want 5", code)
	}
	if code := run("OP=mkdir", "DEST="+filepath.Join(out, "alex", "escape", "new"), "DEST_FENCE="+out); code != 3 {
		t.Errorf("mkdir through a planted link: exit %d, want 3", code)
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); err == nil {
		t.Error("a folder was created outside the tree")
	}
	if code := run("OP=move", "SRC="+filepath.Join(out, "alex", "a.md"), "SRC_FENCE="+out, "DEST="+filepath.Join(out, "alex", "escape", "a.md"), "DEST_FENCE="+out); code != 3 {
		t.Errorf("move through a planted link: exit %d, want 3", code)
	}
	if code := move("move", filepath.Join(out, "alex", "a.md"), filepath.Join(shared, "b.md")); code != 0 {
		t.Errorf("move across trees: exit %d", code)
	}
	if _, err := os.Stat(filepath.Join(out, "alex", "a.md")); err == nil {
		t.Error("the moved file is still at its source")
	}
}

// crewshipd refuses on its own to carry a folder that encloses another
// audience or generated configuration, and to land anything in a
// configuration folder, whatever the caller decided.
func TestCrewFileOps_FoldersEnclosingOtherAudiencesStay(t *testing.T) {
	s, _ := newFileServer(t)
	c := opsClient{t, s}
	for key, body := range map[string]string{
		"crewX/alex/attachments/chatPriv/a1/secret.pdf": "PRIVATE-ATT",
		"crewX/alex/runs/run1/out.txt":                  "RUNREC",
		"crewX/alex/.codex/auth.json":                   "TOKEN",
		"crewX/alex/notes/a.md":                         "note",
	} {
		if err := s.storage.Write(t.Context(), key, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		from, to string
		copy     bool
	}{
		{"crewX/alex/attachments", "shared/loot", true},
		{"crewX/alex/runs", "shared/loot", true},
		{"crewX/alex/.codex", "shared/loot", true},
		{"crewX/alex/.codex", "crewX/alex/codex2", false},
		{"crewX/alex/notes", "crewX/alex/.codex/notes", false},
		{"crewX/alex/notes/a.md", "crewX/alex/.gemini/a.md", true},
	} {
		if rr := c.move(tc.from, tc.to, tc.copy); rr.Code != http.StatusForbidden {
			t.Errorf("move %s -> %s (copy=%v): %d %s", tc.from, tc.to, tc.copy, rr.Code, rr.Body.String())
		}
	}
	for _, leaked := range []string{"crews/crewX/shared/loot/chatPriv/a1/secret.pdf", "crews/crewX/shared/loot/run1/out.txt", "crews/crewX/shared/loot/auth.json", "crewX/alex/codex2/auth.json"} {
		if got := c.read(leaked); got != "<missing>" {
			t.Errorf("%s = %q, want nothing", leaked, got)
		}
	}
	if rr := c.move("crewX/alex/notes", "shared/notes", true); rr.Code != http.StatusOK || c.read("crews/crewX/shared/notes/a.md") != "note" {
		t.Errorf("plain folder copy: %d %s", rr.Code, rr.Body.String())
	}
}
