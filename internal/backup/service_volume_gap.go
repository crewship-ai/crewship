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

// Even the authorized report should include identifiers only,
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
		crew, _ := row["id"].(string)
		ws = gapLabel(ws, crewIndex)
		owner := fmt.Sprintf("Workspace %s, crew %s", ws, gapLabel(crew, crewIndex))
		plain, err := p.openServiceConfig(body)
		var specs []snapshotDeclaration
		if err != nil || (plain != "" && json.Unmarshal([]byte(plain), &specs) != nil) {
			// Recovery without the original vault key must remain possible.
			items = append(items, IncompleteItem{Kind: IncompleteServiceUnverified, Workspace: ws, Count: 1, Detail: owner + ": cannot verify service volumes. Check the original vault key and separate exports."})
			continue
		}
		for i, s := range specs {
			if s.Quota {
				continue
			}
			for j, v := range s.Volumes {
				items = append(items, IncompleteItem{Kind: IncompleteServiceVolume, Workspace: ws, Count: 1, Detail: fmt.Sprintf("%s: service volume %s/%s is not included. Restore it from a separate consistent export.", owner, gapLabel(s.Name, i), gapLabel(v.Name, j))})
			}
		}
	}
	return items
}

// Keep the plaintext manifest independent of the number and names of owners.
// Detailed identifiers belong only in the authenticated receipt or a check
// that opened the encrypted payload.
func serviceVolumeSummary(items []IncompleteItem) []IncompleteItem {
	var missing, unknown int
	for _, item := range items {
		switch item.Kind {
		case IncompleteServiceVolume:
			missing += item.Count
		case IncompleteServiceUnverified:
			unknown += item.Count
		}
	}
	return volumeCounts(missing, unknown)
}

func volumeCounts(missing, unknown int) []IncompleteItem {
	var items []IncompleteItem
	if missing > 0 {
		items = append(items, IncompleteItem{Kind: IncompleteServiceVolume, Count: missing, Detail: "Standalone service volumes require separate exports. Check the decrypted bundle for details."})
	}
	if unknown > 0 {
		items = append(items, IncompleteItem{Kind: IncompleteServiceUnverified, Count: unknown, Detail: "Service volume coverage could not be verified. Check the original vault key."})
	}
	return items
}

// Replace the summary with identified gaps, retaining any unmatched counts
// (for example if a crew configuration remains locked after recovery).
func withServiceVolumeGaps(recorded, detected []IncompleteItem) []IncompleteItem {
	if len(detected) == 0 {
		return recorded
	}
	out := make([]IncompleteItem, 0, len(recorded)+len(detected))
	var missing, unknown int
	for _, it := range recorded {
		switch it.Kind {
		case IncompleteServiceVolume:
			missing += it.Count
		case IncompleteServiceUnverified:
			unknown += it.Count
		default:
			out = append(out, it)
		}
	}
	for _, it := range detected {
		switch it.Kind {
		case IncompleteServiceVolume:
			missing -= it.Count
		case IncompleteServiceUnverified:
			unknown -= it.Count
		}
	}
	out = append(out, detected...)
	return append(out, volumeCounts(missing, unknown)...)
}

// ReportedGaps includes the service identities for the operator creating
// the backup. The catalog and archive use only the public manifest.
func (r *CreateResult) ReportedGaps() []IncompleteItem {
	return withServiceVolumeGaps(r.Manifest.Contents.Incomplete, r.volumeGaps)
}
