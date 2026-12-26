package mooring

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	if err := WaitEngineReady(ctx, engine, "wordcraft"); err != nil {
		return nil, err
	}
	caller := ctx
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
	input := "source.docx" // a name of ours, never the caller's text
	if ext == "doc" {
		input = "source.doc"
	}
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
	// One success line and nothing else, or that line on stdout and on stderr
	// exactly the warnings for the markup the document records it left out
	// (checked below, against the document); any other warning refuses the file.
	success := "wrote " + target + "\n"
	warned := false
	if !EngineWroteOnly(stdout.String(), stderr.String(), success) {
		if stdout.String() != success || stderr.String() == "" {
			return nil, ErrWordImport
		}
		warned = true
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
	dropped, err := WordImportDropped(native)
	if err != nil || warned && !wordImportWarned(stderr.String(), dropped) {
		return nil, ErrWordImport
	}
	// What the engine left out without a word: ignorable markup, for an engine
	// without the import-loss record (packages before it, such as v0.1.0-rc.5),
	// and the marks of tracked table rows and cells. When the file has any, the
	// document is written back and compared, and what it lost is recorded on it
	// the way the engine would, so the agent tools refuse to write it and the
	// editor says so. After a failed write back all ignorable markup counts as
	// lost and the marks as unchecked.
	//
	// The check has time of its own: a slow import must not make the loss look
	// bigger than it is. A cancelled request ends it, and the import, at once.
	checkCtx, cancelCheck := context.WithTimeout(caller, ValidationTimeout(max(len(source), len(native))))
	defer cancelCheck()
	ignorable := len(dropped) == 0 && len(wordIgnorableAtRisk(checkCtx, source)) > 0
	var marks tableMarkScan
	if ext == "docx" {
		marks = scanTableMarks(checkCtx, source)
	}
	if caller.Err() != nil {
		return nil, ErrWordImport
	}
	var written []byte
	if ignorable || len(marks.marks) > 0 {
		written, _ = exportWordDocument(checkCtx, engine, native)
	}
	var back tableMarkScan
	if len(marks.marks) > 0 {
		back = scanTableMarks(checkCtx, written)
	}
	lost := lostTableMarks(marks, back)
	if ignorable {
		lost = joinDropped(wordIgnoredMarkup(checkCtx, source, written), lost)
	}
	if caller.Err() != nil {
		return nil, ErrWordImport
	}
	if len(lost) == 0 {
		return native, nil
	}
	if native, err = withImportDropped(native, joinDropped(dropped, lost)); err != nil {
		return nil, ErrWordImport
	}
	return native, nil
}

// ErrWordExport means the Word engine did not write the document as a .docx.
// It never carries the engine's own output.
var ErrWordExport = errors.New("the Word document could not be exported")

// ErrWordExportTooLarge is the ErrWordExport of a .docx over MaxWordExportBytes.
var ErrWordExportTooLarge = fmt.Errorf("%w: larger than the export limit", ErrWordExport)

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
	if err := WaitEngineReady(ctx, engine, "wordcraft"); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, ValidationTimeout(len(native)))
	defer cancel()
	select {
	case validationSlots <- struct{}{}:
		defer func() { <-validationSlots }()
	case <-ctx.Done():
		return nil, ErrWordExport
	}
	return exportWordDocument(ctx, engine, native)
}

// exportWordDocument is ExportWordDocument within a validation slot the caller holds.
func exportWordDocument(ctx context.Context, engine craftengine.Engine, native []byte) ([]byte, error) {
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
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, ErrWordExport
	}
	if info.Size() > MaxWordExportBytes {
		return nil, ErrWordExportTooLarge
	}
	out, err := os.ReadFile(output)
	if err != nil || !bytes.HasPrefix(out, []byte(wordImportMagic["docx"])) {
		return nil, ErrWordExport
	}
	return out, nil
}
