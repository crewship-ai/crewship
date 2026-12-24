package craftagent

import (
	"context"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// PDFExporter is an adapter whose engine draws a saved document as a PDF.
type PDFExporter interface {
	ExportPDF(ctx context.Context, doc Document, saved []byte) (PDFExport, error)
}

// PDFExport is the PDF of a saved document and what the document holds that
// the PDF does not show as it is.
type PDFExport struct {
	PDF []byte
	// Text is the document's visible text, to compare with the PDF's.
	Text string
	// Comments are left out of the PDF, tracked Changes shown as accepted.
	Comments, Changes int
}

// ExportPDF draws the document with the bound engine; false when the adapter
// has no such thing.
func (s EngineScoped) ExportPDF(ctx context.Context, doc Document, saved []byte) (PDFExport, bool, error) {
	e, ok := s.Adapter.(PDFExporter)
	if !ok {
		return PDFExport{}, false, nil
	}
	out, err := e.ExportPDF(s.ctx(ctx), doc, saved)
	return out, true, err
}

// MissingText counts the letters and digits of want that got does not have, and
// all of want's. The order does not count: a PDF gives a table's cells and the
// columns of a page in another one.
func MissingText(want, got string) (missing, total int) {
	letters := func(s string, each func(rune)) {
		for _, r := range strings.ToLower(norm.NFKC.String(s)) {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				each(r)
			}
		}
	}
	have := map[rune]int{}
	letters(got, func(r rune) { have[r]++ })
	letters(want, func(r rune) {
		total++
		if have[r]--; have[r] < 0 {
			missing++
		}
	})
	return missing, total
}
