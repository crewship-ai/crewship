package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/apidocs"
	"github.com/crewship-ai/crewship/internal/llmproxy"
)

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	// Keep the legacy status="ok" response while sharing liveness and writer
	// ownership checks. The exact route also works before API authentication.
	s.mux.HandleFunc("GET /api/health", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	// /metrics is registered WITHOUT a method so every method reaches the
	// handler. It answers 404 to an unauthorized caller on purpose (F-003), and
	// a method-gated pattern would have ServeMux answer 405 + `Allow: GET, HEAD`
	// first — confirming to a scanner exactly what the 404 hides (#1501). The
	// handler re-imposes the method rule for callers that got past the gate.
	s.mux.HandleFunc("/metrics", s.handleMetrics)
	s.mux.HandleFunc("GET /ws", s.handleWebSocket)
	s.mux.HandleFunc("GET /ws/terminal", s.handleTerminalWebSocket)
	s.mux.HandleFunc("GET /openapi.json", api.ServeOpenAPISpec)

	// Browsable rendering of that same document (#1846). Both patterns are
	// registered: without the exact one, ServeMux would 301 /openapi to
	// /openapi/, and without the subtree one every page under it would fall
	// through to the SPA catch-all — which answers 200 text/html for any
	// path and would make a missing docs page look like a working one.
	docs := apidocs.NewHandler(api.OpenAPISpecJSON())
	s.mux.Handle("GET /openapi", docs)
	s.mux.Handle("GET /openapi/", docs)
}

func (s *Server) registerIPCRoutes() {
	s.ipcMux.HandleFunc("GET /health", s.handleIPCHealth)
	s.ipcMux.HandleFunc("GET /agents/{id}/status", s.handleAgentStatus)
	s.ipcMux.HandleFunc("POST /agents/{id}/start", s.handleAgentStart)
	s.ipcMux.HandleFunc("POST /agents/{id}/stop", s.handleAgentStop)
	s.ipcMux.HandleFunc("GET /crews/{id}/container/status", s.handleContainerStatus)
	s.ipcMux.HandleFunc("POST /crews/{id}/container/start", s.handleContainerStart)
	s.ipcMux.HandleFunc("POST /crews/{id}/container/stop", s.handleContainerStop)
	s.ipcMux.HandleFunc("POST /crews/{id}/container/network-revoke", s.handleNetworkRevocation)
	s.ipcMux.HandleFunc("POST /crews/{id}/container/recycle", s.handleContainerRecycle)
	s.ipcMux.HandleFunc("GET /agents/{id}/logs", s.handleAgentLogs)
	s.ipcMux.HandleFunc("GET /crews/{id}/stats", s.handleCrewStats)
	s.ipcMux.HandleFunc("GET /crews/{id}/container-files", s.handleContainerFileList)
	s.ipcMux.HandleFunc("GET /crews/{id}/home-folders", s.handleCrewHomeFolders)
	s.ipcMux.HandleFunc("GET /crews/{id}/git-log", s.handleContainerGitLog)
	s.ipcMux.HandleFunc("GET /crews/{id}/git-diff", s.handleContainerGitDiff)
	s.ipcMux.HandleFunc("GET /crews/{id}/files", s.handleFileList)
	s.ipcMux.HandleFunc("GET /crews/{id}/files/download", s.handleFileDownload)
	s.ipcMux.HandleFunc("PUT /crews/{id}/files/save", s.handleFileSave)
	s.ipcMux.HandleFunc("DELETE /crews/{id}/files/delete", s.handleFileDelete)
	s.ipcMux.HandleFunc("GET /crews/{id}/files/stat", s.handleFileStat)
	s.ipcMux.HandleFunc("POST /crews/{id}/files/mkdir", s.handleFileMkdir)
	s.ipcMux.HandleFunc("POST /crews/{id}/files/move", s.handleFileMove)
	s.ipcMux.HandleFunc("GET /chats/{id}/messages", s.handleChatMessages)
	s.ipcMux.HandleFunc("GET /chats/{id}/shared-messages", s.handleSharedChatMessages)
	s.ipcMux.HandleFunc("POST /credentials/sync", s.handleCredentialSync)
	s.ipcMux.HandleFunc("GET /credentials/{workspaceId}/token", s.handleCredentialToken)
	s.ipcMux.HandleFunc("GET /debug/logs", s.handleDebugLogs)
	s.ipcMux.HandleFunc("GET /debug/info", s.handleDebugInfo)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	body := map[string]interface{}{
		"status":  "ok",
		"service": "crewshipd",
		"uptime":  time.Since(s.startedAt).String(),
		// Episodic recall mode, from OBSERVED behaviour, not config:
		// "vector" (embedder working, indexer sweeping), "vector-degraded"
		// (embedder configured but its calls are failing — the index is
		// not growing and recall is silently BM25-only), or "sparse-only"
		// (no embedder). `crewship doctor` reads this field.
		"episodic": s.episodicMode(),
	}
	// Only present when something is wrong, so a healthy body is unchanged
	// and "degraded" never arrives without a reason to act on.
	if detail := s.episodicDetail(); detail != "" {
		body["episodic_error"] = detail
	}
	addGridCraftTestBarrierHealth(body)
	// The embedded workbook editor, only while it is enabled, as a coarse
	// state: ok, pending, failed or disabled. /healthz is public, so origins,
	// redirect targets and error text are only in the log and in
	// GET /api/v1/admin/instance/workbook-editor.
	if st := s.editor.Health(); st != "" {
		body["workbook_editor"] = st
	}
	status := http.StatusOK
	if s.writerOwnerCheck != nil {
		body["writer_ownership"] = "held"
		if s.writerOwnerCheck() != nil {
			body["writer_ownership"] = "lost"
			body["status"] = "degraded"
			status = http.StatusServiceUnavailable
		}
	}
	writeJSON(w, status, body)
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	checks := map[string]string{}

	// Crew runtime: a containerized server whose daemon cannot see the runtime
	// files starts no crew. The check names no path; the log has the reason.
	if runtime, ok := s.container.(interface{ RuntimeReady(context.Context) error }); ok {
		checks["runtime"] = "ok"
		if runtime.RuntimeReady(ctx) != nil {
			checks["runtime"] = "unavailable"
		}
	}

	// Database
	if s.db != nil {
		if err := s.db.PingContext(ctx); err != nil {
			checks["db"] = err.Error()
		} else {
			checks["db"] = "ok"
		}
	}

	if s.writerOwnerCheck != nil {
		checks["writer_ownership"] = "ok"
		if s.writerOwnerCheck() != nil {
			checks["writer_ownership"] = "lost"
		}
	}

	// State store (bbolt) — lightweight read on a non-existent bucket is safe
	if s.state != nil {
		if _, err := s.state.List(ctx, "readyz"); err != nil {
			checks["state"] = err.Error()
		} else {
			checks["state"] = "ok"
		}
	}

	allOK := true
	for _, v := range checks {
		if v != "ok" {
			allOK = false
			break
		}
	}

	status := http.StatusOK
	if !allOK {
		status = http.StatusServiceUnavailable
	}
	body := map[string]interface{}{
		"status": allOK,
		"checks": checks,
	}
	// Warnings do not fail readiness: the server serves everything it did
	// before. Managed IPC names only that it is off; the log has the reason.
	// A workspace whose audit chain tail no longer authenticates refuses
	// agent runs until an OWNER reseals it (#5420); the log and the admins'
	// incident name the command.
	warnings := map[string]string{}
	if s.managedIPCWarning != "" {
		warnings["managed_ipc"] = "disabled"
	}
	if s.auditResealPending != nil && s.auditResealPending() > 0 {
		warnings["audit"] = "reseal_required"
	}
	if len(warnings) > 0 {
		body["warnings"] = warnings
	}
	writeJSON(w, status, body)
}

// metricsAuthorized gates /metrics. The endpoint exposes hostname,
// uptime, goroutine and memory counters, and live WS-connection counts —
// useful to a Prometheus scraper, but also a side-channel for an
// attacker timing a DoS or a deploy. Two ways to authorize:
//
//   - The connection peer is loopback (typical: localhost Prometheus or
//     a node-local sidecar scrape — no token needed).
//   - The request carries Authorization: Bearer <token> matching
//     CREWSHIP_METRICS_TOKEN, compared in constant time.
//
// When CREWSHIP_METRICS_TOKEN is unset, only loopback is permitted. The
// previous behaviour ("anyone can read") survived only because no PoC had
// chained the leak into something more impactful — see F-003.
//
// The loopback check evaluates the TRUE client IP via api.ExtractClientIP,
// not the raw r.RemoteAddr — otherwise a same-host reverse proxy (Caddy /
// nginx) silently turns every public request into a loopback hit and the
// bypass exempts the whole internet. gh#553 closed that drift; the rate
// limiter's trusted-proxy + right-to-left XFF rule is the shared truth.
func metricsAuthorized(r *http.Request) bool {
	if isLoopbackPeer(api.ExtractClientIP(r)) {
		return true
	}
	want := strings.TrimSpace(os.Getenv("CREWSHIP_METRICS_TOKEN"))
	if want == "" {
		return false
	}
	got := r.Header.Get("Authorization")
	if !strings.HasPrefix(got, "Bearer ") {
		return false
	}
	gotToken := strings.TrimPrefix(got, "Bearer ")
	// Constant-time compare keeps timing side-channels off the table even
	// though the win against a high-entropy token is tiny.
	return subtle.ConstantTimeCompare([]byte(gotToken), []byte(want)) == 1
}

func isLoopbackPeer(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback()
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !metricsAuthorized(r) {
		// 404 rather than 401 to avoid confirming the endpoint exists to
		// an unauthorized scanner. Prometheus scrapers configured for the
		// authorized path won't notice the difference.
		//
		// This runs BEFORE the method check on purpose: an unauthorized POST
		// must be answered exactly like an unauthorized GET, or the pair of
		// responses says "something is here" (#1501).
		http.NotFound(w, r)
		return
	}
	// Past the gate, an honest answer. The route is registered method-less so
	// the check above can see every request, so the method rule lives here.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	hostname, _ := os.Hostname()

	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	metrics := []struct {
		name  string
		help  string
		mtype string
		value interface{}
	}{
		{"crewshipd_uptime_seconds", "Time since crewshipd started", "gauge", time.Since(s.startedAt).Seconds()},
		{"crewshipd_goroutines", "Number of goroutines", "gauge", runtime.NumGoroutine()},
		{"crewshipd_memory_alloc_bytes", "Bytes of allocated heap", "gauge", mem.Alloc},
		{"crewshipd_memory_sys_bytes", "Total bytes obtained from system", "gauge", mem.Sys},
		{"crewshipd_gc_runs_total", "Total GC runs", "counter", mem.NumGC},
		{"crewshipd_ws_connections", "Active WebSocket connections", "gauge", s.wsHub.ConnectionCount()},
		{"crewshipd_ws_dropped_frames_total", "WebSocket broadcast frames dropped because a client's send buffer was full", "counter", s.wsHub.DroppedFrames()},
		{"crewshipd_credential_audit_dropped_total", "Credential audit events lost by best-effort writers (mutation succeeded, timeline row did not)", "counter", api.CredentialAuditDroppedTotal()},
		{"crewshipd_mission_outcome_lesson_write_failed_total", "Mission-outcome crew lessons the hook failed to write (status transition succeeded, lesson did not)", "counter", api.MissionOutcomeLessonWriteFailedTotal()},
		{"crewshipd_page_save_without_run_token_total", "Agent page saves without an agent run token while artifact_agent_access_modes is on", "counter", api.PageSaveWithoutRunTokenTotal()},
	}

	for _, m := range metrics {
		fmt.Fprintf(w, "# HELP %s %s\n", m.name, m.help)
		fmt.Fprintf(w, "# TYPE %s %s\n", m.name, m.mtype)
		fmt.Fprintf(w, "%s{hostname=%q} %v\n", m.name, hostname, m.value)
	}
	if sample := s.hostResourceLatest.Load(); sample != nil {
		hostMetrics := []struct {
			name, help string
			value      float64
		}{
			{"crewshipd_host_cpu_utilization_ratio", "Host CPU utilization across all cores (0 to 1)", sample.CPUPercent / 100},
			{"crewshipd_host_memory_used_bytes", "Host memory in use, excluding reclaimable memory", float64(sample.MemoryUsedMB) * 1024 * 1024},
			{"crewshipd_host_memory_total_bytes", "Total host memory", float64(sample.MemoryTotalMB) * 1024 * 1024},
		}
		hostMetrics = append(hostMetrics, struct {
			name, help string
			value      float64
		}{"crewshipd_host_sample_timestamp_seconds", "Unix time of the most recent host resource reading", float64(sample.SampledAt.Unix())})
		for _, metric := range hostMetrics {
			fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s{hostname=%q} %g\n", metric.name, metric.help, metric.name, metric.name, hostname, metric.value)
		}
	}

	// Domain metrics (assignments, queue depth, pipeline runs, run
	// events, LLM cost, container health, migration version) — see
	// metrics_domain.go. Cached for domainMetricsTTL.
	fmt.Fprint(w, s.domainMetricsBlock(r.Context(), hostname))
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	s.wsHub.HandleUpgrade(w, r)
}

func (s *Server) handleTerminalWebSocket(w http.ResponseWriter, r *http.Request) {
	if s.terminalHandler == nil {
		http.Error(w, "terminal not available", http.StatusServiceUnavailable)
		return
	}
	s.terminalHandler.ServeHTTP(w, r)
}

// IPC handlers -- wired to real providers

func (s *Server) handleIPCHealth(w http.ResponseWriter, _ *http.Request) {
	status := map[string]interface{}{
		"status":      "ok",
		"uptime":      time.Since(s.startedAt).String(),
		"connections": s.wsHub.ConnectionCount(),
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleCredentialSync(w http.ResponseWriter, _ *http.Request) {
	if s.tokenSyncer == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "LLM proxy not enabled"})
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(s.runCtx, 10*time.Second)
		defer cancel()
		if err := s.tokenSyncer.SyncNow(ctx); err != nil {
			s.logger.Error("credential sync failed", "error", err)
		}
	}()
	writeJSON(w, http.StatusOK, map[string]string{"status": "sync_triggered"})
}

func (s *Server) handleCredentialToken(w http.ResponseWriter, r *http.Request) {
	workspaceID := r.PathValue("workspaceId")
	provider := r.URL.Query().Get("provider")

	if provider == "" {
		provider = "ANTHROPIC"
	}

	if s.tokenPool == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "token pool not initialized"})
		return
	}

	conn := s.tokenPool.SelectToken(workspaceID, llmproxy.ProviderType(provider))
	if conn == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no active credential for provider"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"credential_id": conn.ID,
		"provider":      conn.Provider,
		"type":          conn.Type,
		"access_token":  conn.AccessToken,
	})
}

func (s *Server) handleDebugLogs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 200
	}

	if s.debugLogs == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"logs": []interface{}{}})
		return
	}

	entries := s.debugLogs.Entries(limit)

	filterLevel := r.URL.Query().Get("level")
	filterAgent := r.URL.Query().Get("agent_id")

	if filterLevel != "" || filterAgent != "" {
		var filtered []interface{}
		for _, e := range entries {
			if filterLevel != "" && e.Level != filterLevel {
				continue
			}
			if filterAgent != "" {
				agentVal, hasAgent := e.Attrs["agent_id"]
				if hasAgent && agentVal != filterAgent {
					continue
				}
			}
			filtered = append(filtered, e)
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"logs": filtered})
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"logs": entries})
}

func (s *Server) handleDebugInfo(w http.ResponseWriter, _ *http.Request) {
	info := map[string]interface{}{
		"status":      "ok",
		"uptime":      time.Since(s.startedAt).String(),
		"uptime_secs": time.Since(s.startedAt).Seconds(),
		"connections": s.wsHub.ConnectionCount(),
		"started_at":  s.startedAt.Format(time.RFC3339),
	}

	providers := map[string]string{
		"container": s.cfg.Container.Provider,
		"storage":   s.cfg.Storage.Provider,
		"state":     s.cfg.State.Provider,
	}
	info["providers"] = providers

	info["container_available"] = s.container != nil
	info["storage_available"] = s.storage != nil
	info["state_available"] = s.state != nil
	info["llm_proxy_enabled"] = s.tokenSyncer != nil

	config := map[string]interface{}{
		"runtime_image":     s.cfg.Container.RuntimeImage,
		"default_memory_mb": s.cfg.Container.DefaultMemoryMB,
		"default_cpus":      s.cfg.Container.DefaultCPUs,
		"network":           s.cfg.Container.Network,
		"log_path":          s.cfg.Storage.LogPath,
		"storage_base_path": s.cfg.Storage.BasePath,
	}
	info["config"] = config

	writeJSON(w, http.StatusOK, info)
}

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		slog.Error("failed to encode JSON response", "error", err)
	}
}

// writeEmptyOK implements the graceful-degradation pattern shared by several
// read-only handlers: log the failure (with any extra attrs, then the error),
// then answer 200 with the handler's empty/partial fallback payload so the
// dashboard keeps rendering instead of erroring. The payload is passed
// through verbatim — each call site keeps its exact response shape (whether
// or not it includes an "error" key).
func writeEmptyOK(w http.ResponseWriter, logger *slog.Logger, msg string, err error, payload any, logAttrs ...any) {
	logger.Error(msg, append(logAttrs, "error", err)...)
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleCrewStats(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("id")
	if s.container == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"crew_id": crewID, "stats": nil})
		return
	}
	// Look up container by crew ID from the stats collector instead of
	// trusting a client-supplied container_id query parameter.
	if s.statsCollector != nil {
		containerID, m := s.statsCollector.LatestByCrewID(crewID)
		if m != nil {
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"crew_id": crewID, "container_id": containerID,
				"cpu_percent": m.CPUPercent, "memory_used": m.MemoryUsed,
				"memory_limit": m.MemoryLimit, "memory_percent": m.MemoryPct,
				"net_rx_bytes": m.NetRx, "net_tx_bytes": m.NetTx,
				"pids": m.PIDs, "timestamp": m.Timestamp,
			})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"crew_id": crewID, "stats": nil})
}

var sanitizeMetadataAllowed = map[string]struct{}{
	"source":         {},
	"summary":        {},
	"duration":       {},
	"duration_ms":    {},
	"tool_name":      {},
	"num_turns":      {},
	"total_cost_usd": {},
	"usage":          {},
	"model":          {},
	"session_id":     {},
	"exit_code":      {},
}

func sanitizeMetadata(raw any) map[string]interface{} {
	m, ok := raw.(map[string]interface{})
	if !ok || m == nil {
		return nil
	}
	safe := make(map[string]interface{}, len(m))
	for k, v := range m {
		if _, ok := sanitizeMetadataAllowed[k]; ok {
			safe[k] = v
		}
	}
	return safe
}

// handleContainerFileList runs `find` inside a crew's container and returns the file tree.
