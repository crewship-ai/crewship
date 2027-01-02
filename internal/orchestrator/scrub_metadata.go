package orchestrator

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/crewship-ai/crewship/internal/scrubber"
)

// scrubEventMetadata redacts credentials in an event's metadata: known values
// and patterns anywhere, and the whole value of a field named as a secret. It returns the
// value it was given and false when there is nothing to redact, so ordinary
// metadata keeps its exact types and bytes; otherwise it returns a copy. The
// input is never modified.
func scrubEventMetadata(s *scrubber.Scrubber, v any) (any, bool) {
	switch t := v.(type) {
	case nil, bool, int, int64, float64, json.Number:
		return v, false
	case string:
		return scrubMetadataText(s, t)
	case map[string]any:
		var out map[string]any
		pairKey, isPair := secretPair(t)
		for k, inner := range t {
			key, keyHit := scrubMetadataString(s, k)
			val, valHit := scrubEventMetadata(s, inner)
			if secretFieldName(k) || isPair && k == pairKey {
				if redacted, hit := redactFieldValue(k, inner); hit {
					val, valHit = redacted, true
				}
			}
			if !keyHit && !valHit {
				continue
			}
			if out == nil {
				out = make(map[string]any, len(t))
				for ck, cv := range t {
					out[ck] = cv
				}
			}
			delete(out, k)
			out[key] = val
		}
		if out == nil {
			return v, false
		}
		return out, true
	case []any:
		var out []any
		for i, inner := range t {
			if val, hit := scrubEventMetadata(s, inner); hit {
				if out == nil {
					out = append([]any(nil), t...)
				}
				out[i] = val
			}
		}
		if out == nil {
			return v, false
		}
		return out, true
	case []string:
		var out []string
		for i, inner := range t {
			if val, hit := scrubMetadataString(s, inner); hit {
				if out == nil {
					out = append([]string(nil), t...)
				}
				out[i] = val
			}
		}
		if out == nil {
			return v, false
		}
		return out, true
	case json.RawMessage:
		if out, hit := scrubMetadataJSON(s, t); hit {
			return out, true
		}
		return v, false
	}
	// Any other type (a parser's struct, a typed map) is judged by what it
	// looks like on the wire, which is what its readers get.
	raw, err := json.Marshal(v)
	if err != nil {
		return v, false
	}
	if out, hit := scrubMetadataJSON(s, raw); hit {
		return out, true
	}
	return v, false
}

// scrubMetadataJSON redacts inside decoded values, not on the raw bytes: there
// a secret with a quote or a newline is escaped and would not match.
func scrubMetadataJSON(s *scrubber.Scrubber, raw []byte) (any, bool) {
	decoded, ok := decodeMetadataJSON(raw)
	if !ok {
		if clean, hit := scrubMetadataString(s, string(raw)); hit {
			return clean, true
		}
		return nil, false
	}
	return scrubEventMetadata(s, decoded)
}

func decodeMetadataJSON(raw []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	if dec.Decode(&decoded) != nil {
		return nil, false
	}
	// Text after the value means this is not one JSON document.
	return decoded, !dec.More()
}

func scrubMetadataString(s *scrubber.Scrubber, v string) (string, bool) {
	clean := s.Scrub(v)
	if clean == v || !strings.Contains(clean, redactionMarker) {
		return v, false
	}
	return clean, true
}
