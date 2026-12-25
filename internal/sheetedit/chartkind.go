package sheetedit

// chartKind draws a chart that is there as another type. It stays where it is
// and shows what it showed. i counts the objects before, at those now.
func (p *planner) chartKind(t *target, c chartEntry, i, at int) error {
	if c.kind == "" || c.delete {
		return nil
	}
	is, why := t.outline.ChartType(i, c.kind)
	if is == c.kind {
		if c.title == nil && c.at == nil && c.sheet == "" {
			return problem(c.param+".type", "it is a %s chart already", is)
		}
		return nil // the type it has, given again
	}
	if why != "" {
		return problem(c.param+".type", "%s", why)
	}
	p.do(c.param, "sheet.activate", map[string]any{"sheet": t.before})
	p.do(c.param+".type", "chart.set", map[string]any{"chart": t.numbers[at], "type": c.kind})
	x := &t.objects[at]
	if x.Type = c.kind; x.Ref == "" {
		x.Ref = c.param + ".type"
	}
	return nil
}

var chartTypes = []string{"column", "bar", "line", "pie", "doughnut", "area"}
