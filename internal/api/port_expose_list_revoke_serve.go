package api

import (
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type listItem struct {
	ID            string  `json:"id"`
	AgentID       string  `json:"agent_id"`
	AgentSlug     string  `json:"agent_slug"`
	ContainerPort int     `json:"container_port"`
	Description   string  `json:"description,omitempty"`
	Status        string  `json:"status"`
	ExpiresAt     string  `json:"expires_at"`
	RevokedAt     *string `json:"revoked_at,omitempty"`
	RevokedReason *string `json:"revoked_reason,omitempty"`
	CreatedAt     string  `json:"created_at"`
}

// List is GET /api/v1/crews/{crewId}/port-expose. Any workspace MEMBER can
// list exposures for their crew. Filtering by ?status=active|revoked|expired
// is optional; default is ACTIVE only (matches the CLI's common case).
func (h *PortExposeHandler) List(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	crewID := r.PathValue("crewId")
	if crewID == "" {
		replyError(w, http.StatusBadRequest, "crewId required")
		return
	}

	statusFilter := strings.ToUpper(r.URL.Query().Get("status"))
	if statusFilter == "" {
		statusFilter = "ACTIVE"
	}
	if statusFilter != "ACTIVE" && statusFilter != "REVOKED" && statusFilter != "EXPIRED" && statusFilter != "ALL" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "status must be active, revoked, expired, or all",
		})
		return
	}

	var rows *sql.Rows
	var err error
	const baseQuery = `
		SELECT pe.id, pe.agent_id, a.slug, pe.container_port, pe.description,
		       pe.status, pe.expires_at, pe.revoked_at, pe.revoked_reason, pe.created_at
		FROM port_exposures pe
		JOIN agents a ON a.id = pe.agent_id
		WHERE pe.workspace_id = ? AND pe.crew_id = ?
	`
	if statusFilter == "ALL" {
		rows, err = h.db.QueryContext(r.Context(), baseQuery+" ORDER BY pe.created_at DESC", workspaceID, crewID)
	} else {
		rows, err = h.db.QueryContext(r.Context(),
			baseQuery+" AND pe.status = ? ORDER BY pe.created_at DESC",
			workspaceID, crewID, statusFilter)
	}
	if err != nil {
		replyInternalError(w, h.logger, "port_expose: list query", err)
		return
	}
	defer rows.Close()

	out := make([]listItem, 0, 8)
	for rows.Next() {
		var it listItem
		var description, revokedAt, revokedReason sql.NullString
		if err := rows.Scan(&it.ID, &it.AgentID, &it.AgentSlug, &it.ContainerPort,
			&description, &it.Status, &it.ExpiresAt, &revokedAt, &revokedReason, &it.CreatedAt); err != nil {
			replyInternalError(w, h.logger, "port_expose: list scan", err)
			return
		}
		if description.Valid {
			it.Description = description.String
		}
		if revokedAt.Valid {
			v := revokedAt.String
			it.RevokedAt = &v
		}
		if revokedReason.Valid {
			v := revokedReason.String
			it.RevokedReason = &v
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "port_expose: list rows err", err)
		return
	}

	writeJSON(w, http.StatusOK, out)
}

// revokePayload carries the human-provided reason. Not required, but strongly
// encouraged — it's what shows up in audit queries.
type revokePayload struct {
	Reason string `json:"reason"`
}

// Revoke is POST /api/v1/crews/{crewId}/port-expose/{id}/revoke. Flips the
// row to REVOKED, drops the token from the registry, and broadcasts so any
// UI showing the live list updates. Requires MANAGER+ to match the policy
// used by issue review / escalation resolve.
func (h *PortExposeHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	crewID := r.PathValue("crewId")
	exposeID := r.PathValue("id")
	if crewID == "" || exposeID == "" {
		replyError(w, http.StatusBadRequest, "crewId and id required")
		return
	}

	var body revokePayload
	// Body is optional — ignore decode error on empty payloads.
	_ = readJSON(r, &body)
	if len(body.Reason) > 500 {
		replyError(w, http.StatusBadRequest, "reason too long (max 500)")
		return
	}

	// Two-phase: conditional UPDATE (status was ACTIVE or PENDING) + lookup
	// token afterwards so we can drop it from the registry and broadcast.
	now := time.Now().UTC().Format(time.RFC3339)
	var reasonVal interface{}
	if body.Reason != "" {
		reasonVal = body.Reason
	}
	res, err := h.db.ExecContext(r.Context(), `
		UPDATE port_exposures
		SET status = 'REVOKED', revoked_at = ?, revoked_reason = ?
		WHERE id = ? AND workspace_id = ? AND crew_id = ? AND status IN ('ACTIVE','PENDING')
	`, now, reasonVal, exposeID, workspaceID, crewID)
	if err != nil {
		replyInternalError(w, h.logger, "port_expose: revoke update", err)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		replyError(w, http.StatusConflict, "exposure not found or already revoked/expired")
		return
	}

	// Fetch the at-rest digest to clear the in-memory entry. Post-#1888 the
	// cleartext is not in the row to read back, and it does not need to be:
	// the registry is keyed by the digest.
	//
	// If that misses, fall back to the row id. persistTokenHash is
	// best-effort (5s deadline, and SQLite has a single writer), so a row
	// whose digest write failed carries no digest at all — the entry is
	// keyed by a value that exists only in memory, and the id is the one
	// handle both sides always have. The previous fallback read the `token`
	// column, which post-#1888 always holds `redacted:<id>` and therefore
	// matched nothing: revoke answered 200 while ServeExposed kept
	// reverse-proxying into the crew container until the process restarted.
	removed := false
	var tokenHash sql.NullString
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT token_hash FROM port_exposures WHERE id = ?`, exposeID).Scan(&tokenHash); err != nil {
		h.logger.Warn("port_expose: revoke could not read token_hash", "id", exposeID, "error", err)
	} else if tokenHash.String != "" {
		removed = h.registry.RemoveByHash(tokenHash.String)
	}
	if !removed && h.registry.RemoveByID(exposeID) {
		h.logger.Warn("port_expose: revoked exposure was dropped by id — its row carries no digest",
			"id", exposeID)
	}

	if h.hub != nil {
		broadcastWorkspaceEvent(h.hub, workspaceID, "port_expose.revoked", map[string]string{
			"id":      exposeID,
			"crew_id": crewID,
			"reason":  body.Reason,
		})
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
}

// ServeExposed handles GET /exposed/{token}/... — the capability URL the
// agent hands to the user. No authentication: the token IS the capability.
// Unknown tokens get 404, expired get 410, WebSocket upgrade gets 426.
// Everything else is reverse-proxied into the target container.
//
// The container IP stored on the entry is re-verified against Docker on
// every request when a DockerInspector is wired up. Crew containers can
// restart and grab a different bridge IP; we'd rather do one docker
// inspect per request (~1ms locally) than silently forward to whoever
// inherited the old IP.
func (h *PortExposeHandler) ServeExposed(w http.ResponseWriter, r *http.Request) {
	// Every response on this path, including the 404/410/502 written here,
	// runs under the sandbox policy. The proxy adds the upstream's own CSP
	// headers next to this one, and the browser enforces all of them.
	w.Header().Set("Content-Security-Policy", ExposedContentSecurityPolicy)

	token := r.PathValue("token")
	if token == "" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	entry, ok := h.registry.Lookup(token)
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if entry.Expired(time.Now().UTC()) {
		http.Error(w, "gone (expired)", http.StatusGone)
		return
	}

	// No protocol upgrades of any kind (WebSocket, h2c, anything else): the
	// reverse proxy would hijack the connection on a 101 and tunnel raw
	// bytes, outside every header and policy this handler applies. Refuse
	// any request that names an Upgrade or lists "upgrade" in Connection,
	// rather than silently downgrading to HTTP.
	if requestsProtocolUpgrade(r) {
		http.Error(w, "protocol upgrades not supported", http.StatusUpgradeRequired)
		return
	}

	// Browsers send Service-Worker: script when they fetch a service worker
	// script. A worker registered from this path would run on the Studio
	// origin, so refuse the fetch outright.
	if r.Header.Get("Service-Worker") != "" {
		http.Error(w, "service workers are not allowed", http.StatusForbidden)
		return
	}

	// Resolve the live container IP. If the DockerInspector is not wired
	// (unit tests) we fall back to the cached IP on the entry.
	target := entry.Target()
	if h.docker != nil && entry.ContainerID != "" {
		freshIP, err := h.docker.ContainerIP(r.Context(), entry.ContainerID, h.cfg.NetworkName)
		if err != nil {
			h.logger.Warn("port_expose proxy: container IP re-resolve failed",
				"token", safeTokenPrefix(token), "container_id", entry.ContainerID, "error", err)
			http.Error(w, "bad gateway: container unreachable", http.StatusBadGateway)
			return
		}
		if freshIP != entry.ContainerIP {
			// Container was recreated and re-IP'd. Update the cache so
			// future requests skip the "IP changed" branch until the next
			// restart.
			h.registry.UpdateIP(token, freshIP)
		}
		target = &url.URL{
			Scheme: "http",
			Host:   freshIP + ":" + strconv.Itoa(entry.ContainerPort),
		}
	}

	// Strip the /exposed/{token} prefix before handing the request to the
	// reverse proxy so the target sees the URL it would normally see.
	prefix := "/exposed/" + token
	r.URL.Path = strings.TrimPrefix(r.URL.Path, prefix)
	if r.URL.Path == "" {
		r.URL.Path = "/"
	}
	r.URL.RawPath = ""

	// Strip headers that would leak the capability token to the upstream
	// container and from there to anything the container talks to:
	//   - Referer: an HTML page served from inside the container that loads
	//     a third-party asset will include the full /exposed/{token}/...
	//     URL in the Referer header on that outbound request — token leaks.
	//   - Cookie: the caller's session cookie has nothing to do with the
	//     exposed application; passing it in would let the container read
	//     the user's authn state.
	//   - Authorization: same reasoning — the container never needs the
	//     caller's auth header.
	r.Header.Del("Referer")
	r.Header.Del("Cookie")
	r.Header.Del("Authorization")

	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = sanitizeExposedResponse
	proxy.ErrorLog = slog.NewLogLogger(h.logger.Handler(), slog.LevelWarn)
	proxy.ErrorHandler = func(rw http.ResponseWriter, rq *http.Request, err error) {
		h.logger.Warn("port_expose proxy error",
			"token", safeTokenPrefix(token), "target", target.String(),
			"failure", classifyProxyFailure(err).String(), "error", err)
		http.Error(rw, portExposeProxyError(target, err), http.StatusBadGateway)
	}
	proxy.ServeHTTP(newExposedResponseWriter(w), r)
}

// requestsProtocolUpgrade reports whether r asks for a protocol switch: any
// non-empty Upgrade header, or an "upgrade" token in any Connection header
// (comma-separated lists, case-insensitive).
func requestsProtocolUpgrade(r *http.Request) bool {
	for _, v := range r.Header.Values("Upgrade") {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	for _, v := range r.Header.Values("Connection") {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// ExposedContentSecurityPolicy is the policy every /exposed/ response
// carries. The exposed app is served from the Studio host, so without a
// sandbox its scripts would run on the Studio origin: they could call the
// API with the viewer's session cookie and register a service worker over
// the whole site. The sandbox gives the document an opaque origin instead.
// allow-same-origin is deliberately absent, since adding it would undo all of
// that. Scripts, forms, popups, modals, downloads, pointer lock and
// presentation stay allowed so ordinary apps keep working. The real fix is a separate origin for exposed apps.
const ExposedContentSecurityPolicy = "sandbox allow-scripts allow-forms allow-popups " +
	"allow-popups-to-escape-sandbox allow-modals allow-downloads " +
	"allow-pointer-lock allow-presentation"

// exposedStrippedResponseHeaders are upstream response headers that act on
// the Studio origin as a whole rather than on the exposed document, so the
// container must not be able to send them:
//   - Set-Cookie could overwrite or shadow the Studio session cookies;
//   - Service-Worker-Allowed could widen a worker's scope to the whole site;
//   - Clear-Site-Data could wipe the viewer's Studio cookies and storage.
var exposedStrippedResponseHeaders = []string{
	"Set-Cookie",
	"Service-Worker-Allowed",
	"Clear-Site-Data",
}

// sanitizeExposedResponse is the reverse proxy's ModifyResponse hook for
// /exposed/. It removes the origin-wide headers above. Because the sandbox
// gives the document an opaque origin, the app's own subresource loads that
// use CORS (module scripts, fetch) count as cross-origin; when the upstream
// does not choose a CORS policy itself, allow any origin to read the response
// without credentials. The URL token is the capability, so this exposes
// nothing that a direct request with the URL cannot already read.
//
// It also puts the sandbox policy and the hardening headers on the upstream
// response itself. The headers set before proxying live in the
// ResponseWriter's header map, which the proxy clears after forwarding any
// 1xx response; ModifyResponse runs after the last 1xx, so headers set here
// always reach the final response. The sandbox is added next to the
// upstream's own CSP (the browser enforces every policy it receives).
func sanitizeExposedResponse(resp *http.Response) error {
	for _, name := range exposedStrippedResponseHeaders {
		resp.Header.Del(name)
	}
	resp.Header.Add("Content-Security-Policy", ExposedContentSecurityPolicy)
	resp.Header.Set("X-Content-Type-Options", "nosniff")
	resp.Header.Set("X-Frame-Options", "DENY")
	if resp.Header.Get("Access-Control-Allow-Origin") == "" {
		resp.Header.Set("Access-Control-Allow-Origin", "*")
	}
	return nil
}

// exposedResponseWriter guards the client side of the /exposed/ proxy.
//
// httputil.ReverseProxy forwards an upstream 1xx (for example 103 Early
// Hints) by copying its headers into the ResponseWriter's header map,
// writing the 1xx and then clearing that map. The clear would wipe every
// header set before proxying (the sandbox CSP and the middleware's
// hardening headers), and the 1xx itself would carry upstream headers such
// as Set-Cookie that ModifyResponse never sees. So this writer drops
// informational responses (except 101, which cannot occur: the handler
// refuses every upgrade request before proxying),
// and when the final status is written it restores any header value that
// was set before proxying and has gone missing.
//
// Write is deliberately not overridden. The only writers are the reverse
// proxy and its ErrorHandler (http.Error), and both call WriteHeader with
// the final status before writing a body, so the restore always runs; a
// 1xx, the only thing that clears the map, can only come from the proxy.
type exposedResponseWriter struct {
	http.ResponseWriter
	preset      http.Header
	wroteHeader bool
}

func newExposedResponseWriter(w http.ResponseWriter) *exposedResponseWriter {
	return &exposedResponseWriter{ResponseWriter: w, preset: w.Header().Clone()}
}

func (w *exposedResponseWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		return
	}
	if !w.wroteHeader {
		w.wroteHeader = true
		h := w.ResponseWriter.Header()
		for name, values := range w.preset {
			// Keep what is there, add what went missing, and send each
			// value once: the sandbox policy arrives both from the preset
			// map and from sanitizeExposedResponse.
			merged := make([]string, 0, len(values)+1)
			for _, v := range append(h.Values(name), values...) {
				if !slices.Contains(merged, v) {
					merged = append(merged, v)
				}
			}
			h[http.CanonicalHeaderKey(name)] = merged
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the underlying writer, which the
// reverse proxy uses to flush streamed responses.
func (w *exposedResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// proxyFailureKind is a coarse read of why the reverse proxy could not talk
// to the container. Deliberately coarse: the goal is to point the operator
// at the right class of problem, not to diagnose their network for them.
type proxyFailureKind int

const (
	// proxyFailureOther — not confidently classifiable.
	proxyFailureOther proxyFailureKind = iota
	// proxyFailureRefused — something sent back an RST. Whatever else is
	// wrong, the packets arrived, so routing is not the problem.
	proxyFailureRefused
	// proxyFailureBlackholed — the SYN went nowhere: it timed out, or the
	// kernel had no route for it at all.
	proxyFailureBlackholed
)

func (k proxyFailureKind) String() string {
	switch k {
	case proxyFailureRefused:
		return "refused"
	case proxyFailureBlackholed:
		return "blackholed"
	default:
		return "other"
	}
}

// classifyProxyFailure buckets a reverse-proxy transport error.
//
// Only dial-phase failures say anything about reachability, so anything that
// is not a dial error stays unclassified. A timeout while waiting on a
// response body, for instance, means we connected fine and the application
// inside the container is slow — calling that a routing problem would send
// the operator down entirely the wrong path.
func classifyProxyFailure(err error) proxyFailureKind {
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "dial" {
		return proxyFailureOther
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return proxyFailureRefused
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return proxyFailureBlackholed
	}
	if opErr.Timeout() {
		return proxyFailureBlackholed
	}
	return proxyFailureOther
}

// targetIsContainerNetwork reports whether host ("ip:port") is a literal
// private address — the shape a Docker bridge IP always has. Loopback and
// public addresses both fail this test, and both should: a loopback target
// means crewshipd and the upstream share a namespace, where a VM boundary
// cannot be the explanation.
func targetIsContainerNetwork(host string) bool {
	h := host
	if hostOnly, _, err := net.SplitHostPort(host); err == nil {
		h = hostOnly
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsPrivate()
}

// portExposeProxyError renders the 502 body for a reverse-proxy failure.
//
// The target address is included in every branch. Without it the operator
// sees a bare "bad gateway" and cannot tell a stopped container from a
// network they cannot reach — the dead end reported in #1710, where the one
// useful fact lived only in the server log. The address is an ephemeral
// RFC1918 bridge IP with no meaning off this host, and the caller already
// holds the capability token, so the disclosure is bounded.
//
// The VM-routing paragraph is added only when the dial was blackholed
// against a private address, because that is the only combination the
// explanation fits: a refused connection proves routing works, and a
// loopback or public target has no VM boundary to blame. Even then it stays
// one of two listed possibilities rather than a verdict — a container that
// died and took its bridge interface with it fails in exactly this way, and
// nothing reachable from here distinguishes the two.
func portExposeProxyError(target *url.URL, err error) string {
	addr := target.Host
	switch classifyProxyFailure(err) {
	case proxyFailureRefused:
		return "bad gateway: " + addr + " refused the connection.\n\n" +
			"The address is reachable, so this is not a container-networking " +
			"problem. The process inside the container is most likely no " +
			"longer listening on that port."
	case proxyFailureBlackholed:
		msg := "bad gateway: no response from " + addr + ".\n\n" +
			"Nothing answered at that address."
		if !targetIsContainerNetwork(addr) {
			return msg + " The container may have stopped, or the address is no longer routable."
		}
		return msg + " Two situations look identical from here, and which " +
			"one is likely depends on your container runtime:\n\n" +
			"  1. crewshipd cannot route to the container network at all. " +
			"This is the expected outcome when the Docker daemon runs inside " +
			"a VM — Colima, Rancher Desktop, Docker Desktop — while crewshipd " +
			"runs on the host, because " + addr + " then exists only inside " +
			"that VM. Port expose is not usable on those runtimes; see " +
			"\"Container runtime requirements\" in the port-expose docs.\n" +
			"  2. The container stopped, or nothing is listening on that port " +
			"any more. Check it first if crewshipd and the Docker daemon share " +
			"a host (plain Docker Engine on Linux, or OrbStack), where routing " +
			"is expected to work."
	default:
		return "bad gateway: could not proxy to " + addr + " (" + err.Error() + ")"
	}
}

// ----- helpers -----

// errAgentNotFound is returned from validateAgentBoundary when the (agent,
// crew, workspace) tuple doesn't exist. Callers convert it to 403.
