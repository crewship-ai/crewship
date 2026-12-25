// Package sheetproof proves what a save changed in an .xlsx workbook.
//
// The Sheet engine can write a whole workbook again. It then renumbers styles,
// strings and relationships, and it can drop what it does not know, without
// saying so. This package compares two workbooks by what they hold and accepts
// a difference only when it is one of the few ways to write the same thing
// listed in Notation, or the change the caller asked for (Change). Everything
// else, also anything the package does not know, is a difference.
//
// It reads both files itself and trusts nothing the engine reports.
package sheetproof

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
)

// Notation lists the differences in writing that are not a difference in what
// a workbook holds. The tests have, for each, a real loss that looks like it.
var Notation = []string{
	"XML: the declaration, prefixes, unused namespace declarations, attribute order, <a/> for <a></a>, blanks between elements",
	"xml:space on text that has no blanks to keep",
	"relationship ids and order, a sheet's internal number, and a target written from the package root",
	"a content type declared by extension or by part",
	"text in the shared strings or in the cell; shared strings no cell uses",
	"the numbers of cell formats, fonts, fills, borders and number formats; those no cell, row, column or named style uses",
	"a row's spans, and the sheet's dimension when it covers every cell",
	"rows and cells that hold nothing and have no format",
	"the calculation order (calcChain) left out: it is built again from the formulas",
	"the request to calculate everything when the file opens, added",
	"in a workbook without a theme: the usual theme, the names it gives the usual font and colour, and empty properties, added",
	"a sheet's view, row height, margins and page setup left out or written with their defaults",
}

// maxBytes bounds the unpacked parts this package reads into memory.
const maxBytes = 24 << 20

const (
	nsMain = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
	nsRel  = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	nsMC   = "http://schemas.openxmlformats.org/markup-compatibility/2006"
	nsXML  = "http://www.w3.org/XML/1998/namespace"
	relDoc = nsRel + "/"
	ctypes = "[Content_Types].xml"
)

// ErrTooLarge: the workbook is larger than this package compares.
var ErrTooLarge = errors.New("workbook too large to compare")

type attr struct {
	space, name, value string
}

// node is one XML element. An element holds either elements or text.
type node struct {
	space, name string
	attrs       []attr // sorted, without namespace declarations
	kids        []*node
	text        string
}

func (n *node) is(name string) bool { return n != nil && n.space == nsMain && n.name == name }

func (n *node) attr(name string) (string, bool) {
	if n == nil {
		return "", false
	}
	for _, a := range n.attrs {
		if a.space == "" && a.name == name {
			return a.value, true
		}
	}
	return "", false
}

func (n *node) get(name string) string { v, _ := n.attr(name); return v }

func (n *node) child(name string) *node {
	if n == nil {
		return nil
	}
	for _, k := range n.kids {
		if k.is(name) {
			return k
		}
	}
	return nil
}

type relationship struct {
	id, kind, target string
	external         bool
}

type part struct {
	name  string
	kind  string // content type
	raw   []byte
	doc   *node // nil when the part is not XML
	rels  []relationship
	relOf map[string]relationship
}

type pkg struct {
	parts map[string]*part
	root  []relationship
}

func parseXML(raw []byte) (*node, error) {
	left := maxNodes
	return parseWithin(context.Background(), raw, &left)
}

// parseWithin parses one part and takes its elements from left.
func parseWithin(ctx context.Context, raw []byte, left *int) (*node, error) {
	attributes, pieces := 0, 0
	d := xml.NewDecoder(bytes.NewReader(raw))
	var root *node
	var stack []*node
	scopes := []map[string]string{{"xml": nsXML}}
	for {
		tok, err := d.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if _, start := tok.(xml.StartElement); start {
			*left--
		}
		if *left < 0 {
			return nil, ErrTooLarge
		}
		if *left%1024 == 0 && ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		switch t := tok.(type) {
		case xml.ProcInst:
			if t.Target != "xml" || root != nil {
				return nil, errors.New("processing instruction")
			}
			if s := strings.ToLower(string(t.Inst)); strings.Contains(s, "encoding") && !strings.Contains(s, "utf-8") {
				return nil, errors.New("encoding")
			}
		case xml.StartElement:
			if len(stack) > 200 || root != nil && len(stack) == 0 {
				return nil, errors.New("structure")
			}
			if attributes += len(t.Attr); attributes > 1 {
				*left, attributes = *left-attributes/2, attributes%2
			}
			pieces = 0
			scope := scopes[len(scopes)-1]
			copied := false
			for _, a := range t.Attr {
				prefix, declares := "", false
				if a.Name.Space == "xmlns" {
					prefix, declares = a.Name.Local, true
				} else if a.Name.Space == "" && a.Name.Local == "xmlns" {
					declares = true
				}
				if !declares {
					continue
				}
				if !copied {
					next := make(map[string]string, len(scope)+1)
					for k, v := range scope {
						next[k] = v
					}
					scope, copied = next, true
				}
				if scope[prefix] = a.Value; len(scope) > maxPrefixes {
					return nil, ErrTooLarge
				}
			}
			scopes = append(scopes, scope)
			n := &node{name: t.Name.Local}
			var ok bool
			if n.space, ok = scope[t.Name.Space]; !ok && t.Name.Space != "" {
				return nil, errors.New("undeclared prefix")
			}
			for _, a := range t.Attr {
				if a.Name.Space == "xmlns" || a.Name.Space == "" && a.Name.Local == "xmlns" {
					continue
				}
				x := attr{name: a.Name.Local, value: a.Value}
				if a.Name.Space != "" {
					if x.space, ok = scope[a.Name.Space]; !ok {
						return nil, errors.New("undeclared prefix")
					}
				}
				// Values that name prefixes mean the namespaces behind them.
				if x.space == nsMC || n.space == nsMC && x.name == "Requires" {
					var spaces []string
					for _, prefix := range strings.Fields(a.Value) {
						uri, ok := scope[prefix]
						if !ok {
							return nil, errors.New("undeclared prefix")
						}
						spaces = append(spaces, uri)
					}
					sort.Strings(spaces)
					x.value = strings.Join(spaces, " ")
				}
				n.attrs = append(n.attrs, x)
			}
			sort.Slice(n.attrs, func(i, j int) bool {
				return n.attrs[i].space+" "+n.attrs[i].name < n.attrs[j].space+" "+n.attrs[j].name
			})
			for i := 1; i < len(n.attrs); i++ {
				if n.attrs[i].space == n.attrs[i-1].space && n.attrs[i].name == n.attrs[i-1].name {
					return nil, errors.New("attribute given twice")
				}
			}
			if len(stack) == 0 {
				root = n
			} else {
				parent := stack[len(stack)-1]
				if strings.TrimSpace(parent.text) != "" {
					return nil, errors.New("text between elements")
				}
				parent.kids = append(parent.kids, n)
			}
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) == 0 || stack[len(stack)-1].name != t.Name.Local {
				return nil, errors.New("structure")
			}
			n := stack[len(stack)-1]
			if len(n.kids) > 0 {
				if strings.TrimSpace(n.text) != "" {
					return nil, errors.New("text between elements")
				}
				n.text = ""
			} else if n.text == strings.Join(strings.Fields(n.text), " ") {
				n.attrs = dropSpace(n.attrs)
			}
			stack, scopes, pieces = stack[:len(stack)-1], scopes[:len(scopes)-1], 0
		case xml.CharData:
			if len(stack) == 0 {
				if len(bytes.TrimSpace(bytes.TrimPrefix(t, []byte("\ufeff")))) != 0 {
					return nil, errors.New("text outside the document")
				}
				continue
			}
			n := stack[len(stack)-1]
			if len(n.kids) > 0 && len(bytes.TrimSpace(t)) == 0 {
				continue // between elements
			}
			if pieces++; pieces > maxPieces {
				return nil, ErrTooLarge
			}
			n.text += string(t)
		default: // comments and directives
			return nil, errors.New("unexpected markup")
		}
	}
	if root == nil || len(stack) != 0 {
		return nil, errors.New("structure")
	}
	return root, nil
}

func dropSpace(attrs []attr) []attr {
	for i, a := range attrs {
		if a.space == nsXML && a.name == "space" && a.value == "preserve" {
			return append(attrs[:i:i], attrs[i+1:]...)
		}
	}
	return attrs
}

func isXML(kind string) bool {
	return strings.HasSuffix(kind, "+xml") || kind == "application/xml" || kind == "text/xml"
}

func open(ctx context.Context, file []byte) (*pkg, error) {
	z, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		return nil, err
	}
	p := &pkg{parts: map[string]*part{}}
	raws, seen := map[string][]byte{}, map[string]bool{}
	left, nodes := int64(maxBytes), maxNodes
	if len(z.File) > maxNodes/100 {
		return nil, ErrTooLarge
	}
	for _, f := range z.File {
		if strings.HasSuffix(f.Name, "/") {
			return nil, errors.New("folder entry")
		}
		if seen[strings.ToLower(f.Name)] {
			return nil, errors.New("part given twice")
		}
		seen[strings.ToLower(f.Name)] = true
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(io.LimitReader(r, left+1))
		r.Close()
		if err != nil {
			return nil, err
		}
		if left -= int64(len(raw)); left < 0 {
			return nil, ErrTooLarge
		}
		raws[f.Name] = raw
	}
	types, err := parseWithin(ctx, raws[ctypes], &nodes)
	if err != nil {
		return nil, fmt.Errorf("content types: %w", err)
	}
	byExt, byPart := map[string]string{}, map[string]string{}
	for _, k := range types.kids {
		switch k.name {
		case "Default", "Override":
			list, name := byExt, k.get("Extension")
			if k.name == "Override" {
				list, name = byPart, strings.TrimPrefix(k.get("PartName"), "/")
			}
			name = strings.ToLower(name)
			if _, twice := list[name]; twice || name == "" || k.get("ContentType") == "" {
				return nil, errors.New("content type given twice or empty")
			}
			list[name] = k.get("ContentType")
		default:
			return nil, errors.New("content types")
		}
	}
	rels := map[string][]relationship{}
	for name, raw := range raws {
		if name == ctypes {
			continue
		}
		if dir, base := path.Split(name); strings.HasSuffix(dir, "_rels/") && strings.HasSuffix(base, ".rels") {
			owner := strings.TrimSuffix(dir, "_rels/") + strings.TrimSuffix(base, ".rels")
			list, err := parseRels(ctx, raw, path.Dir(owner), &nodes)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			rels[owner] = list
			continue
		}
		x := &part{name: name, kind: byPart[strings.ToLower(name)], raw: raw, relOf: map[string]relationship{}}
		if x.kind == "" {
			x.kind = byExt[strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))]
		}
		if x.kind == "" {
			return nil, fmt.Errorf("%s: no content type", name)
		}
		if isXML(x.kind) {
			if x.doc, err = parseWithin(ctx, raw, &nodes); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
		p.parts[name] = x
	}
	for owner, list := range rels {
		for _, r := range list {
			if !r.external && p.parts[r.target] == nil {
				return nil, fmt.Errorf("%s: relationship to a missing part", owner)
			}
		}
		if owner == "" {
			p.root = list
			continue
		}
		x := p.parts[owner]
		if x == nil {
			return nil, fmt.Errorf("%s: relationships of a missing part", owner)
		}
		x.rels = list
		for _, r := range list {
			if _, twice := x.relOf[r.id]; twice {
				return nil, errors.New("relationship given twice")
			}
			x.relOf[r.id] = r
		}
	}
	return p, nil
}

func parseRels(ctx context.Context, raw []byte, dir string, left *int) ([]relationship, error) {
	doc, err := parseWithin(ctx, raw, left)
	if err != nil {
		return nil, err
	}
	var out []relationship
	for _, k := range doc.kids {
		r := relationship{id: k.get("Id"), kind: k.get("Type"), target: k.get("Target")}
		if k.name != "Relationship" || r.id == "" || r.kind == "" || r.target == "" {
			return nil, errors.New("relationship")
		}
		switch k.get("TargetMode") {
		case "External":
			r.external = true
		case "", "Internal":
			if strings.HasPrefix(r.target, "/") {
				r.target = strings.TrimPrefix(path.Clean(r.target), "/")
			} else {
				r.target = path.Join(dir, r.target)
			}
		default:
			return nil, errors.New("relationship")
		}
		out = append(out, r)
	}
	return out, nil
}

// one returns the part of the only relationship of a kind, or nil.
func (p *pkg) one(rels []relationship, kind string) (*part, error) {
	var out *part
	for _, r := range rels {
		if r.kind != relDoc+kind {
			continue
		}
		if out != nil || r.external {
			return nil, errors.New(kind + ": expected one part")
		}
		out = p.parts[r.target]
	}
	return out, nil
}
