package sheetpatch

import (
	"bytes"
	"encoding/xml"
	"io"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// element is one XML element and where its pieces are in the part.
type element struct {
	name             xml.Name
	attrs            []xml.Attr
	start, inner     int64 // the element, the end of its opening tag
	closing, end     int64 // its closing tag, the end of the element
	kids             []*element
	body             []byte // the whole part
	hasOwnNamespaces bool
}

// parse reads a part. Elements deeper than depth are not listed.
func parse(body []byte, depth int) (*element, error) {
	d := xml.NewDecoder(bytes.NewReader(body))
	var read func(xml.StartElement, int64, int) (*element, error)
	read = func(s xml.StartElement, at int64, left int) (*element, error) {
		e := &element{name: s.Name, start: at, inner: d.InputOffset(), body: body}
		for _, a := range s.Attr {
			if a.Name.Space == "xmlns" || a.Name.Space == "" && a.Name.Local == "xmlns" {
				e.hasOwnNamespaces = true
			}
			e.attrs = append(e.attrs, a)
		}
		if left == 0 {
			if err := d.Skip(); err != nil {
				return nil, ErrUnreadable
			}
			e.end = d.InputOffset()
			return e, nil
		}
		for {
			at := d.InputOffset()
			token, err := d.Token()
			if err != nil {
				return nil, ErrUnreadable
			}
			switch token := token.(type) {
			case xml.StartElement:
				kid, err := read(token, at, left-1)
				if err != nil {
					return nil, err
				}
				e.kids = append(e.kids, kid)
			case xml.EndElement:
				e.closing, e.end = at, d.InputOffset()
				return e, nil
			}
		}
	}
	var root *element
	for {
		at := d.InputOffset()
		token, err := d.Token()
		if err == io.EOF && root != nil {
			return root, nil
		}
		if err != nil {
			return nil, ErrUnreadable
		}
		switch token := token.(type) {
		case xml.StartElement:
			if root != nil {
				return nil, ErrUnreadable
			}
			if root, err = read(token, at, depth); err != nil {
				return nil, err
			}
		case xml.Directive:
			return nil, ErrUnreadable // a document type is nothing a workbook has
		}
	}
}

func (e *element) is(name string) bool {
	return e != nil && e.name.Space == nsMain && e.name.Local == name
}

func (e *element) child(name string) *element {
	if e != nil {
		for _, k := range e.kids {
			if k.is(name) {
				return k
			}
		}
	}
	return nil
}

func (e *element) attr(name string) (string, bool) {
	if e != nil {
		for _, a := range e.attrs {
			if a.Name.Space == "" && a.Name.Local == name {
				return a.Value, true
			}
		}
	}
	return "", false
}

func (e *element) get(name string) string { v, _ := e.attr(name); return v }

// holds says whether an attribute of a protection is on: what is unclear is.
func (e *element) holds(name string, missing bool) bool {
	v, said := e.attr(name)
	return sheetproof.Holds(v, said, missing)
}

func (e *element) raw() []byte { return e.body[e.start:e.end] }

// open is the opening tag without its end, <row r="1" for example.
func (e *element) open() []byte {
	tag := bytes.TrimSuffix(e.body[e.start:e.inner], []byte(">"))
	return bytes.TrimRight(bytes.TrimSuffix(tag, []byte("/")), " \t\r\n")
}

func (e *element) selfClosed() bool { return e.inner == e.end }

// tag is the name as the part writes it, with its prefix.
func (e *element) tag() string {
	name := e.body[e.start+1 : e.inner]
	return string(name[:bytes.IndexAny(name, " \t\r\n/>")])
}

func (e *element) prefix() string {
	if p, _, ok := strings.Cut(e.tag(), ":"); ok {
		return p + ":"
	}
	return ""
}

// with is the opening tag with these attributes set, or left out when the value
// is dropped. Every other attribute keeps its bytes.
func (e *element) with(values ...[2]string) []byte {
	tag := slices.Clone(e.open())
	for _, v := range values {
		from, to := attributeAt(tag, v[0])
		text := []byte(nil)
		if v[1] != dropped {
			text = []byte(" " + v[0] + `="` + escape(v[1]) + `"`)
		}
		if from < 0 {
			tag = append(tag, text...)
			continue
		}
		tag = slices.Concat(tag[:from], text, tag[to:])
	}
	return tag
}

const dropped = "\x00"

// attributeAt finds an attribute, with the blank before it, in an opening tag.
func attributeAt(tag []byte, name string) (from, to int) {
	for i := 0; i < len(tag); {
		if !strings.ContainsRune(" \t\r\n", rune(tag[i])) {
			i++
			continue
		}
		from := i
		for i < len(tag) && strings.ContainsRune(" \t\r\n", rune(tag[i])) {
			i++
		}
		word := i
		for i < len(tag) && tag[i] != '=' {
			i++
		}
		found := strings.TrimSpace(string(tag[word:i]))
		for i < len(tag) && tag[i] != '"' && tag[i] != '\'' {
			i++
		}
		if i >= len(tag) {
			return -1, -1
		}
		end := bytes.IndexByte(tag[i+1:], tag[i])
		if end < 0 {
			return -1, -1
		}
		i += end + 2
		if found == name {
			return from, i
		}
	}
	return -1, -1
}

func escape(s string) string {
	var out bytes.Buffer
	_ = xml.EscapeText(&out, []byte(s)) // a bytes.Buffer takes every write
	return out.String()
}

// splice replaces a piece of a part.
type splice struct {
	from, to int64
	text     []byte
}

// spliced puts the pieces into the part. Pieces for the same place stay in the
// order they were given in.
func spliced(body []byte, list []splice) []byte {
	slices.SortStableFunc(list, func(a, b splice) int {
		if a.from != b.from {
			return int(a.from - b.from)
		}
		return int(a.to - b.to)
	})
	var out bytes.Buffer
	at := int64(0)
	for _, s := range list {
		out.Write(body[at:s.from])
		out.Write(s.text)
		at = s.to
	}
	out.Write(body[at:])
	return out.Bytes()
}
