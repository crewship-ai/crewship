package server

// SQLite runtime signals: is a slow request waiting for a pooled connection,
// for the single writer, or for a checkpoint? The values come from
// sql.DBStats and from internal/database's process counters, so rendering them
// runs no query. Every label is from a closed set; none carries SQL or an id.

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/database"
)

func (s *Server) collectDatabaseMetrics(b *strings.Builder, hostname string) {
	var pool sql.DBStats
	if s.db != nil {
		pool = s.db.Stats()
	}
	writePromMetric(b, "crewshipd_db_pool_connections",
		"Connections of the main database pool by state", "gauge", hostname, []promSample{
			{labels: map[string]string{"state": "in_use"}, value: float64(pool.InUse)},
			{labels: map[string]string{"state": "idle"}, value: float64(pool.Idle)},
		})
	writePromMetric(b, "crewshipd_db_pool_max_connections",
		"Connection limit of the main database pool", "gauge", hostname,
		[]promSample{{value: float64(pool.MaxOpenConnections)}})
	writePromMetric(b, "crewshipd_db_pool_waits_total",
		"Times a caller had to wait for a connection of the main database pool", "counter", hostname,
		[]promSample{{value: float64(pool.WaitCount)}})
	writePromMetric(b, "crewshipd_db_pool_wait_seconds_total",
		"Total time callers waited for a connection of the main database pool", "counter", hostname,
		[]promSample{{value: pool.WaitDuration.Seconds()}})

	var waits, holds []promHistogram
	var slow []promSample
	for _, h := range database.HandleMetrics() {
		waits = append(waits, promHistogram{"handle", h.Handle, h.WriteWait})
		holds = append(holds, promHistogram{"handle", h.Handle, h.WriteHeld})
		for _, op := range database.SlowStatementOps() {
			slow = append(slow, promSample{
				labels: map[string]string{"handle": h.Handle, "op": op}, value: float64(h.Slow[op]),
			})
		}
	}
	writePromHistogram(b, "crewshipd_db_write_wait_seconds",
		"Time an explicit write transaction waited to begin, refused attempts included, pool wait excluded", hostname, waits)
	writePromHistogram(b, "crewshipd_db_write_held_seconds",
		"Time an explicit write transaction held the writer, from begin to the end of commit or rollback", hostname, holds)
	writePromMetric(b, "crewshipd_db_slow_statements_total",
		"Statements that took at least 100 ms; a query lasts until its rows are closed", "counter", hostname, slow)

	var runs []promSample
	var durations []promHistogram
	for _, c := range database.CheckpointMetrics() {
		mode := strings.ToLower(string(c.Mode))
		for _, r := range []struct {
			result string
			n      uint64
		}{{"ok", c.OK}, {"busy", c.Busy}, {"error", c.Failed}} {
			runs = append(runs, promSample{
				labels: map[string]string{"mode": mode, "result": r.result}, value: float64(r.n),
			})
		}
		durations = append(durations, promHistogram{"mode", mode, c.Duration})
	}
	writePromMetric(b, "crewshipd_db_checkpoints_total",
		"WAL checkpoints run by the background checkpointer", "counter", hostname, runs)
	writePromHistogram(b, "crewshipd_db_checkpoint_seconds",
		"Duration of WAL checkpoints that returned a result, busy ones included", hostname, durations)
}

// promHistogram is one histogram series, told apart by a single label.
type promHistogram struct {
	label, value string
	database.HistogramSnapshot
}

func writePromHistogram(b *strings.Builder, name, help, hostname string, series []promHistogram) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	for _, s := range series {
		labels := fmt.Sprintf("%s=%q,hostname=%q", s.label, s.value, hostname)
		for i, le := range database.DurationBuckets {
			fmt.Fprintf(b, "%s_bucket{%s,le=%q} %d\n", name, labels, strconv.FormatFloat(le, 'f', -1, 64), s.Cumulative[i])
		}
		fmt.Fprintf(b, "%s_bucket{%s,le=\"+Inf\"} %d\n", name, labels, s.Count)
		fmt.Fprintf(b, "%s_sum{%s} %s\n", name, labels, formatPromValue(s.Seconds))
		fmt.Fprintf(b, "%s_count{%s} %d\n", name, labels, s.Count)
	}
}
