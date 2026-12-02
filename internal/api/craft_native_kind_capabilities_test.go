package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts/kindguide"
)

// nativeCapabilityCommand turns a declared capability such as
// "apply.rangeSetValues" into its role and engine command "range.setValues".
func nativeCapabilityCommand(capability string) (role, command string, ok bool) {
	role, name, ok := strings.Cut(capability, ".")
	if !ok || (role != "read" && role != "apply") {
		return "", "", false
	}
	for i, r := range name {
		if r >= 'A' && r <= 'Z' {
			return role, name[:i] + "." + strings.ToLower(string(r)) + name[i+1:], true
		}
	}
	return role, name, true
}

// The native Word and Sheet guides declare in their header exactly the
// operations the host engine accepts for a confirmed native task, each in
// its role: a read capability is a query, an apply capability a command.
func TestNativeKindCapabilitiesMatchTheHostEngine(t *testing.T) {
	params := map[string]string{
		"text": `{}`, "caret.docStart": `{}`, "caret.docEnd": `{}`, "text.insert": `{"text":"x"}`,
		"cell.get": `{"cell":"A1"}`, "sheet.read": `{"range":"A1:B2"}`, "document.inspect": `{}`,
		"cell.set": `{"cell":"A1","input":"x"}`, "range.setValues": `{"range":"A1","values":[["x"]]}`,
	}
	// A batch must change the document, so each apply check sends the command
	// together with one that does; the engine refuses a batch with any
	// unknown command.
	changes := map[string]string{"wordcraft": `{"command":"text.insert","params":{"text":"x"}}`, "gridcraft": `{"command":"cell.set","params":{"cell":"A1","input":"x"}}`}
	for kind, application := range map[string]string{"word": "wordcraft", "sheet": "gridcraft"} {
		guide, err := kindguide.Lookup(kind)
		if err != nil {
			t.Fatal(err)
		}
		for _, capability := range guide.Capabilities.Supported {
			role, command, ok := nativeCapabilityCommand(capability)
			if !ok {
				continue
			}
			p, known := params[command]
			if !known {
				t.Errorf("%s declares %s; add its sample parameters", kind, capability)
				continue
			}
			query := json.RawMessage(`{"command":"` + command + `","params":` + p + `}`)
			batch := json.RawMessage(`[` + string(query) + `,` + changes[application] + `]`)
			_, readErr := nativeAgentEngineCommands(application, query, true)
			_, applyErr := nativeAgentEngineCommands(application, batch, false)
			if role == "read" && (readErr != nil || applyErr == nil) {
				t.Errorf("%s: %s is not a read-only query of %s (read %v, apply %v)", kind, command, application, readErr, applyErr)
			}
			if role == "apply" && (applyErr != nil || readErr == nil) {
				t.Errorf("%s: %s is not an apply command of %s (read %v, apply %v)", kind, command, application, readErr, applyErr)
			}
		}
	}
}
