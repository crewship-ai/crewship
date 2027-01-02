//go:build (linux || darwin) && real_gridcraft_engine

package api

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// What the page relies on when it types a person's number into a cell that
// shows percent (typedInput in sheet-conflict-cells.ts): with an exponent the
// engine keeps the number to its last digit, without one it means percent.
// A cell formatted as text makes text of it; no other format matters.
func TestTypingANumberIntoAPercentCell(t *testing.T) {
	base, err := os.ReadFile("testdata/craft-foreign/everything.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	parts := sitParts(t, base)
	styles := string(parts["xl/styles.xml"])
	from, to := strings.Index(styles, "<cellXfs"), strings.Index(styles, "</cellXfs>")
	if from < 0 || to < 0 {
		t.Fatal("no cell formats")
	}
	first := strings.Count(styles[from:to], "<xf ")
	formats := []string{"9", "10", "11", "12", "49"} // 0%, 0.00%, scientific, fraction, text
	added := ""
	for _, id := range formats {
		added += `<xf numFmtId="` + id + `" fontId="0" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"/>`
	}
	styles = regexp.MustCompile(`<cellXfs count="\d+"`).ReplaceAllString(styles[:to]+added+styles[to:], `<cellXfs count="`+strconv.Itoa(first+len(formats))+`"`)

	inputs := []struct{ typed, percent, other string }{
		{"1.5E0", "1.5", "1.5"}, {"150%", "1.5", ""}, {"1.5", "0.015", "1.5"}, {"-3E0", "-3", "-3"}, {"0E0", "0", "0"}, {"1E0", "1", "1"}, {"0.005E0", "0.005", "0.005"},
		{"1.3333333333333333E0", "1.3333333333333333", "1.3333333333333333"}, {"-61.31287639615199E0", "-61.31287639615199", "-61.31287639615199"},
	}
	rows := ""
	for i := range inputs {
		rows += `<row r="` + strconv.Itoa(60+i) + `">`
		for j := range formats {
			rows += `<c r="` + string(rune('A'+j)) + strconv.Itoa(60+i) + `" s="` + strconv.Itoa(first+j) + `"/>`
		}
		rows += `</row>`
	}
	sheet := strings.Replace(string(parts["xl/worksheets/sheet1.xml"]), "</sheetData>", rows+"</sheetData>", 1)
	sheet = regexp.MustCompile(`<dimension ref="[^"]*"`).ReplaceAllString(sheet, `<dimension ref="A1:Z99"`)
	book := workbookEdited(t, base, "", map[string]string{"xl/styles.xml": styles, "xl/worksheets/sheet1.xml": sheet})

	s, release, err := newRealSheetManager(t, nil, false).Acquire(t.Context(), "percent", func() ([]byte, error) { return book, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for i, in := range inputs {
		for j := range formats {
			if err := s.SetCell(t.Context(), "Data!"+string(rune('A'+j))+strconv.Itoa(60+i), in.typed); err != nil {
				t.Fatal(in.typed, err)
			}
		}
	}
	out, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	saved := string(sitParts(t, out)["xl/worksheets/sheet1.xml"])
	for i, in := range inputs {
		if cell := "E" + strconv.Itoa(60+i); !regexp.MustCompile(`<c r="` + cell + `"[^>]* t="(s|inlineStr|str)"`).MatchString(saved) {
			t.Errorf("%s in a text cell is not text", in.typed)
		}
		for j, id := range formats[:4] {
			want := in.other
			if j < 2 {
				want = in.percent
			}
			cell := string(rune('A'+j)) + strconv.Itoa(60+i)
			got := regexp.MustCompile(`<c r="` + cell + `"[^>]*>(?:<f>[^<]*</f>)?<v>([^<]*)</v>`).FindStringSubmatch(saved)
			if want == "" {
				continue
			}
			if got == nil {
				t.Errorf("%s in format %s: no number", in.typed, id)
				continue
			}
			a, errA := strconv.ParseFloat(got[1], 64)
			b, errB := strconv.ParseFloat(want, 64)
			if errA != nil || errB != nil || a != b {
				t.Errorf("%s in format %s is %s, want %s", in.typed, id, got[1], want)
			}
		}
	}
}
