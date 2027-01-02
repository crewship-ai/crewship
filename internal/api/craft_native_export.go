package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// auditActionCraftSheetExported records a Sheet handed out as a file, next to
// artifact.sheet_saved: who, which version, the format, size and digest prefix — never a value.
const auditActionCraftSheetExported = "artifact.sheet_exported"

// craftSheetCalculationHeader says on a download whether its formula results can
// be used: a state of craftSheetCalculationResponse.
const craftSheetCalculationHeader = "X-Craft-Calculation"

const (
	// craftNativeExportDeadline bounds one conversion; the import takes the same order of time.
	craftNativeExportDeadline = 3 * time.Minute
	// craftNativeExportMaxActive engines run exports at once on this server; more answer 503.
	craftNativeExportMaxActive = 2
)

// exportXLSX is GET /api/v1/pages/{slug}/craft/document/export.xlsx[?version=N]: the Sheet's
// confirmed head (or version N, see exportSource for the version-history flag) as an
// xlsx written by the Sheet engine. It has exactly the document read's admission and authority
// (bind, the read's own authorization, the administrator read audit); the issue is audited as
// artifact.sheet_exported. Nothing is handed out unless the conversion and both audits succeeded.
func (d *craftNativeDocumentsHTTP) exportXLSX(w http.ResponseWriter, r *http.Request) {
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
	if entry.application != "gridcraft" {
		replyError(w, 422, "xlsx export is available for Sheets")
		return
	}
	sendExport := func(data []byte, format, mediaType string) {
		// A download never waits for its results, so what is not known is said too.
		d.sendNativeExport(w, r, entry, version, data, nativeExportFile{auditActionCraftSheetExported, "sheet-exported-", format, mediaType, "sheet"}, func() {
			calculated := "current"
			if found, err := d.recalculations.about(r.Context(), entry.scope, version); err != nil {
				calculated = sheetUnchecked
			} else if found != nil && !found.foreign() {
				calculated = found.State
			}
			w.Header().Set(craftSheetCalculationHeader, calculated)
		})
	}
	if file.Format == "xlsx" || file.Format == "xlsm" {
		// A workbook Sheet's version is the file itself: hand it out as stored.
		sendExport(file.Content, file.Format, file.MediaType)
		return
	}
	native := file.Content
	convert, err := d.faithfulExporter()
	if err != nil {
		craftNativeDocumentError(w, mooring.ErrNativeDisabled)
		return
	}
	ctx, done, ok := d.beginNativeExport(w, r)
	if !ok {
		return
	}
	defer done()
	data, err := convert(ctx, native)
	if err != nil {
		switch {
		case errors.Is(err, craftsession.ErrTooLarge):
			replyError(w, 413, "the exported workbook is larger than the export limit")
		case errors.Is(err, craftsession.ErrFidelityLoss):
			replyError(w, 422, "the workbook could not be exported without losing parts")
		default:
			replyError(w, 500, "the workbook could not be exported")
		}
		return
	}
	sendExport(data, "xlsx", mooring.WorkbookMediaTypeXLSX)
}

// beginNativeExport takes one of the server's export slots for a conversion and bounds it;
// done gives the slot back. False: the answer (503) is written.
func (d *craftNativeDocumentsHTTP) beginNativeExport(w http.ResponseWriter, r *http.Request) (context.Context, func(), bool) {
	im := d.importer()
	im.mu.Lock()
	if im.closed || im.exporting >= craftNativeExportMaxActive {
		im.mu.Unlock()
		w.Header().Set("Retry-After", "30")
		replyError(w, 503, "too many exports are running; try again shortly")
		return nil, nil, false
	}
	im.exporting++
	im.mu.Unlock()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(craftNativeExportDeadline + time.Minute))
	ctx, cancel := context.WithTimeout(r.Context(), craftNativeExportDeadline)
	return ctx, func() {
		cancel()
		im.mu.Lock()
		im.exporting--
		im.mu.Unlock()
	}, true
}

// nativeExportFile is how one application's export is audited and named.
type nativeExportFile struct {
	action, auditID   string
	format, mediaType string
	unnamed           string // the file name of a page without a name
}

// stillReadable is the source read's own authorization again, after a conversion that can take
// minutes: access taken away meanwhile ends the export.
func (d *craftNativeDocumentsHTTP) stillReadable(ctx context.Context, entry *craftNativeSession) error {
	tx, err := d.human.pages.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// A capture of its own: the audits describe the page as it was when its content was read.
	check := context.WithValue(ctx, craftNativeReadCaptureKey{}, &craftNativeReadCapture{})
	_, err = d.human.authorizeNative(check, tx, entry.scope, "read")
	return err
}

// sendNativeExport sends a file only when the person may still read the document and both the
// read and the export audit succeed; describe then adds the application's own headers.
func (d *craftNativeDocumentsHTTP) sendNativeExport(w http.ResponseWriter, r *http.Request, entry *craftNativeSession, version int64, data []byte, file nativeExportFile, describe func()) {
	if err := d.stillReadable(r.Context(), entry); err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	if !d.auditRead(w, r, entry, version) {
		return
	}
	capture, _ := r.Context().Value(craftNativeReadCaptureKey{}).(*craftNativeReadCapture)
	source, err := craftNativeHuman(r.Context())
	if err != nil || capture == nil || capture.record == nil {
		craftNativeDocumentError(w, errCraftNativeAccess)
		return
	}
	if err = recordCraftExported(r.Context(), d, entry, source.UserID, version, file, data); err != nil {
		replyError(w, 500, "the export could not be audited")
		return
	}
	describe()
	h := w.Header()
	h.Set("Content-Type", file.mediaType)
	h.Set("Content-Disposition", craftExportDisposition(capture.record.Name, file.format, file.unnamed))
	h.Set("Content-Length", strconv.Itoa(len(data)))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Craft-Version", strconv.FormatInt(version, 10))
	w.WriteHeader(200)
	_, _ = w.Write(data)
}

// exportSource reads the native bytes the export converts: the head, or ?version=N with the
// version read's gate and answers (404 history off or version absent, 400 malformed). The
// original file, version 1 of a workbook Sheet, does not need the history flag.
func (d *craftNativeDocumentsHTTP) exportSource(w http.ResponseWriter, r *http.Request, entry *craftNativeSession, s *mooring.NativeStore) (mooring.NativeFile, int64, bool) {
	var m artifacts.VersionManifest
	if raw, asked := r.URL.Query()["version"]; asked {
		if !d.craftNativeHistoryReadable(w, r, entry) {
			return mooring.NativeFile{}, 0, false
		}
		v, err := craftNativeVersion(strings.Join(raw, ","))
		// Version 1 of a workbook Sheet is the file it was started from. Whoever may read the
		// Sheet can always take that back, whether or not the history is shown.
		original := err == nil && v == 1 && s.Workbook()
		if !original && !craftVersionHistoryEnabled(w, r, d, entry) {
			return mooring.NativeFile{}, 0, false
		}
		if err != nil {
			replyError(w, 400, "invalid version")
			return mooring.NativeFile{}, 0, false
		}
		got, _, err := s.ReadVersion(r.Context(), entry.scope, v)
		if errors.Is(err, artifacts.ErrVersionNotFound) {
			replyError(w, 404, "native version not found")
			return mooring.NativeFile{}, 0, false
		}
		if err != nil {
			craftNativeDocumentError(w, err)
			return mooring.NativeFile{}, 0, false
		}
		m = got
	} else {
		state, err := s.Read(r.Context(), entry.scope)
		if err != nil {
			craftNativeDocumentError(w, err)
			return mooring.NativeFile{}, 0, false
		}
		m = state.Manifest
		m.Version = state.LatestVersion
	}
	// A native version left from before workbook files is converted like any native Sheet.
	file, err := s.DocumentFile(m)
	if err != nil && !errors.Is(err, mooring.ErrNativeLegacy) {
		craftNativeDocumentError(w, err)
		return mooring.NativeFile{}, 0, false
	}
	return file, m.Version, true
}

// faithfulExporter converts legacy JSON with the qualified engine's
// fidelity check. A conversion may hand out bytes only after that check.
func (d *craftNativeDocumentsHTTP) faithfulExporter() (func(context.Context, []byte) ([]byte, error), error) {
	im := d.importer()
	if im.export != nil {
		return im.export, nil
	}
	profile, ok := d.profile("gridcraft")
	if !ok {
		return nil, mooring.ErrNativeDisabled
	}
	launch, err := im.launch(profile)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, native []byte) ([]byte, error) {
		return craftsession.ExportXLSXFaithful(ctx, launch, im.tempRoot, native, 0)
	}, nil
}

func recordCraftExported(ctx context.Context, d *craftNativeDocumentsHTTP, entry *craftNativeSession, userID string, version int64, file nativeExportFile, data []byte) error {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	meta, err := json.Marshal(map[string]any{"version": strconv.FormatInt(version, 10), "format": file.format, "bytes": len(data), "sha256": hex.EncodeToString(sum[:8])})
	if err != nil {
		return err
	}
	_, err = d.human.pages.db.ExecContext(ctx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at) VALUES(?,?,?,?,'page',?,?,?)`,
		file.auditID+hex.EncodeToString(id[:]), entry.scope.WorkspaceID, userID, file.action, entry.scope.ArtifactID, string(meta), tsformat.Format(time.Now().UTC()))
	return err
}

// craftExportDisposition names the download after the page: an ASCII filename with anything a
// header or a file system could misread replaced by "_", and the exact name as filename*.
func craftExportDisposition(name, ext, unnamed string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = unnamed
	}
	if r := []rune(name); len(r) > 120 {
		name = string(r[:120])
	}
	ascii := strings.Map(func(c rune) rune {
		if c < 0x20 || c > 0x7e || strings.ContainsRune(`"\/:*?<>|;`, c) {
			return '_'
		}
		return c
	}, name)
	exact := strings.ReplaceAll(url.QueryEscape(name+"."+ext), "+", "%20")
	return `attachment; filename="` + ascii + "." + ext + `"; filename*=UTF-8''` + exact
}
