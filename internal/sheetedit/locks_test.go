package sheetedit

import (
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// What each protection forbids, and what it leaves to the agent.
func TestLocksHoldARequest(t *testing.T) {
	all := sheetproof.Locks{On: true, Formats: true, Columns: true, Objects: true}
	open := sheetproof.Locks{On: true}
	for _, c := range []struct {
		name    string
		data    sheetproof.Locks
		book    bool
		request string
		want    string // "" is allowed
	}{
		{"a locked cell", open, false, `{"sheet":"Data","cells":[{"at":"B2","values":[[1]]}]}`, `cells[0].values[0][0]: sheet "Data" is protected and B2 is a locked cell`},
		{"clearing a locked cell", open, false, `{"sheet":"Data","cells":[{"at":"B2","values":[[null]]}]}`, "B2 is a locked cell"},
		{"formats", all, false, `{"sheet":"Data","formats":[{"range":"A1","bold":true}]}`, "locks the format of cells"},
		{"formats allowed", open, false, `{"sheet":"Data","formats":[{"range":"A1","bold":true}]}`, ""},
		{"widths", all, false, `{"sheet":"Data","widths":[{"columns":"A","chars":9}]}`, "locks column widths"},
		{"widths allowed", open, false, `{"sheet":"Data","widths":[{"columns":"A","chars":9}]}`, ""},
		{"merge", open, false, `{"sheet":"Data","merge":["A20:B20"]}`, "can't be merged"},
		{"unmerge", open, false, `{"sheet":"Data","unmerge":["A9:B9"]}`, "sheets[0].unmerge"},
		{"tab", open, false, `{"sheet":"Data","tab_color":"#112233"}`, "tab can't be coloured"},
		{"freeze", all, false, `{"sheet":"Data","freeze":"A2"}`, ""},
		{"a new chart", all, false, `{"sheet":"Data","charts":[{"type":"bar","title":"x","data":"A1:B6","at":"D1"}]}`, "locks objects"},
		{"a chart allowed", open, false, `{"sheet":"Data","charts":[{"type":"bar","title":"x","data":"A1:B6","at":"D1"}]}`, ""},
		{"a title", all, false, `{"sheet":"Data","charts":[{"chart":1,"title":"x"}]}`, "locks objects"},
		{"deleting a chart", all, false, `{"sheet":"Data","charts":[{"chart":1,"delete":true}]}`, "locks objects"},
		{"a chart moved onto it", all, false, `{"sheet":"Table","charts":[{"type":"bar","title":"x","data":"A1:B6","at":"D1"}]},{"sheet":"Data","charts":[{"chart":1,"at":"D1","move_to":"Table"}]}`, "locks objects"},
		{"another sheet", all, false, `{"sheet":"Table","cells":[{"at":"B2","values":[[1]]}],"formats":[{"range":"A1","bold":true}]}`, ""},
		{"a new sheet beside it", all, false, `{"name":"New","cells":[{"at":"B2","values":[[1]]}]}`, ""},
		{"renaming a protected sheet", all, false, `{"sheet":"Data","name":"D"}`, ""},
		{"structure: new", sheetproof.Locks{}, true, `{"name":"New"}`, "sheets[0].name: the structure"},
		{"structure: rename", sheetproof.Locks{}, true, `{"sheet":"Data","name":"D"}`, "sheets[0].name: the structure"},
		{"structure: move", sheetproof.Locks{}, true, `{"sheet":"Data","position":2}`, "sheets[0].position: the structure"},
		{"structure: hide", sheetproof.Locks{}, true, `{"sheet":"Table","hidden":true}`, "sheets[0].hidden: the structure"},
		{"structure: show", sheetproof.Locks{}, true, `{"sheet":"Hidden","hidden":false}`, "sheets[0].hidden: the structure"},
		{"structure: delete", sheetproof.Locks{}, true, `{"sheet":"Data","delete":true}`, "sheets[0].delete: the structure"},
		{"structure: tab", sheetproof.Locks{}, true, `{"sheet":"Data","tab_color":"#112233"}`, "sheets[0].tab_color: the structure"},
		{"structure: a cell", sheetproof.Locks{}, true, `{"sheet":"data","cells":[{"at":"B2","values":[[1]]}]}`, ""},
	} {
		book := outline()
		book.Sheets[0].Locks, book.Locked = c.data, c.book
		_, err := planOf(t, book, `{"sheets":[`+c.request+`]}`)
		var p *Problem
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (!errors.As(err, &p) || !p.Locked || !strings.Contains(p.Error(), c.want)):
			t.Errorf("%s: %v, want %s", c.name, err, c.want)
		}
	}
}
