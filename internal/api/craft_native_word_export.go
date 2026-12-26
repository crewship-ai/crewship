package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// auditActionCraftWordExported records a Word document handed out as a file, as
// artifact.sheet_exported does for a Sheet: never its text.
const auditActionCraftWordExported = "artifact.word_exported"

// craftWordImportLossHeader says on a download what the document's import left out of the
// original file, so the download doesn't have it either: a comma-separated list of
// wordImportLoss kinds. Absent when nothing was left out.
const craftWordImportLossHeader = "X-Craft-Import-Loss"

// exportDOCX is GET /api/v1/pages/{slug}/craft/document/export.docx[?version=N]: the Word
// document's confirmed head (or version N, behind the version-history flag) as a .docx written
// by the Word engine. Admission, authority, the read audit, the limit on conversions and the
// version rules are exportXLSX's own. Nothing is handed out unless the engine wrote the whole
// document without a warning and both audits succeeded.
func (d *craftNativeDocumentsHTTP) exportDOCX(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r, entry, s, _, err := d.bind(r)
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	file, version, ok := d.exportSource(w, r, entry, s)
	if !ok {
		return
	}
	if entry.application != craftapps.Word {
		replyError(w, 422, "docx export is available for Word documents")
		return
	}
	if d.wordExport == nil && d.wordCreationEngine() == nil {
		craftNativeDocumentError(w, mooring.ErrNativeDisabled)
		return
	}
	ctx, done, ok := d.beginNativeExport(w, r)
	if !ok {
		return
	}
	defer done()
	data, err := d.exportWordFile(ctx, file.Content)
	switch {
	case errors.Is(err, mooring.ErrEnginePreparing):
		craftNativeDocumentError(w, err)
		return
	case errors.Is(err, mooring.ErrWordExportTooLarge):
		replyError(w, 413, "the exported document is larger than the export limit")
		return
	case err != nil:
		replyError(w, 500, "the document could not be exported")
		return
	}
	// The page's own record: a later save may no longer name it in the document.
	loss := "unknown"
	if recorded, err := s.ImportLoss(r.Context(), entry.scope); err == nil {
		if own, err := mooring.WordImportDropped(file.Content); err == nil {
			loss = wordImportLoss(append(own, recorded...))
		}
	}
	d.sendNativeExport(w, r, entry, version, data, nativeExportFile{auditActionCraftWordExported, "word-exported-", "docx", documentDOCXMediaType, "document"}, func() {
		if loss != "" {
			w.Header().Set(craftWordImportLossHeader, loss)
		}
	})
}

// wordImportLoss names what an import left out by kind: tracked changes of table rows and
// cells, extension markup, and table changes nobody could check. The parts and namespaces
// stay in the document read.
func wordImportLoss(dropped []mooring.WordDroppedMarkup) string {
	var kinds []string
	if mooring.AnyTableMarks(dropped) {
		kinds = append(kinds, "table-changes")
	}
	if mooring.AnyExtensionMarkup(dropped) {
		kinds = append(kinds, "extension")
	}
	if mooring.UncheckedTableMarks(dropped) {
		kinds = append(kinds, "unchecked")
	}
	return strings.Join(kinds, ", ")
}
