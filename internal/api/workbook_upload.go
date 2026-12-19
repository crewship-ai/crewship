package api

import (
	"io"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func workbookFilename(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".xlsx", ".xlsm":
		return true
	}
	return false
}

// Only the extra capacity above the ordinary file limit needs this check.
// Validate the already spooled upload before publishing any file in a batch.
func validLargeWorkbook(name string, src io.ReaderAt, n int64) bool {
	if !workbookFilename(name) || n > mooring.MaxWorkbookBytes {
		return false
	}
	format, err := mooring.DetectWorkbookAt(src, n)
	if err != nil || !strings.EqualFold(filepath.Ext(name), "."+format) {
		return false
	}
	_, err = craftsession.CheckArchiveAt(src, n, craftWorkbookLimits)
	return err == nil
}

// Stored attachments already passed the upload policy. Bound the read by
// the recorded size and check its digest before initializing the document.
func (f crewSharedFileRow) admitDocument(w http.ResponseWriter, app string) (int64, bool) {
	limit := int64(crewSharedDocumentMaxBytes)
	if app == craftapps.Sheet {
		limit = mooring.MaxWorkbookBytes
	}
	if f.size < 0 || f.size > limit {
		replyCode(w, 413, "too_large", "The file exceeds the document size limit.")
		return 0, false
	}
	if !reserveUpload(f.size) {
		replyError(w, 503, "Other large uploads are in progress. Try again in a minute.")
		return 0, false
	}
	return f.size, true
}
