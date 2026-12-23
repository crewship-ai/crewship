package photo

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts/glb"
)

// Finding is what is known about a place in a file that is not a picture.
type Finding int

const (
	// NoLocation: every picture inside was read and none has a location.
	NoLocation Finding = iota
	// HasLocation: a picture inside has one.
	HasLocation
	// Unchecked: something inside can't be read here and may have one.
	Unchecked
)

// HeadBytes is how much of a file tells what it is.
const HeadBytes = 1024

// IsDocument reports whether head, the first HeadBytes of a file, begins one
// that Embedded reads: a PDF, a 3D model, or an archive, which a document of
// Office is too.
func IsDocument(head []byte) bool { return isModel(head) || isArchive(head) || isPDF(head) }

func isPDF(head []byte) bool   { return bytes.Contains(head, []byte("%PDF-")) }
func isModel(head []byte) bool { return bytes.HasPrefix(head, []byte("glTF")) }
func isArchive(head []byte) bool {
	return bytes.HasPrefix(head, []byte("PK\x03\x04")) || bytes.HasPrefix(head, []byte("PK\x05\x06")) || bytes.HasPrefix(head, []byte("PK\x07\x08"))
}

// IsVideo reports whether a file is a video or a sound recording, by head or by
// its name. Phones write the place into them in many ways, so nothing here says
// that one has none. A picture is told from head first, whatever its name.
func IsVideo(name string, head []byte) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4", ".m4v", ".m4a", ".mov", ".qt", ".3gp", ".3g2", ".avi", ".mkv", ".webm", ".wmv", ".mpg", ".mpeg", ".mts", ".m2ts":
		return true
	}
	if len(head) < 12 || heifPicture(head) {
		return false
	}
	switch string(head[4:8]) {
	case "ftyp", "styp", "moov", "moof", "mdat", "sidx", "wide", "free", "skip", "pnot", "uuid": // MP4 and QuickTime
		return true
	}
	return string(head[:4]) == "RIFF" && string(head[8:12]) == "AVI " ||
		bytes.HasPrefix(head, []byte("\x1a\x45\xdf\xa3")) || // Matroska and WebM
		bytes.HasPrefix(head, []byte("\x30\x26\xb2\x75\x8e\x66\xcf\x11")) || // Windows Media
		bytes.HasPrefix(head, []byte("\x00\x00\x01\xba")) || // MPEG
		len(head) > 196 && (head[0] == 0x47 && head[188] == 0x47 || head[4] == 0x47 && head[196] == 0x47) // MPEG transport stream
}

// Embedded looks for a location in the pictures inside the document in b, and in
// the description of a 3D model. When ctx ends the answer means nothing.
func Embedded(ctx context.Context, b []byte) Finding {
	s := &search{ctx: ctx, left: maxSearch}
	return s.embedded(b, 0)
}

func (s *search) embedded(b []byte, nested int) Finding {
	switch {
	case isModel(b):
		return s.model(b)
	case isArchive(b):
		return s.archive(b, nested)
	}
	return s.pdf(b)
}

func (s *search) finding(found bool) Finding {
	switch {
	case s.over:
		return Unchecked
	case found:
		return HasLocation
	}
	return NoLocation
}

func (s *search) model(b []byte) Finding {
	textures, err := glb.Textures(b)
	if err != nil {
		return Unchecked
	}
	// The model passed the check, so the lengths of its parts are right.
	end := 20 + int(binary.LittleEndian.Uint32(b[12:]))
	var tree any
	if !s.spend(end) || jsonv2.Unmarshal(b[20:end], &tree) != nil {
		return Unchecked
	}
	out := s.notes(tree, 0)
	if out == HasLocation || s.over {
		return out
	}
	if end+8 <= len(b) && !blank(b[end+8+int(binary.LittleEndian.Uint32(b[end:])):]) {
		out = Unchecked // a part of a kind not known here
	}
	for _, texture := range textures {
		// Any number of textures can name the same bytes.
		switch found := s.finding(!s.spend(len(texture)) || s.location(texture)); {
		case found == HasLocation, s.over:
			return found
		case found == Unchecked:
			out = Unchecked
		}
	}
	return out
}

var (
	noteLat     = regexp.MustCompile(`(?:^|[^A-Za-z])(?i:lat)$|[a-z]Lat$`)
	noteLong    = regexp.MustCompile(`(?:^|[^A-Za-z])(?i:lon|lng|long)$|[a-z](?:Lon|Lng|Long)$`)
	noteGeo     = regexp.MustCompile(`(?i)geo[_ -]?(?:tag|location|position|point|coord)|^cesium_rtc$`)
	noteSphere  = regexp.MustCompile(`(?i)segment|band|subdivision|step|counts?$`)
	notePlace   = regexp.MustCompile(`(?i)gps|latitude|longitude|geotag`)
	noteDecimal = regexp.MustCompile(`\d[.,°]\s*\d`)
	// The ways to write a place: +50.0755+014.4378/, 50°4'31"N, geo:50.07,14.43
	// and the address of a map.
	noteWritten = regexp.MustCompile(`[+-]\d{2}(?:\d{2}){0,2}\.\d+[+-]\d{3}(?:\d{2}){0,2}\.\d+|\d{1,3}\s*°\s*\d{1,2}(?:[.,]\d+)?\s*['′’][^A-Za-z]{0,12}[NSEWnsew]\b|` +
		`\bgeo:-?\d+(?:\.\d+)?,-?\d|[@=/]-?\d{1,2}\.\d{3,}(?:,|/|%2C)-?\d{1,3}\.\d{3,}`)
	notePair = regexp.MustCompile(`^\s*-?[1-9]\d?\.\d{4,}\s*[,;]\s*-?[1-9]\d{0,2}\.\d{4,}\s*$`)
)

// notes looks for a place in the description of a 3D model: its extras, its XMP
// packets, and whatever else programs write there. A place is told from the name
// of a value or from the way it is written, never from plain numbers, which are
// the shape of the model. nested counts the texts opened that are JSON
// themselves.
func (s *search) notes(v any, nested int) Finding {
	if !s.spend(1) {
		return Unchecked
	}
	out := NoLocation
	// worse keeps the finding and says whether to go on.
	worse := func(found Finding) bool {
		if found != NoLocation && out != HasLocation {
			out = found
		}
		return out != HasLocation && !s.over
	}
	switch v := v.(type) {
	case string:
		return s.note(v, nested)
	case []any:
		for _, one := range v {
			if !worse(s.notes(one, nested)) {
				return out
			}
		}
	case map[string]any:
		var lat, long bool
		for name, value := range v {
			if !worse(s.named(name, value)) || !worse(s.notes(value, nested)) {
				return out
			}
			lat = lat || noteLat.MatchString(name) && s.filled(value)
			long = long || noteLong.MatchString(name) && s.filled(value)
		}
		kind, _ := v["type"].(string)
		switch kind {
		case "Point", "MultiPoint", "LineString", "MultiLineString", "Polygon", "MultiPolygon": // GeoJSON
			lat, long = true, long || s.filled(v["coordinates"])
		}
		worse(s.finding(lat && long))
	}
	return out
}

// named tells a place from the name of a value.
func (s *search) named(name string, value any) Finding {
	if !noteSphere.MatchString(name) && (notePlace.MatchString(name) || noteGeo.MatchString(name)) || s.textLocation([]byte(name)) {
		return s.finding(s.filled(value))
	}
	// Also short for geometry.
	if numbers, _ := value.([]any); strings.EqualFold(name, "geo") && len(numbers) > 1 {
		if _, ok := numbers[0].(float64); ok {
			return Unchecked
		}
	}
	return NoLocation
}

// filled: there is a number or a text in v.
func (s *search) filled(v any) bool {
	if !s.spend(1) {
		return true
	}
	switch v := v.(type) {
	case float64:
		return true
	case string:
		return strings.TrimSpace(v) != ""
	case []any:
		return slices.ContainsFunc(v, s.filled)
	case map[string]any:
		for _, one := range v {
			if s.filled(one) {
				return true
			}
		}
	}
	return false
}

// note reads one text of a model.
func (s *search) note(text string, nested int) Finding {
	if s.textLocation([]byte(text)) || noteWritten.MatchString(text) || notePlace.MatchString(text) && noteDecimal.MatchString(text) {
		return s.finding(true)
	}
	start := strings.TrimSpace(text)
	if strings.HasPrefix(start, "{") || strings.HasPrefix(start, "[") {
		var tree any
		switch {
		case jsonv2.Unmarshal([]byte(start), &tree) == nil && nested < maxNested:
			return s.notes(tree, nested+1)
		case tree != nil, notePlace.MatchString(start):
			return Unchecked
		}
	}
	// Two numbers may be a place, a namespace of places may be used, and a
	// picture written as text is not read.
	if notePair.MatchString(text) || strings.Contains(text, "/geo/wgs84_pos") || strings.HasPrefix(start, "data:image/") || strings.HasPrefix(start, "data:video/") {
		return Unchecked
	}
	return NoLocation
}

var (
	// A letter of a PDF name can be written as # and its number.
	pdfEncrypt = regexp.MustCompile(`/(E|#45)(n|#6[eE])(c|#63)(r|#72)(y|#79)(p|#70)(t|#74)`)
	pdfHex     = regexp.MustCompile(`#[0-9a-fA-F]{2}`)
	pdfFilter  = regexp.MustCompile(`/Filter\b`)
	// Between a name and its value may be blanks and comments.
	pdfFilters = regexp.MustCompile(`/Filter(?:[\s\x00]|%[^\r\n]*[\r\n])*(\[[^\]]*\]|/[^\s\x00/<>\[\]()%]+)`)
	pdfName    = regexp.MustCompile(`/([^\s\x00/<>\[\]()%]+)`)
)

const pdfBlank = " \t\r\n\f\x00"

// pdf reads the streams that can hold a place: photos, which a PDF keeps as
// whole JPEG files, and descriptions in XMP. The pixels of other pictures say
// nothing. The dictionary of a stream is always in plain sight, except in a
// file that is encrypted. What is written in an unknown way is Unchecked.
func (s *search) pdf(b []byte) Finding {
	if pdfEncrypt.Match(b) {
		return Unchecked
	}
	out := NoLocation
	// b begins behind the last stream, and the word is looked for from i on.
	for i := 0; ; {
		if !s.spend(0) {
			return Unchecked
		}
		word := bytes.Index(b[i:], []byte("stream"))
		if word < 0 {
			return out
		}
		before := bytes.TrimRight(b[:i+word], pdfBlank)
		i += word + len("stream")
		if !bytes.HasSuffix(before, []byte(">>")) {
			if bytes.HasSuffix(before, []byte("end")) {
				out = Unchecked // the end of a stream whose beginning was not known
			}
			continue // the word in a text
		}
		dictionary := before[max(0, bytes.LastIndex(before, []byte("endobj"))):]
		data := b[i:]
		if line := bytes.TrimLeft(data, " \t"); len(line) > 0 && (line[0] == '\r' || line[0] == '\n') {
			data = bytes.TrimPrefix(bytes.TrimPrefix(line, []byte("\r")), []byte("\n"))
		}
		data, b, _ = bytes.Cut(data, []byte("endstream"))
		i = 0
		switch found := s.pdfStream(dictionary, data); {
		case found == HasLocation, s.over:
			return found
		case found == Unchecked:
			out = Unchecked
		}
	}
}

func (s *search) pdfStream(dictionary, data []byte) Finding {
	dictionary = pdfHex.ReplaceAllFunc(dictionary, func(b []byte) []byte {
		n, _ := strconv.ParseUint(string(b[1:]), 16, 8)
		return []byte{byte(n)}
	})
	var filters []string
	if n := len(pdfFilter.FindAllIndex(dictionary, -1)); n > 0 {
		// Some programs of Apple write the same entry twice.
		values := pdfFilters.FindAllSubmatch(dictionary, -1)
		if len(values) != n || slices.ContainsFunc(values, func(m [][]byte) bool { return !bytes.Equal(m[1], values[0][1]) }) {
			return Unchecked // such as one named in another object
		}
		for _, name := range pdfName.FindAllSubmatch(values[0][1], -1) {
			filters = append(filters, string(name[1]))
		}
	}
	photo := false
	for i, name := range filters {
		switch name {
		case "FlateDecode", "LZWDecode", "ASCII85Decode", "ASCIIHexDecode", "RunLengthDecode", "CCITTFaxDecode", "JBIG2Decode":
		case "DCTDecode":
			photo = true
			if i < len(filters)-1 {
				return Unchecked
			}
		default: // JPEG 2000, or one that is not known
			return Unchecked
		}
	}
	switch {
	case bytes.Contains(dictionary, []byte("/EmbeddedFile")): // of any kind
		return Unchecked
	case photo:
		filters = filters[:len(filters)-1]
	case !bytes.Contains(dictionary, []byte("/Metadata")) || !bytes.Contains(dictionary, []byte("/XML")):
		return NoLocation
	}
	switch strings.Join(filters, " ") {
	case "":
	case "FlateDecode":
		r, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return Unchecked
		}
		if data, err = s.unpack(r); err != nil {
			return Unchecked
		}
	default:
		return Unchecked
	}
	if !photo {
		return s.finding(s.textLocation(data))
	}
	if !bytes.HasPrefix(data, []byte("\xff\xd8\xff")) {
		return Unchecked
	}
	return s.finding(s.jpegLocation(data))
}

var errUnpack = errors.New("too much to unpack")

func (s *search) unpack(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, MaxBytes+1))
	if err == nil && (len(b) > MaxBytes || !s.spend(len(b))) {
		err = errUnpack
	}
	return b, err
}

const (
	maxEntries = 10_000
	// maxNested is how deep archives are opened: a chart in a Word document
	// keeps its table as a workbook.
	maxNested = 2
)

// archive reads a ZIP file. A document of Office, OpenDocument or EPUB is one
// too: its pictures are read like any other. In any other archive a picture or a
// video is Unchecked, because people pack originals.
func (s *search) archive(b []byte, nested int) Finding {
	if nested > maxNested || bytes.Count(b, []byte("PK\x01\x02")) > maxEntries {
		return Unchecked
	}
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return Unchecked
	}
	document := len(z.File) > 0 && z.File[0].Name == "mimetype" ||
		slices.ContainsFunc(z.File, func(f *zip.File) bool { return f.Name == "[Content_Types].xml" })
	out := NoLocation
	for _, f := range z.File {
		if strings.HasSuffix(f.Name, "/") {
			continue
		}
		switch found := s.entry(f, document, nested); {
		case s.over:
			return Unchecked
		case found == HasLocation:
			return found
		case found == Unchecked:
			out = Unchecked
		}
	}
	return out
}

func (s *search) entry(f *zip.File, document bool, nested int) Finding {
	r, err := f.Open()
	if err != nil || f.Flags&1 != 0 { // packed in an unknown way, or encrypted
		return Unchecked
	}
	defer r.Close()
	head := make([]byte, HeadBytes)
	n, err := io.ReadFull(r, head)
	head = head[:n:n]
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF || !s.spend(n) {
		return Unchecked
	}
	picture := IsPicture(head)
	switch {
	case !picture && IsVideo(f.Name, head), picture && (!document || unreadPicture(head)):
		return Unchecked
	case !picture && !IsDocument(head):
		// Where a document keeps pictures: a drawing, or a kind not known here.
		// A linked or embedded object of Office can hold a file of any kind.
		if document && (strings.Contains(f.Name, "/media/") || strings.Contains(f.Name, "/embeddings/")) {
			return Unchecked
		}
		return NoLocation
	}
	rest, err := s.unpack(r)
	if err != nil {
		return Unchecked
	}
	body := append(head, rest...)
	if picture {
		return s.finding(s.location(body))
	}
	return s.embedded(body, nested+1)
}
