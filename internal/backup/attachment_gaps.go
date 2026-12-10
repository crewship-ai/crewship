package backup

import (
	"fmt"
	"sort"
	"strings"
)

// maxNamedMissingAttachments caps how many missing attachments a manifest
// item or a drill check names. The count is always complete; the list is a
// starting point for an operator who has to find the files.
const maxNamedMissingAttachments = 20

// MissingAttachment names one attachment row whose file a drill could not
// open. It carries ids only: an attachment's file name is the uploader's
// label and can be private, so it never goes into a report or manifest.
type MissingAttachment struct {
	ID          string `json:"id" yaml:"id"`
	WorkspaceID string `json:"workspace_id,omitempty" yaml:"workspace_id,omitempty"`
	ChatID      string `json:"chat_id,omitempty" yaml:"chat_id,omitempty"`
}

// attachmentKey is one distinct (workspace, blob, output key) reference, the
// unit attachment checks count in.
type attachmentKey struct{ ws, sha, chatKey string }

// missingAttachments is missingByWorkspace plus the ids of the attachment
// rows behind each workspace's gap, so the manifest item can name them.
type missingAttachments struct {
	missingByWorkspace
	ids  map[string][]string // workspace -> up to maxNamedMissingAttachments ids
	more map[string]int      // workspace -> missing rows not listed in ids
}

func newMissingAttachments() missingAttachments {
	return missingAttachments{missingByWorkspace: missingByWorkspace{}, ids: map[string][]string{}, more: map[string]int{}}
}

// noteRow records one attachment row whose file is missing.
func (m missingAttachments) noteRow(ws, id string) {
	if id == "" {
		return
	}
	if len(m.ids[ws]) < maxNamedMissingAttachments {
		m.ids[ws] = append(m.ids[ws], id)
		return
	}
	m.more[ws]++
}

// items is missingByWorkspace.items with the affected attachment ids added
// to each item's detail and, sorted, to its AttachmentIDs.
func (m missingAttachments) items(kind, detail string) []IncompleteItem {
	out := m.missingByWorkspace.items(kind, detail)
	for i := range out {
		if ids := m.ids[out[i].Workspace]; len(ids) > 0 {
			out[i].Detail += "; " + attachmentIDList(ids, m.more[out[i].Workspace])
			out[i].AttachmentIDs = append([]string(nil), ids...)
			sort.Strings(out[i].AttachmentIDs)
		}
	}
	return out
}

// attachmentIDList renders "attachment ids: a, b (and N more)".
func attachmentIDList(ids []string, more int) string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	s := "attachment ids: " + strings.Join(sorted, ", ")
	if more > 0 {
		s += fmt.Sprintf(" (and %d more)", more)
	}
	return s
}
