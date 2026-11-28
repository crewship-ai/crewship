package api

import (
	"strings"
	"testing"
)

func TestCraftWorkbookPreservesSharedFormulaGroupsWithNewCaches(t *testing.T) {
	const follower = `<c r="B8"><f t="shared" si="1"/><v>8</v></c>`
	const master = `<c r="B9"><f t="shared" si="1" ref="B8:B9">E9</f><v>9</v></c>`
	const updatedFollower = `<c r="B8" t="str"><f t="shared" si="1"/><v>Loan_8</v></c>`
	const updatedMaster = `<c r="B9"><f t="shared" si="1" ref="B8:B9">E9</f><v>19</v></c>`
	before := realSheetTestWorkbookForFormulaGuard(t, follower, master)
	good := realSheetTestWorkbookForFormulaGuard(t, updatedFollower, updatedMaster)
	if loss := craftWorkbookPartsLost(t.Context(), before, good, craftWorkbookEdits{}); len(loss) > 0 {
		t.Fatalf("cache-only update refused: %v", loss)
	}
	for _, tc := range []struct {
		name, firstBefore, secondBefore, firstAfter, secondAfter string
	}{
		{"group changed", follower, master, strings.Replace(updatedFollower, `si="1"`, `si="2"`, 1), updatedMaster},
		{"ref changed", follower, master, updatedFollower, strings.Replace(updatedMaster, "B8:B9", "B8:B10", 1)},
		{"formula changed", follower, master, updatedFollower, strings.Replace(updatedMaster, "E9", "F9", 1)},
		{"error cache", follower, master, strings.Replace(updatedFollower, `t="str"`, `t="e"`, 1), updatedMaster},
		{"orphan follower", follower, "", updatedFollower, ""},
		{"out-of-range follower", follower, strings.Replace(master, "B8:B9", "B9:B10", 1), updatedFollower, strings.Replace(updatedMaster, "B8:B9", "B9:B10", 1)},
		{"duplicated master",
			strings.Replace(follower, `si="1"/>`, `si="1" ref="B8:B9">E8</f>`, 1), master,
			strings.Replace(updatedFollower, `si="1"/>`, `si="1" ref="B8:B9">E8</f>`, 1), updatedMaster},
		{"array", `<c r="B8"><f t="array" ref="B8">E8</f><v>8</v></c>`, master,
			`<c r="B8"><f t="array" ref="B8">E8</f><v>18</v></c>`, updatedMaster},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := realSheetTestWorkbookForFormulaGuard(t, tc.firstBefore, tc.secondBefore)
			candidate := realSheetTestWorkbookForFormulaGuard(t, tc.firstAfter, tc.secondAfter)
			loss := craftWorkbookPartsLost(t.Context(), base, candidate, craftWorkbookEdits{})
			if len(loss) != 1 || loss[0].Code != "worksheet" {
				t.Fatalf("unsafe workbook accepted: %v", loss)
			}
		})
	}
}
