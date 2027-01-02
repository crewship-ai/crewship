package pipeline

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// The occurrences that came due while the server was down are counted in the
// schedule's own time zone. Counted in UTC, a daily 09:00 in Prague gained a
// second occurrence at 09:00 UTC: "all" ran twice, "skip" did not run at all
// and "once" reported a miss that never happened.
func TestPipelineScheduler_Catchup_CountsInTheScheduleTimezone(t *testing.T) {
	const daily = "0 9 * * *"
	cases := []struct {
		name, zone, cron string
		due, now         string // wall clock in zone
		want             int    // occurrences due by now, the first included
	}{
		{"30 min late", "UTC", daily, "2027-01-04 09:00", "2027-01-04 09:30", 1},
		{"30 min late", "Europe/Prague", daily, "2027-01-04 09:00", "2027-01-04 09:30", 1},
		{"30 min late", "America/New_York", daily, "2027-01-04 09:00", "2027-01-04 09:30", 1},
		{"90 min late", "UTC", daily, "2027-01-04 09:00", "2027-01-04 10:30", 1},
		{"90 min late", "Europe/Prague", daily, "2027-01-04 09:00", "2027-01-04 10:30", 1},
		{"90 min late", "America/New_York", daily, "2027-01-04 09:00", "2027-01-04 10:30", 1},
		{"down for days", "UTC", daily, "2027-01-04 09:00", "2027-01-07 10:30", 4},
		{"down for days", "Europe/Prague", daily, "2027-01-04 09:00", "2027-01-07 10:30", 4},
		{"down for days", "America/New_York", daily, "2027-01-04 09:00", "2027-01-07 08:30", 3},
		{"over the change to summer time", "Europe/Prague", daily, "2027-03-27 09:00", "2027-03-28 10:30", 2},
		{"over the change to winter time", "Europe/Prague", daily, "2027-10-30 09:00", "2027-10-31 10:30", 2},
		// The same as a server that never stopped: cron leaves out the hour that
		// does not exist and runs in both of the hours that come twice.
		{"the missing hour", "Europe/Prague", "30 2 * * *", "2027-03-27 02:30", "2027-03-28 10:00", 1},
		{"the repeated hour", "Europe/Prague", "30 2 * * *", "2027-10-30 02:30", "2027-10-31 10:00", 3},
		{"the missing hour", "America/New_York", "30 2 * * *", "2027-03-13 02:30", "2027-03-14 10:00", 1},
		{"the repeated hour", "America/New_York", "30 1 * * *", "2027-11-06 01:30", "2027-11-07 10:00", 3},
	}
	for _, tc := range cases {
		for _, policy := range []string{CatchupOnce, CatchupSkip, CatchupAll} {
			t.Run(tc.zone+"/"+tc.name+"/"+policy, func(t *testing.T) {
				loc, err := time.LoadLocation(tc.zone)
				if err != nil {
					t.Fatal(err)
				}
				due, now := wallClock(t, tc.due, loc), wallClock(t, tc.now, loc)
				runs, missed := tc.want, 0 // "all" runs every one
				if policy == CatchupOnce {
					runs, missed = 1, tc.want-1
				}
				if policy == CatchupSkip && tc.want > 1 {
					runs, missed = 0, tc.want
				}
				r := newPinningRig(t)
				got, events := fireInZone(t, r, tc.zone, tc.cron, policy, "", due, now)
				if n := goldenRunCount(t, r.db, "pipe_main"); n != runs || got.LastMissedCount != missed {
					t.Errorf("runs = %d, missed = %d, want %d and %d", n, got.LastMissedCount, runs, missed)
				}
				if wantEvents := min(tc.want-1, 1); len(events) != wantEvents {
					t.Errorf("missed-occurrence events = %d, want %d", len(events), wantEvents)
				}
				if got.NextRunAt == nil || !got.NextRunAt.After(now) {
					t.Errorf("next run = %v, want one after %v", got.NextRunAt, now)
				}
			})
		}
	}
}

// A wake-gated schedule counts its backlog by the same rule.
func TestPipelineScheduler_WakeGate_CountsInTheScheduleTimezone(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		t.Fatal(err)
	}
	r := newPinningRig(t)
	seedPipelineDef(t, r.db, "pipe_probe", "probe", transformPipelineDef("probe", "true"))
	due := wallClock(t, "2027-01-04 09:00", loc)
	got, events := fireInZone(t, r, "Europe/Prague", "0 9 * * *", CatchupOnce, "pipe_probe", due, due.Add(90*time.Minute))
	if n := goldenRunCount(t, r.db, "pipe_main"); n != 1 || got.LastMissedCount != 0 || len(events) != 0 {
		t.Errorf("runs = %d, missed = %d, events = %d, want 1, 0 and 0", n, got.LastMissedCount, len(events))
	}
}

// A zone this server does not know must not stop the schedule silently: it
// goes on in UTC and the log says so.
func TestPipelineScheduler_UnknownTimezone_FiresInUTCAndWarns(t *testing.T) {
	r := newPinningRig(t)
	var logs bytes.Buffer
	r.scheduler.logger = slog.New(slog.NewTextHandler(&logs, nil))
	due := time.Date(2027, 1, 4, 9, 0, 0, 0, time.UTC)
	got, _ := fireInZone(t, r, "Europe/Nowhere", "0 9 * * *", CatchupAll, "", due, due.Add(90*time.Minute))
	if n := goldenRunCount(t, r.db, "pipe_main"); n != 1 || !got.Enabled {
		t.Errorf("runs = %d, enabled = %v, want 1 and true", n, got.Enabled)
	}
	if got.NextRunAt == nil || !got.NextRunAt.Equal(due.AddDate(0, 0, 1)) {
		t.Errorf("next run = %v, want the next 09:00 UTC", got.NextRunAt)
	}
	if !strings.Contains(logs.String(), "unknown timezone") || !strings.Contains(logs.String(), "Europe/Nowhere") {
		t.Errorf("the log does not name the unknown timezone:\n%s", logs.String())
	}
}

func wallClock(t *testing.T, value string, loc *time.Location) time.Time {
	t.Helper()
	at, err := time.ParseInLocation("2006-01-02 15:04", value, loc)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// fireInZone fires one schedule that was due at `due`, with the clock at `now`.
func fireInZone(t *testing.T, r *pinningRig, zone, cronExpr, policy, wakePipeline string, due, now time.Time) (*Schedule, []string) {
	t.Helper()
	ctx := context.Background()
	seedPipelineDef(t, r.db, "pipe_main", "main", transformPipelineDef("main", "ran"))
	saved, err := r.store.Save(ctx, SaveScheduleInput{
		WorkspaceID: "ws_test", Name: "zoned", TargetPipelineID: "pipe_main", CronExpr: cronExpr,
		Timezone: "UTC", CatchupPolicy: policy, WakePipelineID: wakePipeline, Enabled: true,
	})
	if err != nil {
		t.Fatalf("save schedule: %v", err)
	}
	emitter := &captureEmitter{}
	r.scheduler.SetEmitter(emitter)
	r.pinClock(now)
	sched, err := r.store.GetByID(ctx, saved.ID)
	if err != nil {
		t.Fatalf("get schedule: %v", err)
	}
	dueUTC := due.UTC() // as the database returns it
	sched.NextRunAt, sched.Timezone = &dueUTC, zone
	r.scheduler.fireOne(ctx, sched)
	after, err := r.store.GetByID(ctx, saved.ID)
	if err != nil {
		t.Fatalf("reload schedule: %v", err)
	}
	var events []string
	for _, e := range missedEvents(emitter) {
		events = append(events, e.Summary)
	}
	return after, events
}
