package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"io"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// craftWorkbookPartCode groups refusals without including a part name or workbook content.
func craftWorkbookPartCode(name string) string {
	lower := strings.ToLower(name)
	switch {
	case lower == "xl/vbaproject.bin", lower == "xl/_rels/vbaproject.bin.rels":
		return "vba_project"
	case strings.HasPrefix(lower, "xl/vbaprojectsignature") && strings.HasSuffix(lower, ".bin"):
		return "vba_signature"
	case strings.HasPrefix(lower, "_xmlsignatures/"):
		return "xml_signatures"
	case strings.HasPrefix(lower, "customxml/"):
		return "custom_xml"
	case lower == "[content_types].xml":
		return "content_types"
	case strings.HasSuffix(lower, ".rels"):
		return "relationships"
	case lower == strings.ToLower(craftCalcChainPart):
		return "calc_chain"
	case lower == "xl/workbook.xml":
		return "workbook"
	case lower == "xl/styles.xml":
		return "styles"
	default:
		return "package_parts"
	}
}

func craftWorkbookPartFiles(file []byte) (*zip.Reader, map[string]*zip.File, bool) {
	return craftWorkbookPartFilesChecked(file, false)
}

// craftWorkbookPartFilesChecked: validated says the caller has just run craftWorkbookValidate
// over these exact bytes, so the archive check (which inflates every worksheet) is not repeated.
func craftWorkbookPartFilesChecked(file []byte, validated bool) (*zip.Reader, map[string]*zip.File, bool) {
	if !validated && craftWorkbookValidate(context.Background(), file) != nil {
		return nil, nil, false
	}
	zr, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		return nil, nil, false
	}
	files := make(map[string]*zip.File, len(zr.File))
	for _, part := range zr.File {
		if part.FileInfo().IsDir() {
			continue
		}
		if files[part.Name] != nil {
			return nil, nil, false
		}
		files[part.Name] = part
	}
	return zr, files, true
}

// Read to EOF so zip checks both the advertised size and the CRC. CheckArchive bounds the
// advertised sizes, and zip's reader refuses streams that exceed them.
func craftWorkbookPartSum(part *zip.File) ([32]byte, error) {
	r, err := part.Open()
	if err != nil {
		return [32]byte{}, err
	}
	defer r.Close()
	h := sha256.New()
	_, err = io.Copy(h, r)
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum, err
}

// craftWorkbookPartsOptions tunes one fidelity check. The zero value is the full check.
type craftWorkbookPartsOptions struct {
	// skipIdenticalSheetXML leaves out the XML projection of a base worksheet whose
	// bytes the candidate keeps (equal SHA-256), when no observer of edits has to see
	// that sheet. Its result is unused for such a sheet; only the readability of the
	// stored base sheet goes unchecked. Only a person's workbook save sets it: the
	// diagnosis of an unreadable workbook (same bytes on both sides), agent writes and
	// the realtime merge keep the full check.
	skipIdenticalSheetXML bool
	// candidateValidated says the caller ran craftWorkbookValidate over the candidate's exact
	// bytes just before, so it is not run a second time. The base is always checked.
	candidateValidated bool
	// timing, when set, collects how long the phases took (measurement only).
	timing *craftWorkbookPartsTiming
}

// craftWorkbookPartsTiming splits one fidelity check into its phases.
type craftWorkbookPartsTiming struct {
	packageCheck                   time.Duration // archive checks and the worksheet mapping
	zipHash                        time.Duration // decompress and SHA-256 of the package parts, both sides
	baseXML                        time.Duration // worksheet projections of the base
	candidateXML                   time.Duration // worksheet projections of the candidate
	formulaCheck                   time.Duration // the formula proof's observers
	scalarCache                    time.Duration // the scalar-cache retry of a mismatched worksheet
	changedSheets, unchangedSheets int
}

// Only a mapped worksheet may change. All other parts, including those the editor does
// not understand, must keep their original bytes, content type and relationships.
func craftWorkbookPartsLost(ctx context.Context, base, candidate []byte, edits craftWorkbookEdits) []craftsession.FidelityPart {
	return craftWorkbookPartsLostWith(ctx, base, candidate, edits, craftWorkbookPartsOptions{})
}

func craftWorkbookPartsLostWith(ctx context.Context, base, candidate []byte, edits craftWorkbookEdits, opts craftWorkbookPartsOptions) []craftsession.FidelityPart {
	timing := opts.timing
	if timing == nil {
		timing = &craftWorkbookPartsTiming{}
	}
	partSum := func(part *zip.File) ([32]byte, error) {
		started := time.Now()
		defer func() { timing.zipHash += time.Since(started) }()
		return craftWorkbookPartSum(part)
	}
	var differences []string
	note := func(delta, part string) {
		if len(differences) < 16 {
			differences = append(differences, delta+" "+craftWorkbookPartCode(part))
		}
	}
	defer func() {
		if len(differences) != 0 {
			slog.WarnContext(ctx, "craft workbook fidelity refused", "differences", differences)
		}
	}()
	packageLoss := func(delta, part string) []craftsession.FidelityPart {
		note(delta, part)
		return []craftsession.FidelityPart{{Code: "package", Count: 1}}
	}
	started := time.Now()
	beforeZip, before, ok := craftWorkbookPartFiles(base)
	if !ok {
		return packageLoss("unreadable base", "package")
	}
	_, after, ok := craftWorkbookPartFilesChecked(candidate, opts.candidateValidated)
	if !ok {
		return packageLoss("unreadable candidate", "package")
	}
	sheets, err := craftsession.WorkbookWorksheetParts(beforeZip)
	timing.packageCheck += time.Since(started)
	if err != nil {
		return packageLoss("unreadable worksheet mapping", "xl/workbook.xml")
	}
	if edits.allowSheetInsert && craftBlankSheetAdded(before, after) {
		return nil
	}
	// A formula that reads a defined name may take a new cached result only when no name
	// calls a function the engine does not calculate. A changed workbook part is refused below.
	edits.namesComputed = craftWorkbookNamesComputed(before["xl/workbook.xml"])
	counts := map[string]int{}
	changed := false
	droppedChain := craftCalcChainDropped(before, after)
	formulaChanged := false
	proof := craftFormulaProjectionFor(ctx)
	formulaProjected := false
	formulaSheets := 0
	for name, part := range before {
		sum, err := partSum(part)
		if err != nil {
			return packageLoss("unreadable base part", name)
		}
		next := after[name]
		if droppedChain && (name == craftCalcChainPart || name == craftContentTypesPart || name == craftWorkbookRelsPart) {
			changed = true
			continue
		}
		if next == nil {
			note("part removed", name)
			counts[craftWorkbookPartCode(name)]++
			continue
		}
		nextSum, err := partSum(next)
		if err != nil {
			return packageLoss("unreadable candidate part", name)
		}
		if sheet, ok := sheets[name]; ok {
			identical := sum == nextSum
			// The base projection is only compared with a changed candidate. Its observers
			// (edits.observe, edits.observeFormula) must still see every sheet, so it is
			// left out only without them.
			var old craftWorksheetState
			if !identical || !opts.skipIdenticalSheetXML || edits.observe != nil || edits.observeFormula != nil {
				started := time.Now()
				old, err = craftWorksheetProjection(part, sheet, edits, droppedChain)
				timing.baseXML += time.Since(started)
				if err != nil {
					return packageLoss("unreadable base worksheet", name)
				}
			}
			started := time.Now()
			observe, complete := proof.observer(edits, sheet, droppedChain)
			timing.formulaCheck += time.Since(started)
			if observe != nil {
				formulaSheets++
			}
			if identical {
				timing.unchangedSheets++
				continue
			}
			timing.changedSheets++
			changed = true
			candidateEdits := edits
			if observe != nil {
				candidateEdits.observeFormula = observe
			}
			started = time.Now()
			new, err := craftWorksheetProjection(next, sheet, candidateEdits, droppedChain)
			timing.candidateXML += time.Since(started)
			if err != nil {
				return packageLoss("unreadable candidate worksheet", name)
			}
			if complete != nil {
				started = time.Now()
				formulaProjected = complete()
				timing.formulaCheck += time.Since(started)
			}
			formulaChanged = formulaChanged || old.formulas != new.formulas
			if !old.preservedBy(new) {
				started = time.Now()
				kept := craftWorksheetKeepsScalarCaches(part, next, sheet, edits)
				timing.scalarCache += time.Since(started)
				if !kept {
					note("worksheet changed outside allowed edits", name)
					counts["worksheet"]++
				}
			}
			continue
		}
		if sum == nextSum {
			continue
		}
		changed = true
		// PROTOTYPE (variant C2): the engine refreshes a chart's cached points when the cells
		// it reads change; nothing else in the chart may differ.
		if old, ok := craftReadPart(before, name); ok {
			if nu, ok := craftReadPart(after, name); ok && craftChartCachesOnly(name, old, nu) {
				continue
			}
		}
		note("part changed", name)
		counts[craftWorkbookPartCode(name)]++
	}
	for name, part := range after {
		if before[name] == nil {
			if _, err := partSum(part); err != nil {
				return packageLoss("unreadable candidate part", name)
			}
			note("part added", name)
			counts[craftWorkbookPartCode(name)]++
		}
	}
	if droppedChain && (craftChatFormula(ctx) == craftChatFormulaLiteral || !formulaChanged) {
		note("part removed without an edited formula", craftCalcChainPart)
		counts["calc_chain"]++
	}
	if changed {
		for _, code := range []string{"xml_signatures", "vba_signature"} {
			if counts[code] == 0 && craftWorkbookHasSignature(before, code) {
				note("signature invalidated by changes", code)
				counts[code] = 1
			}
		}
	}
	if len(counts) == 0 {
		if formulaProjected && formulaSheets == 1 {
			proof.candidate = sha256.Sum256(candidate)
			proof.verified = true
		}
		return nil
	}
	out := make([]craftsession.FidelityPart, 0, len(counts))
	for code, n := range counts {
		part := craftsession.FidelityPart{Code: code, Count: n}
		switch code {
		case "worksheet":
			part.Part, part.Element, part.Check = "worksheet", "worksheet", "outside_edit_scope"
		case "calc_chain":
			if droppedChain {
				part.Part, part.Element, part.Check = "calc_chain", "relationships", "dependencies_unchanged"
			}
		}
		out = append(out, part)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

// A signed workbook can still be opened and read. Agent edits are refused
// before the engine makes any changes, including inside a warm session.
func craftWorkbookEditSignatures(file []byte) []craftsession.FidelityPart {
	zr, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		return []craftsession.FidelityPart{{Code: "package", Count: 1}}
	}
	parts := make(map[string]*zip.File, len(zr.File))
	for _, part := range zr.File {
		parts[part.Name] = part
	}
	var refused []craftsession.FidelityPart
	for _, code := range []string{"vba_signature", "xml_signatures"} {
		if craftWorkbookHasSignature(parts, code) {
			refused = append(refused, craftsession.FidelityPart{Code: code, Count: 1})
		}
	}
	return refused
}

// A signature can be stored outside the conventional directory. Recognize its
// OPC declaration as well as the usual part names.
func craftWorkbookHasSignature(parts map[string]*zip.File, code string) bool {
	for name := range parts {
		if craftWorkbookPartCode(name) == code {
			return true
		}
	}
	types := parts["[Content_Types].xml"]
	if types == nil {
		return true
	}
	r, err := types.Open()
	if err != nil {
		return true
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, (1<<20)+1))
	if err != nil || len(b) > 1<<20 {
		return true
	}
	needle := "digital-signature"
	if code == "vba_signature" {
		needle = "vbaprojectsignature"
	}
	return strings.Contains(strings.ToLower(string(b)), needle)
}

// craftWorkbookSigned says the workbook file carries an XML package signature. Any change of its
// cells no longer matches that signature (a VBA signature covers only the VBA project).
func craftWorkbookSigned(file []byte) bool {
	zr, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		return false
	}
	for _, f := range zr.File {
		if craftWorkbookPartCode(f.Name) == "xml_signatures" {
			return true
		}
	}
	return false
}

// recordCraftSignatureBreak marks, in the version's own transaction, that version no longer
// matches the workbook's signature.
func recordCraftSignatureBreak(ctx context.Context, tx *sql.Tx, workspace, page string, version int64) error {
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO craft_version_signature_breaks(workspace_id,page_id,version,created_at) VALUES(?,?,?,?)`, workspace, page, version, tsformat.Format(time.Now().UTC()))
	return err
}

// Keep the existing projection as the common path. Retry a mismatch with the
// narrow scalar-cache projection so legacy same-type behavior is preserved.
func craftWorksheetKeepsScalarCaches(before, after *zip.File, sheet string, edits craftWorkbookEdits) bool {
	edits.observe = nil // this fallback compares packages without visiting inputs again
	old, err := craftWorksheetProjectionWithScalarCaches(before, sheet, edits, false, true)
	if err != nil {
		return false
	}
	new, err := craftWorksheetProjectionWithScalarCaches(after, sheet, edits, false, true)
	return err == nil && old.preservedBy(new)
}
