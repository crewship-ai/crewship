package sheetproof

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// A reference of a chart as the Sheet engine writes it: the cells, then the
// points it keeps of them. Written another way it stays as it is, and Compare
// refuses points that are not the cells'.
var chartRef = regexp.MustCompile(`<c:f>([^<]*)</c:f><c:(num|str)Cache>(<c:formatCode>[^<]*</c:formatCode>)?<c:ptCount val="[0-9]+"/>(?:<c:pt idx="[0-9]+"><c:v>[^<]*</c:v></c:pt>)*</c:(?:num|str)Cache>`)

// RefreshCharts writes into the charts of a workbook the points their cells
// hold now. Nothing else in the file changes.
func RefreshCharts(ctx context.Context, file []byte) ([]byte, error) {
	b, err := readBook(ctx, file)
	if err != nil {
		return nil, err
	}
	in, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		return nil, err
	}
	charts := map[string]bool{}
	for name, p := range b.parts {
		if p.doc != nil && p.doc.space == nsChart && p.doc.name == "chartSpace" {
			charts[strings.TrimPrefix(name, "/")] = true
		}
	}
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	changed, budget := false, maxTouched
	for _, f := range in.File {
		if !charts[strings.TrimPrefix(f.Name, "/")] {
			if err := z.Copy(f); err != nil {
				return nil, err
			}
			continue
		}
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(r, maxCopied))
		r.Close()
		if err != nil {
			return nil, err
		}
		next := chartRef.ReplaceAllStringFunc(string(raw), func(s string) string {
			m := chartRef.FindStringSubmatch(s)
			points, ok := b.points(html.UnescapeString(m[1]), m[2] == "num", &budget)
			if !ok {
				return s
			}
			return `<c:f>` + m[1] + `</c:f><c:` + m[2] + `Cache>` + m[3] + points + `</c:` + m[2] + `Cache>`
		})
		changed = changed || next != string(raw)
		w, err := z.Create(f.Name)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(w, next); err != nil {
			return nil, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	if !changed {
		return file, nil
	}
	return out.Bytes(), nil
}

var pointText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\r", "&#13;")

// points are the count and the points of one row or column of cells.
func (b *book) points(formula string, numbers bool, budget *int) (string, bool) {
	name, a, ok := readArea(formula)
	if !ok || a.Col1 != a.Col2 && a.Row1 != a.Row2 {
		return "", false
	}
	if *budget -= a.size(); *budget < 0 {
		return "", false
	}
	for _, s := range b.sheets {
		if !strings.EqualFold(s.name, name) {
			continue
		}
		var out strings.Builder
		fmt.Fprintf(&out, `<c:ptCount val="%d"/>`, a.size())
		for i := 0; i < a.size(); i++ {
			r := ref{a.Col1, a.Row1 + i}
			if a.Row1 == a.Row2 {
				r = ref{a.Col1 + i, a.Row1}
			}
			x := s.cells[r]
			if x == nil {
				continue
			}
			text, number := strings.CutPrefix(x.value, "n:")
			if !number {
				if text = x.shows(); numbers || text == "" {
					continue
				}
			}
			out.WriteString(`<c:pt idx="` + strconv.Itoa(i) + `"><c:v>` + pointText.Replace(text) + `</c:v></c:pt>`)
		}
		return out.String(), true
	}
	return "", false
}
