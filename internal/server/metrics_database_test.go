package server

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
)

// databaseMetricValue returns the value of the one series whose name matches and whose
// labels include every given pair.
func databaseMetricValue(t *testing.T, body, name string, labels ...string) float64 {
	t.Helper()
	var found []string
lines:
	for line := range strings.Lines(body) {
		if !strings.HasPrefix(line, name+"{") {
			continue
		}
		for _, label := range labels {
			if !strings.Contains(line, label) {
				continue lines
			}
		}
		found = append(found, strings.TrimSpace(line))
	}
	if len(found) != 1 {
		t.Fatalf("%s %v matched %d series: %v", name, labels, len(found), found)
	}
	v, err := strconv.ParseFloat(found[0][strings.LastIndexByte(found[0], ' ')+1:], 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestHandleMetrics_DatabaseSeries(t *testing.T) {
	s := newTestServerWithDeps(t)
	// The router looks for pending provider sign-ins once, off the request path.
	// On a slow machine that query took a connection while this test counted
	// them. Shutdown waits for it, and nothing else uses the pool after that.
	s.apiRouter.Shutdown()
	// The test server's pool is not the daemon's, so it reports as "other".
	const handle = `handle="other"`
	var before strings.Builder
	s.collectDatabaseMetrics(&before, "h")

	s.db.SetMaxOpenConns(2)
	held, err := s.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Both connections are taken: the next caller has to queue and is counted
	// even though it gives up.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := s.db.PingContext(ctx); err == nil {
		t.Fatal("ping succeeded on an exhausted pool")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	body := scrapeMetrics(t, s)
	for _, want := range []struct {
		value float64
		name  string
		label string
	}{
		{1, "crewshipd_db_pool_connections", `state="in_use"`},
		{1, "crewshipd_db_pool_connections", `state="idle"`},
		{2, "crewshipd_db_pool_max_connections", ""},
		{1, "crewshipd_db_pool_waits_total", ""},
	} {
		if got := databaseMetricValue(t, body, want.name, want.label); got != want.value {
			t.Errorf("%s %s = %v, want %v", want.name, want.label, got, want.value)
		}
	}
	if got := databaseMetricValue(t, body, "crewshipd_db_pool_wait_seconds_total"); got <= 0 {
		t.Errorf("pool wait seconds = %v, want more than 0", got)
	}
	for _, name := range []string{"crewshipd_db_write_wait_seconds", "crewshipd_db_write_held_seconds"} {
		was, is := databaseMetricValue(t, before.String(), name+"_count", handle), databaseMetricValue(t, body, name+"_count", handle)
		if is < was+1 {
			t.Errorf("%s_count = %v, was %v: the transaction was not recorded", name, is, was)
		}
		if inf := databaseMetricValue(t, body, name+"_bucket", handle, `le="+Inf"`); inf != is {
			t.Errorf("%s: +Inf bucket %v differs from count %v", name, inf, is)
		}
	}
}

func TestHandleMetrics_DatabaseLabelsAreClosed(t *testing.T) {
	s := newTestServerWithDeps(t)
	var b strings.Builder
	s.collectDatabaseMetrics(&b, "h")

	allowed := map[string][]string{
		"hostname": {"h"},
		"state":    {"in_use", "idle"},
		"handle":   {database.HandleMain, database.HandleAcceptance, database.HandleBackground, database.HandleOther},
		"op":       database.SlowStatementOps(),
		"mode":     {"passive", "truncate"},
		"result":   {"ok", "busy", "error"},
		"le":       {"+Inf"},
	}
	for _, le := range database.DurationBuckets {
		allowed["le"] = append(allowed["le"], strconv.FormatFloat(le, 'f', -1, 64))
	}
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`(\w+)="([^"]*)"`).FindAllStringSubmatch(b.String(), -1) {
		ok := false
		for _, v := range allowed[m[1]] {
			ok = ok || v == m[2]
		}
		if !ok {
			t.Errorf("label %s=%q is outside the closed set", m[1], m[2])
		}
		seen[m[1]+"="+m[2]] = true
	}
	// Zero-filled: every value is present before anything has happened.
	for label, values := range allowed {
		for _, v := range values {
			if !seen[label+"="+v] {
				t.Errorf("label %s=%q is missing from the first scrape", label, v)
			}
		}
	}
}
