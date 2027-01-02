package api

import (
	"net/http"
	"testing"
)

// A page returned to private while its public link is being made gets no link.
// The other order, a link made first, is ended by the return itself
// (TestReturnPrivateOwnerReturnsSharedWorkbook).
func TestPublishRefusesAPageThatBecamePrivateMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		code, links  int
	}{
		{"returned to private", `UPDATE pages SET private_audience=1 WHERE slug='late'`, http.StatusConflict, 0},
		{"unchanged", `UPDATE pages SET private_audience=0 WHERE slug='late'`, http.StatusCreated, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, spy, _, ws, owner := newPagesPublicFixture(t, "late")
			changed := false
			h.clock = pagesClockFunc(func() {
				if !changed {
					changed = true
					mustExec(t, h.db, tc.change)
				}
			})
			got := pagesPublishRaw(t, h, ws, owner, "late", "")
			var links int
			if err := h.db.QueryRow(`SELECT count(*) FROM page_public_tokens`).Scan(&links); err != nil {
				t.Fatal(err)
			}
			if !changed || got.Code != tc.code || links != tc.links {
				t.Errorf("changed %t, %d %s, links %d", changed, got.Code, got.Body, links)
			}
			if recorded := spy.firstOfType(journalPagePublished) != nil; recorded != (tc.links == 1) {
				t.Errorf("recorded as published: %t", recorded)
			}
		})
	}
}
