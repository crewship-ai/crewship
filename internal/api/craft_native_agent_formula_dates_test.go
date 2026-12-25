package api

import (
	"strings"
	"testing"
)

func TestAgentFormulaAmbiguousDates(t *testing.T) {
	for _, f := range []string{
		`=VALUE("5.6.2026")`, `=VALUE("5/6/2026")`, `=VALUE("5-6-2026")`, `=VALUE("05.06.26")`, `=VALUE("5. 6. 2026")`, `=VALUE("5/6/2026 8:00")`, `= value ( "5.6.2026" )`, `=VALUE("5/6")`, `="5-6"+0`, `=COUNTIF(A1:A9,">5/6")`,
		`="5/6/2026"+0`, `=0+"5/6/2026"`, `=("5/6/2026")*1`, `=-"5/6/2026"`, `=--"5/6/2026"`, `=A1-"5.6.2026"`, `="5.6.2026"%`,
		`=YEAR("5.6.2026")`, `=EDATE("5.6.2026",1)`, `=TEXT("5.6.2026","d. m. yyyy")`, `=SUM(A1:A3,"5.6.2026")`, `=IF(A1>0,VALUE("5.6.2026"),0)`, `=MAX(("5.6.2026"),1)`,
		`=COUNTIF(A1:A9,">5.6.2026")`, `=SUMIFS(C1:C9,A1:A9,">="&"5/6/2026",B1:B9,"x")`, `=COUNTIF(A1:A9,"5.6.2026")`, `=COUNTIFS(A1:A9,"<>5.6.2026")`, `=COUNTIF('it''s'!A1:A9,"<5.6.2026")`,
	} {
		if nativeAgentEngineFormula(f) {
			t.Errorf("accepted: %s", f)
		}
		if why := CraftAgentFormulaRefusal(f); !strings.Contains(why, "month first") || !strings.Contains(why, "DATE(2026,6,5)") || !strings.Contains(why, `"2026-06-05"`) {
			t.Errorf("%s: %q", f, why)
		}
	}
	for _, f := range []string{
		`=VALUE("2026-06-05")`, `="2026-06-05"+0`, `=COUNTIF(A1:A9,">2026-06-05")`, `=VALUE("5.5.2026")`, `=VALUE("25.12.2026")`, `=VALUE("5.6")`, `=COUNTIF(A1:A9,"5/6")`, `="5/6"`, `=VALUE("2026/6/5")`, `=VALUE("2026.6.5")`, `=VALUE("5 Jun 2026")`, `=VALUE("1,500")`, `=VALUE(A1)`,
		`="Platnost do 5.6.2026"`, `="5.6.2026"`, `="Od "&"5.6.2026"`, `=IF(A1>0,"5.6.2026","")`, `=CONCAT("5.6.2026"," ",A1)`, `=LEN("5.6.2026")`, `=VLOOKUP("5.6.2026",A1:B9,2,FALSE)`,
		`=A1="5.6.2026"`, `=IF(A1="5.6.2026",1,0)+1`, `=COUNTIF(A1:A9,"Akce 5.6.2026")`, `=SUM('5.6.2026'!A1:A3)+1`, `=COUNTIF(A1:A9,">"&DATE(2026,6,5))`, `=SUBSTITUTE("5.6.2026",".","/")`,
	} {
		if why := CraftAgentFormulaRefusal(f); why != "" {
			t.Errorf("refused: %s: %s", f, why)
		}
	}
}
