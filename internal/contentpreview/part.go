package contentpreview

import (
	"archive/zip"
	"encoding/xml"
	"errors"
	"io"
)

// What one part of a workbook may hold. encoding/xml keeps the attributes of a
// tag and the names of all open elements in memory, so a limit on bytes alone
// does not limit what the decoder allocates.
const (
	partRun        = 1 << 20 // bytes in one tag, text run or comment
	partAttributes = 256     // of one element
	partDepth      = 100     // open elements
)

var errMarkup = errors.New("contentpreview: markup a workbook does not use")

// openPart returns a decoder over at most limit decompressed bytes. The limits
// apply to what is read, not to what the part declares.
func openPart(f *zip.File, limit int) (*xml.Decoder, *limitedPart, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, nil, ErrInvalid
	}
	part := &limitedPart{rc: rc, left: limit}
	return xml.NewDecoder(part), part, nil
}

// limitedPart checks the bytes before the decoder sees them.
type limitedPart struct {
	rc       io.ReadCloser
	left     int
	exceeded bool
	refused  error // by the scan; nothing is read after it
	markup   markupScan
}

func (l *limitedPart) Read(p []byte) (int, error) {
	if l.refused != nil {
		return 0, l.refused
	}
	if l.left <= 0 {
		l.exceeded = true
		return 0, ErrTooLarge
	}
	if len(p) > l.left {
		p = p[:l.left]
	}
	n, err := l.rc.Read(p)
	l.left -= n
	if l.refused = l.markup.scan(p[:n]); l.refused != nil {
		l.exceeded = errors.Is(l.refused, ErrTooLarge)
		return 0, l.refused
	}
	return n, err
}

// fail names why decoding stopped: a limit, or a damaged part.
func (l *limitedPart) fail() error {
	if l.exceeded {
		return ErrTooLarge
	}
	return ErrInvalid
}

func decodePart(f *zip.File, limit int, into any) error {
	if f == nil {
		return ErrInvalid
	}
	d, part, err := openPart(f, limit)
	if err != nil {
		return err
	}
	defer part.rc.Close()
	if err := d.Decode(into); err != nil {
		return part.fail()
	}
	return nil
}

type markupState uint8

const (
	inText        markupState = iota
	inOpening                 // after "<"
	inStartTag                // <name ...
	inEndTag                  // </name
	inInstruction             // <? ... ?>
	inDeclaration             // "<!", not yet known which
	inComment                 // <!-- ... -->
	inCDATA                   // <![CDATA[ ... ]]>
)

// markupScan follows the structure of XML as encoding/xml reads it: what one
// takes for the end of a comment or a value, the other does too. Input the
// decoder would refuse may be misread, because nothing after it is decoded.
type markupScan struct {
	state      markupState
	run        int // bytes of the current tag, text run or comment
	attributes int
	depth      int
	quote      byte    // the open quote inside a start tag, or 0
	last       [2]byte // the two bytes before, within the same construct
	opening    string  // what followed "<!" so far
}

func (m *markupScan) enter(state markupState) {
	m.state, m.last, m.quote = state, [2]byte{}, 0
	if state == inText || state == inOpening {
		m.run = 0
	}
}

func (m *markupScan) scan(p []byte) error {
	for _, b := range p {
		if m.run++; m.run > partRun {
			return ErrTooLarge
		}
		switch m.state {
		case inText:
			if b == '<' {
				m.enter(inOpening)
			}
			continue
		case inOpening:
			switch b {
			case '/':
				m.enter(inEndTag)
			case '?':
				m.enter(inInstruction)
			case '!':
				m.enter(inDeclaration)
				m.opening = ""
			default:
				m.enter(inStartTag)
				m.attributes = 0
				if m.depth++; m.depth > partDepth {
					return ErrTooLarge
				}
			}
			continue
		case inStartTag:
			switch {
			case m.quote != 0:
				if b == m.quote {
					m.quote = 0
				}
			case b == '"' || b == '\'':
				m.quote = b
			case b == '=':
				if m.attributes++; m.attributes > partAttributes {
					return ErrTooLarge
				}
			case b == '>':
				if m.last[1] == '/' {
					m.depth--
				}
				m.enter(inText)
				continue
			}
		case inEndTag:
			if b == '>' {
				m.depth--
				m.enter(inText)
				continue
			}
		case inInstruction:
			if b == '>' && m.last[1] == '?' {
				m.enter(inText)
				continue
			}
		case inDeclaration:
			const comment, cdata = "--", "[CDATA["
			m.opening += string(b)
			switch {
			case m.opening == comment:
				m.enter(inComment)
			case m.opening == cdata:
				m.enter(inCDATA)
			case m.opening != comment[:min(len(m.opening), len(comment))] && m.opening != cdata[:min(len(m.opening), len(cdata))]:
				return errMarkup // a document type; no workbook has one
			}
			continue
		case inComment:
			if b == '>' && m.last == [2]byte{'-', '-'} {
				m.enter(inText)
				continue
			}
		case inCDATA:
			if b == '>' && m.last == [2]byte{']', ']'} {
				m.enter(inText)
				continue
			}
		}
		m.last[0], m.last[1] = m.last[1], b
	}
	return nil
}
