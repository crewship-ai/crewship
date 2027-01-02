package composio

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

// ToolsHash identifies a set of tool slugs, whatever their order, case or
// repeats. The list of a custom grant is stored only at Composio; this is what
// Crewship keeps to tell whether a declared list is the one granted.
func ToolsHash(tools []string) string {
	set := make([]string, 0, len(tools))
	for _, t := range tools {
		if t = strings.ToUpper(strings.TrimSpace(t)); t != "" {
			set = append(set, t)
		}
	}
	slices.Sort(set)
	sum := sha256.Sum256([]byte(strings.Join(slices.Compact(set), "\n")))
	return hex.EncodeToString(sum[:])
}
