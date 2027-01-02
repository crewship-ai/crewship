package server

// Agent lifecycle handlers — start, stop, status, logs, chat-message
// IPC. Extracted from routes.go for readability; the routes themselves
// are still mounted by registerIPCRoutes / registerRoutes.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

func (s *Server) handleAgentStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.logger.Debug("agent status request", "agent_id", id)

	if s.state == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"agent_id": id, "status": "idle"})
		return
	}

	states, err := s.state.List(r.Context(), "agent_runs")
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runtime status unavailable"})
		return
	}
	// Runs are keyed by run ID, not agent ID. Prefer a still-running run even
	// when another invocation finished more recently; break ties deterministically.
	var selected *orchestrator.RunState
	for _, raw := range states {
		var run orchestrator.RunState
		if err := json.Unmarshal(raw, &run); err != nil {
			if owner := orchestrator.RuntimeRecordAgent(raw); owner != "" && owner != id {
				s.logger.Warn("skip corrupt runtime for another agent", "agent_id", owner, "error", err)
				continue
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runtime status unavailable"})
			return
		}
		if run.AgentID != id {
			continue
		}
		newer := selected == nil
		if selected != nil {
			if (run.Status == "running") != (selected.Status == "running") {
				newer = run.Status == "running"
			} else {
				newer = run.StartedAt.After(selected.StartedAt) || (run.StartedAt.Equal(selected.StartedAt) && run.ID > selected.ID)
			}
		}
		if newer {
			selected = &run
		}
	}
	if selected == nil {
		writeJSON(w, http.StatusOK, map[string]string{"agent_id": id, "status": "idle"})
		return
	}
	if selected.Output != nil {
		// Only recovery needs the fingerprints of the run's secrets.
		selected.Output.Secrets = nil
	}
	writeJSON(w, http.StatusOK, selected)
}

type agentStartRequest struct {
	WorkspaceID    string                    `json:"workspace_id"`
	CrewID         string                    `json:"crew_id"`
	CrewSlug       string                    `json:"crew_slug"`
	AgentSlug      string                    `json:"agent_slug"`
	ChatID         string                    `json:"session_id"`
	CLIAdapter     string                    `json:"cli_adapter"`
	SystemPrompt   string                    `json:"system_prompt"`
	UserMessage    string                    `json:"user_message"`
	ToolProfile    string                    `json:"tool_profile"`
	TimeoutSecs    int                       `json:"timeout_seconds"`
	Credentials    []orchestrator.Credential `json:"credentials"`
	NetworkMode    string                    `json:"network_mode"`
	AllowedDomains []string                  `json:"allowed_domains"`
	MemoryMB       int                       `json:"memory_mb"`
	CPUs           float64                   `json:"cpus"`
	TTLHours       int                       `json:"ttl_hours"`
}

func (s *Server) handleAgentStart(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("id")
	s.logger.Info("agent start request", "agent_id", agentID)

	if s.container == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "container provider not configured"})
		return
	}

	var req agentStartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	memoryMB := req.MemoryMB
	if memoryMB <= 0 {
		memoryMB = s.cfg.Container.DefaultMemoryMB
	}
	cpus := req.CPUs
	if cpus <= 0 {
		cpus = s.cfg.Container.DefaultCPUs
	}
	// Resource limits come from the request (an agent run may size its own
	// container); the crew's provisioned image and declared sidecars are filled
	// in by the starter, which is what this route never looked up (#1717/#1708).
	runtimeUse, _, err := s.crewStarter().StartUse(r.Context(), provider.CrewConfig{
		ID:       req.CrewID,
		Slug:     req.CrewSlug,
		MemoryMB: memoryMB,
		CPUs:     cpus,
	}, nil)
	if err != nil {
		runtimeUse.Release()
		s.logger.Error("failed to ensure team runtime", "crew_id", req.CrewID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to start container"})
		return
	}

	containerID := runtimeUse.ContainerID()
	// Start file watcher for this crew's output directory (idempotent).
	s.ensureFileWatcher(req.CrewID)

	// Register container for stats collection.
	if s.statsCollector != nil {
		s.statsCollector.Register(containerID, req.CrewID, req.WorkspaceID)
	}

	// E0 run identity. This is the ONE dispatch path that mints no run id of
	// its own and writes no run row anywhere — unlike the webhook, chatbridge,
	// scheduler, assignment and peer-query paths, which all already create one
	// for the journal and now hand it to the orchestrator. Mint it in the same
	// shape here so the run still gets its own tmux session and /tmp file set
	// rather than sharing the agent's; orchestrator.NewRunID is the single
	// greppable place a run id is invented rather than inherited.
	runID := orchestrator.NewRunID()

	runReq := orchestrator.AgentRunRequest{
		RuntimeUse:     runtimeUse,
		AgentID:        agentID,
		AgentSlug:      req.AgentSlug,
		RunID:          runID,
		CrewID:         req.CrewID,
		CrewSlug:       req.CrewSlug,
		WorkspaceID:    req.WorkspaceID,
		ChatID:         req.ChatID,
		ContainerID:    containerID,
		CLIAdapter:     req.CLIAdapter,
		SystemPrompt:   req.SystemPrompt,
		UserMessage:    req.UserMessage,
		ToolProfile:    req.ToolProfile,
		Credentials:    req.Credentials,
		TimeoutSecs:    req.TimeoutSecs,
		NetworkMode:    req.NetworkMode,
		AllowedDomains: req.AllowedDomains,
		MemoryMB:       memoryMB,
		CPUs:           cpus,
		TTLHours:       req.TTLHours,
	}

	go func() {
		defer runtimeUse.Release()
		ctx := s.runCtx
		if limit := orchestrator.RunLimit(req.TimeoutSecs); limit > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, limit)
			defer cancel()
		}

		var logBuf *logcollector.OutputBuffer
		if s.logWriter != nil {
			logBuf = logcollector.NewOutputBuffer(s.logWriter, req.CrewID, req.AgentSlug)
			defer logBuf.Close()
		}

		base, _ := orchestrator.NewBufferingHandler(orchestrator.BufferingHandlerOpts{
			LogBuf:    logBuf,
			AgentSlug: req.AgentSlug,
		})
		handler := func(event orchestrator.AgentEvent) {
			base(event)

			// Broadcast real-time log events to the workspace channel
			s.wsHub.BroadcastWorkspace(req.WorkspaceID, "agent.log",
				map[string]interface{}{
					"ts":       event.Timestamp,
					"level":    "info",
					"agent":    req.AgentSlug,
					"agent_id": agentID,
					"event":    event.Type,
					"content":  event.Content,
					"metadata": sanitizeMetadata(func() map[string]interface{} {
						if m, ok := event.Metadata.(map[string]interface{}); ok {
							return m
						}
						return nil
					}()),
				})
		}
		if err := s.orchestrator.RunAgent(ctx, runReq, handler); err != nil {
			if errors.Is(err, orchestrator.ErrHostCaptureUnconfirmed) || errors.Is(err, orchestrator.ErrDetachedStillRunning) {
				// RunAgent retains execution occupancy until its reconciliation
				// owner confirms the outcome. Ending this observer grants neither
				// terminal status nor permission to run the agent again.
				s.logger.Warn("agent observer ended without a confirmed execution outcome", "agent_id", agentID, "error", err)
			} else {
				s.logger.Error("agent run failed", "agent_id", agentID, "error", err)
			}
		}
	}()

	writeJSON(w, http.StatusAccepted, map[string]interface{}{
		"agent_id":     agentID,
		"container_id": containerID,
		"status":       "starting",
	})
}

func (s *Server) handleAgentStop(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.logger.Info("agent stop request", "agent_id", id)

	if s.orchestrator == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runtime stop unavailable", "code": orchestrator.AgentStopCodeRuntimeUnavailable})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	outcome, err := s.orchestrator.StopAgentOutcome(ctx, id)
	if err != nil {
		s.logger.Warn("agent stop not confirmed", "agent_id", id, "error", err)
		// The agent certainly goes on working; that outranks both others.
		if errors.Is(err, orchestrator.ErrStopRefused) {
			code := orchestrator.AgentStopCodeRefused
			if errors.Is(err, orchestrator.ErrStopUnsupported) {
				code = orchestrator.AgentStopCodeUnsupported
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runtime stop refused", "code": code})
			return
		}
		// A possibly live process outranks an unreadable runtime.
		if errors.Is(err, orchestrator.ErrStopNotConfirmed) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runtime stop not confirmed", "code": orchestrator.AgentStopCodeNotConfirmed})
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "runtime stop unavailable", "code": orchestrator.AgentStopCodeRuntimeUnavailable})
		return
	}
	if err := s.flushRecoveredStops(ctx); err != nil {
		s.logger.Warn("confirmed stop history pending retry", "agent_id", id, "error", err)
	}

	// status stays "stopped" for both outcomes: the agent is confirmed not
	// running. outcome says whether this request ended anything.
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"agent_id": id,
		"status":   "stopped",
		"outcome":  string(outcome),
	})
}

func (s *Server) handleAgentLogs(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("id")
	crewID := r.URL.Query().Get("crew_id")

	if crewID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "crew_id query parameter required"})
		return
	}

	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	// Clamp the offset: a negative value is meaningless and a huge one would
	// drive a wasteful full scan of the agent log file with nothing to return.
	const maxLogOffset = 10_000_000
	if offset < 0 {
		offset = 0
	}
	if offset > maxLogOffset {
		offset = maxLogOffset
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 100
	}

	if s.logReader == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"agent_id": agentID, "logs": []interface{}{}})
		return
	}

	// An offset counts from the beginning of the log, so a caller that sends
	// one pages forward from there. Without it the newest entries are returned.
	var entries []logcollector.LogEntry
	var err error
	if r.URL.Query().Has("offset") {
		entries, err = s.logReader.ReadAgentLogs(crewID, agentID, offset, limit)
	} else {
		entries, err = s.logReader.ReadAgentLogsTail(crewID, agentID, limit)
	}
	if err != nil {
		writeEmptyOK(w, s.logger, "read agent logs failed", err,
			map[string]interface{}{"agent_id": agentID, "logs": []interface{}{}},
			"agent_id", agentID)
		return
	}
	if entries == nil {
		entries = []logcollector.LogEntry{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"agent_id": agentID, "logs": entries})
}

func (s *Server) handleChatMessages(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	if s.convStore == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"chat_id": id, "messages": []interface{}{}})
		return
	}

	// The API proxy applies the chat audience before this IPC read.
	// Chat v5: versions=1 adds replaced messages flagged "superseded"; the
	// default hides them so older clients see only the live conversation.
	// The revision is the same either way. versions=superseded returns ONLY
	// the replaced messages: the v5 thread already holds the live transcript
	// from the plain read and asks just for the earlier answers, instead of
	// downloading the whole conversation a second time.
	mode := r.URL.Query().Get("versions")
	versions := mode == "1" || mode == "superseded"
	view, err := s.convStore.ReadTranscriptView(r.Context(), id, versions)
	messages, revision := view.Messages, view.Revision
	if err != nil {
		// A failed read is not an empty conversation (PRD 6.0 O1): answering
		// 200 with [] made the chat look brand new and the client replaced the
		// transcript it was showing. A chat whose transcript file does not
		// exist yet is still a legitimate empty list (no error from the store).
		requestID := newRequestID()
		s.logger.Error("read chat messages failed", "chat_id", id, "request_id", requestID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]interface{}{
			"error":      "Couldn't load this conversation",
			"code":       HistoryUnavailableCode,
			"request_id": requestID,
		})
		return
	}

	// Run state and the merge anchor describe the live conversation only.
	live := messages
	if versions {
		live = make([]conversation.Message, 0, len(messages))
		for _, m := range messages {
			if m.Superseded == nil {
				live = append(live, m)
			}
		}
	}
	tailStart := len(live) - runStateTailMessages
	if tailStart < 0 {
		tailStart = 0
	}
	runState := s.deriveChatRunState(r.Context(), id, s.wsHub.SessionRunActive(id), live[tailStart:], revision)
	messages = s.projectResolvedNotRun(r.Context(), id, messages)
	if messages == nil {
		messages = []conversation.Message{}
	}
	lastMessageID := ""
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Superseded == nil {
			lastMessageID = messages[i].ID
			break
		}
	}
	if mode == "superseded" {
		replaced := make([]conversation.Message, 0)
		for _, m := range messages {
			if m.Superseded != nil {
				replaced = append(replaced, m)
			}
		}
		messages = replaced
	}
	body := map[string]interface{}{
		"chat_id":         id,
		"messages":        messages,
		"revision":        revision,
		"last_message_id": lastMessageID,
		"run_state":       runState,
	}
	if report := conversation.LatestContextReport(live); report != nil {
		body["context"] = report
	}
	writeJSON(w, http.StatusOK, body)
}
