package sheetedit

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

func TestTextsMeantAsValues(t *testing.T) {
	for text, want := range map[string]Entry{
		"1,5": {"a number", "1.5", true}, "-1,5": {"a number", "-1.5", true}, "1 234,50": {"a number", "1234.50", true}, "1\u00a0234,50": {"a number", "1234.50", true},
		"1.234,50": {"a number", "1234.50", true}, "1,234.50": {"a number", "1234.50", true}, "1,234,567": {"a number", "1234567", true},
		"1,500": {"a number", "", true}, "1.500": {"a number", "", false}, "1.5": {"a number", "1.5", false}, "1 234": {"a number", "1234", false}, "42": {"a number", "42", false},
		"100 Kč": {"an amount", "100", true}, "100,- Kč": {"an amount", "100", true}, "99.90 Kč": {"an amount", "99.90", true}, "1 234,50 Kč": {"an amount", "1234.50", true},
		"1.500 Kč": {"an amount", "", true}, "$1,234.50": {"an amount", "1234.50", true}, "€ 5": {"an amount", "5", true},
		"12,5 %": {"a percentage", "12.5/100", true}, "12%": {"a percentage", "12/100", true},
		"23.12.2026": {"a date", "=DATE(2026,12,23)", false}, "5. 6. 2026": {"a date", "=DATE(2026,6,5)", false}, "2026-12-08": {"a date", "=DATE(2026,12,8)", false},
	} {
		if got, ok := EntryOf(text); !ok || got != want {
			t.Errorf("%q: %+v %v, want %+v", text, got, ok, want)
		}
	}
	for _, text := range []string{"", "007", "777 12 34", "+420 777 123 456", "1.5.", "5.6.", "32.1.2026", "1.13.2026", "12,34,5", "M6", "4×40", "10-20", "1,5 kg", "Sleva 10 %", "Kč", "1.2.3", strings.Repeat("1", 61)} {
		if got, ok := EntryOf(text); ok {
			t.Errorf("%q is taken for %+v", text, got)
		}
	}
	for formula, want := range map[string]bool{"SUM(A1:A3)": true, "sum (A1)": true, "A1*2": true, "A1<TODAY()": true, "A1": false, `A1&" - "&B1`: false, "'2026-12'!A1": false, "VLOOKUP(A1,C1:D9,2,FALSE)": false, "MAXIMUM": false} {
		if counts(formula) != want {
			t.Errorf("%s: %v", formula, !want)
		}
	}
}

func TestATextThatATotalReadsIsRefused(t *testing.T) {
	// The blank workbook has no formula, so everything is only told.
	at := func(row int, text string) Text {
		return Text{sheetproof.Place{Sheet: "Sheet1", Col: 1, Row: row}, text}
	}
	refusal, told, err := TextInsteadOfValue(t.Context(), blankWorkbook(t), []Text{at(1, "1,5"), at(2, "Celkem"), at(3, "1.5"), at(4, "23.12.2026")})
	if err != nil || refusal != "" || len(told) != 2 || !strings.Contains(told[0], `'Sheet1'!A1 "1,5"`) || !strings.Contains(told[0], "send 1.5 without quotes") || !strings.Contains(told[1], "=DATE(2026,12,23)") {
		t.Errorf("%q %q %v", refusal, told, err)
	}
	if _, told, err := TextInsteadOfValue(t.Context(), []byte("not read without need"), []Text{at(2, "Celkem")}); err != nil || told != nil {
		t.Errorf("%q %v", told, err)
	}
}
