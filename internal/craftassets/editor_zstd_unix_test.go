//go:build linux || darwin

package craftassets

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/crewship-ai/crewship/internal/editororigin"
)

func TestEditorZstdReplacedAfterActivation(t *testing.T) {
	body := bytes.Repeat([]byte("editor wasm"), 10000)
	manifest, err := json.Marshal(map[string]any{"source_commit": strings.Repeat("a", 40), "files": map[string]string{"app.wasm": digest(body), "index.html": digest([]byte(indexBytes))}})
	if err != nil {
		t.Fatal(err)
	}
	pin := digest(manifest)
	dir := t.TempDir()
	inst := &Installed{Dir: dir, files: os.DirFS(dir)}
	inst.Component.Application = "wordcraft"
	inst.Component.Editor.Digest = pin
	prefix := "wordcraft/editor/" + pin + "/"
	if err := os.MkdirAll(filepath.Join(dir, prefix), 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"app.wasm": body, "index.html": []byte(indexBytes), "manifest.json": manifest} {
		f := File{Path: prefix + name + ".zst", Size: int64(len(data)), SHA256: digest(data)}
		if err := os.WriteFile(filepath.Join(dir, f.Path), compress(t, data), 0600); err != nil {
			t.Fatal(err)
		}
		inst.Component.Editor.Files = append(inst.Component.Editor.Files, f)
	}
	source := inst.EditorPackages()
	h, err := editororigin.New(editororigin.Options{SameHost: true, StudioOrigin: "https://studio.example.test", ApplicationPackages: source})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, prefix, "app.wasm.zst")
	if err := os.Rename(path, path+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("app.wasm.zst.original", path); err != nil {
		t.Fatal(err)
	}
	if f, err := source.(*lazyPackages).OpenEditorZstd(pin + "/app.wasm"); err == nil {
		f.Close()
		t.Fatal("followed a replacement symlink")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	const clients = 8
	start := make(chan struct{})
	done := make(chan *httptest.ResponseRecorder, clients)
	for range clients {
		go func() {
			r := httptest.NewRequest("GET", "https://studio.example.test/_editor/b/"+pin+"/app.wasm", nil)
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Sec-Fetch-Dest", "empty")
			r.Header.Set("Accept-Encoding", "zstd")
			w := httptest.NewRecorder()
			<-start
			h.ServeHTTP(w, r)
			done <- w
		}()
	}
	close(start)
	dec, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	deadline := time.After(5 * time.Second)
	for range clients {
		select {
		case w := <-done:
			got, err := dec.DecodeAll(w.Body.Bytes(), nil)
			if w.Code != 200 || w.Header().Get("Content-Encoding") != "zstd" || err != nil || !bytes.Equal(got, body) {
				t.Fatalf("fallback: status %d, decode %v", w.Code, err)
			}
		case <-deadline:
			t.Fatal("first requests blocked on a replacement FIFO")
		}
	}
}
