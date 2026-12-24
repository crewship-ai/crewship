package wordcraft

import (
	"bytes"
	"encoding/json"
)

// A saved document can hold tens of megabytes of pictures. These walk its JSON
// in place, so that reading a few of its fields copies nothing else. raw must
// be valid JSON (json.Valid).

// maxScanDepth is the nesting the engine itself reads (serde_json's limit).
const maxScanDepth = 128

func jsonSpace(raw []byte, i int) int {
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\n' || raw[i] == '\r' || raw[i] == '\t') {
		i++
	}
	return i
}

// jsonEnd is the end of the value that starts at raw[i].
func jsonEnd(raw []byte, i int) int {
	depth := 0
	for i < len(raw) {
		switch raw[i] {
		case '"':
			for i++; i < len(raw) && raw[i] != '"'; i++ {
				if raw[i] == '\\' {
					i++
				}
			}
			i++
		case '{', '[':
			depth++
			i++
		case '}', ']':
			depth--
			i++
		default:
			if depth == 0 {
				for i < len(raw) && bytes.IndexByte([]byte(",]} \n\r\t"), raw[i]) < 0 {
					i++
				}
				return i
			}
			i++
			continue
		}
		if depth <= 0 {
			return i
		}
	}
	return len(raw)
}

// eachMember calls f with the members of the object raw until it returns false.
func eachMember(raw []byte, f func(key string, value []byte) bool) {
	i := jsonSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return
	}
	for i = jsonSpace(raw, i+1); i < len(raw) && raw[i] == '"'; i = jsonSpace(raw, i) {
		end := jsonEnd(raw, i)
		var key string
		if json.Unmarshal(raw[i:end], &key) != nil {
			return
		}
		i = jsonSpace(raw, jsonSpace(raw, end)+1) // past the colon
		end = jsonEnd(raw, i)
		if !f(key, raw[i:end]) {
			return
		}
		if i = jsonSpace(raw, end); i < len(raw) && raw[i] == ',' {
			i++
		}
	}
}

// eachElement calls f with the elements of the array raw.
func eachElement(raw []byte, f func(value []byte)) {
	i := jsonSpace(raw, 0)
	if i >= len(raw) || raw[i] != '[' {
		return
	}
	for i = jsonSpace(raw, i+1); i < len(raw) && raw[i] != ']'; i = jsonSpace(raw, i) {
		end := jsonEnd(raw, i)
		f(raw[i:end])
		if i = jsonSpace(raw, end); i < len(raw) && raw[i] == ',' {
			i++
		}
	}
}

// jsonCount is how many members or elements raw has.
func jsonCount(raw []byte) int {
	n := 0
	eachMember(raw, func(string, []byte) bool { n++; return true })
	eachElement(raw, func([]byte) { n++ })
	return n
}
