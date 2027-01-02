package scrubber

import (
	"encoding/json"
	"strings"
	"testing"
)

// A value printed inside a JSON document carries JSON escapes, so the literal
// alone does not match it.
func TestAddSecretValues_CoversJSONEscapedForm(t *testing.T) {
	for _, secret := range []string{`Horse"battery\staple-42`, "first-line\nsecond-line", "a<b>c&d-7731"} {
		doc, err := json.Marshal(map[string]string{"value": secret})
		if err != nil {
			t.Fatal(err)
		}
		var plain strings.Builder
		enc := json.NewEncoder(&plain)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(map[string]string{"value": secret}); err != nil {
			t.Fatal(err)
		}
		s := New()
		s.AddSecretValues(secret)
		for _, in := range []string{string(doc), strings.TrimSpace(plain.String()), "raw " + secret} {
			if out := s.Scrub(in); !strings.Contains(out, "[REDACTED:secret-value]") {
				t.Errorf("not redacted: %q", out)
			}
		}
		if in := `{"value":"unrelated \"text\""}`; s.Scrub(in) != in {
			t.Errorf("unrelated text changed: %q", s.Scrub(in))
		}
	}
}
