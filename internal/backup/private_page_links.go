package backup

import (
	"maps"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

const pagePublicTokensTable = "page_public_tokens"

// endedPageLink is the public link of a page as a restore writes it: revoked. A
// backup does not carry the link's password, so a link that asked for one
// would open without it, and the page may have become private since. Sharing
// the page again makes a new link. A link this server already has is not the
// bundle's and stays as it is.
func endedPageLink(row map[string]any, now time.Time) map[string]any {
	out := maps.Clone(row)
	delete(out, "password_hash")
	if rowString(out, "revoked_at") == "" {
		out["revoked_at"] = tsformat.Format(now)
	}
	return out
}
