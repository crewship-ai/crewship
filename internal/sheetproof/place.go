package sheetproof

// Place is one cell of a workbook.
type Place struct {
	Sheet    string
	Col, Row int
}

func (p Place) String() string { return Quoted(p.Sheet, ref{p.Col, p.Row}.String()) }
