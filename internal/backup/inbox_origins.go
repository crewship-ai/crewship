package backup

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/crewship-ai/crewship/internal/inbox"
)

// withoutInboxOrigins takes the kept origins out of the Inbox items of a
// bundle. An origin decides who reads an item and only run retention of this
// installation may write it; a bundle can come from anywhere. The dump the
// caller holds stays as it is, so a failed restore can be repeated.
func withoutInboxOrigins(dump *DBDump) (*DBDump, error) {
	var items []map[string]any
	for i, row := range dump.Tables["inbox_items"] {
		var payload map[string]json.RawMessage
		if json.Unmarshal([]byte(rowString(row, "payload_json")), &payload) != nil {
			continue
		}
		if _, set := payload[inbox.OriginKey]; !set {
			continue
		}
		delete(payload, inbox.OriginKey)
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("backup: clean Inbox payload: %w", err)
		}
		if items == nil {
			items = slices.Clone(dump.Tables["inbox_items"])
		}
		items[i] = maps.Clone(row)
		items[i]["payload_json"] = string(encoded)
	}
	if items == nil {
		return dump, nil
	}
	clean := *dump
	clean.Tables = maps.Clone(dump.Tables)
	clean.Tables["inbox_items"] = items
	return &clean, nil
}
