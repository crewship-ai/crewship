package terminal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/crewstart"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/gorilla/websocket"
)

// validSlugRe matches safe slug values (alphanumeric, hyphens, underscores).
//
// The leading underscore is admitted deliberately, and this regex is kept in
// step with orchestrator.validSlugRe on purpose. Both were
// `^[a-zA-Z0-9][...]` — first character alphanumeric — and that excluded the
// onboarding setup agent's slug, `_crewship-setup-guide`. The underscore
// there is load-bearing: api.validSlugFormat refuses a leading underscore on
// anything a user can type, so the setup crew cannot collide with a real one
// by construction rather than by a reserved-name check somebody forgets.
//
// The orchestrator's copy was widened when it turned out to reject every
// message to that agent. This one is the same regex on the terminal-attach
// path and would have rejected every terminal opened against it — the same
// bug, found only because the fix for the first one went looking for
// siblings. Two validators disagreeing about what a legal slug is is what
// produced the original outage; leaving a known identical copy unfixed would
// have re-armed it on a different door.
//
// What this actually defends is path traversal and shell metacharacters in a
// value that lands in container paths and exec argv. A leading underscore is
// neither, and was already legal mid-slug.
var validSlugRe = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_-]*$`)

// Handler manages WebSocket-based terminal sessions into crew containers.
type Handler struct {
	container provider.ContainerProvider
	logger    *slog.Logger
	validator *auth.JWTValidator
	db        *sql.DB
	// sessionStore backs revocation enforcement for browser tickets
	// (kind=ws tickets carrying a non-empty sid). It mirrors the chat
	// hub's sessions.Store so a force-logged-out / password-changed /
	// admin-revoked user cannot open a NEW container shell within the
	// ticket TTL, and a live shell is torn down when the row is revoked
	// mid-session. May be nil in dev / no-DB paths — the checks are then
	// skipped (same tolerance the slug lookup uses for a nil db).
	sessionStore       sessions.Store
	authenticateStream func(context.Context, *auth.Claims) (context.Context, func(), error)
	// revokePollInterval is the cadence of the mid-session revocation
	// poll. Defaults to 30s (set in New, matching ws/client.go); tests
	// override it to a few ms to exercise teardown without waiting.
	revokePollInterval time.Duration
	upgrader           websocket.Upgrader
	sessions           sync.Map // sessionID -> *Session
	sessionID          atomic.Int64
	// containerHolder pins the crew container against the idle-TTL reaper
	// for the life of an attached terminal (#1662). A shell sitting at a
	// prompt produces no agent runs, so nothing else refreshes the crew's
	// activity clock and a long debugging session would be stopped out from
	// under the user. Optional: nil in dev / no-orchestrator paths.
	containerHolder func(crewID string) func()
}

// SetContainerHolder wires the idle-reaper hold. Called once at bootstrap
// with the orchestrator's RetainCrewContainer.
func (h *Handler) SetContainerHolder(fn func(crewID string) func()) {
	h.containerHolder = fn
}

// SetStreamAuthenticator joins the router's credential registry. Configure once
// before serving, exactly as the chat WebSocket hub is wired.
func (h *Handler) SetStreamAuthenticator(f func(context.Context, *auth.Claims) (context.Context, func(), error)) {
	h.authenticateStream = f
}

// Session represents an active terminal connection.
//
// userID and authSid identify who this shell belongs to and which
// user_sessions row authorized it (authSid empty for CLI-token-derived
// tickets). NotifySessionRevoked / NotifyUserRevoked match on them to
// tear a shell down the moment its backing session is revoked, without
// waiting for the 30s watchSessionRevocation poll.
type Session struct {
	id      string
	execID  string
	userID  string
	authSid string
	conn    io.ReadWriteCloser // Docker hijacked / Apple pipe connection
	ws      *websocket.Conn
	cancel  context.CancelFunc
}

// liveRunSessionTimeout bounds the one `tmux list-sessions` probe attach makes
// to resolve a slug to a run. It is a read against a local daemon and answers
// in milliseconds; a container that cannot answer it this fast is not going to
// give the user a usable terminal either.
const liveRunSessionTimeout = 2 * time.Second

// liveRunIDs returns the run ids of agentSlug's live tmux sessions inside
// containerName, sorted (see orchestrator.RunIDsFromSessionNames). Deliberately
// ALL of them, not "the newest": which run a user meant is not something this
// layer can infer, so the caller decides — and refuses when it cannot.
//
// A non-zero exit from tmux is NOT an error here: `tmux list-sessions` exits
// non-zero with "no server running on /tmp/tmux-1001/default" when no agent
// has ever run in this container, which is an ordinary empty result. Only a
// failure to run the exec at all is reported as an error, so the caller can
// tell "this agent has no runs" apart from "we could not find out".
func (h *Handler) liveRunIDs(ctx context.Context, containerName, agentSlug string) ([]string, error) {
	listCtx, cancel := context.WithTimeout(ctx, liveRunSessionTimeout)
	defer cancel()
	res, err := h.container.Exec(listCtx, provider.ExecConfig{
		ContainerID: containerName,
		Cmd:         provider.TmuxListSessionsCmd(),
		User:        "1001:1001",
	})
	if err != nil {
		return nil, fmt.Errorf("list tmux sessions: %w", err)
	}
	out, readErr := io.ReadAll(res.Reader)
	_ = res.Reader.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read tmux sessions: %w", readErr)
	}
	return orchestrator.RunIDsFromSessionNames(string(out), agentSlug), nil
}

// InitMessage is sent by the client as the first text message after connecting.
type InitMessage struct {
	Mode      string `json:"mode"`       // "shell"
	CrewID    string `json:"crew_id"`    // crew UUID
	CrewSlug  string `json:"crew_slug"`  // crew slug for container lookup
	AgentSlug string `json:"agent_slug"` // optional: agent-level shell
	// RunID names WHICH RUN of that agent to attach to (mode "attach").
	// Optional, and optional on purpose: the existing clients send only a
	// slug. When it is empty the handler resolves the agent's live sessions
	// itself and attaches only if there is exactly one — with several it
	// refuses and names them rather than picking one silently, because
	// attaching to the wrong run of an agent is indistinguishable from
	// attaching to the right one until the user types something into it.
	//
	// Ignored in "shell" mode: a shell is not a run.
	RunID string `json:"run_id,omitempty"`
	Rows  uint16 `json:"rows"`
	Cols  uint16 `json:"cols"`
}

// resizeMessage is a control message for terminal resize.
type resizeMessage struct {
	Type string `json:"type"` // "resize"
	Rows uint16 `json:"rows"`
	Cols uint16 `json:"cols"`
}

// New creates a new terminal Handler.
//
// sessionStore enforces session revocation for browser tickets (mirrors
// the chat hub, ws.NewHub). Unlike the hub — which panics on a nil store
// because production always has a DB-backed one — the terminal handler
// tolerates a nil store and skips the revocation checks. This matches
// the handler's existing dev-mode tolerance for a nil db (the crew-slug
// lookup falls back to the client-supplied slug when h.db == nil) and
// keeps the many handler-in-isolation tests that pass nil deps working.
// Production additionally wires SetStreamAuthenticator through the router's
// revocation notifier registration, sharing source validation and stream leases
// with HTTP and chat WebSockets. CLI sources cannot use the standalone fallback.
func New(container provider.ContainerProvider, validator *auth.JWTValidator, db *sql.DB, logger *slog.Logger, sessionStore sessions.Store) *Handler {
	return &Handler{
		container:          container,
		logger:             logger,
		validator:          validator,
		db:                 db,
		sessionStore:       sessionStore,
		revokePollInterval: 30 * time.Second,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin: func(r *http.Request) bool {
				origin := r.Header.Get("Origin")
				if origin != "" {
					// Browser case: Origin must match Host (same-origin
					// only). Cross-origin browser JS that crafts a WS
					// handshake will still carry the originating page's
					// scheme://host as Origin per the WS spec, so a strict
					// equality check defeats CSRF-style cross-site
					// upgrades.
					host := r.Host
					return origin == "http://"+host || origin == "https://"+host
				}
				// Non-browser clients (CLI / scripts) routinely omit
				// Origin. Pre-Patch-I this was an unconditional allow —
				// any caller that could reach /ws/terminal could pass
				// the CheckOrigin gate just by not setting the header.
				// Now require the explicit X-Crewship-Client header so
				// the caller has to know our protocol, not just stumble
				// into it. Bearer-token auth still happens in the post-
				// upgrade init message so this only adds a CSRF-style
				// gate; legitimate CLI clients (crewship cmd) set the
				// header in cmd_terminal.go.
				return r.Header.Get("X-Crewship-Client") != ""
			},
		},
	}
}

// ServeHTTP handles the WebSocket upgrade and terminal session lifecycle.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.validator == nil {
		http.Error(w, "auth not configured", http.StatusServiceUnavailable)
		return
	}

	// Upgrade to WebSocket first (auth happens post-open to avoid token in URL).
	// Origin/CSRF gate is enforced via h.upgrader.CheckOrigin (defined in New()
	// above: same-origin equality for browsers, X-Crewship-Client header for CLI).
	ws, err := h.upgrader.Upgrade(w, r, nil) // nosemgrep: websocket-missing-origin-check — CheckOrigin set on h.upgrader in New()
	if err != nil {
		h.logger.Error("terminal ws upgrade failed", "error", err)
		return
	}
	defer ws.Close()

	// Before resource admission only credential checks apply. Afterwards every
	// emitted info/error/pong also requires a fresh resource snapshot.
	var resourceUser, resourceCrew string
	current := func(ctx context.Context) bool {
		if resourceUser == "" {
			return auth.StreamCredentialCurrent(ctx)
		}
		return h.streamAccessCurrent(ctx, resourceUser, resourceCrew)
	}
	writeError := func(message string) {
		if current(r.Context()) {
			h.writeError(ws, message)
		}
	}
	writeAccessDenied := func() {
		if current(r.Context()) {
			h.writeErrorCode(ws, accessDeniedCode, accessDeniedMessage)
		}
	}
	writeInfo := func(message string) {
		if current(r.Context()) {
			h.writeInfo(ws, message)
		}
	}
	ws.SetPingHandler(func(message string) error {
		if !current(r.Context()) {
			return context.Canceled
		}
		return ws.WriteControl(websocket.PongMessage, []byte(message), time.Now().Add(time.Second))
	})

	// Limit read size to 1 MB to prevent unbounded memory allocation.
	ws.SetReadLimit(1 << 20)

	// Read auth message (first text message from client).
	ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, authMsg, err := ws.ReadMessage()
	if err != nil {
		h.logger.Warn("terminal auth read failed", "error", err)
		writeError("failed to read auth message")
		return
	}

	var authPayload struct {
		Type  string `json:"type"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(authMsg, &authPayload); err != nil || authPayload.Type != "auth" || authPayload.Token == "" {
		writeError("invalid auth message")
		return
	}

	// Terminal WS uses the same kind=ws ticket as the chat hub. CLI
	// tokens go through here too (their tickets carry empty sid).
	claims, err := h.validator.ValidateWS(authPayload.Token)
	if err != nil {
		h.logger.Warn("terminal auth failed", "error", err)
		writeError("invalid token")
		return
	}
	userID := claims.ID

	if h.authenticateStream != nil {
		tracked, release, authErr := h.authenticateStream(r.Context(), claims)
		if release != nil {
			defer release()
		}
		if tracked != nil {
			r = r.WithContext(tracked)
		}
		if authErr != nil || tracked == nil || release == nil || !auth.StreamCredentialCurrent(tracked) {
			h.logger.Warn("terminal credential unavailable", "error", authErr)
			writeError("credential unavailable")
			return
		}
		// Wake an idle auth/init read as well as an established PTY bridge.
		stop := context.AfterFunc(tracked, func() { _ = ws.Close() })
		defer stop()
	} else if claims.Sid == "" {
		// Standalone legacy browser fixtures retain their existing session-store
		// contract, but no CLI ticket may skip source-token authentication.
		writeError("credential unavailable")
		return
	}

	// Mirror the chat hub (ws/hub.go HandleUpgrade): browser tickets carry
	// a sid that joins to user_sessions; refuse the connection if the row
	// is gone or already revoked (force-logout, password change, admin
	// revoke) even though the 15-min ws ticket is still cryptographically
	// valid. This is a shell / code-exec surface, so a revoked user must
	// not be able to open a NEW container shell within the ticket TTL.
	// The shared authenticator above validates CLI source rows and browser
	// sessions. This branch preserves standalone browser fixture behavior.
	// A nil sessionStore (dev / no-DB) also skips, per the New() contract.
	// Fail CLOSED at connect time (reject on any lookup error): unlike the
	// ongoing poll below, we can't establish a trustworthy session here.
	if h.authenticateStream == nil && claims.Sid != "" && h.sessionStore != nil {
		sess, sErr := h.sessionStore.Get(r.Context(), claims.Sid)
		if sErr != nil {
			if !errors.Is(sErr, sessions.ErrNotFound) {
				h.logger.Error("terminal ws session lookup", "error", sErr, "sid", claims.Sid)
			}
			writeError("session_revoked")
			return
		}
		if !sess.Active(time.Now()) {
			writeError("session_revoked")
			return
		}
	}

	// Read init message (second text message from client).
	_, msg, err := ws.ReadMessage()
	if err != nil {
		h.logger.Warn("terminal init read failed", "error", err)
		writeError("failed to read init message")
		return
	}
	ws.SetReadDeadline(time.Time{}) // clear deadline

	var init InitMessage
	if err := json.Unmarshal(msg, &init); err != nil {
		writeError("invalid init message")
		return
	}

	if init.CrewSlug == "" || init.CrewID == "" {
		writeError("crew_slug and crew_id are required")
		return
	}
	if init.Mode == "" {
		init.Mode = "shell"
	}
	if init.Rows == 0 {
		init.Rows = 24
	}
	if init.Cols == 0 {
		init.Cols = 80
	}

	// Verify user has access to this crew's workspace.
	if err := h.verifyAccess(r.Context(), userID, init.CrewID); err != nil {
		if !errors.Is(err, errAccessDenied) {
			h.logger.Error("terminal access check failed", "user_id", userID, "crew_id", init.CrewID, "error", err)
			writeError("access could not be checked, try again")
			return
		}
		h.logger.Warn("terminal access denied", "user_id", userID, "crew_id", init.CrewID, "error", err)
		writeAccessDenied()
		return
	}

	resourceUser, resourceCrew = userID, init.CrewID

	// Resolve actual crew slug from DB to prevent slug spoofing.
	// Fail closed: if DB is available but lookup fails, reject the request.
	var actualSlug string
	if h.db != nil {
		err := h.db.QueryRowContext(r.Context(), "SELECT slug FROM crews WHERE id = ?", init.CrewID).Scan(&actualSlug)
		if err != nil {
			h.logger.Error("terminal: crew slug lookup failed", "crew_id", init.CrewID, "error", err)
			writeError("failed to resolve crew")
			return
		}
	} else {
		actualSlug = init.CrewSlug // dev mode only
	}

	// #1662: pin the container for the whole session, taken BEFORE the ensure
	// below so the window between "we started it" and "the shell is attached"
	// is covered too. No container id is passed: the terminal works in
	// container NAMES, and overwriting the reaper's recorded id with a name
	// would break the port-exposure occupancy check, which compares against
	// the id in port_exposures.
	_, managedRuntime := h.container.(provider.CrewRuntimeUseProvider)
	if !managedRuntime && h.containerHolder != nil && init.CrewID != "" {
		defer h.containerHolder(init.CrewID)()
	}

	if !current(r.Context()) {
		return
	}

	// Ensure container is running (start if needed).
	containerName := h.container.CrewContainerName(init.CrewID, actualSlug)
	status, err := h.container.ContainerStatus(r.Context(), containerName)
	{
		if err != nil || status == nil || status.State != "running" {
			h.logger.Info("terminal: starting container", "crew_slug", actualSlug)
			writeInfo("Starting container...")
		}
		// {id, slug} was the whole config this passed, which is why the
		// terminal — the surface an operator opens specifically to look at a
		// crew's environment — came up in the bare default image with none of
		// the crew's provisioned toolchain, and without the crew's declared
		// sidecars (#1717/#1708). The starter resolves both from the crews row.
		var use *provider.RuntimeUse
		if reserving, ok := h.container.(provider.CrewRuntimeUseProvider); ok && err == nil && status != nil && status.State == "running" {
			// A terminal inspects the current runtime, even when a newer
			// image is desired. It must not wait for the work it will inspect.
			use, err = reserving.RetainCrewRuntimeUse(provider.WithRuntimeUseNoWait(r.Context()), init.CrewID, status.ID)
		} else {
			use, _, err = crewstart.New(h.container, api.NewCrewConfigCompleter(h.db), h.logger).StartUse(r.Context(), provider.CrewConfig{ID: init.CrewID, Slug: actualSlug}, nil)
		}
		defer use.Release()
		if use != nil {
			containerName = use.ContainerID()
		}
		switch {
		case errors.Is(err, crewstart.ErrSidecarStart):
			// The one caller that proceeds anyway. Everywhere else a crew
			// without its declared database cannot do the work it was woken
			// for; here, the operator is opening a shell to find out WHY the
			// database did not come up. Refusing over that fault leaves them
			// with a message and no way in — and the runtime container is up,
			// only the sidecar half failed.
			h.logger.Warn("terminal: crew sidecars failed, opening the shell anyway",
				"crew_slug", actualSlug, "error", err)
			writeInfo("Sidecar services failed to start — opening the shell anyway: " + err.Error())
		case err != nil:
			h.logger.Error("terminal: failed to start container", "error", err)
			writeError("failed to start container: " + err.Error())
			return
		}
		// Managed admission covers preparation; add the legacy activity hold
		// only after acquisition so it cannot veto its own idle activation.
		if managedRuntime && h.containerHolder != nil && init.CrewID != "" {
			defer h.containerHolder(init.CrewID)()
		}
		// Poll for container readiness with timeout.
		readyCtx, readyCancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer readyCancel()
		ready := false
		for {
			if st, stErr := h.container.ContainerStatus(readyCtx, containerName); stErr == nil && st.State == "running" {
				ready = true
				break
			}
			select {
			case <-readyCtx.Done():
			case <-time.After(200 * time.Millisecond):
				continue
			}
			break
		}
		if !ready {
			writeError("container did not become ready in time")
			return
		}
	}

	interactive, ok := h.container.(provider.InteractiveExecProvider)
	if !ok {
		writeError("terminal not supported by container provider")
		return
	}

	// Validate agent slug to prevent path traversal.
	if init.AgentSlug != "" && !validSlugRe.MatchString(init.AgentSlug) {
		writeError("invalid agent_slug")
		return
	}

	// Build exec config based on mode.
	var execCmd []string
	var execEnv []string
	var workingDir string
	marker := newShellMarker()

	switch init.Mode {
	case "attach":
		// Attach to a running agent's tmux session.
		if init.AgentSlug == "" {
			writeError("agent_slug is required for attach mode")
			return
		}
		// E0: a tmux session names one RUN of the agent, not the agent
		// ("agent-<slug>-<runID>"), so the slug the client sent is no longer
		// enough to attach. Resolve it to a specific run, explicitly.
		runID := init.RunID
		if runID != "" && !orchestrator.ValidRunID(runID) {
			writeError("invalid run_id")
			return
		}
		if runID == "" {
			live, listErr := h.liveRunIDs(r.Context(), containerName, init.AgentSlug)
			if listErr != nil {
				h.logger.Error("terminal: list tmux sessions failed",
					"agent_slug", init.AgentSlug, "error", listErr)
				writeError("failed to list the agent's running sessions")
				return
			}
			switch len(live) {
			case 0:
				writeError("agent is not running (no active tmux session)")
				return
			case 1:
				runID = live[0]
			default:
				// Refuse rather than guess. Two runs of one agent are exactly
				// what E0 makes possible, and the wrong one is not visibly
				// wrong once you are inside it. Name them so the client can
				// re-init with run_id set.
				writeError(fmt.Sprintf(
					"agent %s has %d runs in progress (%s) — reconnect with run_id set to the one you want",
					init.AgentSlug, len(live), strings.Join(live, ", ")))
				return
			}
		}
		tmuxSession := orchestrator.TmuxSessionName(init.AgentSlug, runID)
		// Check if tmux session exists (agent is running).
		checkResult, err := h.container.Exec(r.Context(), provider.ExecConfig{
			ContainerID: containerName,
			Cmd:         []string{"tmux", "has-session", "-t", tmuxSession},
			User:        "1001:1001",
		})
		if err != nil {
			writeError("agent is not running")
			return
		}
		// Read and discard output, check exit code.
		if checkResult.Reader != nil {
			io.Copy(io.Discard, checkResult.Reader)
			checkResult.Reader.Close()
		}
		running, exitCode, inspectErr := h.container.ExecInspect(r.Context(), checkResult.ExecID)
		if inspectErr != nil {
			h.logger.Error("terminal: exec inspect failed", "exec_id", checkResult.ExecID, "error", inspectErr)
			writeError("failed to check agent session")
			return
		}
		if !running && exitCode != 0 {
			writeError("agent is not running (no active tmux session)")
			return
		}

		// Ending this client only detaches it: the agent belongs to the tmux
		// server, which has a session of its own.
		execCmd = []string{"sh", "-c", `tmux attach -t "$1"; exit $?`, marker, tmuxSession}
		execEnv = []string{"TERM=xterm-256color"}
		workingDir = ""

	default: // "shell"
		workingDir = "/crew/shared"
		if init.AgentSlug != "" {
			workingDir = "/crew/agents/" + init.AgentSlug
			// Ensure agent directory exists (it's created on first agent run,
			// but user may open terminal before that).
			mkdirResult, err := h.container.Exec(r.Context(), provider.ExecConfig{
				ContainerID: containerName,
				Cmd:         []string{"mkdir", "-p", workingDir},
				User:        "1001:1001",
			})
			if err != nil {
				h.logger.Debug("terminal: mkdir failed", "dir", workingDir, "error", err)
			} else if mkdirResult.Reader != nil {
				io.Copy(io.Discard, mkdirResult.Reader)
				mkdirResult.Reader.Close()
			}
		}
		// The container already carries the provisioned login/feature PATH.
		// A login shell would reset it via /etc/profile; a private PATH here
		// also hid mise tools. Inherit the runtime contract, without any
		// agent-run environment (which may contain scoped credentials).
		// With -s the marker is only an argument, see endShellScript.
		execCmd = []string{"/bin/bash", "-i", "-s", marker}
		execEnv = []string{
			"TERM=xterm-256color",
			"HOME=/home/agent",
		}
		execEnv, err = crewstart.NativeToolExecEnv(r.Context(), h.container, containerName, execEnv)
		if err != nil {
			h.logger.Warn("terminal PATH inspection failed; inheriting container PATH", "error", err)
		}
	}

	if !current(r.Context()) {
		return
	}
	execResult, err := interactive.ExecInteractive(r.Context(), provider.InteractiveExecConfig{
		ContainerID: containerName,
		Cmd:         execCmd,
		Env:         execEnv,
		WorkingDir:  workingDir,
		User:        "1001:1001",
		Rows:        init.Rows,
		Cols:        init.Cols,
	})
	if err != nil {
		h.logger.Error("terminal exec failed", "error", err, "container", containerName)
		writeError("failed to start shell: " + err.Error())
		return
	}
	defer h.endShell(r.Context(), containerName, execResult.ExecID, marker)
	defer execResult.Conn.Close()
	if !current(r.Context()) {
		return
	}

	sessionID := fmt.Sprintf("term-%d", h.sessionID.Add(1))
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	session := &Session{
		id:      sessionID,
		execID:  execResult.ExecID,
		userID:  userID,
		authSid: claims.Sid,
		conn:    execResult.Conn,
		ws:      ws,
		cancel:  cancel,
	}
	h.sessions.Store(sessionID, session)
	defer h.sessions.Delete(sessionID)

	// One existing periodic watcher now covers standing resource authority for
	// every shell, including CLI. Browser-session polling retains its separate
	// transient-error behavior; resource checks always fail closed.
	go h.watchSessionRevocation(ctx, cancel, claims.Sid, userID, init.CrewID)

	h.logger.Info("terminal session started",
		"session_id", sessionID,
		"user_id", userID,
		"crew_slug", actualSlug,
		"agent_slug", init.AgentSlug,
		"mode", init.Mode,
	)

	// Bridge: two goroutines copying data between WebSocket and container exec.
	var wg sync.WaitGroup
	wg.Add(2)

	// container → ws (stdout)
	go func() {
		defer wg.Done()
		defer cancel()
		buf := make([]byte, 4096)
		for {
			n, err := execResult.Conn.Read(buf)
			if n > 0 {
				if !current(ctx) {
					return
				}
				if writeErr := ws.WriteMessage(websocket.BinaryMessage, buf[:n]); writeErr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// ws → container (stdin + control messages)
	go func() {
		defer wg.Done()
		defer cancel()
		for {
			msgType, data, err := ws.ReadMessage()
			if err != nil {
				return
			}

			if !current(ctx) {
				return
			}
			switch msgType {
			case websocket.TextMessage:
				// JSON control message (resize).
				var ctrl resizeMessage
				if json.Unmarshal(data, &ctrl) == nil && ctrl.Type == "resize" && ctrl.Rows > 0 && ctrl.Cols > 0 {
					_ = interactive.ExecResize(ctx, execResult.ExecID, ctrl.Rows, ctrl.Cols)
				}
			case websocket.BinaryMessage:
				// Raw terminal input.
				if _, writeErr := execResult.Conn.Write(data); writeErr != nil {
					return
				}
			}
		}
	}()

	// Wait for either goroutine to finish (connection closed, exec exited).
	<-ctx.Done()
	// Force close both sides to unblock goroutines.
	_ = execResult.Conn.Close()
	_ = ws.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		time.Now().Add(time.Second))
	_ = ws.Close() // unblock ws.ReadMessage() in reader goroutine
	wg.Wait()

	h.logger.Info("terminal session ended", "session_id", sessionID, "user_id", userID)
}

// accessDeniedCode marks that answer for a client, which must not read the text:
// connecting again does not help until somebody changes the membership.
const accessDeniedCode = "access_denied"

// accessDeniedMessage is the one answer to every access refusal, a crew that
// does not exist included, so it says nothing about the crew that was asked for.
const accessDeniedMessage = "access denied: a terminal opens only for workspace owners and admins and for members of its crew who are not viewers. Ask an owner or admin for access."

// errAccessDenied is a decision about the person. Any other error of
// verifyAccess means that nothing could be decided.
var errAccessDenied = errors.New("terminal access denied")

// verifyAccess checks that the user belongs to the workspace that owns the crew,
// has at least MEMBER role (VIEWER cannot use terminal) and reaches the crew's
// files: workspace OWNER/ADMIN, or a member of the crew. A shell reads the whole
// container, so it must not be wider than the file routes (requireCrewReach).
//
// Fail-closed: a nil h.db is a configuration bug, not a "dev mode" shortcut.
// The pre-Patch-F branch returned nil on nil db so any valid JWT could open
// /ws/terminal against any crew — which would silently fire in production
// if server.New ever stops panicking on deps.DB == nil for any reason.
// The production constructor still panics on missing deps.DB, so this is
// strictly belt-and-braces.
func (h *Handler) verifyAccess(ctx context.Context, userID, crewID string) error {
	if h.db == nil {
		return fmt.Errorf("terminal: access verification not configured (db is nil)")
	}
	var role string
	var inCrew bool
	err := h.db.QueryRowContext(ctx, `
		SELECT wm.role, EXISTS (SELECT 1 FROM crew_members cm WHERE cm.crew_id = c.id AND cm.user_id = wm.user_id)
		FROM workspace_members wm
		JOIN crews c ON c.workspace_id = wm.workspace_id AND c.deleted_at IS NULL
		JOIN workspaces w ON w.id = wm.workspace_id AND w.deleted_at IS NULL
		JOIN users u ON u.id = wm.user_id AND u.suspended_at IS NULL
		WHERE wm.user_id = ? AND c.id = ? AND wm.access_mode = 'trusted'
		AND NOT EXISTS (SELECT 1 FROM workspace_members restricted
		  WHERE restricted.user_id=wm.user_id AND restricted.access_mode='restricted')
	`, userID, crewID).Scan(&role, &inCrew)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: user %s has no live access to the crew's workspace", errAccessDenied, userID)
	}
	if err != nil {
		return fmt.Errorf("access check query: %w", err)
	}
	if role == "VIEWER" {
		return fmt.Errorf("%w: user %s has insufficient role", errAccessDenied, userID)
	}
	if role != "OWNER" && role != "ADMIN" && !inCrew {
		return fmt.Errorf("%w: user %s is not a member of the crew", errAccessDenied, userID)
	}
	return nil
}

// NotifySessionRevoked immediately tears down every live shell that was
// authorized by the given user_sessions ID. It implements the API
// layer's SessionRevocationNotifier: the notifying session store calls
// it the moment a Revoke commits, so a force-logout kills an open shell
// in milliseconds. The watchSessionRevocation poll below stays as the
// backstop for revocations that bypass that chokepoint. Nil-safe and
// callable from any goroutine (h.sessions is a sync.Map; cancel is
// idempotent).
func (h *Handler) NotifySessionRevoked(sid string) {
	if h == nil || sid == "" {
		return
	}
	h.sessions.Range(func(_, v any) bool {
		s, ok := v.(*Session)
		if !ok || s.authSid != sid {
			return true
		}
		h.logger.Info("terminal session revoked, tearing down shell",
			"session_id", s.id, "sid", sid)
		s.cancel()
		return true
	})
}

// NotifyUserRevoked tears down every live shell belonging to userID that
// was authorized by a browser session (non-empty authSid) — the
// RevokeAllForUser companion (password change, forced re-auth). CLI
// shells (empty authSid) are left alone: their auth artifact is the CLI
// token, which RevokeAllForUser does not touch.
func (h *Handler) NotifyUserRevoked(userID string) {
	if h == nil || userID == "" {
		return
	}
	h.sessions.Range(func(_, v any) bool {
		s, ok := v.(*Session)
		if !ok || s.userID != userID || s.authSid == "" {
			return true
		}
		h.logger.Info("terminal user sessions revoked, tearing down shell",
			"session_id", s.id, "user_id", userID)
		s.cancel()
		return true
	})
}

// streamAccessCurrent is a conservative security fallback, not a cached H1
// authority lease: one fresh composed SQL query per data/control delivery.
// Failure closes the stream; it never mutates/revokes a source credential.
func (h *Handler) streamAccessCurrent(ctx context.Context, userID, crewID string) bool {
	if !auth.StreamCredentialCurrent(ctx) {
		return false
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := h.verifyAccess(checkCtx, userID, crewID); err != nil {
		h.logger.Debug("terminal standing access check failed", "error", err)
		return false
	}
	return auth.StreamCredentialCurrent(ctx)
}

// watchSessionRevocation checks idle standing authority on a 30s default
// cadence with a configured 5s query context deadline. Native SQLite busy
// handling can outlast cancellation; no hard elapsed closure bound is promised.
// CLI has no session row but still checks resources. A resource error closes fail-closed;
// browser-session lookup errors retain the existing retry behavior.
func (h *Handler) watchSessionRevocation(ctx context.Context, cancel context.CancelFunc, sid, userID, crewID string) {
	interval := h.revokePollInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !h.streamAccessCurrent(ctx, userID, crewID) {
				cancel()
				return
			}
			if sid == "" || h.sessionStore == nil {
				continue
			}
			lookupCtx, lookupCancel := context.WithTimeout(ctx, 5*time.Second)
			sess, err := h.sessionStore.Get(lookupCtx, sid)
			lookupCancel()

			revoked := false
			switch {
			case errors.Is(err, sessions.ErrNotFound):
				revoked = true
			case err == nil && sess != nil && !sess.Active(time.Now()):
				revoked = true
			case err != nil:
				// Transient — skip this tick, keep the shell alive.
				h.logger.Debug("terminal session-revoke poll: transient error, retrying next tick",
					"error", err, "sid", sid)
				continue
			}

			if !revoked {
				continue
			}

			h.logger.Info("terminal session revoked mid-session, tearing down shell", "sid", sid)
			cancel()
			return
		}
	}
}

// writeError sends a JSON error message to the WebSocket client.
func (h *Handler) writeError(ws *websocket.Conn, msg string) {
	data, _ := json.Marshal(map[string]string{"type": "error", "message": msg})
	_ = ws.WriteMessage(websocket.TextMessage, data)
}

// writeErrorCode is writeError with a code a client can act on.
func (h *Handler) writeErrorCode(ws *websocket.Conn, code, msg string) {
	data, _ := json.Marshal(map[string]string{"type": "error", "code": code, "message": msg})
	_ = ws.WriteMessage(websocket.TextMessage, data)
}

// writeInfo sends a JSON info message to the WebSocket client.
func (h *Handler) writeInfo(ws *websocket.Conn, msg string) {
	data, err := json.Marshal(map[string]string{"type": "info", "message": msg})
	if err != nil {
		return
	}
	_ = ws.WriteMessage(websocket.TextMessage, data)
}
