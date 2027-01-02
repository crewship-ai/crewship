package consolidate

import (
	"strings"
	"testing"
)

// The run-events metric in internal/server reads only journal_entries,
// because run.* entries never reach journal_entries_archived. Opting a
// run.* type into compaction would silently drop archived runs from it.
func TestCompactableTypesExcludeRunLifecycle(t *testing.T) {
	for _, entryType := range compactableTypes {
		if strings.HasPrefix(string(entryType), "run.") {
			t.Fatalf("compactable type %q is a run lifecycle entry; update collectRunEventMetrics to count the archive", entryType)
		}
	}
}
