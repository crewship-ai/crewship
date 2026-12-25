package sheetedit

import (
	"errors"
	"strings"
	"testing"
)

func TestChartTypeRefusalsNameTheParameter(t *testing.T) {
	for request, want := range map[string]string{
		`{"chart":1,"type":"radar"}`:               "sheets[0].charts[0].type: it is one of",
		`{"chart":1,"type":"line"}`:                "sheets[0].charts[0].type: the type of an existing chart",
		`{"chart":1,"type":"line","delete":true}`:  "sheets[0].charts[0].delete: a deleted chart",
		`{"chart":1,"type":"line","data":"A1:B5"}`: "sheets[0].charts[0]",
	} {
		_, err := planOf(t, outline(), `{"sheets":[{"sheet":"Data","charts":[`+request+`]}]}`)
		var p *Problem
		if !errors.As(err, &p) || !strings.HasPrefix(p.Error(), want) {
			t.Errorf("%s\n got %v\nwant %s", request, err, want)
		}
	}
}
