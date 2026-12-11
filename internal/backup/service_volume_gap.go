package backup

import (
	"encoding/json"
	"fmt"
	"regexp"
)

const (
	IncompleteServiceVolume     = "service_volume_missing"
	IncompleteServiceUnverified = "service_volumes_unverified"
)

// The manifest is public even for encrypted bundles. Copy identifiers only,
// never a mount path, image URL, environment, raw declaration or parser error.
var serviceGapLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func gapLabel(name string, index int) string {
	if serviceGapLabel.MatchString(name) {
		return name
	}
	return fmt.Sprintf("#%d", index+1)
}

// Inspect the captured declarations, not the live instance. Older manifests
// did not report ordinary volumes. A quota snapshot covers only its own disk.
func (p *ExtractedPayload) serviceVolumeGaps() []IncompleteItem {
	if p.DBDump == nil {
		return nil
	}
	var items []IncompleteItem
	for crewIndex, row := range p.DBDump.Tables["crews"] {
		if rowIsDeleted(row) {
			continue
		}
		body, _ := row["services_json"].(string)
		if b, ok := row["services_json"].([]byte); ok {
			body = string(b)
		}
		if body == "" {
			continue
		}
		ws, _ := row["workspace_id"].(string)
		crew, _ := row["slug"].(string)
		plain, err := p.openServiceConfig(body)
		var specs []snapshotDeclaration
		if err != nil || (plain != "" && json.Unmarshal([]byte(plain), &specs) != nil) {
			// Recovery without the original vault key must remain possible.
			items = append(items, IncompleteItem{Kind: IncompleteServiceUnverified, Workspace: ws, Count: 1, Detail: "Cannot verify service volumes for crew " + gapLabel(crew, crewIndex) + ". Check the source service configuration and separate exports."})
			continue
		}
		for i, s := range specs {
			if s.Quota {
				continue
			}
			for j, v := range s.Volumes {
				items = append(items, IncompleteItem{Kind: IncompleteServiceVolume, Workspace: ws, Count: 1, Detail: fmt.Sprintf("Crew %s: service volume %s/%s is not included. Restore it from a separate consistent export.", gapLabel(crew, crewIndex), gapLabel(s.Name, i), gapLabel(v.Name, j))})
			}
		}
	}
	return items
}

// A new bundle already records these gaps. Keep other recorded losses even
// when some declarations cannot be opened on this host.
func withServiceVolumeGaps(recorded, detected []IncompleteItem) []IncompleteItem {
	if len(detected) == 0 {
		return recorded
	}
	type key struct{ kind, workspace, detail string }
	seen := make(map[key]bool)
	for _, it := range recorded {
		seen[key{it.Kind, it.Workspace, it.Detail}] = true
	}
	for _, it := range detected {
		k := key{it.Kind, it.Workspace, it.Detail}
		if !seen[k] {
			seen[k] = true
			recorded = append(recorded, it)
		}
	}
	return recorded
}
