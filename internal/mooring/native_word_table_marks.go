package mooring

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"slices"
	"strings"
)

// Word tracks an inserted or deleted table row or cell on the row or cell
// itself, apart from the tracked text in it. WordCraft up to 0.21 keeps the
// text's marks and leaves these out, so Accept and Reject no longer remove the
// row. The import counts them in the file and in the file written back, and
// records what is missing with the rest of the loss (importDropped).

// wordTableMarks names each mark as importDropped lists it. The text for the
// person (lib/mooring/craft-agent-word.ts) knows the same names.
var wordTableMarks = []string{"trPr/ins", "trPr/del", "tcPr/cellIns", "tcPr/cellDel", "tcPr/cellMerge"}

// OnlyTableMarks reports whether all that was left out is marks of tracked table
// rows and cells, and AnyTableMarks whether some is. Accepting or rejecting the
// changes in Word leaves nothing of them to lose.
func OnlyTableMarks(dropped []WordDroppedMarkup) bool {
	return len(dropped) > 0 && !slices.ContainsFunc(dropped, func(d WordDroppedMarkup) bool {
		return slices.ContainsFunc(d.Namespaces, func(n string) bool { return !isTableMark(n) })
	})
}

func AnyTableMarks(dropped []WordDroppedMarkup) bool {
	return slices.ContainsFunc(dropped, func(d WordDroppedMarkup) bool { return slices.ContainsFunc(d.Namespaces, isTableMark) })
}

// AnyExtensionMarkup reports whether markup other than table marks was left out.
func AnyExtensionMarkup(dropped []WordDroppedMarkup) bool {
	return slices.ContainsFunc(dropped, func(d WordDroppedMarkup) bool {
		return slices.ContainsFunc(d.Namespaces, func(n string) bool { return !isTableMark(n) && n != UncheckedTableMark })
	})
}

func isTableMark(name string) bool {
	mark, ok := strings.CutPrefix(name, wordMainNamespace+"#")
	return ok && mark != tableMarksUnchecked
}

// UncheckedTableMarks reports whether the check of a part did not finish.
func UncheckedTableMarks(dropped []WordDroppedMarkup) bool {
	return slices.ContainsFunc(dropped, func(d WordDroppedMarkup) bool {
		return slices.Contains(d.Namespaces, UncheckedTableMark)
	})
}

// tableMarksUnchecked stands for the marks of a part whose check did not finish
// (too large, unreadable, out of time): nobody knows whether it lost any.
const tableMarksUnchecked = "unchecked"

// UncheckedTableMark is how importDropped lists it.
const UncheckedTableMark = wordMainNamespace + "#" + tableMarksUnchecked

var errTableMarksUnchecked = errors.New("tracked table rows and cells not checked")

const wordMainNamespace = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"

func isWordMain(ns string) bool {
	return ns == wordMainNamespace || ns == "http://purl.oclc.org/ooxml/wordprocessingml/main"
}

// mayHoldTableMarks is a quick look that spares most parts the parsing.
func mayHoldTableMarks(part []byte) bool {
	has := func(s string) bool { return bytes.Contains(part, []byte(s)) }
	return has("cellIns") || has("cellDel") || has("cellMerge") || has("trPr") && (has("ins") || has("del"))
}

// countTableMarks counts the marks in one XML part. Properties from before a
// tracked format change are history, and mc:Fallback repeats the content
// beside it: neither counts.
func countTableMarks(ctx context.Context, part []byte) (map[string]int, error) {
	if bytes.HasPrefix(part, []byte("\xff\xfe")) || bytes.HasPrefix(part, []byte("\xfe\xff")) {
		return nil, errTableMarksUnchecked // UTF-16: neither look below can read it
	}
	if !mayHoldTableMarks(part) {
		return nil, nil
	}
	out := map[string]int{}
	d := xml.NewDecoder(ctxReader{ctx, bytes.NewReader(part)})
	parent := []string{""}
	skipped := 0 // depth of the element being left out, 0 for none
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if len(parent) > ignorableMaxDepth {
				return nil, errTableMarksUnchecked
			}
			name := ""
			if isWordMain(t.Name.Space) {
				name = t.Name.Local
			}
			if skipped == 0 {
				if name == "trPrChange" || name == "tcPrChange" || t.Name.Space == mcNamespace && t.Name.Local == "Fallback" {
					skipped = len(parent)
				} else if mark := parent[len(parent)-1] + "/" + name; slices.Contains(wordTableMarks, mark) {
					out[mark]++
				}
			}
			parent = append(parent, name)
		case xml.EndElement:
			parent = parent[:len(parent)-1]
			if len(parent) == skipped {
				skipped = 0
			}
		}
	}
}

// tableMarkScan is the marks of a .docx, part by part; parts without any are
// left out. unchecked names the parts whose check did not finish.
type tableMarkScan struct {
	marks     map[string]map[string]int
	unchecked []string
}

// wordTableParts are the content types of the parts that can hold a table, in
// lower case. ISO strict files use the same ones.
var wordTableParts = map[string]bool{
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml":     true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.template.main+xml":     true,
	"application/vnd.ms-word.document.macroenabled.main+xml":                               true,
	"application/vnd.ms-word.template.macroenabledtemplate.main+xml":                       true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document.glossary+xml": true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.header+xml":            true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.footer+xml":            true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.footnotes+xml":         true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.endnotes+xml":          true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.comments+xml":          true,
}

// tableParts is the parts of a .docx that can hold a table, as
// [Content_Types].xml gives them. When it can't be read or names none, that is
// every XML part under word/. Custom data, properties, styles and the like are
// left out: whatever is in them, they lose no mark.
func tableParts(ctx context.Context, z *zip.Reader) []*zip.File {
	var typed, word []*zip.File
	overrides, defaults := packageTypes(ctx, z)
	for _, f := range z.File {
		name := strings.ToLower(f.Name)
		contentType, ok := overrides[name]
		if !ok {
			contentType = defaults[strings.TrimPrefix(path.Ext(name), ".")]
		}
		if wordTableParts[contentType] {
			typed = append(typed, f)
		}
		if strings.HasPrefix(name, "word/") && strings.HasSuffix(name, ".xml") {
			word = append(word, f)
		}
	}
	if len(typed) > 0 {
		return typed
	}
	return word
}

// packageTypes reads [Content_Types].xml: the type of each part named in it and
// of each file extension, all in lower case. Both are nil when it can't be read
// to the end.
func packageTypes(ctx context.Context, z *zip.Reader) (overrides, defaults map[string]string) {
	i := slices.IndexFunc(z.File, func(f *zip.File) bool { return strings.EqualFold(f.Name, "[Content_Types].xml") })
	if i < 0 {
		return nil, nil
	}
	raw, err := readTablePart(ctx, z.File[i].Open, maxContentTypesBytes)
	if err != nil {
		return nil, nil
	}
	overrides, defaults = map[string]string{}, map[string]string{}
	d := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return overrides, defaults
		}
		if err != nil {
			return nil, nil
		}
		el, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		attr := map[string]string{}
		for _, a := range el.Attr {
			attr[a.Name.Local] = strings.ToLower(a.Value)
		}
		contentType, _, _ := strings.Cut(attr["ContentType"], ";")
		contentType = strings.TrimSpace(contentType)
		switch el.Name.Local {
		case "Override":
			overrides[strings.TrimPrefix(attr["PartName"], "/")] = contentType
		case "Default":
			defaults[attr["Extension"]] = contentType
		}
	}
}

// scanTableMarks reads the parts of a .docx that can hold a table within ctx and
// one limit of unpacked bytes for all of them. It stops at the first part over
// the limit.
func scanTableMarks(ctx context.Context, docx []byte) tableMarkScan {
	s := tableMarkScan{marks: map[string]map[string]int{}}
	z, ok := openPackage(docx)
	if !ok {
		s.unchecked = []string{"word/document.xml"}
		return s
	}
	left := int64(ignorableMaxPartBytes)
	for _, f := range tableParts(ctx, z) {
		part, err := readTablePart(ctx, f.Open, left)
		left -= int64(len(part))
		var marks map[string]int
		if err == nil {
			marks, err = countTableMarks(ctx, part)
		}
		if err != nil {
			s.unchecked = append(s.unchecked, f.Name)
			if left < 0 || ctx.Err() != nil {
				return s
			}
		}
		if len(marks) > 0 {
			s.marks[f.Name] = marks
		}
	}
	return s
}

// readTablePart reads one part whole, or fails once it is over the bytes left.
func readTablePart(ctx context.Context, open func() (io.ReadCloser, error), left int64) ([]byte, error) {
	r, err := open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	part, err := io.ReadAll(io.LimitReader(ctxReader{ctx, r}, left+1))
	if err == nil && int64(len(part)) > left {
		err = errTableMarksUnchecked
	}
	return part, err
}

// lostTableMarks is what source has more of than written, and the parts nobody
// can say it of: those not read to the end, and all with marks when what was
// written could not be read. The totals decide, as the engine may write a
// header or a note to a part of another name.
func lostTableMarks(source, written tableMarkScan) []WordDroppedMarkup {
	total := func(s tableMarkScan, mark string) (n int) {
		for _, marks := range s.marks {
			n += marks[mark]
		}
		return n
	}
	lost := map[string][]string{}
	add := func(part, mark string) { lost[part] = append(lost[part], wordMainNamespace+"#"+mark) }
	for _, part := range source.unchecked {
		add(part, tableMarksUnchecked)
	}
	if len(written.unchecked) > 0 {
		for part := range source.marks {
			add(part, tableMarksUnchecked)
		}
		return droppedByPart(lost)
	}
	for _, mark := range wordTableMarks {
		if total(written, mark) >= total(source, mark) {
			continue
		}
		for part, marks := range source.marks {
			if marks[mark] > written.marks[part][mark] {
				add(part, mark)
			}
		}
	}
	return droppedByPart(lost)
}
