package sidecar

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/mcpauditspool"
)

// MCP gateway audit (D8): two-phase, write-ahead, fail-closed.
//
//   - Intent is recorded before a tool call leaves the sidecar. It is appended
//     to a JSONL spool in the sidecar's private state dir (fsync) and queued
//     for delivery. If the spool cannot be written, or the in-memory backlog
//     stays full for mcpAuditEnqueueWait, Intent fails and the call is refused.
//   - Result (and denials) are recorded the same way but never refuse: the
//     call already happened, so losing nothing matters more than the bound.
//   - One worker delivers records in order to crewshipd with retry; each
//     delivered record gets an ack line in the spool. A restarted sidecar
//     replays the records without an ack, and crewshipd deduplicates by
//     event_id + phase, so a record is stored exactly once.
//
// The spool lives next to the run journal (CREWSHIP_SIDECAR_STATE_DIR,
// default /tmp/crewship-sidecar-state, 0700 owned by the sidecar UID). /tmp is
// a tmpfs, so the spool survives a sidecar restart but not a container stop.
// The container's PID 1 does not forward SIGTERM to the sidecar, so a stop
// gives the sidecar no chance to flush; instead crewshipd reads the pending
// records out of the running container before it stops or removes it
// (provider docker drainGatewayAudit, api IngestMCPGatewayAuditSpool). A
// sidecar stopped on its own (SIGTERM, Close) keeps delivering until the queue
// is empty or a delivery fails; what is left stays in the spool.
//
// Bounds (one agent must not be able to grow the queue without limit or block
// another agent's allowed calls):
//
//   - Refusals (Deny) are aggregated: per agent × run × server × error code,
//     the first refusal in a window is queued at once and the repeats within
//     the window only bump a counter, queued as one summary record with
//     count=N when the window ends. An agent gets at most
//     mcpAuditMaxDenialKeysPerAgent distinct keys per window; further keys
//     (an agent cycling server ids) fold into one overflow bucket. While the
//     agent is over its quota, refusals are only counted, never queued.
//   - Intent (the gate of an allowed call) waits for room both in the agent's
//     own quota (mcpAuditMaxPendingPerAgent records of any phase) and in the
//     global backlog (mcpAuditMaxPending), and refuses the call when none
//     appears in time. Since one agent can hold at most its quota plus its
//     bounded refusal summaries, it cannot fill the global backlog alone.
//   - Results are never refused (the call already happened); each follows an
//     admitted intent, so they are bounded by the quota too.
//   - Every record is clamped (bounded) so it always fits crewshipd's
//     per-record limit (mcpauditspool.MaxRecordBytes).
//   - Intent also waits while the pending records take mcpAuditMaxLiveBytes
//     of spool, and the spool is compacted to the pending records whenever
//     the delivered records and acks in it outweigh the pending ones (and
//     mcpAuditSpoolCompactMinBytes). Results follow admitted intents, so the
//     pending bytes stay within about twice the limit and the file within
//     about four times it, below the drain's mcpauditspool.MaxSpoolBytes.
//     Without the compaction the spool only shrank when the queue emptied,
//     and a queue that never empties (sustained calls, crewshipd slow) grew
//     it past what the drain reads, so a stop lost the records.

const (
	mcpAuditEnqueueWait           = 100 * time.Millisecond
	mcpAuditMaxPending            = 10000
	mcpAuditMaxPendingPerAgent    = 1000
	mcpAuditMaxRetry              = 30 * time.Second
	mcpAuditDenialWindow          = time.Minute
	mcpAuditMaxDenialKeysPerAgent = 16
	// mcpAuditMaxFieldLen clamps every string field of a record; the tool
	// name and server id are validated to mcpMaxToolNameLen and
	// mcpMaxServerIDLen before that.
	mcpAuditMaxFieldLen = 256
	// mcpAuditMaxLiveBytes bounds the spool bytes of pending records for
	// Intent; see the bounds above.
	mcpAuditMaxLiveBytes = mcpauditspool.MaxSpoolBytes / 5
	// mcpAuditSpoolCompactMinBytes is the smallest spool worth compacting.
	mcpAuditSpoolCompactMinBytes = 1 << 20
)

var (
	errMCPAuditFull        = errors.New("audit_queue_full")
	errMCPAuditUnavailable = errors.New("audit_spool_unavailable")
)

// mcpAuditRecord is one audit line. It never carries tool arguments, results,
// upstream error text or credential values.
type mcpAuditRecord struct {
	EventID      string    `json:"event_id"`
	Phase        string    `json:"phase"` // intent | result
	WorkspaceID  string    `json:"workspace_id"`
	CrewID       string    `json:"crew_id,omitempty"`
	AgentID      string    `json:"agent_id"`
	RunID        string    `json:"run_id"`
	ServerID     string    `json:"mcp_server_id"`
	ServerScope  string    `json:"mcp_server_scope,omitempty"`
	ServerName   string    `json:"mcp_server_name,omitempty"`
	ToolName     string    `json:"tool_name"`
	CredentialID string    `json:"credential_id,omitempty"`
	Revision     string    `json:"revision,omitempty"`
	Protocol     string    `json:"protocol,omitempty"`
	Status       string    `json:"status,omitempty"` // success | error | denied | timeout (result only)
	ErrorCode    string    `json:"error_code,omitempty"`
	DurationMS   int64     `json:"duration_ms,omitempty"`
	Count        int64     `json:"count,omitempty"` // refusals an aggregated denial stands for (0 = one)
	At           time.Time `json:"at"`
}

func (r mcpAuditRecord) key() string { return r.EventID + "/" + r.Phase }

// bounded clamps every string field so a record always fits crewshipd's
// per-record limit; a rejected record would be dropped for good.
func (r mcpAuditRecord) bounded() mcpAuditRecord {
	for _, f := range []*string{&r.EventID, &r.Phase, &r.WorkspaceID, &r.CrewID, &r.AgentID, &r.RunID,
		&r.ServerID, &r.ServerScope, &r.ServerName, &r.CredentialID, &r.Revision, &r.Protocol, &r.Status, &r.ErrorCode} {
		*f = truncateUTF8(*f, mcpAuditMaxFieldLen)
	}
	r.ToolName = auditToolName(r.ToolName)
	return r
}

// auditToolName is the tool name as audited: never empty (crewshipd requires
// one) and at most mcpMaxToolNameLen bytes.
func auditToolName(name string) string {
	if name == "" {
		return "(empty)"
	}
	return truncateUTF8(name, mcpMaxToolNameLen)
}

func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

type mcpAuditSpoolLine struct {
	Rec *mcpAuditRecord `json:"rec,omitempty"`
	Ack string          `json:"ack,omitempty"`
}

type mcpAuditor struct {
	ipc    *IPCConfig
	logger *slog.Logger

	maxPending         int
	maxPendingPerAgent int
	maxLiveBytes       int64
	compactMinBytes    int64
	denialWindow       time.Duration
	// retryBase is read by the worker goroutine; tests shorten it while the
	// worker runs, so it is atomic.
	retryBase atomic.Int64

	mu        sync.Mutex
	pending   []mcpAuditRecord
	pendingBy map[string]int // pending records per agent
	spool     *os.File
	spoolPath string
	failing   bool
	// spoolBytes is the spool file's size, liveBytes the part of it the
	// pending records take (compactLocked).
	spoolBytes int64
	liveBytes  int64

	denials    map[mcpDenialKey]*mcpDenialBucket
	flushTimer *time.Timer

	wake      chan struct{}
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func newEventID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// mcpAuditSpoolPath is shared with the reader that drains the spool before
// crewshipd stops the crew container (mcpauditspool.Path).
func mcpAuditSpoolPath(ipc *IPCConfig) string {
	crew := ""
	if ipc != nil {
		crew = ipc.CrewID
	}
	dir := os.Getenv(runStateDirEnv)
	if dir == "" {
		dir = defaultRunStateDir
	}
	return mcpauditspool.Path(dir, crew)
}

// newMCPAuditor opens (and replays) the spool and starts the delivery worker.
// A spool that cannot be opened leaves the auditor running but refusing every
// Intent: the gateway then fails closed.
func newMCPAuditor(ipc *IPCConfig, logger *slog.Logger) *mcpAuditor {
	if logger == nil {
		logger = slog.Default()
	}
	a := &mcpAuditor{
		ipc:                ipc,
		logger:             logger,
		maxPending:         mcpAuditMaxPending,
		maxPendingPerAgent: mcpAuditMaxPendingPerAgent,
		maxLiveBytes:       mcpAuditMaxLiveBytes,
		compactMinBytes:    mcpAuditSpoolCompactMinBytes,
		denialWindow:       mcpAuditDenialWindow,
		spoolPath:          mcpAuditSpoolPath(ipc),
		pendingBy:          map[string]int{},
		denials:            map[mcpDenialKey]*mcpDenialBucket{},
		wake:               make(chan struct{}, 1),
		stop:               make(chan struct{}),
		done:               make(chan struct{}),
	}
	a.retryBase.Store(int64(time.Second))
	if err := a.openSpool(); err != nil {
		logger.Error("MCP gateway audit spool unavailable; gateway calls will be refused", "path", a.spoolPath, "error", err)
	}
	// Read the replayed backlog before the worker starts: afterwards the
	// worker owns a.pending and only reads under a.mu are safe.
	replayed := len(a.pending) > 0
	go a.worker()
	if replayed {
		a.signal()
	}
	return a
}

func (a *mcpAuditor) openSpool() error {
	if err := os.MkdirAll(filepath.Dir(a.spoolPath), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(a.spoolPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_ = f.Chmod(0o600)
	// Replay: records without an ack are still owed to crewshipd. A torn
	// final line from a killed process is skipped.
	acked := map[string]bool{}
	var recs []mcpAuditRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var line mcpAuditSpoolLine
		if json.Unmarshal(sc.Bytes(), &line) != nil {
			continue
		}
		if line.Ack != "" {
			acked[line.Ack] = true
		} else if line.Rec != nil {
			recs = append(recs, *line.Rec)
		}
	}
	for _, r := range recs {
		if !acked[r.key()] {
			a.pending = append(a.pending, r)
			a.pendingBy[r.AgentID]++
		}
	}
	// Compact to exactly the pending records.
	if err := f.Truncate(0); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return err
	}
	buf := a.pendingLinesLocked()
	if _, err := f.Write(buf); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	a.spool = f
	a.compactedLocked(int64(len(buf)))
	return nil
}

// spoolLine is one spool line, newline included.
func spoolLine(line mcpAuditSpoolLine) ([]byte, error) {
	b, err := json.Marshal(line)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// recordLineBytes is the spool size of rec's line, for liveBytes.
func recordLineBytes(rec *mcpAuditRecord) int64 {
	b, _ := spoolLine(mcpAuditSpoolLine{Rec: rec})
	return int64(len(b))
}

// pendingLinesLocked is the spool content holding exactly the pending records.
func (a *mcpAuditor) pendingLinesLocked() []byte {
	var buf bytes.Buffer
	for i := range a.pending {
		b, _ := spoolLine(mcpAuditSpoolLine{Rec: &a.pending[i]})
		buf.Write(b)
	}
	return buf.Bytes()
}

// compactedLocked records a spool that now holds exactly the pending records.
func (a *mcpAuditor) compactedLocked(size int64) {
	a.spoolBytes, a.liveBytes = size, size
}

// compactLocked rewrites the spool to the pending records once the delivered
// records and acks in it take at least as many bytes as the pending ones and
// compactMinBytes, so the file stays within twice the larger of the two and
// each rewrite is paid for by as many bytes appended. The new file is written beside the spool, synced and renamed
// over it, so a sidecar killed mid-compaction leaves either spool intact,
// never a truncated one; the drain reads the path, so it sees one or the
// other. On failure the old file stays in use and only the next ack retries.
func (a *mcpAuditor) compactLocked() {
	if a.spool == nil || a.spoolBytes-a.liveBytes < max(a.compactMinBytes, a.liveBytes) {
		return
	}
	buf := a.pendingLinesLocked()
	tmp := a.spoolPath + ".compact"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		a.logger.Warn("MCP gateway audit spool compaction failed", "error", err)
		return
	}
	if _, err = f.Write(buf); err == nil {
		err = f.Sync()
	}
	if err == nil {
		err = os.Rename(tmp, a.spoolPath)
	}
	if err != nil {
		f.Close()
		_ = os.Remove(tmp)
		a.logger.Warn("MCP gateway audit spool compaction failed", "error", err)
		return
	}
	if d, derr := os.Open(filepath.Dir(a.spoolPath)); derr == nil {
		_ = d.Sync()
		d.Close()
	}
	_ = a.spool.Close()
	a.spool = f
	a.compactedLocked(int64(len(buf)))
}

// Pending reports the number of records not yet delivered.
func (a *mcpAuditor) Pending() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pending)
}

// Intent records the pre-call audit line. An error means the call must not
// proceed.
func (a *mcpAuditor) Intent(rec mcpAuditRecord) error {
	if a == nil {
		return errMCPAuditUnavailable
	}
	if rec.At.IsZero() {
		rec.At = time.Now().UTC()
	}
	rec = rec.bounded()
	deadline := time.Now().Add(mcpAuditEnqueueWait)
	a.mu.Lock()
	for len(a.pending) >= a.maxPending || a.pendingBy[rec.AgentID] >= a.maxPendingPerAgent || a.liveBytes >= a.maxLiveBytes {
		a.mu.Unlock()
		if !time.Now().Before(deadline) {
			return errMCPAuditFull
		}
		time.Sleep(5 * time.Millisecond)
		a.mu.Lock()
	}
	defer a.mu.Unlock()
	if a.spool == nil {
		return errMCPAuditUnavailable
	}
	if err := a.appendLocked(mcpAuditSpoolLine{Rec: &rec}); err != nil {
		return errMCPAuditUnavailable
	}
	a.pending = append(a.pending, rec)
	a.pendingBy[rec.AgentID]++
	a.liveBytes += recordLineBytes(&rec)
	a.signal()
	return nil
}

// Record queues a result or denial line. It never refuses; a spool failure is
// logged and the record is still delivered from memory.
func (a *mcpAuditor) Record(rec mcpAuditRecord) {
	if a == nil {
		return
	}
	if rec.EventID == "" {
		rec.EventID = newEventID()
	}
	if rec.At.IsZero() {
		rec.At = time.Now().UTC()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.queueLocked(rec)
}

// queueLocked spools and queues a record that is never refused.
func (a *mcpAuditor) queueLocked(rec mcpAuditRecord) {
	rec = rec.bounded()
	if a.spool == nil || a.appendLocked(mcpAuditSpoolLine{Rec: &rec}) != nil {
		a.logger.Warn("MCP gateway audit record not spooled; delivering from memory", "event_id", rec.EventID, "phase", rec.Phase)
	}
	a.pending = append(a.pending, rec)
	a.pendingBy[rec.AgentID]++
	a.liveBytes += recordLineBytes(&rec)
	a.signal()
}

// mcpDenialKey groups identical refusals. The tool name is deliberately not
// part of it: the agent chooses it freely.
type mcpDenialKey struct {
	agent, run, server, code string
}

type mcpDenialBucket struct {
	first      mcpAuditRecord
	start      time.Time
	unrecorded int64 // refusals counted but not yet queued
}

// Deny records a refused call (aggregated; see the bounds above). It never
// refuses and never blocks.
func (a *mcpAuditor) Deny(rec mcpAuditRecord) {
	if a == nil {
		return
	}
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	key := mcpDenialKey{rec.AgentID, rec.RunID, rec.ServerID, rec.ErrorCode}
	b := a.denials[key]
	if b == nil && a.denialKeysLocked(rec.AgentID) >= mcpAuditMaxDenialKeysPerAgent {
		key = mcpDenialKey{agent: rec.AgentID, run: rec.RunID, code: "*"}
		b = a.denials[key]
		rec.ErrorCode = "refusal_flood"
	}
	if b != nil && now.Sub(b.start) >= a.denialWindow {
		a.flushBucketLocked(key, b, now)
		b = a.denials[key] // kept only while the agent is over quota
	}
	if b == nil {
		b = &mcpDenialBucket{first: rec, start: now}
		a.denials[key] = b
		if a.pendingBy[rec.AgentID] < a.maxPendingPerAgent {
			rec.EventID, rec.At = newEventID(), now.UTC()
			a.queueLocked(rec)
			return
		}
	}
	b.unrecorded++
	a.armFlushLocked()
}

func (a *mcpAuditor) denialKeysLocked(agentID string) int {
	n := 0
	for k := range a.denials {
		if k.agent == agentID {
			n++
		}
	}
	return n
}

// flushBucketLocked queues the summary of an expired bucket and drops it. A
// bucket whose agent is over quota stays, still counting, until room appears.
func (a *mcpAuditor) flushBucketLocked(key mcpDenialKey, b *mcpDenialBucket, now time.Time) {
	if b.unrecorded > 0 {
		if a.pendingBy[key.agent] >= a.maxPendingPerAgent {
			return
		}
		sum := b.first
		sum.EventID, sum.At, sum.Count = newEventID(), now.UTC(), b.unrecorded
		a.queueLocked(sum)
	}
	delete(a.denials, key)
}

// flushDenials queues the summaries of every bucket whose window has ended
// (all of them when final is set, on Close).
func (a *mcpAuditor) flushDenials(final bool) {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flushTimer = nil
	if !final {
		select {
		case <-a.stop:
			return // closed: Close already flushed
		default:
		}
	}
	for key, b := range a.denials {
		if final || now.Sub(b.start) >= a.denialWindow {
			a.flushBucketLocked(key, b, now)
		}
	}
	if !final {
		a.armFlushLocked()
	}
}

func (a *mcpAuditor) armFlushLocked() {
	if a.flushTimer != nil {
		return
	}
	for _, b := range a.denials {
		if b.unrecorded > 0 {
			a.flushTimer = time.AfterFunc(a.denialWindow, func() { a.flushDenials(false) })
			return
		}
	}
}

func (a *mcpAuditor) appendLocked(line mcpAuditSpoolLine) error {
	b, err := spoolLine(line)
	if err != nil {
		return err
	}
	n, err := a.spool.Write(b)
	a.spoolBytes += int64(n)
	if err != nil {
		return err
	}
	return a.spool.Sync()
}

func (a *mcpAuditor) signal() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// Close stops the worker. The worker only observes the stop while idle or
// backing off, so records crewshipd accepts are still delivered first; the
// rest stay in the spool.
func (a *mcpAuditor) Close() {
	if a == nil {
		return
	}
	a.closeOnce.Do(func() {
		// Counted refusals go to the spool before the worker stops; what
		// is not delivered is replayed by the next sidecar or the drain.
		a.flushDenials(true)
		a.mu.Lock()
		if a.flushTimer != nil {
			a.flushTimer.Stop()
			a.flushTimer = nil
		}
		a.mu.Unlock()
		close(a.stop)
	})
	<-a.done
	a.mu.Lock()
	if a.spool != nil {
		_ = a.spool.Close()
		a.spool = nil
	}
	a.mu.Unlock()
}

func (a *mcpAuditor) worker() {
	defer close(a.done)
	backoff := time.Duration(0)
	for {
		if backoff > 0 {
			select {
			case <-a.stop:
				return
			case <-time.After(backoff):
			}
		}
		a.mu.Lock()
		if len(a.pending) == 0 {
			a.mu.Unlock()
			select {
			case <-a.stop:
				return
			case <-a.wake:
			}
			continue
		}
		head := a.pending[0]
		a.mu.Unlock()

		permanent, err := a.deliver(head)
		if err != nil && !permanent {
			if !a.failing {
				a.failing = true
				a.logger.Warn("MCP gateway audit delivery failing; records kept in spool", "reason", err.Error())
			}
			if backoff == 0 {
				backoff = time.Duration(a.retryBase.Load())
			} else if backoff *= 2; backoff > mcpAuditMaxRetry {
				backoff = mcpAuditMaxRetry
			}
			continue
		}
		if permanent {
			a.logger.Error("MCP gateway audit record rejected by crewshipd; dropping", "event_id", head.EventID, "phase", head.Phase, "reason", err.Error())
		} else if a.failing {
			a.failing = false
			a.logger.Info("MCP gateway audit delivery recovered")
		}
		backoff = 0
		a.mu.Lock()
		if len(a.pending) > 0 && a.pending[0].key() == head.key() {
			a.pending = a.pending[1:]
			if a.pendingBy[head.AgentID]--; a.pendingBy[head.AgentID] <= 0 {
				delete(a.pendingBy, head.AgentID)
			}
			a.liveBytes = max(0, a.liveBytes-recordLineBytes(&head))
		}
		if a.spool != nil {
			if len(a.pending) == 0 {
				// Everything delivered: compact the spool to empty.
				if a.spool.Truncate(0) == nil {
					_, _ = a.spool.Seek(0, io.SeekStart)
					_ = a.spool.Sync()
					a.compactedLocked(0)
				}
			} else {
				_ = a.appendLocked(mcpAuditSpoolLine{Ack: head.key()})
				a.compactLocked()
			}
		}
		a.mu.Unlock()
	}
}

// deliver posts one record. permanent=true means crewshipd refused it for good
// (4xx other than 408/429) and retrying cannot help.
func (a *mcpAuditor) deliver(rec mcpAuditRecord) (permanent bool, err error) {
	if a.ipc == nil || a.ipc.BaseURL == "" {
		return false, errors.New("ipc_not_configured")
	}
	body, _ := json.Marshal(rec)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.ipc.BaseURL+mcpGatewayAuditPath, bytes.NewReader(body))
	if err != nil {
		return true, errors.New("request_build_failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", a.ipc.Token)
	resp, err := a.ipc.client(ipcClient).Do(req)
	if err != nil {
		return false, errors.New("authority_unreachable")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests:
		return false, errors.New("authority_busy")
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return true, errors.New("authority_rejected")
	default:
		return false, errors.New("authority_http_error")
	}
}
