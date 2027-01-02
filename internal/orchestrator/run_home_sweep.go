package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// A run removes its own HOME and secrets when it ends. A server that dies
// before that leaves them in the container, and /crew is persistent: the values
// of MCP servers and login files would stay readable for every later run of the
// crew. SweepDeadRunHomes removes what such runs left.

const (
	runHomeSweepTimeout = 2 * time.Minute
	// runHomeSweepLimit bounds the runs looked at in one container and pass.
	runHomeSweepLimit = 100
)

// listRunHomesScript prints <slug>/<run> for every run HOME and every run's
// secrets directory. The names come from the container; the caller checks them.
const listRunHomesScript = `for r in ` + containerRunHomeRoot + ` /secrets; do for d in "$r"/*/*; do [ -d "$d" ] && printf '%s\n' "${d#"$r"/}"; done; done; echo END`

// runHomeSweep holds the containers that may still keep a dead run's files.
type runHomeSweep struct {
	mu     sync.Mutex
	loaded bool
	seen   map[string]bool // container -> still to be looked at
}

func (s *runHomeSweep) note(containerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	if _, known := s.seen[containerID]; !known && containerID != "" {
		s.seen[containerID] = true
	}
}

func (s *runHomeSweep) pending() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, pending := range s.seen {
		if pending {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func (s *runHomeSweep) done(containerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen[containerID] = false
}

// SweepDeadRunHomes removes the HOME and the secrets of runs of an earlier
// server that are proven over. It looks at the containers of the recorded runs
// and at those this server has used. Each is looked at until nothing undecided
// is left in it; what this server starts, it cleans up itself.
func (o *Orchestrator) SweepDeadRunHomes(ctx context.Context) (removed int, err error) {
	if o.container == nil || o.state == nil {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, runHomeSweepTimeout)
	defer cancel()
	if err := o.loadSweepContainers(ctx); err != nil {
		return 0, err
	}
	var errs []error
	for _, id := range o.runHomeSweep.pending() {
		if ctx.Err() != nil {
			return removed, errors.Join(append(errs, ctx.Err())...)
		}
		n, left, err := o.sweepContainerRunHomes(ctx, id)
		removed += n
		if err != nil {
			errs = append(errs, fmt.Errorf("container %s: %w", id, err))
		} else if !left {
			o.runHomeSweep.done(id)
		}
	}
	return removed, errors.Join(errs...)
}

func (o *Orchestrator) loadSweepContainers(ctx context.Context) error {
	o.runHomeSweep.mu.Lock()
	loaded := o.runHomeSweep.loaded
	o.runHomeSweep.mu.Unlock()
	if loaded {
		return nil
	}
	records, err := o.state.List(ctx, "agent_runs")
	if err != nil {
		return fmt.Errorf("read the recorded runs: %w", err)
	}
	for _, raw := range records {
		var run struct {
			ContainerID string `json:"container_id"`
		}
		if json.Unmarshal(raw, &run) == nil {
			o.runHomeSweep.note(run.ContainerID)
		}
	}
	o.runHomeSweep.mu.Lock()
	o.runHomeSweep.loaded = true
	o.runHomeSweep.mu.Unlock()
	return nil
}

// sweepContainerRunHomes reports how many runs it cleaned up and whether the
// container has to be looked at again.
func (o *Orchestrator) sweepContainerRunHomes(ctx context.Context, containerID string) (removed int, left bool, err error) {
	status, err := o.container.ContainerStatus(ctx, containerID)
	if errors.Is(err, provider.ErrContainerNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, true, err
	}
	if status == nil || status.State != "running" && status.State != "idle" {
		return 0, true, nil // its files come back with it
	}
	out, err := o.probeExec(ctx, containerID, listRunHomesScript)
	if err != nil {
		return 0, true, err
	}
	names, complete := strings.CutSuffix(strings.TrimSpace(out), "END")
	if !complete {
		return 0, true, errors.New("the list of run directories is incomplete")
	}
	lines := strings.Fields(names)
	slices.Sort(lines)
	looked := 0
	for _, name := range slices.Compact(lines) {
		slug, runID, _ := strings.Cut(name, "/")
		if !validSlugRe.MatchString(slug) || !ValidRunID(runID) || o.ownsRunHome(containerID, slug, runID) {
			continue
		}
		if looked++; looked > runHomeSweepLimit {
			return removed, true, nil
		}
		location := RunLocation{ContainerID: containerID, AgentSlug: slug, RunID: runID}
		over, err := o.runProvenOver(ctx, location)
		if err != nil || !over {
			left = true
			o.logger.Debug("keep the files of an earlier run", "container_id", containerID, "agent_slug", slug, "run_id", runID, "error", err)
			continue
		}
		if err := o.removeRunFiles(ctx, location); err != nil {
			return removed, true, fmt.Errorf("remove the files of run %s: %w", runID, err)
		}
		removed++
	}
	return removed, left, nil
}

// ownsRunHome reports whether this server works on the run or still answers for
// its HOME, and so removes it itself.
func (o *Orchestrator) ownsRunHome(containerID, agentSlug, runID string) bool {
	return o.RunLocallyOwned(runID) || slices.Contains(liveRunIDsForAgent(containerID, agentSlug), runID) ||
		o.secretsHoldCount(containerID, agentSlug, runID) > 0
}

// runProvenOver reports whether nothing of the run can still use its HOME. A
// run whose record does not say that it ended is left to recovery, which ends it.
func (o *Orchestrator) runProvenOver(ctx context.Context, location RunLocation) (bool, error) {
	raw, err := o.state.Get(ctx, "agent_runs", location.RunID)
	if err != nil {
		return false, err
	}
	if len(raw) > 0 {
		var run RunState
		if err := json.Unmarshal(raw, &run); err != nil {
			return false, err
		}
		if !endedStatus(run.Status) {
			return false, nil
		}
		if run.Output != nil && run.Output.RetainedResult != nil {
			return true, nil // its end was observed; the capture may be gone since
		}
		if run.ContainerID != "" && run.ContainerID != location.ContainerID {
			// The crew got a new container on the same storage.
			return o.containerRuntimeAbsent(ctx, run.ContainerID)
		}
		location.Managed = run.ManagedLaunch != nil
	}
	alive, err := o.RunIsAliveAt(ctx, location)
	return err == nil && !alive, err
}

func (o *Orchestrator) removeRunFiles(ctx context.Context, location RunLocation) error {
	script := buildRunHomeCleanupScript(location.AgentSlug, location.RunID)
	if secrets := buildSecretsCleanupScript(location.AgentSlug, location.RunID); secrets != "" {
		script += " && " + secrets
	}
	res, err := o.container.Exec(ctx, provider.ExecConfig{
		ContainerID: location.ContainerID, Cmd: []string{"sh", "-c", script}, User: "1001:1001",
	})
	if err != nil {
		return err
	}
	if res == nil {
		return errors.New("the runtime returned no exec to wait for")
	}
	if res.Reader != nil {
		_, _ = io.Copy(io.Discard, res.Reader)
		_ = res.Reader.Close()
	}
	code, err := provider.WaitExecExit(ctx, o.container, res.ExecID, runHomeCleanupTimeout)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit code %d", code)
	}
	return err
}
