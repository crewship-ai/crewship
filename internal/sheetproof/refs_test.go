package sheetproof

import "testing"

func TestEachRef(t *testing.T) {
	mark := func(sheet string, s *span) error {
		if sheet == "Data" {
			s.Row1, s.Row2 = s.Row1+1, s.Row2+1
		}
		return nil
	}
	for in, want := range map[string]string{
		`SUM(B2:B4)`:                       `SUM(B3:B5)`,
		`$C2/$C$5+C$5`:                     `$C3/$C$6+C$6`,
		`Data!B2+'Data'!B2+Other!B2`:       `Data!B3+'Data'!B3+Other!B2`,
		`"B2"&B2&"""B3"`:                   `"B2"&B3&"""B3"`,
		`LOG10(B2)+A1B+Rate2x+_A1`:         `LOG10(B3)+A1B+Rate2x+_A1`,
		`Tab1[B2]+Tab1[[#This Row],[C3]]`:  `Tab1[B2]+Tab1[[#This Row],[C3]]`,
		`[1]List1!A1+A1`:                   `[1]List1!A1+A2`,
		`'[1]List 1'!A1:A3+A1`:             `'[1]List 1'!A1:A3+A2`,
		`#REF!+Data!#REF!+IF(#N/A,B2,1E5)`: `#REF!+Data!#REF!+IF(#N/A,B3,1E5)`,
		`SUM(3:4)+SUM(B:C)`:                `SUM(4:5)+SUM(B:C)`,
		`SUM(B2:B4 B3:C3,B2)`:              `SUM(B3:B5 B4:C4,B3)`,
		`XFE1+XFD1+A1048577`:               `XFE1+XFD2+A1048577`,
		`B2:INDEX(C2:C4,1)`:                `B3:INDEX(C3:C5,1)`,
		`Tab1[a]:Tab1[b]+B2`:               `Tab1[a]:Tab1[b]+B3`,
		`Žluť2+'It''s'!A1+1.5+2`:           `Žluť2+'It''s'!A1+1.5+2`,
	} {
		if got, err := eachRef(in, "Data", mark); err != nil || got != want {
			t.Errorf("%s: %s %v, want %s", in, got, err, want)
		}
	}
	for _, bad := range []string{`SUM(Jan:Mar!A1)`, `SUM('Jan:Mar'!A1)`, `"open`, `'open`, `Tab[open`,
		`SUM(Data!A1 : A5)`, `SUM(Data!A1: A5)`, `SUM(Data!A1 :A5)`, `SUM(Data!A1:Data!A5)`, `SUM('Data'!A1:'Data'!A5)`, `SUM(A1:(A5))`, `SUM((A1):A5)`, `SUM(A1:Rate)`, `SUM(Rate:A5)`,
		`INDEX(Data!A1:A5,1):A5`, `SUM(A : B)`, `SUM(3 : 5)`, `SUM(A1:B)`, `SUM(Data! A1)`, `SUM('Data'! A1)`, `[1]List1! A1`, `SUM(A1#)`, `LOG10 (A1)`, `A01+1`, `$XFE$1`, `SUM($A 1)`, `SUM(A1:B2:C3)`,
		"SUM(Data!A1\u00a0:\u00a0A5)", `SUM(Data!A1` + "\n" + `:A5)`, `A1..A5`} {
		if got, err := eachRef(bad, "Data", mark); err == nil {
			t.Errorf("%s is read as %s", bad, got)
		}
	}
	for text, want := range map[string]bool{
		`INDIRECT("A1")`: true, `SUM(INDIRECT (B1))`: true, `HYPERLINK("#Data!A1","x")`: true, `HYPERLINK("https://example.com","x")`: false,
		`"INDIRECT("&A1`: false, `ROW(A1)`: false,
	} {
		if movesAddresses(text) != want {
			t.Errorf("%s: %v", text, !want)
		}
	}
}
