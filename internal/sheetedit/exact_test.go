package sheetedit

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// A workbook keeps 15 significant digits. A number with more would be saved as
// another one, and the check would compare that one with itself.
func TestNumbersAWorkbookCannotKeep(t *testing.T) {
	parse := func(value string) (any, error) {
		r, err := Parse(json.RawMessage(`{"sheets":[{"sheet":"A","cells":[{"at":"A1","values":[[`+value+`]]}]}]}`), anyFormula)
		if err != nil {
			return nil, err
		}
		return r.sheets[0].cells[0].values[0][0], nil
	}
	for _, s := range []string{"99999999999999.999", "-99999999999999.999", "1234567890123456", "0.1234567890123456", "0.30000000000000004", "1000000000000001e-3", "1e-400", "1e400", "1e308", "9007199254740993",
		`"=99999999999999.999+1"`, `"=SUM(A2,.1234567890123456)"`, `"=1234567890123456E-3"`, `"=1e400"`} {
		if v, err := parse(s); err == nil {
			t.Errorf("%s became %v", s, v)
		}
	}
	for s, want := range map[string]any{"99999999999999.9": 99999999999999.9, "123456789012345": 123456789012345.0, "1000000000000000000000": 1e21, "0.000000000000000000123456789012345": 1.23456789012345e-19, "-0.10": -0.1, "1.50000000000000000000": 1.5, "0": 0.0, "0.000": 0.0, "1E+21": 1e21,
		`"99999999999999.999"`: "99999999999999.999", `"=A1234567*2"`: sheetproof.Formula("A1234567*2"), `"=\"1234567890123456\"&A2"`: sheetproof.Formula(`"1234567890123456"&A2`), `"='1234567890123456'!A1"`: sheetproof.Formula(`'1234567890123456'!A1`), `"=1.5E-3*A2"`: sheetproof.Formula("1.5E-3*A2")} {
		if v, err := parse(s); err != nil || fmt.Sprintf("%T %v", v, v) != fmt.Sprintf("%T %v", want, want) {
			t.Errorf("%s became %v, %v", s, v, err)
		}
	}
}
