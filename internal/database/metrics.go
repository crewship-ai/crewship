package database

// Process-local timings of the SQLite handles Open returns, rendered on
// /metrics by internal/server. Every label comes from a closed set declared
// here. SQL text, arguments and identifiers are never stored or logged.

import (
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// slowStatementThreshold is the duration from which a statement is counted and
// logged as slow. A query lasts until its rows are closed.
const slowStatementThreshold = 100 * time.Millisecond

// slowLogInterval bounds the log to one slow-statement line per handle in this
// period; the counter still sees every one.
const slowLogInterval = time.Second

// Handle label values.
const (
	// HandleMain is the daemon's pool, opened with WithManagedWAL.
	HandleMain = "main"
	// HandleAcceptance is a handle opened with WithSharedCheckpointer, whose
	// only users are the work acceptors.
	HandleAcceptance = "acceptance"
	// HandleBackground is the one-connection handle OpenBackgroundWriter
	// returns: conversation writes and their notification projection.
	HandleBackground = "background"
	// HandleOther is everything else: offline commands, restore drills, tests.
	HandleOther = "other"
)

// slowOps is the closed set of statement kinds. The last one is the fallback.
var slowOps = [...]string{"select", "with", "insert", "update", "delete", "pragma", "commit", "other"}

// DurationBuckets are the histogram upper bounds in seconds. 30 s is the
// default busy_timeout, so a wait above it means a refused writer.
var DurationBuckets = [...]float64{0.001, 0.005, 0.025, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

type durationHistogram struct {
	buckets [len(DurationBuckets) + 1]atomic.Uint64
	nanos   atomic.Int64
}

func (h *durationHistogram) observe(d time.Duration) {
	i, s := 0, d.Seconds()
	for i < len(DurationBuckets) && s > DurationBuckets[i] {
		i++
	}
	h.buckets[i].Add(1)
	h.nanos.Add(int64(d))
}

// DurationHistogram lets another package record durations on the same buckets
// as the database series, so internal/server renders them the same way. The
// zero value is ready; it is safe for concurrent use.
type DurationHistogram struct{ h durationHistogram }

// Observe records one duration.
func (d *DurationHistogram) Observe(took time.Duration) { d.h.observe(took) }

// Snapshot returns the histogram in Prometheus form.
func (d *DurationHistogram) Snapshot() HistogramSnapshot { return d.h.snapshot() }

// HistogramSnapshot is a histogram in Prometheus form: Cumulative[i] counts the
// observations at or below DurationBuckets[i].
type HistogramSnapshot struct {
	Cumulative [len(DurationBuckets)]uint64
	Count      uint64
	Seconds    float64
}

func (h *durationHistogram) snapshot() HistogramSnapshot {
	var s HistogramSnapshot
	for i := range h.buckets {
		s.Count += h.buckets[i].Load()
		if i < len(s.Cumulative) {
			s.Cumulative[i] = s.Count
		}
	}
	s.Seconds = time.Duration(h.nanos.Load()).Seconds()
	return s
}

// handleMetrics collects for every handle sharing one label.
type handleMetrics struct {
	name string
	// log is off for HandleOther: an offline command must not gain log lines
	// on its terminal.
	log       bool
	threshold time.Duration

	writeWait durationHistogram
	writeHeld durationHistogram
	slow      [len(slowOps)]atomic.Uint64

	lastLog    atomic.Int64
	suppressed atomic.Int64
}

func newHandleMetrics(name string, log bool) *handleMetrics {
	m := &handleMetrics{name: name, log: log, threshold: slowStatementThreshold}
	m.lastLog.Store(-int64(slowLogInterval))
	return m
}

var (
	mainMetrics       = newHandleMetrics(HandleMain, true)
	acceptanceMetrics = newHandleMetrics(HandleAcceptance, true)
	backgroundMetrics = newHandleMetrics(HandleBackground, true)
	otherMetrics      = newHandleMetrics(HandleOther, false)
)

// HandleSnapshot is what the handles sharing one label have recorded.
type HandleSnapshot struct {
	Handle string
	// WriteWait is the time spent in BEGIN taking the writer lock, refused
	// attempts included. Waiting for a pooled connection is not part of it.
	WriteWait HistogramSnapshot
	// WriteHeld runs from a successful BEGIN to the end of COMMIT or ROLLBACK.
	WriteHeld HistogramSnapshot
	// Slow counts statements over the threshold by kind, zero-filled.
	Slow map[string]uint64
}

func (m *handleMetrics) snapshot() HandleSnapshot {
	s := HandleSnapshot{
		Handle:    m.name,
		WriteWait: m.writeWait.snapshot(),
		WriteHeld: m.writeHeld.snapshot(),
		Slow:      make(map[string]uint64, len(slowOps)),
	}
	for i, op := range slowOps {
		s.Slow[op] = m.slow[i].Load()
	}
	return s
}

// HandleMetrics returns one snapshot per handle label, always in the same order.
func HandleMetrics() []HandleSnapshot {
	return []HandleSnapshot{mainMetrics.snapshot(), acceptanceMetrics.snapshot(), backgroundMetrics.snapshot(), otherMetrics.snapshot()}
}

// SlowStatementOps lists the statement kinds in exposition order.
func SlowStatementOps() []string { return slowOps[:] }

// checkpointMetrics collects for one checkpoint mode.
type checkpointMetrics struct {
	ok, busy, failed atomic.Uint64
	duration         durationHistogram
}

var passiveMetrics, truncateMetrics checkpointMetrics

func checkpointMetricsFor(mode CheckpointMode) *checkpointMetrics {
	if mode == CheckpointTruncate {
		return &truncateMetrics
	}
	return &passiveMetrics
}

func (m *checkpointMetrics) record(res CheckpointResult) {
	if res.Busy {
		m.busy.Add(1)
	} else {
		m.ok.Add(1)
	}
	m.duration.observe(res.Duration)
}

// CheckpointSnapshot is what Checkpoint has recorded for one mode. Failed
// calls have no duration.
type CheckpointSnapshot struct {
	Mode             CheckpointMode
	OK, Busy, Failed uint64
	Duration         HistogramSnapshot
}

// CheckpointMetrics returns one snapshot per mode, always in the same order.
func CheckpointMetrics() []CheckpointSnapshot {
	out := make([]CheckpointSnapshot, 0, 2)
	for _, mode := range []CheckpointMode{CheckpointPassive, CheckpointTruncate} {
		m := checkpointMetricsFor(mode)
		out = append(out, CheckpointSnapshot{
			Mode: mode, OK: m.ok.Load(), Busy: m.busy.Load(), Failed: m.failed.Load(),
			Duration: m.duration.snapshot(),
		})
	}
	return out
}

var processStart = time.Now()

// monotonic reads only the monotonic clock, about half the cost of time.Now.
func monotonic() time.Duration { return time.Since(processStart) }

// statement records one finished statement. caller may be empty, in which case
// it is resolved from the current stack.
func (m *handleMetrics) statement(query string, took time.Duration, caller string) {
	if took < m.threshold {
		return
	}
	op := slowOpIndex(query)
	m.slow[op].Add(1)
	if !m.log {
		return
	}
	now, last := int64(monotonic()), m.lastLog.Load()
	if now-last < int64(slowLogInterval) || !m.lastLog.CompareAndSwap(last, now) {
		m.suppressed.Add(1)
		return
	}
	if caller == "" {
		caller = statementCaller()
	}
	slog.Info("slow database statement",
		"handle", m.name, "op", slowOps[op], "duration_ms", took.Milliseconds(),
		"caller", caller, "suppressed", m.suppressed.Swap(0))
}

func slowOpIndex(query string) int {
	query = strings.TrimSpace(query)
	end := 0
	for end < len(query) && (query[end]|0x20) >= 'a' && (query[end]|0x20) <= 'z' {
		end++
	}
	for i, op := range slowOps {
		if strings.EqualFold(query[:end], op) {
			return i
		}
	}
	return len(slowOps) - 1
}

const modulePrefix = "github.com/crewship-ai/crewship/"

// statementCaller names the code that issued the statement, which identifies it
// without repeating any of its text.
func statementCaller() string {
	var pcs [32]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		f, more := frames.Next()
		if name := strings.TrimPrefix(f.Function, modulePrefix); name != "" && !isPlumbingFrame(name) {
			return name + ":" + strconv.Itoa(f.Line)
		}
		if !more {
			return "unknown"
		}
	}
}

func isPlumbingFrame(function string) bool {
	for _, prefix := range []string{
		"database/sql.", "runtime.",
		"internal/database.(*handleMetrics)", "internal/database.(*instrumented",
		"internal/database.WithTx",
	} {
		if strings.HasPrefix(function, prefix) {
			return true
		}
	}
	return false
}
