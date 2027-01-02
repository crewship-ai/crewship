// Package artifactrun records the trusted identity of a run without a human
// (#5317 step 5, #5339): a routine, webhook or scheduled run that may reach
// artifacts only through its agent's own standing access.
//
// The run token a crew container holds (internaltoken agtv2) cannot carry
// that identity. It is derived from the per-crew run key, which the crew's
// sidecar holds, so anything with that key can mint a valid token for any
// agent and any run id of the crew. For a chat run that is harmless because
// the artifact tool also requires a principal that only trusted human
// admission writes. A run without a human has no such principal, so this
// package gives it one:
//
//   - the HOST records the run (agent, crew, trigger, source) before the
//     agent starts; no HTTP endpoint and no internal token can write it;
//   - the server mints a random capability for that one run and stores only
//     its SHA-256. It is not a function of any key a container holds, so it
//     cannot be derived for another agent or a fresh run id;
//   - the capability ends with the run (End, an expiry, and the run's
//     terminal journal entry, which the API checks on every use).
//
// The capability travels to the crew sidecar (never the agent environment)
// and is attached by it to the artifact tool calls of that run only.
package artifactrun

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Header carries the capability from the crew sidecar to the API.
const Header = "X-Crewship-Run-Capability"

// Prefix marks a capability on the wire. It is a format marker, not a secret.
const Prefix = "urcv1."

// FlagKey is the workspace flag the unattended mode sits behind (the same
// flag as every other agent access mode, artifact_agent_access_modes). Here
// only the workspace's own choice counts (On): the instance default opens
// chat, never a run without a human.
const FlagKey = "artifact_agent_access_modes"

// On reports whether runs without a human may reach artifacts in the
// workspace: only where the workspace itself turned the flag on.
func On(ctx context.Context, db featureflags.RowQuerier, workspaceID string) (bool, error) {
	return featureflags.IsChosenOnWith(ctx, db, workspaceID, FlagKey)
}

// SourceAgentSchedule is the source of a run started by the schedule set on
// the agent itself, not by a routine's schedule.
const SourceAgentSchedule = "schedule"

// MaxTTL bounds a recorded run without a work item even when its end is never
// reported (see AccessEnd).
const MaxTTL = 2 * time.Hour

// ttlSlack covers the time between recording a run and its agent starting,
// and the run's own teardown, on top of the run's timeout.
const ttlSlack = 5 * time.Minute

// TTLFor is the capability lifetime for a run whose timeout is timeout: the
// timeout plus a small slack. A run with no timeout has no lifetime of its own
// either (0); its access ends with the run.
func TTLFor(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 0
	}
	return timeout + ttlSlack
}

// Triggers a run without a human may be recorded for.
const (
	TriggerRoutine   = "ROUTINE"
	TriggerWebhook   = "WEBHOOK"
	TriggerScheduled = "SCHEDULED"
)

// Run is what the host knows about the run before the agent starts.
type Run struct {
	WorkspaceID, CrewID, AgentID, RunID string
	Trigger                             string
	// Source names what started the run (pipeline step, webhook, schedule
	// occurrence). Informational; it is copied into the audit.
	Source string
	// Bounded keeps the ttl also for a run that is at work: a routine step.
	Bounded bool
}

// ErrInvalid refuses a run that cannot be recorded.
var ErrInvalid = errors.New("artifactrun: invalid unattended run")

// Execer is satisfied by *sql.DB and *sql.Tx.
type Execer interface {
	featureflags.RowQuerier
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Record records run and returns its capability. It returns "" and no error
// when the workspace did not turn the flag on itself, so nothing is minted and the run reaches
// nothing through the artifact path, exactly as before. The capability is
// returned once and never stored in clear. How long it lasts is
// AccessEnd's to say; ttl is the bound of a run without a work item, MaxTTL if 0.
func Record(ctx context.Context, db Execer, run Run, ttl time.Duration) (string, error) {
	if run.WorkspaceID == "" || run.CrewID == "" || run.AgentID == "" || run.RunID == "" || len(run.Source) > 500 {
		return "", ErrInvalid
	}
	switch run.Trigger {
	case TriggerRoutine, TriggerWebhook, TriggerScheduled:
	default:
		return "", ErrInvalid
	}
	on, err := On(ctx, db, run.WorkspaceID)
	if err != nil {
		return "", err
	}
	if !on {
		return "", nil
	}
	secret := make([]byte, 32)
	if _, err = rand.Read(secret); err != nil {
		return "", err
	}
	capability := Prefix + hex.EncodeToString(secret)
	now := time.Now().UTC()
	if ttl <= 0 {
		ttl = MaxTTL
	}
	end, err := AccessEnd(ctx, db, run.RunID, now, ttl)
	if err != nil {
		return "", err
	}
	if bound := now.Add(ttl); run.Bounded && end.After(bound) {
		end = bound
	}
	// A run id is recorded once. A second Record for the same id (a retry or
	// a replay) is refused rather than handed a second live capability.
	res, err := db.ExecContext(ctx, `INSERT INTO artifact_unattended_runs(run_id,workspace_id,crew_id,agent_id,trigger_type,source_ref,capability_sha256,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(run_id) DO NOTHING`,
		run.RunID, run.WorkspaceID, run.CrewID, run.AgentID, run.Trigger, run.Source, Digest(capability), tsformat.Format(now), tsformat.Format(end))
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return "", ErrInvalid
	}
	if !end.Equal(NoEnd) {
		issued.add(Digest(capability), now, end)
	}
	return capability, nil
}

// issued holds the digests of the capabilities this process minted. A run
// without a work item has no lease: once its server is gone nobody reports its
// end, and the agent can outlive it. So its capability counts only in the
// process that minted it, whatever the table says.
var issued = issuedDigests{until: map[string]time.Time{}}

type issuedDigests struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func (i *issuedDigests) add(digest string, now, end time.Time) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for d, until := range i.until {
		if !now.Before(until) {
			delete(i.until, d)
		}
	}
	i.until[digest] = end
}

// IssuedHere reports whether this process minted the capability with that
// stored digest.
func IssuedHere(digest string) bool {
	issued.mu.Lock()
	defer issued.mu.Unlock()
	_, ok := issued.until[digest]
	return ok
}

// EndLeft ends every open capability of a run without a work item. Only the
// process that owns the database may call it, at boot and before it starts a run
// or serves a request: each of them then belongs to a server that is gone. A run
// with a work item keeps its access, which its lease ends.
func EndLeft(ctx context.Context, db Execer) (int64, error) {
	res, err := db.ExecContext(ctx, `UPDATE artifact_unattended_runs SET ended_at=? WHERE ended_at IS NULL
 AND NOT EXISTS (SELECT 1 FROM work_attempts a WHERE a.run_id=artifact_unattended_runs.run_id)`, tsformat.Format(time.Now().UTC()))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// End ends the run's capability. Idempotent; a run never recorded is a no-op.
func End(ctx context.Context, db Execer, runID string) error {
	if runID == "" {
		return nil
	}
	_, err := db.ExecContext(ctx, `UPDATE artifact_unattended_runs SET ended_at=? WHERE run_id=? AND ended_at IS NULL`, tsformat.Format(time.Now().UTC()), runID)
	return err
}

// Digest is the stored form of a capability.
func Digest(capability string) string {
	sum := sha256.Sum256([]byte(capability))
	return hex.EncodeToString(sum[:])
}

// Matches reports, in constant time, whether capability is the one whose
// digest was stored. A value without the prefix never matches.
func Matches(capability, storedDigest string) bool {
	if !strings.HasPrefix(capability, Prefix) || len(capability) != len(Prefix)+64 || len(storedDigest) != 64 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(Digest(capability)), []byte(storedDigest)) == 1
}

// ScheduleID is the schedule a scheduled run belongs to, read from the source
// its host producer recorded ("schedule:<id>/routine:..."), or "".
func ScheduleID(trigger, source string) string {
	rest, ok := strings.CutPrefix(source, "schedule:")
	if trigger != TriggerScheduled || !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, "/")
	return id
}
