package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/localfs"
)

func savingServer(t *testing.T) (opsClient, *localfs.Provider) {
	t.Helper()
	store, err := localfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := opsClient{t, newContainerFallbackServer(t, store, &recordingContainer{mockContainer: &mockContainer{}})}
	if rr := c.save("crewX/alex/a.md", "original", nil); rr.Code != http.StatusOK {
		t.Fatalf("first save: %d %s", rr.Code, rr.Body)
	}
	return c, store
}

func (c opsClient) saveReader(p string, r io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	c.t.Helper()
	req := httptest.NewRequest("PUT", "/crews/crewX/files/save?path="+p, r)
	req.SetPathValue("id", "crewX")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	c.s.ipcMux.ServeHTTP(rr, req)
	return rr
}

// afterReader runs f when everything before it was read, then ends with err.
type afterReader struct {
	f   func()
	err error
}

func (r afterReader) Read([]byte) (int, error) {
	if r.f != nil {
		r.f()
	}
	return 0, r.err
}

// An upload that breaks off half way leaves the earlier file and its version.
func TestHandleFileSave_BrokenUploadKeepsTheFile(t *testing.T) {
	c, _ := savingServer(t)
	before, _ := c.stat("crewX/alex/a.md")
	rr := c.saveReader("crewX/alex/a.md", io.MultiReader(strings.NewReader("NEW"), afterReader{err: io.ErrUnexpectedEOF}), nil)
	if rr.Code < 400 {
		t.Errorf("a broken upload answered %d", rr.Code)
	}
	if got := c.read("crewX/alex/a.md"); got != "original" {
		t.Errorf("the file is now %q", got)
	}
	if after, _ := c.stat("crewX/alex/a.md"); after != before {
		t.Errorf("version %s became %s", before, after)
	}
}

// An agent that changes the file during the upload is not overwritten when the
// person said which version they edited. Agents do not take the path lock.
func TestHandleFileSave_PreconditionHoldsUntilTheEnd(t *testing.T) {
	for name, c := range map[string]struct {
		path   string
		header func(tag string) map[string]string
		want   int
	}{
		"If-Match":      {"crewX/alex/a.md", func(tag string) map[string]string { return map[string]string{"If-Match": tag} }, http.StatusPreconditionFailed},
		"If-None-Match": {"crewX/alex/new.md", func(string) map[string]string { return map[string]string{"If-None-Match": "*"} }, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			cl, store := savingServer(t)
			tag, _ := cl.stat("crewX/alex/a.md")
			agent := func() {
				if err := store.Write(context.Background(), c.path, strings.NewReader("written by the agent")); err != nil {
					t.Error(err)
				}
			}
			rr := cl.saveReader(c.path, io.MultiReader(strings.NewReader("NEW"), afterReader{agent, io.EOF}), c.header(tag))
			if rr.Code != c.want {
				t.Errorf("answered %d %s, want %d", rr.Code, rr.Body, c.want)
			}
			if got := cl.read(c.path); got != "written by the agent" {
				t.Errorf("the agent's version is gone: %q", got)
			}
		})
	}
}

func TestHandleFileSave_DiskFullSaysTheFileIsUnchanged(t *testing.T) {
	for _, cause := range []error{syscall.ENOSPC, syscall.EDQUOT} {
		c, _ := savingServer(t)
		rr := c.saveReader("crewX/alex/a.md", io.MultiReader(strings.NewReader("NEW"), afterReader{err: cause}), nil)
		if rr.Code != http.StatusInsufficientStorage || !strings.Contains(rr.Body.String(), "no free space") || !strings.Contains(rr.Body.String(), "unchanged") {
			t.Errorf("%v: %d %s", cause, rr.Code, rr.Body)
		}
		if got := c.read("crewX/alex/a.md"); got != "original" {
			t.Errorf("%v: the file is now %q", cause, got)
		}
		rr = httptest.NewRecorder()
		c.s.replyFileOpError(rr, "copy", "crewX/alex/a.md", errors.Join(errors.New("copy"), cause))
		if rr.Code != http.StatusInsufficientStorage {
			t.Errorf("%v: a copy answers %d", cause, rr.Code)
		}
	}
}

// fullContainer is a crew container whose disk is full.
type fullContainer struct{ *recordingContainer }

func (fullContainer) Exec(context.Context, provider.ExecConfig) (*provider.ExecResult, error) {
	return &provider.ExecResult{ExecID: "e1", Reader: io.NopCloser(strings.NewReader("cat: write error: No space left on device\n"))}, nil
}

func TestHandleFileSave_DiskFullInTheContainer(t *testing.T) {
	store, err := localfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newContainerFallbackServer(t, &permOverwriteStorage{StorageProvider: store, failKey: "crewX/alex/a.md"},
		fullContainer{&recordingContainer{mockContainer: &mockContainer{}, exitCode: 1}})
	rr := opsClient{t, s}.save("crewX/alex/a.md", "new", nil)
	if rr.Code != http.StatusInsufficientStorage || !strings.Contains(rr.Body.String(), "no free space") {
		t.Errorf("%d %s", rr.Code, rr.Body)
	}
}
