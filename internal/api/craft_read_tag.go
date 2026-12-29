package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"

	"github.com/crewship-ai/crewship/internal/mooring"
)

// The two reads that answer with a whole Word or Sheet document.
const (
	craftReadDocument = "document"
	craftReadPreview  = "preview"
)

// craftReadTag names everything one answer holds: which read it was, of which
// page, in which form, with which metadata and content. metadata is the whole
// struct the answer carries, so a field added to it later counts by itself.
func craftReadTag(kind string, scope mooring.EditLeaseScope, binary bool, metadata any, content []byte) (string, error) {
	raw, err := json.Marshal([]any{kind, scope.WorkspaceID, scope.ArtifactID, binary, metadata, sha256.Sum256(content)})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return `"` + hex.EncodeToString(sum[:]) + `"`, nil
}

// craftReadUnchanged tags the answer that is ready to be sent, and answers 304
// without content when the reader says (If-None-Match) that they still show
// exactly this one. Call it last: after the content was read, the reader's
// right to it was checked and the read was audited. The tag never decides what
// a reader may see. A page open all day asks every few seconds, and used to
// receive the whole document each time.
func craftReadUnchanged(w http.ResponseWriter, r *http.Request, kind string, scope mooring.EditLeaseScope, binary bool, metadata any, content []byte) bool {
	tag, err := craftReadTag(kind, scope, binary, metadata, content)
	if err != nil {
		return false // without a tag the reader gets the whole answer
	}
	w.Header().Set("ETag", tag)
	if !holdsPreview(r.Header.Values("If-None-Match"), tag) {
		return false
	}
	w.WriteHeader(http.StatusNotModified)
	return true
}
