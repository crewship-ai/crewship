package api

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/policy"
)

// meetingClock holds the first reader until a second one comes. Every create
// path reads the clock right before its transaction, after the early check of
// the page limit, so two requests meet exactly between the two.
type meetingClock struct {
	mu    sync.Mutex
	reads int
	met   chan struct{}
}

func (c *meetingClock) Now() time.Time {
	c.mu.Lock()
	if c.reads++; c.reads == 2 {
		close(c.met)
	}
	c.mu.Unlock()
	select {
	case <-c.met:
	case <-time.After(20 * time.Second):
	}
	return time.Date(2026, 8, 12, 9, 14, 22, 0, time.UTC)
}

// Two requests that both saw one free place: one page is made and the other
// request gets the ordinary refusal.
func TestPageCapHoldsWhenTwoRequestsTakeTheLastPlace(t *testing.T) {
	const limit = 10
	for _, path := range []string{"page", "agent", "import"} {
		t.Run(path, func(t *testing.T) {
			seed, _, _, ws, owner := newPagesFixture(t)
			agent := seedAgentRow(t, seed.db, "a-page", ws, "crew-lookout", "Lead", "lead-pages", "LEAD")
			execOrFatal(t, seed.db, `UPDATE crews SET autonomy_level='full' WHERE id='crew-lookout'`)
			pagesCreate(t, seed, ws, owner, "source")
			bundle, _ := pagesExport(t, seed, ws, owner, "source")
			setPageCap(t, seed, limit)
			fillPages(t, seed, ws, owner, limit-1)

			clock := &meetingClock{met: make(chan struct{})}
			h := NewPageHandler(seed.db, nil, newTestLogger()).SetClockForTesting(clock)
			h.SetPolicyResolver(policy.NewResolver(seed.db))
			create := func(n int) *httptest.ResponseRecorder {
				slug := fmt.Sprintf("racer-%d", n)
				w := httptest.NewRecorder()
				switch path {
				case "page":
					h.Create(w, pagesRequest(t, "POST", "/api/v1/pages", ws, owner, "OWNER", pagesSpecBody(slug)))
				case "agent":
					body := fmt.Sprintf(`{"workspace_id":%q,"crew_id":"crew-lookout","agent_id":%q,"name":%q,"panels":[{"id":"p1","schema":"status.v1","owner":"crew/lookout","producer":"agent/lead-pages","sla_seconds":30,"span":4}]}`, ws, agent, slug)
					h.InternalSave(w, hostCall(httptest.NewRequest("POST", "/api/v1/internal/pages/save", bytes.NewBufferString(body))))
				case "import":
					w = pagesImport(t, h, ws, owner, bundle, slug, nil)
				}
				return w
			}
			var answers [2]*httptest.ResponseRecorder
			var wg sync.WaitGroup
			for i := range answers {
				wg.Add(1)
				go func() { defer wg.Done(); answers[i] = create(i) }()
			}
			wg.Wait()

			select {
			case <-clock.met:
			default:
				t.Fatalf("the requests did not meet: %d %s, %d %s", answers[0].Code, answers[0].Body, answers[1].Code, answers[1].Body)
			}
			if n := pagesCountIn(t, seed, `SELECT COUNT(*) FROM pages WHERE workspace_id=?`, ws); n != limit {
				t.Errorf("the workspace holds %d pages, the limit is %d", n, limit)
			}
			made, refused := answers[0], answers[1]
			if made.Code != http.StatusCreated {
				made, refused = refused, made
			}
			if made.Code != http.StatusCreated {
				t.Fatalf("nothing was made: %d %s", made.Code, made.Body)
			}
			wantCapRefusal(t, refused, limit)
		})
	}
}
