package internalapi

import (
	"encoding/json"
	"maps"
	"net/url"
	"slices"
	"strings"
)

// MCPJSONUses reports whether one of the raw JSON MCP configs of a crew and
// its agents has a server of this name. The server lets only an OWNER or ADMIN
// create an integration in its place, and compares names the same way.
func MCPJSONUses(name string, configs ...*string) bool {
	for _, config := range configs {
		if config == nil {
			continue
		}
		var doc struct {
			MCPServers map[string]json.RawMessage `json:"mcpServers"`
		}
		if json.Unmarshal([]byte(*config), &doc) != nil {
			continue // the server runs nothing from it
		}
		for used := range doc.MCPServers {
			if strings.EqualFold(strings.TrimSpace(used), strings.TrimSpace(name)) {
				return true
			}
		}
	}
	return false
}

// MCPJSONNote says in a plan what creating such an integration does.
const MCPJSONNote = "runs in place of the server of this name in the JSON MCP config of the crew or an agent"

// RedactedValue is what the server returns in place of args, env values and
// parts of an endpoint a role may not read.
const RedactedValue = "[redacted]"

// RedactedArgsDiffer reports whether what shows of redacted args, their number
// at least, is not what the manifest wants.
func RedactedArgsDiffer(want, have []string) bool {
	return !slices.EqualFunc(want, have, func(w, h string) bool { return h == RedactedValue || w == h })
}

// RedactedEndpointDiffers does the same for an address: the server hides the
// user, the values of the query, the fragment and path segments that look
// secret, and shows the rest.
func RedactedEndpointDiffers(want, have string) bool {
	const hidden = "crewship-redacted"
	if have == RedactedValue {
		return false
	}
	have = strings.NewReplacer(RedactedValue, hidden, url.QueryEscape(RedactedValue), hidden).Replace(have)
	w, err := url.Parse(strings.TrimSpace(want))
	if err != nil {
		return true
	}
	h, err := url.Parse(have)
	if err != nil {
		return false // nothing to compare
	}
	same := func(w, h string) bool { return h == hidden || w == h }
	return w.Scheme != h.Scheme || w.Host != h.Host ||
		(w.User == nil) != (h.User == nil) || (w.Fragment == "") != (h.Fragment == "") ||
		!slices.EqualFunc(strings.Split(w.Path, "/"), strings.Split(h.Path, "/"), same) ||
		!maps.EqualFunc(w.Query(), h.Query(), func(w, h []string) bool { return slices.EqualFunc(w, h, same) })
}

// Redacted reports whether a value the server returned hides something.
func Redacted(value *string) bool {
	return value != nil && (strings.Contains(*value, RedactedValue) || strings.Contains(*value, url.QueryEscape(RedactedValue)))
}
