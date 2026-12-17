package mooring

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

// ErrWordImport means the Word engine did not turn the file into a document:
// it is damaged, protected by a password, not a Word file, or the engine
// failed. It never carries the engine's own output.
var ErrWordImport = errors.New("the Word file could not be converted")

// Word files the pinned engine reads (wordcraft-cli convert: docx, doc [read]),
// each with the signature its bytes start with.
var wordImportMagic = map[string]string{
	"docx": "PK\x03\x04",
	"doc":  "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1",
}

// WordImportable reports whether ext (without the dot, any case) is a Word file
// ImportWordDocument converts.
func WordImportable(ext string) bool {
	_, ok := wordImportMagic[strings.ToLower(ext)]
	return ok
}

// ImportWordDocument converts a Word file into WordCraft's native document
// with the pinned engine's own `convert <in> <out.json>`: the same engine and
// the same command that validate every Word save. It succeeds only when the
// engine confirms the write with its one success line and nothing else, and
// the result is one JSON object within the native size limit. The caller
// publishes the result through the native store, whose validation then runs
// the engine on it once more; nothing here writes a version.
func ImportWordDocument(ctx context.Context, engine craftengine.Engine, source []byte, ext string) ([]byte, error) {
	ext = strings.ToLower(ext)
	magic, known := wordImportMagic[ext]
	if engine == nil || engine.Application() != "wordcraft" || !known || len(source) == 0 || len(source) > 32<<20 || !bytes.HasPrefix(source, []byte(magic)) {
		return nil, ErrWordImport
	}
	ctx, cancel := context.WithTimeout(ctx, ValidationTimeout(len(source)))
	defer cancel()
	select {
	case validationSlots <- struct{}{}:
		defer func() { <-validationSlots }()
	case <-ctx.Done():
		return nil, ErrWordImport
	}
	dir, err := os.MkdirTemp("", "craft-word-import-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	input := "source." + ext
	if err = os.WriteFile(filepath.Join(dir, input), source, 0o600); err != nil {
		return nil, err
	}
	root := engine.Root(dir)
	target := root + "/document.json"
	stdout := &nativeEngineOutput{limit: 64 << 10}
	stderr := &nativeEngineOutput{limit: 64 << 10}
	if err = engine.Run(ctx, dir, []string{"convert", root + "/" + input, target}, stdout, stderr); err != nil {
		return nil, ErrWordImport
	}
	// One success line and nothing else: any warning refuses the file.
	if !EngineWroteOnly(stdout.String(), stderr.String(), "wrote "+target+"\n") {
		return nil, ErrWordImport
	}
	output := filepath.Join(dir, "document.json")
	info, err := os.Lstat(output)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > MaxValidationOutputBytes {
		return nil, ErrWordImport
	}
	f, err := os.Open(output)
	if err != nil {
		return nil, ErrWordImport
	}
	native, err := compactJSON(f, 32<<20)
	_ = f.Close()
	if err != nil || len(native) == 0 || native[0] != '{' || !json.Valid(native) {
		return nil, ErrWordImport
	}
	return native, nil
}

// ErrWordExport means the Word engine did not write the document as a .docx.
// It never carries the engine's own output.
var ErrWordExport = errors.New("the Word document could not be exported")

// MaxWordExportBytes bounds the .docx ExportWordDocument hands back.
const MaxWordExportBytes = 64 << 20

// ExportWordDocument writes WordCraft's native document as a .docx with the
// pinned engine's own `convert <document.json> <out.docx>`, the command the
// import uses in the other direction. It succeeds only when the engine
// confirms the write with its one success line and nothing else, and the
// result is a zip within MaxWordExportBytes. Nothing here reads or writes a
// version.
func ExportWordDocument(ctx context.Context, engine craftengine.Engine, native []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(native)
	if engine == nil || engine.Application() != "wordcraft" || len(trimmed) == 0 || len(native) > 32<<20 || trimmed[0] != '{' {
		return nil, ErrWordExport
	}
	ctx, cancel := context.WithTimeout(ctx, ValidationTimeout(len(native)))
	defer cancel()
	select {
	case validationSlots <- struct{}{}:
		defer func() { <-validationSlots }()
	case <-ctx.Done():
		return nil, ErrWordExport
	}
	dir, err := os.MkdirTemp("", "craft-word-export-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err = os.WriteFile(filepath.Join(dir, "document.json"), native, 0o600); err != nil {
		return nil, err
	}
	root := engine.Root(dir)
	target := root + "/document.docx"
	stdout := &nativeEngineOutput{limit: 64 << 10}
	stderr := &nativeEngineOutput{limit: 64 << 10}
	if err = engine.Run(ctx, dir, []string{"convert", root + "/document.json", target}, stdout, stderr); err != nil {
		return nil, ErrWordExport
	}
	if !EngineWroteOnly(stdout.String(), stderr.String(), "wrote "+target+"\n") {
		return nil, ErrWordExport
	}
	output := filepath.Join(dir, "document.docx")
	info, err := os.Lstat(output)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > MaxWordExportBytes {
		return nil, ErrWordExport
	}
	out, err := os.ReadFile(output)
	if err != nil || !bytes.HasPrefix(out, []byte(wordImportMagic["docx"])) {
		return nil, ErrWordExport
	}
	return out, nil
}
