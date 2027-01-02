// Package sheetpatch writes formats, column widths, frozen rows, filters and
// the order of rows into an
// .xlsx workbook itself, whoever made it.
//
// The Sheet engine writes a whole workbook anew, in its own words, and a
// workbook from another program then loses what the engine does not know. Here
// new cell formats go to the end of the style lists, a cell gets the number of
// its new one, and other parts of the file keep their bytes, as does the rest of
// the parts that change. Frozen rows also replace what the sheet had selected
// and how far it was scrolled. A filter hides rows, and its cells have a hidden name
// in the workbook part.
//
// It writes no value and no formula. A sort moves whole cells of a list without
// formulas, and what reads the list is for the caller to check. The outcome is
// proved by internal/sheetproof, which reads both files itself.
package sheetpatch

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

const (
	nsMain = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
	nsRel  = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	// maxPart bounds one unpacked part.
	maxPart = 24 << 20
)

// ErrUnreadable: the file is not a workbook this package can change.
var ErrUnreadable = errors.New("sheetpatch: unreadable workbook")

// Refused says in words for the agent why this workbook can't take the change.
type Refused struct{ Why string }

func (r *Refused) Error() string { return r.Why }

func refuse(format string, args ...any) error { return &Refused{fmt.Sprintf(format, args...)} }

// Apply makes the change and proves it. The change names every sheet of the
// workbook, in order, and holds only formats, widths, frozen rows, a sort
// and filters.
func Apply(ctx context.Context, file []byte, change sheetproof.Change) ([]byte, error) {
	for _, s := range change.Sheets {
		if s.From != s.Name || s.Hidden != nil || s.TabColor != nil || s.ChangesCharts || len(s.Cells)+len(s.Likes)+len(s.Merge)+len(s.Unmerge) > 0 {
			return nil, refuse("only formats, column widths, frozen rows, the order of rows and filters can be changed in a workbook that was not made in Crewship")
		}
	}
	z, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		return nil, ErrUnreadable
	}
	files := map[string]*zip.File{}
	for _, f := range z.File {
		if files[f.Name] != nil {
			return nil, ErrUnreadable
		}
		files[f.Name] = f
		lower := strings.ToLower(f.Name)
		if strings.HasPrefix(lower, "_xmlsignatures/") {
			return nil, refuse("this workbook is signed, and any change would break its signature")
		}
		if strings.HasSuffix(lower, "vbaproject.bin") {
			return nil, refuse("this workbook has macros and can't be changed here yet")
		}
	}
	sheets, stylesAt, bookAt, err := locate(files)
	if err != nil {
		return nil, err
	}
	body, err := read(files[stylesAt])
	if err != nil {
		return nil, err
	}
	st, err := readStyles(body)
	if err != nil {
		return nil, err
	}
	hidden, err := filterRows(ctx, file, change)
	if err != nil {
		return nil, err
	}
	orders, err := sortOrders(ctx, file, change)
	if err != nil {
		return nil, err
	}
	changed := map[string][]byte{}
	for i, s := range change.Sheets {
		if len(s.Formats)+len(s.Widths) == 0 && s.Freeze == nil && s.Filter == nil && s.Sort == nil {
			continue
		}
		at, ok := sheets[s.Name]
		if !ok {
			return nil, refuse("%q is not a sheet with cells", s.Name)
		}
		body, err := read(files[at])
		if err != nil {
			return nil, err
		}
		if body, err = patchSheet(body, s, st); err != nil {
			return nil, err
		}
		if s.Sort != nil {
			if body, err = patchOrder(body, *s.Sort, orders[i]); err != nil {
				return nil, err
			}
		}
		if s.Filter != nil {
			if body, err = patchFilter(body, *s.Filter, hidden[i]); err != nil {
				return nil, err
			}
			book := changed[bookAt]
			if book == nil {
				if book, err = read(files[bookAt]); err != nil {
					return nil, err
				}
			}
			if changed[bookAt], err = nameFilter(book, s.Name, *s.Filter); err != nil {
				return nil, err
			}
		}
		changed[at] = body
	}
	if st.changed() {
		changed[stylesAt] = st.file()
	}
	out, err := pack(z, changed)
	if err != nil {
		return nil, err
	}
	if err := others(files, out, changed); err != nil {
		return nil, err
	}
	if err := sheetproof.Compare(ctx, file, out, change); err != nil {
		return nil, err
	}
	return out, nil
}

// filterRows are the rows each filter of the change hides or shows, by the place
// of its sheet.
func filterRows(ctx context.Context, file []byte, change sheetproof.Change) (map[int]map[int]bool, error) {
	out := map[int]map[int]bool{}
	var book sheetproof.Outline
	for i, s := range change.Sheets {
		if s.Filter == nil {
			continue
		}
		var err error
		if book.Sheets == nil {
			if book, err = sheetproof.Read(ctx, file); err != nil {
				return nil, err
			}
		}
		if i >= len(book.Sheets) {
			return nil, ErrUnreadable
		}
		if out[i], err = book.Sheets[i].FilterRows(*s.Filter, s.Formats); err != nil {
			return nil, refuse("%s", err)
		}
	}
	return out, nil
}

func read(f *zip.File) ([]byte, error) {
	if f == nil || f.UncompressedSize64 > maxPart {
		return nil, ErrUnreadable
	}
	r, err := f.Open()
	if err != nil {
		return nil, ErrUnreadable
	}
	defer r.Close()
	body, err := io.ReadAll(io.LimitReader(r, maxPart+1))
	if err != nil || len(body) > maxPart {
		return nil, ErrUnreadable
	}
	return body, nil
}

// targets are the relationships of a part: the part each id leads to, and its kind.
func targets(files map[string]*zip.File, from string) (map[string][2]string, error) {
	dir, name := path.Split(from)
	body, err := read(files[dir+"_rels/"+name+".rels"])
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			ID     string `xml:"Id,attr"`
			Type   string `xml:"Type,attr"`
			Target string `xml:"Target,attr"`
			Mode   string `xml:"TargetMode,attr"`
		} `xml:"Relationship"`
	}
	if xml.Unmarshal(body, &list) != nil {
		return nil, ErrUnreadable
	}
	out := map[string][2]string{}
	for _, r := range list.Items {
		if r.Mode == "External" {
			continue
		}
		at := path.Join(dir, r.Target)
		if strings.HasPrefix(r.Target, "/") {
			at = r.Target[1:]
		}
		out[r.ID] = [2]string{at, r.Type}
	}
	return out, nil
}

// locate finds the worksheets by name, the styles and the workbook part.
func locate(files map[string]*zip.File) (sheets map[string]string, styles, book string, err error) {
	root, err := targets(files, "")
	if err != nil {
		return nil, "", "", err
	}
	for _, t := range root {
		if t[1] == nsRel+"/officeDocument" {
			book = t[0]
		}
	}
	to, err := targets(files, book)
	if err != nil {
		return nil, "", "", err
	}
	for _, t := range to {
		if t[1] == nsRel+"/styles" {
			styles = t[0]
		}
	}
	body, err := read(files[book])
	if err != nil {
		return nil, "", "", err
	}
	doc, err := parse(body, 2)
	if err != nil {
		return nil, "", "", err
	}
	if !doc.is("workbook") || styles == "" {
		return nil, "", "", ErrUnreadable
	}
	sheets = map[string]string{}
	if list := doc.child("sheets"); list != nil {
		for _, s := range list.kids {
			for _, a := range s.attrs {
				if a.Name.Space == nsRel && a.Name.Local == "id" && to[a.Value][1] == nsRel+"/worksheet" {
					sheets[s.get("name")] = to[a.Value][0]
				}
			}
		}
	}
	return sheets, styles, book, nil
}

func pack(z *zip.Reader, changed map[string][]byte) ([]byte, error) {
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	for _, f := range z.File {
		body, ok := changed[f.Name]
		if !ok {
			if err := w.Copy(f); err != nil {
				return nil, ErrUnreadable
			}
			continue
		}
		p, err := w.CreateHeader(&zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: f.Modified})
		if err != nil {
			return nil, err
		}
		if _, err := p.Write(body); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// others checks that every part that was not to change has the same bytes.
func others(before map[string]*zip.File, file []byte, changed map[string][]byte) error {
	z, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil || len(z.File) != len(before) {
		return ErrUnreadable
	}
	for _, f := range z.File {
		old := before[f.Name]
		if _, ok := changed[f.Name]; ok && old != nil {
			continue
		}
		if old == nil || old.CRC32 != f.CRC32 || old.UncompressedSize64 != f.UncompressedSize64 {
			return sheetproof.Differences{{Where: f.Name, What: "it changed, and nobody asked for that"}}
		}
	}
	return nil
}
