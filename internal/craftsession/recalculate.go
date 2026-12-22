package craftsession

import (
	"context"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// recalculateBlock is how many cells one read of calculated results covers.
const recalculateBlock = 5000

// Recalculate calculates every formula of a workbook file and returns the file
// with the results its report asks for. A formula that computed rejects, and
// every formula that reads its result, counts as not calculated whatever the
// engine answers (sheetresults.Uncalculated). It uses a worker of its own, which ends
// with the call: the only way to stop a calculation is to end its process, so a
// ctx that ends does exactly that.
func (m *Manager) Recalculate(ctx context.Context, file []byte, report sheetresults.Report, computed func(formula string, namesComputed bool) bool) ([]byte, sheetresults.Written, error) {
	session, release, err := m.Acquire(ctx, "recalculate", func() ([]byte, error) { return file, nil })
	if err != nil {
		return nil, sheetresults.Written{}, err
	}
	defer func() {
		session.Close()
		release()
	}()
	if _, err = session.call(ctx, "execute_command", map[string]any{"command": "formulas.calculateNow", "params": map[string]any{}}); err != nil {
		return nil, sheetresults.Written{}, err
	}
	type cell struct{ sheet, ref string }
	results := map[cell]sheetresults.Value{}
	for _, sheet := range report.Sheets {
		name := "'" + strings.ReplaceAll(sheet.Name, "'", "''") + "'!"
		for _, block := range sheetresults.Blocks(sheet.Cells, recalculateBlock) {
			got, err := session.ReadRangeWith(ctx, name+block.Ref, ReadOptions{})
			if err != nil {
				return nil, sheetresults.Written{}, err
			}
			// The rows are placed by the range asked for, so another one must not pass.
			if got.Range != block.Ref && got.Range != block.Ref+":"+block.Ref {
				return nil, sheetresults.Written{}, fmt.Errorf("%w: another range was read", ErrRefused)
			}
			held := make(map[string]bool, len(got.HeldValues))
			for _, ref := range got.HeldValues {
				held[ref] = true
			}
			for i, row := range got.Values {
				for j, raw := range row {
					ref := sheetresults.Address(block.Left+j, block.Top+i)
					if v, ok := calculatedValue(raw); ok && !held[ref] {
						results[cell{sheet.Name, ref}] = v
					}
				}
			}
		}
	}
	asked := map[cell]bool{}
	for _, sheet := range report.Sheets {
		for _, ref := range sheet.Cells {
			asked[cell{sheet.Name, ref}] = true
		}
	}
	uncalculated, err := sheetresults.Uncalculated(ctx, file, computed, func(sheet, ref string) bool {
		v, ok := results[cell{sheet, ref}]
		return asked[cell{sheet, ref}] && (!ok || v.Kind == sheetresults.Unknown)
	})
	if err != nil {
		return nil, sheetresults.Written{}, err
	}
	return sheetresults.Write(file, func(sheet, ref string) (sheetresults.Value, bool) {
		v, ok := results[cell{sheet, ref}]
		if ok && uncalculated(sheet, ref) {
			v = sheetresults.Value{Kind: sheetresults.Unknown}
		}
		return v, ok
	})
}

// calculatedValue reads one value of a sheet.read answer. An error comes as
// {"error":"#DIV/0!"}; an empty cell has no value.
func calculatedValue(raw any) (sheetresults.Value, bool) {
	switch v := raw.(type) {
	case float64:
		return sheetresults.Value{Kind: sheetresults.Number, Number: v}, true
	case string:
		return sheetresults.Value{Kind: sheetresults.Text, Text: v}, true
	case bool:
		return sheetresults.Value{Kind: sheetresults.Bool, Bool: v}, true
	case map[string]any:
		text, ok := v["error"].(string)
		if text == "#NAME?" {
			return sheetresults.Value{Kind: sheetresults.Unknown}, true
		}
		return sheetresults.Value{Kind: sheetresults.Error, Text: text}, ok
	}
	return sheetresults.Value{}, false
}
