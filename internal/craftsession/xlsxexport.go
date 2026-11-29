package craftsession

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
)

// ErrExportFailed is an engine that did not write a workbook from the document.
var ErrExportFailed = errors.New("craftsession: export failed")

// DefaultMaxExportBytes caps the workbook an export hands out (the import accepts 64 MiB; an
// exported workbook of the same document is of that order).
const DefaultMaxExportBytes = 256 << 20

// ExportXLSX converts a native document to an xlsx package with a one-shot engine worker
// (`run --in doc.json --out out.xlsx`; ExecLauncher in production). The result must be a zip
// with [Content_Types].xml and xl/workbook.xml and at most maxBytes (0 = DefaultMaxExportBytes);
// anything else is ErrExportFailed or ErrTooLarge and nothing is returned. The work directory is
// removed either way.
func ExportXLSX(ctx context.Context, launch Launcher, tempRoot string, native []byte, maxBytes int64) ([]byte, error) {
	return exportXLSX(ctx, launch, tempRoot, native, maxBytes, false)
}

// FidelityPart is one kind of workbook part an export would lose (pivot_fields, charts, …) and how
// many; never a name or content.
type FidelityPart struct {
	Code    string `json:"code"`
	Count   int    `json:"count"`
	Part    string `json:"part,omitempty"`
	Element string `json:"element,omitempty"`
	Check   string `json:"check,omitempty"`
}

// The whole tuple is validated so engine output cannot introduce workbook data
// into a refusal's tool payload or logs.
type writerFidelityDetail struct {
	code    string
	part    string
	element string
	check   string
}

var writerFidelityDetails = map[writerFidelityDetail]struct{}{
	{"formula_cache_type", "worksheet", "formula_cache", "cache_kind_compatible"}: {},
	{"package_edit", "content_types", "override", "workbook_format"}:              {},
	{"package_edit", "workbook", "workbook", "non_cell_change"}:                   {},
	{"package_edit", "worksheet", "worksheet", "non_cell_change"}:                 {},
	{"package_edit", "worksheet", "cell", "style_changed"}:                        {},
	{"package_edit", "worksheet", "cell", "python_cell"}:                          {},
	{"package_edit", "worksheet", "cell", "unsupported_attribute"}:                {},
	{"package_edit", "worksheet", "cell", "invalid_cell_type"}:                    {},
	{"package_edit", "worksheet", "cell", "invalid_style"}:                        {},
	{"package_edit", "worksheet", "cell", "unexpected_content"}:                   {},
	{"package_edit", "worksheet", "cell", "unsupported_child"}:                    {},
	{"package_edit", "worksheet", "cell", "nested_content"}:                       {},
	{"package_edit", "worksheet", "formula", "unsupported_attributes"}:            {},
	{"package_edit", "worksheet", "formula", "unsupported_formula_kind"}:          {},
	{"package_edit", "worksheet", "formula", "model_xml_mismatch"}:                {},
	{"package_edit", "worksheet", "value", "unsupported_attributes"}:              {},
	{"package_edit", "worksheet", "value", "unsupported_value_kind"}:              {},
	{"package_edit", "worksheet", "inline_string", "unsupported_attributes"}:      {},
	{"package_edit", "worksheet", "inline_string", "unsupported_structure"}:       {},
	{"package_edit", "worksheet", "formula", "invalid_shared_group"}:              {},
	{"package_edit", "worksheet", "formula", "shared_formula_changed"}:            {},
}

// The writer compares structural fields, never their values. Keep this list
// synchronized with worksheet_field_change in the packaged GridCraft writer.
var worksheetFields = map[string]struct{}{
	"name": {}, "file_id": {}, "cell_pictures": {}, "spill": {},
	"spill_ranges": {}, "cols": {}, "rows": {}, "default_col_width": {},
	"default_row_height": {}, "merges": {}, "freeze": {}, "tab_color": {},
	"visibility": {}, "show_gridlines": {}, "show_headings": {}, "show_formulas": {},
	"show_zeros": {}, "show_outline_symbols": {}, "summary_below": {}, "summary_right": {},
	"right_to_left": {}, "zoom": {}, "cond_formats": {}, "validations": {},
	"tables": {}, "autofilter": {}, "comments": {}, "hyperlinks": {},
	"charts": {}, "images": {}, "shapes": {}, "sparklines": {},
	"slicers": {}, "controls": {}, "pivots": {}, "protection": {},
	"edit_ranges": {}, "print": {}, "view": {}, "preserved": {},
}

func approvedWriterFidelityDetail(key writerFidelityDetail) bool {
	if _, allowed := writerFidelityDetails[key]; allowed {
		return true
	}
	_, field := worksheetFields[key.element]
	return field && key.code == "package_edit" && key.part == "worksheet" && key.check == "non_cell_change"
}

// ErrFidelityLoss matches a *FidelityLossError.
var ErrFidelityLoss = errors.New("craftsession: the workbook would lose parts")

// FidelityLossError: the engine compared the written workbook with the document (--fidelity) and
// the workbook would lose these parts; nothing was written.
type FidelityLossError struct{ Parts []FidelityPart }

func (e *FidelityLossError) Error() string {
	out := ErrFidelityLoss.Error() + ":"
	for _, p := range e.Parts {
		out += " " + p.Code + " " + strconv.Itoa(p.Count)
	}
	return out
}
func (e *FidelityLossError) Is(target error) bool { return target == ErrFidelityLoss }

var fidelityCode = regexp.MustCompile(`^[a-z_]{1,32}$`)

// fidelityParts reads the engine's {"parts":[…]} line; ok is false for anything else.
func fidelityParts(line []byte) (parts []FidelityPart, ok bool) {
	var v struct {
		Parts *[]json.RawMessage `json:"parts"`
	}
	if json.Unmarshal(line, &v) != nil || v.Parts == nil || len(*v.Parts) > 32 {
		return nil, false
	}
	parts = make([]FidelityPart, 0, len(*v.Parts))
	for _, raw := range *v.Parts {
		var basic struct {
			Code  string `json:"code"`
			Count int    `json:"count"`
		}
		if json.Unmarshal(raw, &basic) != nil || !fidelityCode.MatchString(basic.Code) || basic.Count < 1 {
			return nil, false
		}
		var part FidelityPart
		if err := json.Unmarshal(raw, &part); err == nil {
			key := writerFidelityDetail{part.Code, part.Part, part.Element, part.Check}
			if approvedWriterFidelityDetail(key) {
				parts = append(parts, part)
				continue
			}
		}
		parts = append(parts, FidelityPart{Code: basic.Code, Count: basic.Count})
	}
	return parts, true
}

// AuditFidelityPart keeps only closed structural metadata in durable chat
// records. Legacy unknown codes become a general refusal without unknown text.
func AuditFidelityPart(part FidelityPart) FidelityPart {
	key := writerFidelityDetail{part.Code, part.Part, part.Element, part.Check}
	switch key {
	case writerFidelityDetail{"formula_plan_mismatch", "worksheet", "formula", "plan_mismatch"},
		writerFidelityDetail{"worksheet", "worksheet", "worksheet", "outside_edit_scope"},
		writerFidelityDetail{"calc_chain", "calc_chain", "relationships", "dependencies_unchanged"}:
		return part
	}
	if approvedWriterFidelityDetail(key) {
		return part
	}
	switch part.Code {
	case "package", "package_edit", "formula_cache_type", "formula_plan_mismatch", "worksheet", "workbook",
		"calc_chain", "styles", "content_types", "package_parts", "relationships", "vba_project", "custom_xml",
		"vba_signature", "xml_signatures", "charts", "pivot_tables", "pivot_fields":
		return FidelityPart{Code: part.Code, Count: part.Count}
	default:
		return FidelityPart{Code: "package_edit", Count: 1}
	}
}

// ExportXLSXFaithful is ExportXLSX with the engine's fidelity check (--fidelity): the workbook is
// returned only when the engine confirms it loses nothing; a loss is a *FidelityLossError. An
// engine that does not confirm (no fidelity line) is a failed export.
func ExportXLSXFaithful(ctx context.Context, launch Launcher, tempRoot string, native []byte, maxBytes int64) ([]byte, error) {
	return exportXLSX(ctx, launch, tempRoot, native, maxBytes, true)
}

func exportXLSX(ctx context.Context, launch Launcher, tempRoot string, native []byte, maxBytes int64, faithful bool) ([]byte, error) {
	if len(native) == 0 {
		return nil, ErrInvalid
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxExportBytes
	}
	dir, err := os.MkdirTemp(tempRoot, "craft-export-")
	if err != nil {
		return nil, ErrExportFailed
	}
	defer os.RemoveAll(dir)
	if err = os.WriteFile(filepath.Join(dir, "doc.json"), native, 0o600); err != nil {
		return nil, ErrExportFailed
	}
	args := []string{"run", "--in", "/work/doc.json", "--quiet", "--out", "/work/out.xlsx"}
	if faithful {
		args = append(args, "--fidelity")
	}
	w, err := launch(ctx, dir, args)
	if err != nil {
		return nil, ErrExportFailed
	}
	defer w.Close()
	if err = w.Wait(ctx); err != nil {
		// Exit 3 is the engine's "would lose parts", with its parts line (the worker's own exit 3,
		// an unusable module, prints none).
		if faithful && w.ExitCode() == 3 {
			if parts, ok := fidelityParts(w.LastLine(ctx)); ok && len(parts) > 0 {
				return nil, &FidelityLossError{Parts: parts}
			}
		}
		return nil, ErrExportFailed
	}
	if faithful {
		if parts, ok := fidelityParts(w.LastLine(ctx)); !ok || len(parts) != 0 {
			return nil, ErrExportFailed
		}
	}
	path := filepath.Join(dir, "out.xlsx")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, ErrExportFailed
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%w: the exported workbook is %d bytes", ErrTooLarge, info.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, ErrExportFailed
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, ErrExportFailed
	}
	parts := map[string]bool{}
	for _, f := range zr.File {
		parts[f.Name] = true
	}
	if !parts["[Content_Types].xml"] || !parts["xl/workbook.xml"] {
		return nil, ErrExportFailed
	}
	return data, nil
}
