package api

import (
	"encoding/json"
	"sort"
)

// gridCraftMCPInspectCap bounds the inspect_workbook result an agent gets on
// the hosted path. The engine's document.inspect of a large workbook can run
// to hundreds of kilobytes, more than a client keeps of one tool result.
const gridCraftMCPInspectCap = 16 << 10

const gridCraftMCPInspectNote = "The full inspection is larger than 16 KB, so this is a summary: each sheet with its scalar fields (name, used range), and for larger lists only their size. Read the cells you need with read_range on the exact sheet and range (formulas:true for formula text)."

// gridCraftMCPInspectSummary returns an inspect_workbook tool result within
// gridCraftMCPInspectCap. A result under the cap is returned unchanged.
func gridCraftMCPInspectSummary(result json.RawMessage) json.RawMessage {
	if len(result) <= gridCraftMCPInspectCap {
		return result
	}
	var envelope struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	var inspect map[string]json.RawMessage
	if json.Unmarshal(result, &envelope) != nil || len(envelope.Content) == 0 || envelope.Content[0].Type != "text" ||
		json.Unmarshal([]byte(envelope.Content[0].Text), &inspect) != nil {
		inspect = nil
	}
	// Escaping the summary into the text content grows it, so measure the
	// wrapped result and shrink the budget until it fits.
	var wrapped json.RawMessage
	for budget := gridCraftMCPInspectCap - 2<<10; budget > 0; budget -= 2 << 10 {
		text, _ := json.Marshal(gridCraftMCPInspectSummaryOf(inspect, budget))
		wrapped, _ = json.Marshal(map[string]any{"isError": false, "content": []map[string]string{{"type": "text", "text": string(text)}}})
		if len(wrapped) <= gridCraftMCPInspectCap {
			break
		}
	}
	return wrapped
}

// The budget leaves room for the envelope, the note and the counts.
func gridCraftMCPInspectSummaryOf(inspect map[string]json.RawMessage, budget int) map[string]any {
	summary := map[string]any{"truncated": true, "note": gridCraftMCPInspectNote}
	used := len(gridCraftMCPInspectNote) + 64

	var rawSheets []map[string]json.RawMessage
	if json.Unmarshal(inspect["sheets"], &rawSheets) != nil {
		rawSheets = nil
	}
	sheets := make([]map[string]json.RawMessage, 0, len(rawSheets))
	omittedFields := map[string]bool{}
	for _, sheet := range rawSheets {
		kept := map[string]json.RawMessage{}
		for key, value := range sheet {
			if gridCraftMCPInspectScalar(value) {
				kept[key] = value
			} else {
				omittedFields[key] = true
			}
		}
		encoded, _ := json.Marshal(kept)
		if used+len(encoded)+1 > budget {
			break
		}
		used += len(encoded) + 1
		sheets = append(sheets, kept)
	}
	summary["sheets"] = sheets
	summary["sheet_count"] = len(rawSheets)
	if len(sheets) < len(rawSheets) {
		summary["sheets_listed"] = len(sheets)
	}
	if len(omittedFields) != 0 {
		names := make([]string, 0, len(omittedFields))
		for name := range omittedFields {
			names = append(names, name)
		}
		sort.Strings(names)
		summary["omitted_sheet_fields"] = names
	}

	// Other top-level entries in a stable order: scalars and small lists
	// (defined names, tables) as they are while they fit, otherwise a count.
	keys := make([]string, 0, len(inspect))
	for key := range inspect {
		if key != "sheets" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	counts := map[string]int{}
	for _, key := range keys {
		value := inspect[key]
		if len(key) > 64 {
			continue
		}
		if (gridCraftMCPInspectScalar(value) || len(value) <= 4<<10) && used+len(key)+len(value)+4 <= budget {
			summary[key] = value
			used += len(key) + len(value) + 4
			continue
		}
		var list []json.RawMessage
		var object map[string]json.RawMessage
		switch {
		case json.Unmarshal(value, &list) == nil:
			counts[key] = len(list)
		case json.Unmarshal(value, &object) == nil:
			counts[key] = len(object)
		}
	}
	if len(counts) != 0 {
		summary["omitted_counts"] = counts
	}
	return summary
}

func gridCraftMCPInspectScalar(value json.RawMessage) bool {
	if len(value) == 0 {
		return false
	}
	switch value[0] {
	case '{', '[':
		return false
	case '"':
		return len(value) <= 256
	default:
		return true
	}
}
