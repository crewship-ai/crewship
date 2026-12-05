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
	"time"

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

const (
	mcpAuditEnqueueWait = 100 * time.Millisecond
	mcpAuditMaxPending  = 10000
	mcpAuditMaxRetry    = 30 * time.Second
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
	At           time.Time `json:"at"`
}

func (r mcpAuditRecord) key() string { return r.EventID + "/" + r.Phase }

type mcpAuditSpoolLine struct {
	Rec *mcpAuditRecord `json:"rec,omitempty"`
	Ack string          `json:"ack,omitempty"`
}

type mcpAuditor struct {
	ipc    *IPCConfig
	logger *slog.Logger

	maxPending int
	retryBase  time.Duration

	mu        sync.Mutex
	pending   []mcpAuditRecord
	spool     *os.File
	spoolPath string
	failing   bool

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
	return mcpauditspool.Path(os.Getenv(runStateDirEnv), crew)
}

// newMCPAuditor opens (and replays) the spool and starts the delivery worker.
// A spool that cannot be opened leaves the auditor running but refusing every
// Intent: the gateway then fails closed.
func newMCPAuditor(ipc *IPCConfig, logger *slog.Logger) *mcpAuditor {
	if logger == nil {
		logger = slog.Default()
	}
	a := &mcpAuditor{
		ipc:        ipc,
		logger:     logger,
		maxPending: mcpAuditMaxPending,
		retryBase:  time.Second,
		spoolPath:  mcpAuditSpoolPath(ipc),
		wake:       make(chan struct{}, 1),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	if err := a.openSpool(); err != nil {
		logger.Error("MCP gateway audit spool unavailable; gateway calls will be refused", "path", a.spoolPath, "error", err)
	}
	go a.worker()
	if len(a.pending) > 0 {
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
	var buf bytes.Buffer
	for i := range a.pending {
		b, _ := json.Marshal(mcpAuditSpoolLine{Rec: &a.pending[i]})
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	a.spool = f
	return nil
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
	deadline := time.Now().Add(mcpAuditEnqueueWait)
	a.mu.Lock()
	for len(a.pending) >= a.maxPending {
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
	if a.spool == nil || a.appendLocked(mcpAuditSpoolLine{Rec: &rec}) != nil {
		a.logger.Warn("MCP gateway audit record not spooled; delivering from memory", "event_id", rec.EventID, "phase", rec.Phase)
	}
	a.pending = append(a.pending, rec)
	a.signal()
}

func (a *mcpAuditor) appendLocked(line mcpAuditSpoolLine) error {
	b, err := json.Marshal(line)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if _, err := a.spool.Write(b); err != nil {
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
	a.closeOnce.Do(func() { close(a.stop) })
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
				backoff = a.retryBase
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
		}
		if a.spool != nil {
			if len(a.pending) == 0 {
				// Everything delivered: compact the spool to empty.
				if a.spool.Truncate(0) == nil {
					_, _ = a.spool.Seek(0, io.SeekStart)
					_ = a.spool.Sync()
				}
			} else {
				_ = a.appendLocked(mcpAuditSpoolLine{Ack: head.key()})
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
	resp, err := ipcClient.Do(req)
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
