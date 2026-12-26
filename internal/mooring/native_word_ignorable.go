package mooring

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"slices"
	"sort"
	"strings"
)

// The server's own check for ignorable markup an import left out, for an
// engine that does not record it (WordCraft packages before the import-loss
// record, such as the signed v0.1.0-rc.5): the same rule as the engine's
// ignored_markup. A part's namespace that the part marks ignorable
// (mc:Ignorable) and uses, but that the package written from the imported
// document does not declare in that part, is markup the document lost.

const (
	mcNamespace  = "http://schemas.openxmlformats.org/markup-compatibility/2006"
	xmlNamespace = "http://www.w3.org/XML/1998/namespace"
)

// Identifiers Word makes again when it saves: leaving them out loses nothing.
var wordRegeneratedNamespaces = map[string]bool{"http://schemas.microsoft.com/office/word/2016/wordml/cid": true}

// Bounds on what is read: within the import's own size limit.
const (
	ignorableMaxParts     = 20000
	ignorableMaxPartBytes = 64 << 20
	ignorableMaxDepth     = 256 // nested elements
)

// ctxReader stops a read of a part once the request or its time is over.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

type xmlNamespaceScan struct{ declared, used, ignorable map[string]bool }

// scanXMLNamespaces reads one XML part. ok is false when it is not well-formed.
func scanXMLNamespaces(r io.Reader) (s xmlNamespaceScan, ok bool) {
	s = xmlNamespaceScan{declared: map[string]bool{}, used: map[string]bool{}, ignorable: map[string]bool{}}
	type binding struct{ prefix, uri string }
	var scope []binding
	var depth []int
	resolve := func(prefix string) string {
		if prefix == "xml" {
			return xmlNamespace
		}
		for i := len(scope) - 1; i >= 0; i-- {
			if scope[i].prefix == prefix {
				return scope[i].uri
			}
		}
		return ""
	}
	d := xml.NewDecoder(r)
	d.Strict = true
	for {
		tok, err := d.RawToken()
		if err == io.EOF {
			return s, len(depth) == 0
		}
		if err != nil {
			return s, false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if len(depth) >= ignorableMaxDepth {
				return s, false
			}
			depth = append(depth, len(scope))
			for _, a := range t.Attr {
				prefix, ok := "", false
				if a.Name.Space == "" && a.Name.Local == "xmlns" {
					ok = true
				} else if a.Name.Space == "xmlns" {
					prefix, ok = a.Name.Local, true
				}
				if ok {
					scope = append(scope, binding{prefix, a.Value})
					if a.Value != "" {
						s.declared[a.Value] = true
					}
				}
			}
			if ns := resolve(t.Name.Space); ns != "" {
				s.used[ns] = true
			}
			for _, a := range t.Attr {
				if a.Name.Space == "" || a.Name.Space == "xmlns" {
					continue
				}
				ns := resolve(a.Name.Space)
				if ns == "" {
					continue
				}
				if ns == mcNamespace && a.Name.Local == "Ignorable" {
					for _, p := range strings.Fields(a.Value) {
						if u := resolve(p); u != "" {
							s.ignorable[u] = true
						}
					}
				} else {
					s.used[ns] = true
				}
			}
		case xml.EndElement:
			if len(depth) == 0 {
				return s, false
			}
			scope = scope[:depth[len(depth)-1]]
			depth = depth[:len(depth)-1]
		}
	}
}

func openPackage(data []byte) (*zip.Reader, bool) {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(z.File) > ignorableMaxParts {
		return nil, false
	}
	return z, true
}

func readPart(ctx context.Context, f *zip.File) (xmlNamespaceScan, bool) {
	if f.UncompressedSize64 > ignorableMaxPartBytes {
		return xmlNamespaceScan{}, false
	}
	r, err := f.Open()
	if err != nil {
		return xmlNamespaceScan{}, false
	}
	defer r.Close()
	return scanXMLNamespaces(ctxReader{ctx, io.LimitReader(r, ignorableMaxPartBytes)})
}

// wordIgnorableAtRisk is, per XML part of source, the ignorable namespaces the
// part uses (but the regenerated identifiers): what an import could leave out.
func wordIgnorableAtRisk(ctx context.Context, source []byte) map[string][]string {
	z, ok := openPackage(source)
	if !ok {
		return nil
	}
	out := map[string][]string{}
	for _, f := range z.File {
		if !strings.HasSuffix(f.Name, ".xml") {
			continue
		}
		s, ok := readPart(ctx, f)
		if !ok {
			continue
		}
		var lost []string
		for ns := range s.ignorable {
			if s.used[ns] && !wordRegeneratedNamespaces[ns] {
				lost = append(lost, ns)
			}
		}
		if len(lost) > 0 {
			sort.Strings(lost)
			out[f.Name] = lost
		}
	}
	return out
}

// wordIgnoredMarkup is the markup of source at risk that written (the package
// written from the document imported from source) no longer declares, part by
// part in part-name order.
func wordIgnoredMarkup(ctx context.Context, source, written []byte) []WordDroppedMarkup {
	risk := wordIgnorableAtRisk(ctx, source)
	if len(risk) == 0 {
		return nil
	}
	declared := map[string]map[string]bool{}
	if z, ok := openPackage(written); ok {
		for _, f := range z.File {
			if _, at := risk[f.Name]; at {
				if s, ok := readPart(ctx, f); ok {
					declared[f.Name] = s.declared
				}
			}
		}
	}
	lost := map[string][]string{}
	for part, namespaces := range risk {
		for _, ns := range namespaces {
			if !declared[part][ns] {
				lost[part] = append(lost[part], ns)
			}
		}
	}
	return droppedByPart(lost)
}

// droppedByPart is one record per part, in part-name order.
func droppedByPart(lost map[string][]string) []WordDroppedMarkup {
	var out []WordDroppedMarkup
	for part, names := range lost {
		out = append(out, WordDroppedMarkup{Part: part, Namespaces: names})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Part < out[j].Part })
	return out
}

// joinDropped is both records as one, still with one entry per part.
func joinDropped(a, b []WordDroppedMarkup) []WordDroppedMarkup {
	parts := map[string][]string{}
	for _, d := range slices.Concat(a, b) {
		parts[d.Part] = append(parts[d.Part], d.Namespaces...)
	}
	return droppedByPart(parts)
}

// withImportDropped records dropped on a native document (importDropped), as
// an engine with the record writes it.
func withImportDropped(native []byte, dropped []WordDroppedMarkup) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(native, &top); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(dropped)
	if err != nil {
		return nil, err
	}
	top["importDropped"] = raw
	return json.Marshal(top)
}
