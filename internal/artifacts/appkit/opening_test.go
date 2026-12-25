package appkit

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

func TestOpeningKeepsOneScreen(t *testing.T) {
	source := []byte(`{"schema_version":1,"title":"T","screens":[{"id":"a","title":"First","blocks":[{"id":"x","type":"text","content":[{"paragraph":"Shown"}]}]},{"id":"b","title":"Second","blocks":[{"id":"y","type":"text","content":[{"paragraph":"Hidden"}]},{"id":"z","type":"text","content":[{"paragraph":"Hidden"}]}]}]}`)
	out, ok := Opening(source)
	if !ok || !strings.Contains(string(out), "Shown") || !strings.Contains(string(out), "Second") || strings.Contains(string(out), "Hidden") {
		t.Fatalf("%v %s", ok, out)
	}
	if check := CheckFiles(map[string]artifacts.VersionFile{EntryPoint: {Content: out, MediaType: "application/json"}}); len(check.Errors) > 0 {
		t.Errorf("%+v", check.Errors)
	}
	for _, bad := range []string{"", "{", "{}", `{"screens":[]}`, `{"screens":[{},{}]}`, `[1]`} {
		if out, ok := Opening([]byte(bad)); ok {
			t.Errorf("%q: %s", bad, out)
		}
	}
}
