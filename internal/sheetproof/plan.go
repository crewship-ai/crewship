package sheetproof

// Change is the exact result a save was asked for. The zero Change is none.
// What it cannot state exactly it cannot ask for.
type Change struct {
	// Sheets are the workbook's sheets after the change, in order. Nil: the same
	// sheets, unchanged.
	Sheets []Sheet
	// Rounded are the formulas whose result may differ from the one before because
	// a sort made a total add up in another order; SortDrift shows which.
	Rounded map[Place]bool
}

// Sheet is one sheet after the change.
type Sheet struct {
	Name string
	// From is the sheet's name before, "" for a new sheet.
	From string
	// Lines are rows and columns put in and taken away, one after another, before
	// anything else: every address below is one of the sheet after them.
	Lines []Lines
	// Hidden is set when the change hides or shows the sheet.
	Hidden *bool
	// Cells are the cells written, each with what it holds afterwards.
	Cells []Cell
	// Likes are cells that take the format another cell had before the change.
	Likes []Like
	// Formats are applied in order; what one does not name stays.
	Formats []Format
	Widths  []Width
	// Merge and Unmerge are merged areas added and removed.
	Merge, Unmerge []Area
	// Freeze are the rows and columns to keep in view.
	Freeze *Freeze
	// TabColor is the tab's new colour, as RRGGBB.
	TabColor *string
	// Charts are the sheet's charts and pictures after the change, in order,
	// when ChangesCharts is set.
	Charts        []Chart
	ChangesCharts bool
	// Sort and Filter come last, see arrange.go.
	Sort   *Sort
	Filter *Filter
	// Rules are conditional formats, Validations limits on what can be typed.
	Rules       []Rule
	Validations []Validation
	// Print is how the sheet is printed, nil when nothing of it changes.
	Print *Print
	// Ref is the caller's name for the formats asked for, see Difference.Ref.
	Ref string
}

// Formula is a cell's formula, without "=".
type Formula string

// Cell is one written cell, 1-based. Value is nil (emptied), a bool, a
// float64, a string of some length or a Formula.
type Cell struct {
	Col, Row int
	Value    any
}

// Like is a cell that takes the format the cell From had before the change,
// its number format only when Number is set. Formats are applied after it.
type Like struct {
	Col, Row         int
	FromCol, FromRow int
	Number           bool
}

// Format is an area and what its format becomes; nil stays as it is.
type Format struct {
	Area
	Number                  *string // the format code
	Bold, Italic, Underline *bool
	Color, FontName         *string // colours are RRGGBB
	Size                    *float64
	Fill                    *string // RRGGBB, "" for none
	Border                  *Border
	Horizontal, Vertical    *string
	Wrap                    *bool
}

// Border is a line around cells. Edges: "all", "outside", "top", "bottom".
// Color is RRGGBB, "" for automatic.
type Border struct{ Edges, Style, Color string }

// Width is a run of columns and their width in characters.
type Width struct {
	First, Last int
	Chars       float64
}

// Freeze is a frozen pane; zero is none.
type Freeze struct{ Rows, Cols int }

// Chart is one drawing object of a sheet after the change: one the sheet had
// before, or a new chart.
type Chart struct {
	// Sheet and Index name the object before the change (0-based, in the sheet's
	// order). A new chart has Sheet "" and needs At, Title, Type and Data.
	Sheet string
	Index int
	// At is the cell under its upper left corner; nil stays.
	At *Area
	// Title is its title; nil stays.
	Title *string
	// Type is column, bar, line, pie, doughnut or area; "" stays.
	Type string
	// Data are the cells a new chart shows, on the sheet named so afterwards.
	// With them a chart there was shows these cells from now on.
	DataSheet string
	Data      Area
	// Skip are the columns of Data the chart does not show, or the rows when
	// Across is set. Each other one after the first is a series.
	Skip   []int
	Across bool
	// Ref is the caller's name for it, see Difference.Ref.
	Ref string
}
