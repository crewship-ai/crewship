package sheetedit

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/crewship-ai/crewship/internal/sheetproof"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// drift puts the rows and columns in and takes them away, writes nothing else,
// and compares every result with the one before. Empty lines change no result;
// where one changes, a formula reads other cells than it did, for whatever
// reason. This stands behind the refusals that know the reason.
func (p Plan) drift(ctx context.Context, engine Engine, base []byte) (changed []string, unchecked int, err error) {
	if len(p.alone) == 0 {
		return nil, 0, nil
	}
	if report, err := sheetresults.Scan(base); err != nil || report.Formulas == 0 {
		return nil, 0, err
	}
	was, err := calculated(ctx, engine, base)
	if err != nil {
		return nil, 0, err
	}
	param := p.alone[len(p.alone)-1].param
	// From here on every result is the engine's own, so it calculates again
	// just what the lines touch and saves it.
	now, err := engine.Run(ctx, was, p.alone)
	if err != nil {
		var step *StepError
		if errors.As(err, &step) && step.Step >= 1 && step.Step <= len(p.alone) {
			return nil, 0, problem(p.alone[step.Step-1].param, "the engine refused it: %s", step.Why)
		}
		return nil, 0, err
	}
	all, unchecked, err := sheetproof.Drift(ctx, was, now, p.moved)
	if err != nil {
		return nil, 0, err
	}
	deletes := false
	for _, list := range p.moved {
		deletes = deletes || slices.ContainsFunc(list, func(m sheetproof.Moved) bool { return m.Delete })
	}
	var wrong []sheetproof.Drifted
	for _, d := range all {
		if d.Broken || !deletes && !d.Placed {
			wrong = append(wrong, d)
		}
		changed = append(changed, d.String())
	}
	if len(wrong) == 0 {
		return changed, unchecked, nil
	}
	more := ""
	if n := len(wrong) - 3; n > 0 {
		more = fmt.Sprintf(" and %d more", n)
		wrong = wrong[:3]
	}
	said := ""
	for i, d := range wrong {
		if i > 0 {
			said += ", "
		}
		said += d.String()
	}
	return nil, 0, problem(param, "these rows and columns alone would change results: %s%s; the formulas there would read other cells. Change those formulas first, or put the lines in or delete them elsewhere", said, more)
}

func calculated(ctx context.Context, engine Engine, file []byte) ([]byte, error) {
	asking, err := sheetresults.RequestCalculation(file)
	if err != nil {
		return nil, err
	}
	report, err := sheetresults.Scan(asking)
	if err != nil {
		return nil, err
	}
	out, _, err := engine.Calculate(ctx, asking, report)
	return out, err
}
