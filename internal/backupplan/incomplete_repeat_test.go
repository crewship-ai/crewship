package backupplan

import (
	"context"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/notify"
	"github.com/crewship-ai/crewship/internal/testutil"
)

type countingAlerter struct{ raised, resolved, unchanged int }

func (c *countingAlerter) Raised(context.Context, *Incident, bool, string) { c.raised++ }
func (c *countingAlerter) Unchanged(context.Context, *Incident)            { c.unchanged++ }
func (c *countingAlerter) Resolved(context.Context, *Incident)             { c.resolved++ }

// Night after night with the same gaps is one incident and one message. A
// different gap, or the same one after a complete night, is told again.
func TestSameGapsEveryNightAlertOnce(t *testing.T) {
	db := testutil.MigratedSQLDB(t)
	al := &countingAlerter{}
	s := New(db, slog.Default())
	s.Alerts = al
	at := time.Now().UTC().Add(-240 * time.Hour)
	gap := func(d string) []backup.IncompleteItem {
		return []backup.IncompleteItem{{Kind: backup.IncompleteContainerMissing, Count: 1, Detail: d}}
	}
	for i, n := range []struct {
		name   string
		gaps   []backup.IncompleteItem
		raised int
	}{
		{"first night", gap("a"), 1},
		{"same gap", gap("a"), 1},
		{"same gap again", gap("a"), 1},
		{"another crew", gap("b"), 2},
		{"two gaps", append(gap("b"), gap("a")...), 3},
		{"the same two in another order", append(gap("a"), gap("b")...), 3},
		{"complete", nil, 3},
		{"the gap is back", gap("b"), 4},
	} {
		at = at.Add(24 * time.Hour)
		end := at.Add(time.Minute)
		r := &Run{ID: newID("brn_"), PlanID: "nightly", Trigger: TriggerSchedule, Scope: ScopeInstance, Status: StatusDone, StartedAt: at, DueAt: &at, EndedAt: &end, Incomplete: n.gaps}
		if n.gaps != nil {
			r.Status = StatusIncomplete
		}
		if _, err := insertRun(t.Context(), db, r); err != nil {
			t.Fatal(err)
		}
		if err := finishRun(t.Context(), db, r); err != nil {
			t.Fatal(err)
		}
		s.afterRun(t.Context(), r, nil)
		if al.raised != n.raised {
			t.Errorf("night %d (%s): %d messages, want %d", i, n.name, al.raised, n.raised)
		}
	}
	if al.unchanged != 3 {
		t.Errorf("%d silent repeats, want 3", al.unchanged)
	}
	if al.resolved != 1 {
		t.Errorf("resolved %d times, want 1", al.resolved)
	}
}

// A message counts as told only once it was delivered: a channel whose last
// one failed, and one that joined the route later, hear about the same gap.
func TestUnchangedReachesOnlyChannelsThatWereNotTold(t *testing.T) {
	r := newAlertRig(t, true)
	r.route(r.channel.ID)
	night := func(send func(*Incident)) {
		t.Helper()
		r.clock.Add(24 * time.Hour)
		inc, _ := r.raise(IncidentIncomplete, "gap", true)
		send(inc)
		r.alerter.wg.Wait()
	}
	posts := func(want int, when string) {
		t.Helper()
		if got := len(r.hook.titles()); got != want {
			t.Fatalf("%s: %d messages arrived, want %d", when, got, want)
		}
	}
	same := func(inc *Incident) { r.alerter.Unchanged(t.Context(), inc) }
	night(func(inc *Incident) { r.alerter.Raised(t.Context(), inc, true) })
	posts(1, "first night")
	night(same)
	posts(1, "same gap, delivered before")
	if _, err := r.db.Exec(`UPDATE notification_deliveries SET status = 'failed'`); err != nil {
		t.Fatal(err)
	}
	night(same)
	posts(2, "the last message had failed")
	night(same)
	posts(2, "delivered now")
	late := newAlertHook(t)
	ch, err := notify.NewChannelStore(r.db).Create(t.Context(), notify.ChannelInput{WorkspaceID: "ws_a", Type: notify.ChannelWebhook, URL: late.URL})
	if err != nil {
		t.Fatal(err)
	}
	r.route(r.channel.ID, ch.ID)
	night(same)
	posts(2, "the first channel stays quiet")
	if got := len(late.titles()); got != 1 {
		t.Fatalf("the channel added later got %d messages, want 1", got)
	}
	var count int
	if err := r.db.QueryRow(`SELECT count FROM backup_incidents WHERE kind = ?`, IncidentIncomplete).Scan(&count); err != nil || count != 5 {
		t.Fatalf("the incident counts %d nights (%v), want 5", count, err)
	}
}

func TestGapSetIgnoresOnlyTheNumberOfLinksAndExecutables(t *testing.T) {
	item := func(kind, ws, detail string, n int) backup.IncompleteItem {
		return backup.IncompleteItem{Kind: kind, Workspace: ws, Detail: detail, Count: n}
	}
	for _, tc := range []struct {
		name          string
		before, after []backup.IncompleteItem
		same          bool
	}{
		{"more links", []backup.IncompleteItem{item(backup.IncompleteLinkSkipped, "", "1 link, e.g. a", 1)}, []backup.IncompleteItem{item(backup.IncompleteLinkSkipped, "", "7 links, e.g. b", 7)}, true},
		{"fewer executables", []backup.IncompleteItem{item(backup.IncompleteModeLost, "", "9 files", 9)}, []backup.IncompleteItem{item(backup.IncompleteModeLost, "", "2 files", 2)}, true},
		{"links of another workspace", []backup.IncompleteItem{item(backup.IncompleteLinkSkipped, "a", "x", 1)}, []backup.IncompleteItem{item(backup.IncompleteLinkSkipped, "b", "x", 1)}, false},
		{"executables on top of links", []backup.IncompleteItem{item(backup.IncompleteLinkSkipped, "", "x", 1)}, []backup.IncompleteItem{item(backup.IncompleteLinkSkipped, "", "x", 1), item(backup.IncompleteModeLost, "", "y", 1)}, false},
		{"more attachments missing", []backup.IncompleteItem{item(backup.IncompleteAttachmentMissing, "a", "missing", 1)}, []backup.IncompleteItem{item(backup.IncompleteAttachmentMissing, "a", "missing", 2)}, false},
		{"more memory missing", []backup.IncompleteItem{item(backup.IncompleteMemoryBlobMissing, "a", "missing", 1)}, []backup.IncompleteItem{item(backup.IncompleteMemoryBlobMissing, "a", "missing", 2)}, false},
		{"another crew", []backup.IncompleteItem{item(backup.IncompleteContainerMissing, "a", "crew one", 1)}, []backup.IncompleteItem{item(backup.IncompleteContainerMissing, "a", "crew two", 1)}, false},
	} {
		if got := reflect.DeepEqual(gapSet(tc.before), gapSet(tc.after)); got != tc.same {
			t.Errorf("%s: same = %v, want %v", tc.name, got, tc.same)
		}
	}
}
