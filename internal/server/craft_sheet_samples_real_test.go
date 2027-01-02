//go:build (linux || darwin) && real_gridcraft_engine

package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// Four workbooks to open in other spreadsheet programs. The expected values
// are worked out by hand, not by the engine. SHEET_SAMPLES_DIR keeps the files.
func TestRealEngineSamplesForOtherPrograms(t *testing.T) {
	e := realSheetEditor(t)
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	for _, s := range []struct {
		file  string
		steps []string
		want  map[string]string // sheet!cell to value
	}{
		{"TEST-a-typy-a-presnost.xlsx", []string{
			`{"sheets":[{"sheet":"Sheet1","name":"Typy","freeze":"A2","widths":[{"columns":"A:A","chars":34},{"columns":"B:B","chars":24}],
			"cells":[{"at":"A1","values":[["Co","Hodnota"],["Celé číslo, 15 číslic",123456789012345],["Desetinné číslo, 15 číslic",1234567890.12345],["Malé číslo",0.00000000012345],["Záporné číslo",-1234.5],["0,1 + 0,2","=0.1+0.2"],["Je 0,1 + 0,2 rovno 0,3?","=ROUND(0.1+0.2,10)=0.3"],["55 × 21 %","=55*21%"],["Kód s nulami, text","00123"],["Dlouhý kód, text","99999999999999.999"],["Text, který vypadá jako vzorec v uvozovkách","'=1+1"],["Datum","=DATE(2026,2,28)"],["Den poté","=B12+1"],["Pravda","=TRUE()"],["Procento",0.125],["Koruny",1234567.891],["Česky a emoji","Příliš žluťoučký kůň 🐎"]]}],
			"formats":[{"range":"A1:B1","bold":true,"fill":"#DDEBF7"},{"range":"B12:B13","number":"d.m.yyyy"},{"range":"B15","number":"0.0%"},{"range":"B16","number":"#,##0.00 \"Kč\""}]}]}`},
			map[string]string{"Typy!B2": "123456789012345", "Typy!B3": "1234567890.12345", "Typy!B4": "1.2345e-10", "Typy!B5": "-1234.5", "Typy!B6": "0.3", "Typy!B8": "11.55", "Typy!B9": "00123", "Typy!B10": "99999999999999.999", "Typy!B12": "46081", "Typy!B13": "46082", "Typy!B15": "0.125", "Typy!B16": "1234567.891", "Typy!B17": "Příliš žluťoučký kůň 🐎"}},
		{"TEST-b-listy-po-prejmenovani.xlsx", []string{
			`{"sheets":[{"sheet":"Sheet1","name":"Data","cells":[{"at":"A1","values":[["Datum","Položka","Kusy","Cena","Celkem"],["=DATE(2026,1,31)","Káva",3,100,"=C2*D2"],["=DATE(2026,2,28)","Čaj",5,80,"=C3*D3"],["=DATE(2026,3,31)","Káva",2,120,"=C4*D4"]]}],"formats":[{"range":"A2:A4","number":"d.m.yyyy"},{"range":"A1:E1","bold":true}],"widths":[{"columns":"A:E","chars":14}]},
			{"name":"Souhrn","cells":[{"at":"A1","values":[["Ukazatel","Hodnota"],["Tržby","=SUM(Data!E2:E4)"],["Tržby za kávu","=SUMIF(Data!B2:B4,\"Káva\",Data!E2:E4)"],["Poslední prodej","=MAX(Data!A2:A4)"],["Dní mezi prvním a posledním","=MAX(Data!A2:A4)-MIN(Data!A2:A4)"],["DPH 21 %","=B2*21%"]]}],"formats":[{"range":"B4","number":"d.m.yyyy"},{"range":"A1:B1","bold":true}],"widths":[{"columns":"A:A","chars":30},{"columns":"B:B","chars":14}]},
			{"name":"Pracovní","cells":[{"at":"A1","values":[["Smaže se"]]}]}]}`,
			`{"sheets":[{"sheet":"Data","name":"Prodeje 2026","cells":[{"at":"C4","values":[[4]]}]},{"sheet":"Souhrn","position":1},{"sheet":"Pracovní","delete":true}]}`},
			map[string]string{"Prodeje 2026!A2": "46053", "Prodeje 2026!A3": "46081", "Prodeje 2026!A4": "46112", "Prodeje 2026!E2": "300", "Prodeje 2026!E3": "400", "Prodeje 2026!E4": "480", "Souhrn!B2": "1180", "Souhrn!B3": "780", "Souhrn!B4": "46112", "Souhrn!B5": "59", "Souhrn!B6": "247.8"}},
		{"TEST-c-graf-po-zmene-dat.xlsx", []string{
			`{"sheets":[{"sheet":"Sheet1","name":"Ceník","cells":[{"at":"A1","values":[["Položka","Bez DPH","DPH","S DPH"],["Káva",100,"=B2*21%","=B2+C2"],["Čaj",80,"=B3*21%","=B3+C3"],["Dort",120,"=B4*21%","=B4+C4"]]}],"charts":[{"type":"column","title":"Ceny s DPH","data":"A1:B3","at":"F2"},{"type":"line","title":"Obrat podle let","data":"Roky!A1:B4","at":"F20"}]},
			{"name":"Roky","cells":[{"at":"A1","values":[["Rok","Obrat"],[2024,1000],[2025,1500],[2026,1250]]}]}]}`,
			`{"sheets":[{"sheet":"Ceník","cells":[{"at":"B2","values":[[110],[88],[132]]}],"charts":[{"chart":1,"data":"A1:A4,D1:D4"}]}]}`},
			map[string]string{"Ceník!C2": "23.1", "Ceník!D2": "133.1", "Ceník!C3": "18.48", "Ceník!D3": "106.48", "Ceník!C4": "27.72", "Ceník!D4": "159.72", "Roky!B3": "1500"}},
		{"TEST-d-format-slouceni-ukotveni.xlsx", []string{
			`{"sheets":[{"sheet":"Sheet1","name":"Rozpočet","tab_color":"#C00000","freeze":"B3","merge":["A1:D1"],"cells":[{"at":"A1","values":[["TEST rozpočet 2026"],["Měsíc","Příjmy bez DPH v korunách","Výdaje","Rozdíl"],["Leden",50000,42000.5,"=B3-C3"],["Únor",48000,51000,"=B4-C4"],["Celkem","=SUM(B3:B4)","=SUM(C3:C4)","=SUM(D3:D4)"]]}],
			"formats":[{"range":"A1:D1","bold":true,"size":16,"align":"center","fill":"#1F4E78","color":"#FFFFFF"},{"range":"A2:D2","bold":true,"wrap":true,"valign":"center","border":"all"},{"range":"B3:D5","number":"#,##0.00 \"Kč\""},{"range":"A5:D5","bold":true,"border":"top","border_style":"double"},{"range":"A3:A4","italic":true}],"widths":[{"columns":"A:A","chars":12},{"columns":"B:D","chars":18}]}]}`},
			map[string]string{"Rozpočet!A1": "TEST rozpočet 2026", "Rozpočet!D3": "7999.5", "Rozpočet!D4": "-3000", "Rozpočet!B5": "98000", "Rozpočet!C5": "93000.5", "Rozpočet!D5": "4999.5"}},
	} {
		file := blank
		for i, step := range s.steps {
			out, err := editWorkbook(t, e, file, step)
			if err != nil {
				t.Fatalf("%s, step %d: %v", s.file, i+1, err)
			}
			file = out.File
		}
		book, err := sheetproof.Read(t.Context(), file)
		if err != nil {
			t.Fatal(err)
		}
		for at, want := range s.want {
			name, cell, _ := strings.Cut(at, "!")
			got := "no such sheet"
			for _, sheet := range book.Sheets {
				if sheet.Name == name {
					got = sheet.Shows(int(cell[0]-'A')+1, atoi(t, cell[1:]))
					if sheet.Number(int(cell[0]-'A')+1, atoi(t, cell[1:])) {
						got = shown15(got)
					}
				}
			}
			if got != want {
				t.Errorf("%s: %s is %s, want %s", s.file, at, got, want)
			}
		}
		if dir := os.Getenv("SHEET_SAMPLES_DIR"); dir != "" {
			if err := os.WriteFile(filepath.Join(dir, s.file), file, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func atoi(t *testing.T, s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			t.Fatalf("%q is no row", s)
		}
		n = n*10 + int(r-'0')
	}
	return n
}
