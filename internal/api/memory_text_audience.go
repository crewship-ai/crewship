package api

import (
	"net/http"
	"path"
)

// What agents remember is written from their conversations, also private ones,
// and no note says which. Until it does, the text of a note, of its versions and
// of the rules learned from them is for owners, admins and managers. Everybody
// sees that a note exists. What agents themselves read does not change.

const memoryRestricted = "restricted"

func readsMemoryText(r *http.Request) bool {
	role := RoleFromContext(r.Context())
	return role == "OWNER" || role == "ADMIN" || role == "MANAGER"
}

// refuseMemoryText answers a reader who may not have the text. The persona is
// written by people, not from conversations.
func refuseMemoryText(w http.ResponseWriter, r *http.Request, file string) bool {
	if readsMemoryText(r) || path.Base(file) == "PERSONA.md" {
		return false
	}
	replyError(w, http.StatusForbidden, "agents write their memory from conversations, also private ones, so owners, admins and managers can read it")
	return true
}

// withholdMemoryText keeps the note and leaves out what it says. The digest goes
// too: it would confirm a guess.
func withholdMemoryText(docs []memoryDocument) {
	for i := range docs {
		if docs[i].State == "available" {
			docs[i].State = memoryRestricted
		}
		docs[i].Content, docs[i].Revision, docs[i].HistoryPath, docs[i].Bytes = "", "", "", nil
	}
}
