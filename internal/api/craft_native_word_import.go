package api

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// A Word file (.docx, .doc) opened from a chat or shared with a crew becomes a
// Word document: the Word engine that creates Word documents on this server
// converts it into its native model (wordcraft-cli convert, the command that
// validates every Word save), and that model is published as version 1
// through the unchanged initialize path, where the same engine validates it
// once more. Crewship has no converter of its own.

// wordImportExt is the extension of a Word file the engine converts, or "".
func wordImportExt(filename string) string {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(filename)), ".")
	if mooring.WordImportable(ext) {
		return ext
	}
	return ""
}

// wordCreationEngine is the engine of the Word profile new documents are
// created with (creationProfile), or nil.
func (d *craftNativeDocumentsHTTP) wordCreationEngine() craftengine.Engine {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if _, ok := d.applications[craftapps.Word]; ok {
		return d.profiles[craftapps.Word].Engine
	}
	if len(d.retainedWord) == 1 {
		for _, retained := range d.retainedWord {
			return retained.profile.Engine
		}
	}
	return nil
}

// convertWordFile turns a Word file into the native document version 1 holds.
func (d *craftNativeDocumentsHTTP) convertWordFile(ctx context.Context, data []byte, filename string) ([]byte, error) {
	ext := wordImportExt(filename)
	if d.wordImport != nil {
		return d.wordImport(ctx, data, ext)
	}
	return mooring.ImportWordDocument(ctx, d.wordCreationEngine(), data, ext)
}

// replyWordImportFailed says a Word file could not be converted; nothing was made.
func replyWordImportFailed(w http.ResponseWriter) {
	replyCode(w, http.StatusUnprocessableEntity, "conversion_failed", "Word couldn't read this file. It may be damaged, protected by a password or not a Word document.")
}

// exportWordFile writes a Word document's native model as a .docx with the
// Word engine new documents are created with, the one that imported it.
func (d *craftNativeDocumentsHTTP) exportWordFile(ctx context.Context, native []byte) ([]byte, error) {
	if d.wordExport != nil {
		return d.wordExport(ctx, native)
	}
	return mooring.ExportWordDocument(ctx, d.wordCreationEngine(), native)
}
