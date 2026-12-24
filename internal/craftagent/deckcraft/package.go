// Package deckcraft is the DeckCraft side of the Craft native agent tools.
//
// DeckCraft writes a .pptx anew on every save, so a save cannot be compared with the file it came from
// byte by byte. This package reads what a presentation holds (package.go, inventory.go) and says what a
// save lost (fidelity.go), without the engine and without trusting it.
package deckcraft

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// App is the craftapps id of DeckCraft.
const App = craftapps.Deck

// The file is somebody else's: every read of it is bounded. The number of parts, their declared and total
// size and their ratio are those the document store already enforces (mooring.ValidateNativeFile).
const (
	maxPartXML   = 16 << 20  // one XML part, unpacked
	maxTotalXML  = 128 << 20 // all XML read for one presentation
	maxTag       = 64 << 10  // one tag with its attributes
	maxAttrs     = 256       // of one tag
	maxRelations = 20_000    // of one part
	maxDepth     = 256       // nested elements
	maxTokens    = 8_000_000 // XML tokens of one presentation
	maxSlides    = 2_000
	maxFacts     = 500_000
	maxTextBytes = 32 << 20 // text kept in memory
	readTimeout  = 30 * time.Second
	checkEvery   = 1 << 10 // tokens between two looks at the clock
)

var (
	errUnreadable = errors.New("the presentation is not readable")
	errTooMuch    = errors.New("the presentation is past the limits of the check")
)

// pptx is one opened package and what is left of its budget.
type pptx struct {
	ctx    context.Context
	parts  map[string]*zip.File // by lower-case name
	hashes map[string]string
	bytes  int64
	tokens int
	facts  int
	text   int
	links  map[string]int // of the slide being read: links to other slides, by the part's lower-case name
	// objects of the slide being read: their places by id, from 1
	objects map[int64]int
	tables  []table // of the slide being read
	layout  string  // its layout
}

func openPackage(ctx context.Context, raw []byte) (*pptx, error) {
	app, _ := craftapps.Lookup(App)
	kinds := make([]mooring.NativeFileKind, 0, len(app.Files))
	for _, k := range app.Files {
		kinds = append(kinds, mooring.NativeFileKind{Extension: k.Extension, MediaType: k.MediaType, Magic: k.Magic, MainType: k.MainType})
	}
	if err := mooring.ValidateNativeFile(kinds)(ctx, raw); err != nil {
		if errors.Is(err, mooring.ErrNativeFileKind) {
			return nil, errUnreadable
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errTooMuch
	}
	z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, errUnreadable
	}
	p := &pptx{ctx: ctx, parts: make(map[string]*zip.File, len(z.File)), hashes: map[string]string{}}
	for _, f := range z.File {
		p.parts[strings.ToLower(f.Name)] = f
	}
	return p, nil
}

// within reads r while the context lives.
type within struct {
	ctx context.Context
	r   io.Reader
}

func (w within) Read(b []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.r.Read(b)
}

// each calls fn for every token of an XML part, with the depth of the element it is in. A document type
// declaration is refused, so no entity is ever defined, expanded or fetched.
func (p *pptx) each(name string, fn func(tok xml.Token, depth int) error) error {
	f := p.parts[strings.ToLower(name)]
	if f == nil {
		return errUnreadable
	}
	if f.UncompressedSize64 > maxPartXML {
		return errTooMuch
	}
	if p.bytes += int64(f.UncompressedSize64); p.bytes > maxTotalXML {
		return errTooMuch
	}
	r, err := f.Open()
	if err != nil {
		return errUnreadable
	}
	defer r.Close()
	d := xml.NewDecoder(&tagLimit{r: within{p.ctx, io.LimitReader(r, maxPartXML)}})
	depth := 0
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if p.ctx.Err() != nil {
				return p.ctx.Err()
			}
			if errors.Is(err, errTooMuch) {
				return errTooMuch
			}
			return errUnreadable
		}
		if p.tokens++; p.tokens > maxTokens {
			return errTooMuch
		}
		if p.tokens%checkEvery == 0 && p.ctx.Err() != nil {
			return p.ctx.Err()
		}
		switch tok.(type) {
		case xml.Directive:
			return errUnreadable
		case xml.StartElement:
			if depth++; depth > maxDepth {
				return errTooMuch
			}
		}
		if err := fn(tok, depth); err != nil {
			return err
		}
		if _, ok := tok.(xml.EndElement); ok {
			depth--
		}
	}
}

// tagLimit lets XML through while its tags stay within maxTag and maxAttrs. The decoder keeps a whole tag
// with all its attributes in memory before it gives it out, many times its size in the file, so this has to
// come before it.
type tagLimit struct {
	r     io.Reader
	in    tagState
	quote byte // the quote an attribute's value began with, 0 outside one
	size  int  // of the tag so far
	attrs int
	last  [2]byte // the two bytes before this one, for the ends of comments and the like
}

type tagState byte

const (
	inText    tagState = iota
	inTag              // after <
	inMarkup           // after <!, not known yet as what
	inComment          // until -->
	inCDATA            // until ]]>
	inPI               // until ?>
)

func (l *tagLimit) Read(b []byte) (int, error) {
	n, err := l.r.Read(b)
	for _, c := range b[:n] {
		if bad := l.next(c); bad != nil {
			return 0, bad
		}
	}
	return n, err
}

func (l *tagLimit) next(c byte) error {
	switch l.in {
	case inText:
		if c == '<' {
			l.in, l.quote, l.size, l.attrs, l.last = inTag, 0, 0, 0, [2]byte{}
		}
		return nil
	case inMarkup:
		// Only a comment or CDATA may follow: a document type is refused.
		switch l.size++; {
		case l.size == 1 && c == '-', l.size == 1 && c == '[':
			l.last[1] = c
		case l.size == 2 && l.last[1] == '-' && c == '-':
			l.in, l.last = inComment, [2]byte{}
		case l.last[1] == '[' && l.size <= len("[CDATA[") && c == "[CDATA["[l.size-1]:
			if l.size == len("[CDATA[") {
				l.in, l.last = inCDATA, [2]byte{}
			}
		default:
			return errUnreadable
		}
		return nil
	case inComment, inCDATA, inPI:
		if c == '>' && (l.in == inComment && l.last == [2]byte{'-', '-'} || l.in == inCDATA && l.last == [2]byte{']', ']'} || l.in == inPI && l.last[1] == '?') {
			l.in = inText
		}
		l.last = [2]byte{l.last[1], c}
		return nil
	}
	if l.size++; l.size > maxTag {
		return errTooMuch
	}
	switch {
	case l.quote != 0:
		if c == l.quote {
			l.quote = 0
		}
	case l.size == 1 && c == '!':
		l.in, l.size = inMarkup, 0
	case l.size == 1 && c == '?':
		l.in = inPI
	case c == '"', c == '\'':
		l.quote = c
	case c == '=':
		if l.attrs++; l.attrs > maxAttrs {
			return errTooMuch
		}
	case c == '>':
		l.in = inText
	}
	return nil
}

// relation is one relationship of a part.
type relation struct {
	Kind     string // the last word of its type: slide, image, chart …
	Target   string // the part's name, or the address of an external one
	External bool
}

// relations are the relationships of a part by id, of the package itself for ""; none when it has none.
func (p *pptx) relations(part string) (map[string]relation, error) {
	out := map[string]relation{}
	name := "_rels/.rels" // the package's own
	if part != "" {
		name = path.Join(path.Dir(part), "_rels", path.Base(part)+".rels")
	}
	if p.parts[strings.ToLower(name)] == nil {
		return out, nil
	}
	err := p.each(name, func(tok xml.Token, _ int) error {
		el, ok := tok.(xml.StartElement)
		if !ok || el.Name.Local != "Relationship" {
			return nil
		}
		kind := attr(el, "Type")
		r := relation{Kind: kind[strings.LastIndexByte(kind, '/')+1:], Target: attr(el, "Target"), External: strings.EqualFold(attr(el, "TargetMode"), "External")}
		if !r.External {
			if target, ok := strings.CutPrefix(r.Target, "/"); ok {
				r.Target = path.Clean(target)
			} else {
				r.Target = path.Join(path.Dir(part), r.Target)
			}
		}
		if out[attr(el, "Id")] = r; len(out) > maxRelations {
			return errTooMuch
		}
		return nil
	})
	return out, err
}

// hash is the digest of a part's bytes; "" for a part that is not there.
func (p *pptx) hash(name string) (string, error) {
	key := strings.ToLower(name)
	if h, ok := p.hashes[key]; ok {
		return h, nil
	}
	f := p.parts[key]
	if f == nil {
		return "", nil
	}
	r, err := f.Open()
	if err != nil {
		return "", errUnreadable
	}
	defer r.Close()
	sum := sha256.New()
	if _, err = io.Copy(sum, within{p.ctx, r}); err != nil {
		if p.ctx.Err() != nil {
			return "", p.ctx.Err()
		}
		return "", errUnreadable
	}
	p.hashes[key] = hex.EncodeToString(sum.Sum(nil))
	return p.hashes[key], nil
}

// attr is an attribute without a namespace.
func attr(el xml.StartElement, name string) string {
	for _, a := range el.Attr {
		if a.Name.Local == name && a.Name.Space == "" {
			return a.Value
		}
	}
	return ""
}

// refusal says why the person's presentation could not be read, without anything from inside it.
func refusal(err error) error {
	switch {
	case errors.Is(err, errTooMuch):
		r := craftagent.Refuse(craftagent.ReasonTooLarge, errTooMuch.Error())
		r.Message = "This presentation is too large for agents; nothing was changed."
		r.Hint = "Tell the person. A smaller change does not help: the whole presentation is read and saved each time. They can edit it themselves, or split it."
		r.Retry = craftagent.RetryNever
		return r
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return craftagent.Refusef(craftagent.ReasonBusy, "the check did not finish in time")
	}
	r := craftagent.Refuse(craftagent.ReasonNotSavable, errUnreadable.Error())
	r.Message = "This presentation is damaged or is not a .pptx Crewship can read, so an agent cannot change it. Nothing was changed."
	r.Hint = "Tell the person. Opening it in PowerPoint and saving it again may repair it."
	return r
}

// unusable is refusal for a file the engine wrote: that it cannot be read says nothing about the person's.
func unusable(err error) error {
	if errors.Is(err, errUnreadable) {
		return craftagent.Refusef(craftagent.ReasonEngine, "the engine wrote a file that is not readable")
	}
	return refusal(err)
}
