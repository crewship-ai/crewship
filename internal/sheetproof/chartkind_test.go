package sheetproof

import (
	"fmt"
	"strings"
	"testing"
)

// kindXML is a chart of Data's columns as the engine writes it.
func kindXML(kind string, series int, look, extra string) string {
	k := chartKinds[kind]
	element := func(s string) string {
		if s == "marker(symbol=none)" {
			return `<c:marker><c:symbol val="none"/></c:marker>`
		}
		name, v, _ := strings.Cut(s, "=")
		return `<c:` + name + ` val="` + v + `"/>`
	}
	before, after, sers := "", "", ""
	for _, s := range strings.Fields(k.own) {
		if strings.HasPrefix(s, "barDir") || strings.HasPrefix(s, "grouping") || strings.HasPrefix(s, "varyColors") {
			before += element(s)
		} else {
			after += element(s)
		}
	}
	for i := range series {
		col := ColumnName(2 + i)
		sers += fmt.Sprintf(`<c:ser><c:idx val="%d"/><c:order val="%d"/><c:tx><c:strRef><c:f>Data!$%s$1</c:f></c:strRef></c:tx>%s`, i, i, col, look)
		for _, s := range strings.Fields(k.series) {
			if !strings.HasPrefix(s, "smooth") {
				sers += element(s)
			}
		}
		sers += extra + `<c:val><c:numRef><c:f>Data!$` + col + `$2:$` + col + `$4</c:f></c:numRef></c:val>`
		if strings.Contains(k.series, "smooth") {
			sers += element("smooth=0")
		}
		sers += `</c:ser>`
	}
	axes := ""
	if sides := strings.Fields(k.places); len(sides) == 2 {
		after += `<c:axId val="1"/><c:axId val="2"/>`
		format := `<c:numFmt formatCode="General" sourceLinked="1"/><c:majorTickMark val="out"/><c:minorTickMark val="none"/><c:tickLblPos val="nextTo"/>`
		scale := `<c:scaling><c:orientation val="minMax"/></c:scaling><c:delete val="0"/>`
		axes = `<c:catAx><c:axId val="1"/>` + scale + `<c:axPos val="` + sides[0] + `"/>` + format + `<c:crossAx val="2"/><c:crosses val="autoZero"/><c:auto val="1"/><c:lblAlgn val="ctr"/><c:lblOffset val="100"/><c:noMultiLvlLbl val="0"/></c:catAx>` +
			`<c:valAx><c:axId val="2"/>` + scale + `<c:axPos val="` + sides[1] + `"/><c:majorGridlines/>` + format + `<c:crossAx val="1"/><c:crosses val="autoZero"/><c:crossBetween val="between"/></c:valAx>`
	}
	plot := plots[kind][0]
	return head + `<c:chartSpace xmlns:c="` + nsChart + `" xmlns:a="` + nsDrawing + `"><c:roundedCorners val="0"/><c:chart><c:title><a:t>Tržby</a:t></c:title><c:plotArea><c:layout/><c:` + plot + `>` + before + sers +
		`<c:dLbls><c:showVal val="0"/></c:dLbls>` + after + `</c:` + plot + `>` + axes + `</c:plotArea><c:legend><c:legendPos val="b"/></c:legend></c:chart></c:chartSpace>`
}

func TestAChartGetsAnotherType(t *testing.T) {
	const part = "xl/charts/chart1.xml"
	file := func(chart string, more ...string) []byte {
		return pack(t, edit(t, plainBook(t), append([]string{part, "", chart}, more...)...))
	}
	change := func(kind string) Change {
		return Change{Sheets: []Sheet{{Name: "Data", From: "Data"}, {Name: "Přehled", From: "Přehled", ChangesCharts: true, Charts: []Chart{{Sheet: "Přehled", Type: kind}, {Sheet: "Přehled", Index: 1}}}}}
	}
	red := func(kind string) string {
		fill := `<a:solidFill><a:srgbClr val="FF0000"/></a:solidFill>`
		if kind == "line" {
			fill = `<a:ln w="28575" cap="rnd">` + fill + `<a:round/></a:ln>`
		}
		return `<c:spPr>` + fill + `</c:spPr>`
	}
	for from := range chartKinds {
		for to := range chartKinds {
			if from == to {
				continue
			}
			base, now := kindXML(from, 1, "", ""), kindXML(to, 1, "", "")
			if err := Compare(t.Context(), file(base), file(now), change(to)); err != nil {
				t.Errorf("%s to %s: %v", from, to, err)
			}
			for what, edits := range map[string][]string{
				"nothing":        {part, "", base},
				"title":          {part, `Tržby`, `Jiné`},
				"data":           {part, `$B$4`, `$B$3`},
				"name":           {part, `Data!$B$1`, `Data!$C$1`},
				"legend":         {part, `legendPos val="b"`, `legendPos val="r"`},
				"data labels":    {part, `showVal val="0"`, `showVal val="1"`},
				"place":          {"xl/drawings/drawing1.xml", `<xdr:col>8</xdr:col>`, `<xdr:col>9</xdr:col>`},
				"the picture":    {"xl/media/image1.png", `picture`, `other`},
				"a colour":       {part, "", kindXML(to, 1, red(to), "")},
				"a trendline":    {part, "", kindXML(to, 1, "", `<c:trendline/>`)},
				"another series": {part, "", kindXML(to, 2, "", "")},
			} {
				if Compare(t.Context(), file(base), file(now, edits...), change(to)) == nil {
					t.Errorf("%s to %s, %s: nobody noticed", from, to, what)
				}
			}
			if lines := Compare(t.Context(), file(base), file(strings.Replace(now, `<c:majorGridlines/>`, ``, 1)), change(to)); !round(to) && round(from) != (lines == nil) {
				t.Errorf("%s to %s without lines across: %v", from, to, lines)
			}
			several := Compare(t.Context(), file(kindXML(from, 2, "", "")), file(kindXML(to, 2, "", "")), change(to))
			if one := round(from) || round(to); one != (several != nil) {
				t.Errorf("%s to %s with two series: %v", from, to, several)
			}
			coloured := Compare(t.Context(), file(kindXML(from, 1, red(from), "")), file(kindXML(to, 1, red(to), "")), change(to))
			if kept := round(from) == round(to); kept != (coloured == nil) {
				t.Errorf("%s to %s in red: %v", from, to, coloured)
			}
		}
	}
	for what, chart := range map[string]string{
		"a trendline":  kindXML("column", 1, "", `<c:trendline/>`),
		"stacked":      strings.Replace(kindXML("column", 1, "", ""), "clustered", "stacked", 1),
		"a third axis": strings.Replace(kindXML("column", 1, "", ""), `</c:plotArea>`, `<c:valAx/></c:plotArea>`, 1),
		"combined":     strings.Replace(kindXML("column", 1, "", ""), `<c:layout/>`, `<c:layout/><c:lineChart/>`, 1),
	} {
		o, err := Read(t.Context(), file(chart))
		if err != nil {
			t.Fatal(err)
		}
		if _, why := o.Sheets[1].ChartType(0, "line"); !strings.HasPrefix(why, keepsType) {
			t.Errorf("%s: %q", what, why)
		}
	}
}
