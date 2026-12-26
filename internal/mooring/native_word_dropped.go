package mooring

import (
	"encoding/json"
	"strings"
)

// WordDroppedMarkup is one part of an imported Word file with markup the Word
// document doesn't keep: namespaces the file marks ignorable (mc:Ignorable),
// and the marks of tracked table rows and cells (wordTableMarks, each after
// the Word namespace and a #), or that they could not be checked. wordcraft-cli convert records it on the native document
// (importDropped) and warns about it, so the loss is never silent: the
// document can't give that markup back, in its downloads or after any edit.
type WordDroppedMarkup struct {
	Part       string   `json:"part"`
	Namespaces []string `json:"namespaces"`
}

// WordImportDropped is what a WordCraft native document records its import
// left out (importDropped): none for a document made here or imported whole.
func WordImportDropped(native []byte) ([]WordDroppedMarkup, error) {
	var top struct {
		ImportDropped []WordDroppedMarkup `json:"importDropped"`
	}
	if err := json.Unmarshal(native, &top); err != nil {
		return nil, err
	}
	return top.ImportDropped, nil
}

// wordImportWarned reports whether the engine's stderr is exactly its warning
// for each part the document records as left out, in order, and nothing else:
// a convert that warned about anything else (or about something it did not
// record) still refuses the file.
func wordImportWarned(stderr string, dropped []WordDroppedMarkup) bool {
	if len(dropped) == 0 {
		return false
	}
	var want strings.Builder
	for _, d := range dropped {
		if d.Part == "" || len(d.Namespaces) == 0 {
			return false
		}
		want.WriteString("wordcraft-cli: warning: " + d.Part + ": markup in " + strings.Join(d.Namespaces, ", ") + " is not kept\n")
	}
	return stderr == want.String()
}
