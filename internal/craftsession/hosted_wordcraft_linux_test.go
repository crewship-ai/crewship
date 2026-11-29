//go:build real_wordcraft_engine

package craftsession

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

func TestHostedWordCraftReadsAndPreparesAppendFromImportedDOCX(t *testing.T) {
	modulePath, pin := os.Getenv("WORDCRAFT_ENGINE_WASM"), os.Getenv("WORDCRAFT_ENGINE_WASM_SHA256")
	module, err := os.ReadFile(modulePath)
	if err != nil || len(pin) != 64 {
		t.Fatal("set WORDCRAFT_ENGINE_WASM and WORDCRAFT_ENGINE_WASM_SHA256 for the pinned WASI package")
	}
	engine, err := craftengine.NewWASM("wordcraft", module, pin, craftengine.Limits{})
	if err != nil {
		t.Fatal("load pinned WASI", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	dir := t.TempDir()
	root := engine.Root(dir)
	marker := "Crewship synthetic Word MCP qualification"
	for _, args := range [][]string{
		{"run", "--template", "blank", "--cmd", `text.insert={"text":"` + marker + `"}`, "--save", root + "/fixture.docx"},
		{"convert", root + "/fixture.docx", root + "/document.json"},
	} {
		var stderr bytes.Buffer
		if err := engine.Run(ctx, dir, args, io.Discard, &stderr); err != nil {
			t.Fatalf("prepare DOCX fixture: %v: %s", err, stderr.String())
		}
	}
	doc, err := os.ReadFile(filepath.Join(dir, "document.json"))
	if err != nil {
		t.Fatal("read native DOCX import", err)
	}
	manager := NewManager(Config{
		Launch: ExecLauncher("wordcraft", modulePath, pin, 1024), HostedWordcraft: true,
	})
	t.Cleanup(manager.Close)
	key := HostedDocumentKey{WorkspaceID: "workspace", PageID: "page", Version: 3, EnginePin: pin}
	reader, release, err := manager.AcquireHostedWordCraftReader(ctx, key, func() ([]byte, error) { return doc, nil })
	if err != nil {
		t.Fatal("open hosted WordCraft reader", err)
	}
	defer release()
	for _, name := range []string{"get_text", "inspect_document"} {
		raw, err := reader.HostedWordCraftRead(ctx, name)
		if err != nil || !bytes.Contains(raw, []byte(marker)) {
			t.Fatalf("%s omitted the imported marker: %s (%v)", name, raw, err)
		}
	}
	if _, err := reader.HostedWordCraftRead(ctx, "open_document"); !errors.Is(err, ErrRefused) {
		t.Fatalf("unexpected open_document result: %v", err)
	}
	if _, err := reader.HostedWordCraftRead(ctx, "type_text"); !errors.Is(err, ErrRefused) {
		t.Fatalf("unexpected type_text result: %v", err)
	}
	if _, err := manager.PrepareHostedWordCraftAppend(ctx, doc, " appended"); !errors.Is(err, ErrBusy) {
		t.Fatalf("writer overlapped an active reader: %v", err)
	}
	release()
	candidate, err := manager.PrepareHostedWordCraftAppend(ctx, doc, " appended")
	if err != nil {
		t.Fatal("prepare hosted WordCraft append", err)
	}
	key.Version++
	edited, releaseEdited, err := manager.AcquireHostedWordCraftReader(ctx, key, func() ([]byte, error) { return candidate, nil })
	if err != nil {
		t.Fatal("reopen candidate", err)
	}
	defer releaseEdited()
	text, err := edited.HostedWordCraftRead(ctx, "get_text")
	if err != nil || !bytes.Contains(text, []byte(marker+" appended")) {
		t.Fatalf("reopened WordCraft candidate omitted the appended text: %s (%v)", text, err)
	}

}
