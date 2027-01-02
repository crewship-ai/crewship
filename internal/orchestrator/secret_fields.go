package orchestrator

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/crewship-ai/crewship/internal/scrubber"
)

// A name is camelCase, snake_case, kebab-case or SCREAMING_CASE. The first two
// expressions mark the borders inside APIKey and accessToken2.
var (
	acronymBorder = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
	caseBorder    = regexp.MustCompile(`([a-z0-9])([A-Z])|([a-zA-Z])([0-9])`)
	fieldWords    = regexp.MustCompile(`[a-z0-9]+`)
)

func splitFieldName(name string) []string {
	name = acronymBorder.ReplaceAllString(name, "${1}_${2}")
	name = caseBorder.ReplaceAllString(name, "${1}${3}_${2}${4}")
	return fieldWords.FindAllString(strings.ToLower(name), -1)
}

var (
	secretWords = map[string]bool{
		"password": true, "passwords": true, "passwd": true, "pwd": true, "passphrase": true, "passcode": true,
		"secret": true, "secrets": true, "token": true, "authorization": true, "apikey": true, "apikeys": true,
		"credential": true, "credentials": true, "cookie": true, "bearer": true,
	}
	// secretKeyKinds are what "key" must be preceded by to hold a secret: a
	// primary or cache key does not.
	secretKeyKinds = map[string]bool{
		"api": true, "secret": true, "private": true, "access": true, "encryption": true, "signing": true, "auth": true,
	}
	// publicTokenKinds are positions in a list, not credentials.
	publicTokenKinds = map[string]bool{"page": true, "next": true, "previous": true, "prev": true, "continuation": true, "sync": true, "cursor": true}
	runTogether      = []string{"password", "secret", "apikey", "secretkey", "privatekey", "accesstoken", "authtoken", "apitoken", "refreshtoken", "bearertoken", "idtoken"}
)

// secretFieldName reports whether a field of this name holds a secret. The name
// has to end in the secret word, so token_count, max_tokens, secret_name and
// password_policy stay readable.
func secretFieldName(name string) bool {
	words := splitFieldName(name)
	// password2, passwordConfirmation and token_value hold what the plain name does.
	for len(words) > 1 {
		last := words[len(words)-1]
		if last != "value" && last != "confirmation" && last != "confirm" && (last[0] < '0' || last[0] > '9') {
			break
		}
		words = words[:len(words)-1]
	}
	if len(words) == 0 {
		return false
	}
	last, before := words[len(words)-1], ""
	if len(words) > 1 {
		before = words[len(words)-2]
	}
	switch {
	case last == "token" && publicTokenKinds[before]:
		return false
	case secretWords[last]:
		return true
	case last == "key" || last == "keys":
		return secretKeyKinds[before]
	}
	for _, s := range runTogether {
		if strings.HasSuffix(last, s) {
			return true
		}
	}
	return false
}

// secretPair reports whether m is one header or variable written as a name and
// a value, and returns the key that holds the value.
func secretPair(m map[string]any) (string, bool) {
	if _, ok := m["value"]; !ok {
		return "", false
	}
	for _, k := range []string{"name", "key", "header"} {
		if name, ok := m[k].(string); ok && secretFieldName(name) {
			return "value", true
		}
	}
	return "", false
}

// redactFieldValue replaces every text under a secret field and keeps the shape
// around it. Booleans stay. A number stays too, unless the field is a password:
// "token": 3 is a count far more often than a credential.
func redactFieldValue(name string, v any) (any, bool) {
	switch t := v.(type) {
	case nil, bool:
		return v, false
	case string:
		if t == "" || t == redactionMarker {
			return v, false
		}
		return redactionMarker, true
	case int, int64, float64, json.Number:
		if !strings.Contains(strings.ToLower(name), "pass") {
			return v, false
		}
		return redactionMarker, true
	case map[string]any:
		out, hit := make(map[string]any, len(t)), false
		for k, inner := range t {
			clean, h := redactFieldValue(name, inner)
			out[k], hit = clean, hit || h
		}
		if !hit {
			return v, false
		}
		return out, true
	case []any:
		out, hit := make([]any, len(t)), false
		for i, inner := range t {
			clean, h := redactFieldValue(name, inner)
			out[i], hit = clean, hit || h
		}
		if !hit {
			return v, false
		}
		return out, true
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return redactionMarker, true
	}
	decoded, ok := decodeMetadataJSON(raw)
	if !ok {
		return redactionMarker, true
	}
	if clean, hit := redactFieldValue(name, decoded); hit {
		return clean, true
	}
	return v, false
}

// scrubMetadataText also looks inside a string that is itself a JSON object or
// list: some CLIs report tool arguments that way.
func scrubMetadataText(s *scrubber.Scrubber, v string) (any, bool) {
	if trimmed := strings.TrimSpace(v); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		if decoded, ok := decodeMetadataJSON([]byte(trimmed)); ok {
			if clean, hit := scrubEventMetadata(s, decoded); hit {
				if raw, err := json.Marshal(clean); err == nil {
					return string(raw), true
				}
			}
		}
	}
	return scrubMetadataString(s, v)
}
