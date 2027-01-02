package pdfcraft

import (
	"bytes"
	"compress/zlib"
	"io"
	"regexp"
	"strconv"
)

var (
	objectRE  = regexp.MustCompile(`(?:^|[\s>\]])(\d{1,10})\s+\d{1,5}\s+obj\b`)
	trailerRE = regexp.MustCompile(`\btrailer\s*<<`)
	streamRE  = regexp.MustCompile(`\bstream\r?\n`)
	filterRE  = regexp.MustCompile(`/Filter\s*(\[\s*)?/([A-Za-z0-9#]+)\s*(\])?`)
	intRE     = regexp.MustCompile(`\d+`)
)

// trailerKey stands for the trailer dictionaries (and cross-reference stream
// dictionaries) of a file in objectNames.
const trailerKey = "trailer"

// objectNames is the set of names in each object of b, by object number,
// with #xx escapes decoded and names inside strings and comments left out.
// A stream counts by its dictionary only; an object stream's objects are
// read from its decoded data. Every revision of a number counts. ok is false
// when an object stream uses a filter other than FlateDecode or cannot be
// decoded within budget: its objects cannot be inspected.
func objectNames(b []byte, budget *int) (map[string]map[string]bool, bool) {
	out := map[string]map[string]bool{}
	add := func(key string, body []byte) {
		set := out[key]
		if set == nil {
			set = map[string]bool{}
			out[key] = set
		}
		for _, n := range pdfNames(body) {
			set[n] = true
		}
	}
	ok := true
	locs := objectRE.FindAllSubmatchIndex(b, -1)
	for i, loc := range locs {
		num := string(b[loc[2]:loc[3]])
		end := len(b)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		body := b[loc[1]:end]
		if e := bytes.Index(body, []byte("endobj")); e >= 0 {
			body = body[:e]
		}
		dict, data := body, []byte(nil)
		if s := streamRE.FindIndex(body); s != nil {
			dict, data = body[:s[0]], body[s[1]:]
			if e := bytes.LastIndex(data, []byte("endstream")); e >= 0 {
				data = data[:e]
			}
		}
		names := pdfNames(dict)
		if hasString(names, "/XRef") {
			add(trailerKey, dict)
			continue
		}
		add(num, dict)
		if !hasString(names, "/ObjStm") {
			continue
		}
		decoded, good := decodeStream(dict, data, budget)
		if !good {
			ok = false
			continue
		}
		for key, member := range objectStreamMembers(dict, decoded) {
			add(key, member)
		}
	}
	for _, loc := range trailerRE.FindAllIndex(b, -1) {
		end := bytes.Index(b[loc[0]:], []byte("startxref"))
		if end < 0 {
			end = len(b) - loc[0]
		}
		add(trailerKey, b[loc[0]:loc[0]+end])
	}
	return out, ok && *budget > 0
}

func hasString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// decodeStream is an object stream's data: unfiltered or FlateDecode only.
func decodeStream(dict, data []byte, budget *int) ([]byte, bool) {
	filters := filterRE.FindAllSubmatch(dict, -1)
	switch {
	case len(filters) == 0:
		*budget -= len(data)
		return data, *budget > 0
	case len(filters) > 1 || len(filters[0][1]) != 0 && len(filters[0][3]) == 0 || decodeName(filters[0][2]) != "FlateDecode":
		return nil, false
	}
	if bytes.Contains(dict, []byte("/DecodeParms")) {
		return nil, false // predictors: not needed for object streams PdfCraft writes
	}
	r, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, int64(*budget)+1))
	*budget -= len(out)
	if err != nil || *budget <= 0 {
		return nil, false
	}
	return out, true
}

// objectStreamMembers splits an object stream's decoded data into its
// objects by number (ISO 32000-1 7.5.7). A malformed header leaves the whole
// data under each listed number, so nothing goes unread.
func objectStreamMembers(dict, data []byte) map[string][]byte {
	first := dictInt(dict, "/First")
	members := map[string][]byte{}
	if first <= 0 || first > len(data) {
		members["objstm"] = data
		return members
	}
	ints := intRE.FindAll(data[:first], -1)
	var nums []string
	var offs []int
	for i := 0; i+1 < len(ints); i += 2 {
		off, err := strconv.Atoi(string(ints[i+1]))
		if err != nil || first+off > len(data) || len(offs) > 0 && off < offs[len(offs)-1] {
			members["objstm"] = data
			return members
		}
		nums, offs = append(nums, string(ints[i])), append(offs, off)
	}
	for i := range nums {
		end := len(data)
		if i+1 < len(offs) {
			end = first + offs[i+1]
		}
		members[nums[i]] = append(members[nums[i]], data[first+offs[i]:end]...)
	}
	return members
}

func dictInt(dict []byte, key string) int {
	m := regexp.MustCompile(regexp.QuoteMeta(key) + `\s+(\d{1,10})`).FindSubmatch(dict)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(string(m[1]))
	return n
}

// PdfCraft writes a Measure dictionary's area units under /A. Recognize
// only its inline array of one numeric format. An action dictionary, an
// indirect reference or a second /A still goes through the normal checks.
var areaFormat = regexp.MustCompile(`^/A \[<</Type /NumberFormat/U \([A-Za-z0-9.^ ]{1,32}\)/C [0-9.]+/F /D/D [0-9]+/FD (?:true|false)/SS \(\)>>\]`)

// pdfNames lists the names in b ("/Name", #xx decoded), skipping literal and
// hex strings and comments, where a slash is text rather than a name.
func pdfNames(b []byte) []string {
	var names []string
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == '(':
			depth := 1
			for i++; i < len(b) && depth > 0; i++ {
				switch b[i] {
				case '\\':
					i++
				case '(':
					depth++
				case ')':
					depth--
				}
			}
			i--
		case c == '<' && i+1 < len(b) && b[i+1] != '<':
			for i++; i < len(b) && b[i] != '>'; i++ {
			}
		case c == '<':
			i++
		case c == '%':
			for i++; i < len(b) && b[i] != '\n' && b[i] != '\r'; i++ {
			}
		case c == '/':
			j := i + 1
			for j < len(b) && regular(b[j]) {
				j++
			}
			if !areaFormat.Match(b[i:]) {
				names = append(names, "/"+decodeName(b[i+1:j]))
			}
			i = j - 1
		}
	}
	return names
}

// decodeName resolves #xx escapes (ISO 32000-1 7.3.5).
func decodeName(raw []byte) string {
	if bytes.IndexByte(raw, '#') < 0 {
		return string(raw)
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '#' && i+2 < len(raw) {
			if v, err := strconv.ParseUint(string(raw[i+1:i+3]), 16, 8); err == nil {
				out = append(out, byte(v))
				i += 2
				continue
			}
		}
		out = append(out, raw[i])
	}
	return string(out)
}

func regular(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', '\f', 0, '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return false
	}
	return true
}
