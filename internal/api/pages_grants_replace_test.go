package api

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"
)

func TestPageGrantReplaceAtomic(t *testing.T) {
	f := newPageGrantAuditFixture(t)
	f.seed(t, "write", "comment", "produce")
	change := func(levels string) int {
		rr := pagesGrantCall(t, f.h, "PUT", "/api/v1/pages/fleet-201/grants", f.ws, f.actor, "OWNER", "fleet-201", `{"subject_type":"crew","subject":"engine","level":"read","replace_levels":`+levels+`}`)
		if rr.Code == 200 {
			var out pageGrantsWire
			if json.Unmarshal(rr.Body.Bytes(), &out) != nil || len(out.Grants) != 2 {
				t.Fatalf("unexpected response %s", rr.Body)
			}
			for _, g := range out.Grants {
				if !g.Live || g.Level != "read" && g.Level != "produce" {
					t.Fatalf("unexpected grant %v", g)
				}
			}
		}
		return rr.Code
	}
	for _, invalid := range []string{"null", "[]", `["write","write"]`, `["produce"]`, `["propose"]`} {
		if got := change(invalid); got != 400 {
			t.Fatalf("invalid set %s: %d", invalid, got)
		}
	}
	if got := change(`["write"]`); got != 409 {
		t.Fatalf("stale set: %d", got)
	}
	const want = `["write","comment"]`
	mustExec(t, f.h.db, `CREATE TRIGGER fail_replace BEFORE INSERT ON journal_entries BEGIN SELECT RAISE(ABORT,'audit failure'); END`)
	if got := change(want); got != 500 {
		t.Fatalf("audit rollback: %d", got)
	}
	mustExec(t, f.h.db, "DROP TRIGGER fail_replace")
	if f.published.Load() != 0 || f.count(t, "page_grants", "level IN ('produce','comment','write')") != 3 || f.count(t, "page_grants", "level='read'") != 0 {
		t.Fatal("failed change had side effects")
	}
	for range 2 {
		if got := change(want); got != 200 {
			t.Fatalf("replace or retry: %d", got)
		}
	}
	if f.published.Load() != 1 || f.count(t, "journal_entries", `entry_type='page.grant_added' AND json_extract(payload,'$.grant.level')='read' AND json_extract(payload,'$.previous_grants[0].level')='comment' AND json_extract(payload,'$.previous_grants[1].level')='write'`) != 1 {
		t.Fatal("expected one replacement receipt")
	}
	f.chain(t)
}

func TestPageGrantReplaceConcurrent(t *testing.T) {
	f := newPageGrantAuditFixture(t)
	f.seed(t, "write")
	start := make(chan struct{})
	result := make(chan int, 2)
	for _, level := range []string{"read", "comment"} {
		go func() {
			<-start
			rr := pagesGrantCall(t, f.h, "PUT", "/api/v1/pages/fleet-201/grants", f.ws, f.actor, "OWNER", "fleet-201", fmt.Sprintf(`{"subject_type":"crew","subject":"engine","level":%q,"replace_levels":["write"]}`, level))
			result <- rr.Code
		}()
	}
	close(start)
	codes := []int{<-result, <-result}
	slices.Sort(codes)
	if !slices.Equal(codes, []int{200, 409}) || f.published.Load() != 1 || f.count(t, "page_grants", "level IN ('read','comment')") != 1 || f.count(t, "page_grants", "level='write'") != 0 {
		t.Fatalf("concurrent change: %v", codes)
	}
	f.chain(t)
}

func TestPageGrantExpectedLevels(t *testing.T) {
	f := newPageGrantAuditFixture(t)
	f.seed(t, "produce")
	put := func(want string, code int) {
		rr := pagesGrantCall(t, f.h, "PUT", "/api/v1/pages/fleet-201/grants", f.ws, f.actor, "OWNER", "fleet-201", `{"subject_type":"crew","subject":"engine","level":"write","expected_levels":`+want+`}`)
		if rr.Code != code {
			t.Fatalf("%s: %d %s", want, rr.Code, rr.Body)
		}
	}
	put("null", 400)
	put(`["read"]`, 409)
	put("[]", 200)
	put("[]", 409)
	put(`["read"]`, 409)
	if f.published.Load() != 1 || f.count(t, "page_grants", "level IN ('produce','write')") != 2 {
		t.Fatal("unexpected grants or events")
	}
}

func TestPageGrantExpectedLevelsAdditive(t *testing.T) {
	f := newPageGrantAuditFixture(t)
	f.seed(t, "read", "produce")
	rr := pagesGrantCall(t, f.h, "PUT", "/api/v1/pages/fleet-201/grants", f.ws, f.actor, "OWNER", "fleet-201", `{"subject_type":"crew","subject":"engine","level":"write","expected_levels":["read"]}`)
	if rr.Code != 200 || f.count(t, "page_grants", "level IN ('produce','write','read')") != 3 {
		t.Fatalf("expected additive grant: %d %s", rr.Code, rr.Body)
	}
}
