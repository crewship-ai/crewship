package craftsession

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

const wordCraftWriteRoot = craftengine.GuestRoot + "/out"
const maxWordCraftDocument = 32 << 20

// PrepareHostedWordCraftAppend uses a private writer and returns a candidate.
// The caller must validate, authorize and commit the candidate independently.
func (m *Manager) PrepareHostedWordCraftAppend(ctx context.Context, document []byte, text string) ([]byte, error) {
	if !m.cfg.HostedWordcraft || len(document) > maxWordCraftDocument || !json.Valid(document) ||
		len(text) == 0 || len(text) > 8<<10 || !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return nil, ErrRefused
	}
	release, err := m.ReserveHostedExclusive()
	if err != nil {
		return nil, err
	}
	defer release()
	dir, err := os.MkdirTemp(m.cfg.TempRoot, "wordcraft-mcp-writer-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	input := craftengine.GuestRoot + "/document.json"
	if err := os.WriteFile(filepath.Join(dir, "document.json"), document, 0o600); err != nil {
		return nil, err
	}
	if err := os.Mkdir(filepath.Join(dir, "out"), 0o700); err != nil {
		return nil, err
	}
	args := []string{"mcp", wordCraftReadRoot, craftengine.GuestRoot, "--automation-write-root", wordCraftWriteRoot}
	ctx, cancel := context.WithTimeout(ctx, m.cfg.OpenTimeout)
	defer cancel()
	worker, err := m.cfg.Launch(ctx, dir, args)
	if err != nil {
		return nil, err
	}
	defer func() {
		worker.Kill()
		_ = worker.Close()
	}()
	if initializeMCPWorker(ctx, worker) != nil || openHostedWordCraft(ctx, worker, input) != nil {
		return nil, ErrLost
	}
	if err := wordCraftMCPTool(ctx, worker, "execute", map[string]string{"command": "caret.docEnd"}); err != nil {
		return nil, err
	}
	if err := wordCraftMCPTool(ctx, worker, "type_text", map[string]string{"text": text}); err != nil {
		return nil, err
	}
	if err := wordCraftMCPTool(ctx, worker, "save_document", map[string]string{"path": wordCraftWriteRoot + "/document.json"}); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "out", "document.json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxWordCraftDocument {
		return nil, ErrRefused
	}
	candidate, err := os.ReadFile(path)
	if err != nil || len(candidate) > maxWordCraftDocument || !json.Valid(candidate) {
		return nil, ErrRefused
	}
	return candidate, nil
}
