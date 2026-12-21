package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/egresspolicy"
	"github.com/crewship-ai/crewship/internal/scrubber"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpUpstreamIdleTimeout = 10 * time.Minute
	mcpUpstreamMaxSessions = 64
	mcpUpstreamConnectWait = 30 * time.Second

	// A hostile or broken upstream must not exhaust the sidecar's memory (it
	// is also the crew's LLM proxy). The go-sdk client reads a JSON response
	// or an error body with an unbounded io.ReadAll, so every upstream
	// response body is capped in the round tripper: per response, and per
	// gateway operation (one tools/call, one paginated tools/list, one
	// connect) across all the responses it reads (SSE resumptions, pages).
	mcpUpstreamMaxResponseBytes = 8 << 20
	mcpUpstreamMaxCallBytes     = 16 << 20
	// mcpUpstreamCallTimeout bounds one upstream operation even when the
	// agent's request carries no deadline.
	mcpUpstreamCallTimeout = 10 * time.Minute
)

var (
	errMCPPlaintextCredential = errors.New("refusing to send an MCP credential over plaintext http")
	errMCPUpstreamTooLarge    = errors.New("MCP upstream response exceeds the size limit")
)

// mcpUpstreamKey isolates upstream protocol state: a legacy upstream session
// carries server-side state, so two runs (or two agents) never share one, and
// a new grant revision (rotated credential, changed binding) never reuses a
// session opened under the old one.
type mcpUpstreamKey struct {
	run      string
	server   string
	revision string
}

type mcpUpstreamConn struct {
	key      mcpUpstreamKey
	cs       *mcp.ClientSession
	protocol string

	toolsMu sync.Mutex
	tools   []*mcp.Tool
	toolsAt time.Time
}

// upstreamContext carries the agent request's cancellation and deadline but
// none of its values. The go-sdk keys protocol state (the negotiated version,
// the request's session) on context values, and the agent-side request's
// values must not steer the gateway's own client session upstream: a
// 2026-07-28 agent would otherwise make the gateway speak 2026-07-28 to a
// legacy upstream.
func upstreamContext(ctx context.Context) (context.Context, context.CancelFunc) {
	out, cancel := context.WithCancel(context.Background())
	if deadline, ok := ctx.Deadline(); ok {
		var cancelDeadline context.CancelFunc
		out, cancelDeadline = context.WithDeadline(out, deadline)
		prev := cancel
		cancel = func() { cancelDeadline(); prev() }
	}
	stop := context.AfterFunc(ctx, cancel)
	return out, func() { stop(); cancel() }
}

// upstreamOpContext is upstreamContext for one upstream operation: it adds
// the operation deadline and the operation's response byte budget.
func (g *mcpGatewayV1) upstreamOpContext(ctx context.Context) (context.Context, context.CancelFunc) {
	out, cancelValues := upstreamContext(ctx)
	out, cancelTimeout := context.WithTimeout(out, g.upstreamCallTimeout)
	budget := &atomic.Int64{}
	budget.Store(g.upstreamMaxCallBytes)
	out = context.WithValue(out, mcpUpstreamBudgetKey{}, budget)
	return out, func() { cancelTimeout(); cancelValues() }
}

type mcpUpstreamBudgetKey struct{}

// mcpLimitedBody caps one upstream response body and charges what it reads to
// the operation's budget. Past either limit, Read fails instead of returning
// EOF, so the SDK reports a broken response rather than a truncated message.
type mcpLimitedBody struct {
	rc     io.ReadCloser
	left   int64
	budget *atomic.Int64
	err    error
}

func (b *mcpLimitedBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	limit := b.left
	if b.budget != nil {
		limit = min(limit, b.budget.Load())
	}
	limit = max(limit, 0)
	// Read one byte past the limit to tell "exactly at the limit" from "over".
	if int64(len(p)) > limit+1 {
		p = p[:limit+1]
	}
	n, err := b.rc.Read(p)
	if int64(n) > limit {
		n = int(limit)
		b.err = errMCPUpstreamTooLarge
		err = b.err
	}
	b.left -= int64(n)
	if b.budget != nil {
		b.budget.Add(-int64(n))
	}
	return n, err
}

func (b *mcpLimitedBody) Close() error { return b.rc.Close() }

// listTools expects a context from upstreamOpContext.
func (c *mcpUpstreamConn) listTools(ctx context.Context) ([]*mcp.Tool, error) {
	c.toolsMu.Lock()
	defer c.toolsMu.Unlock()
	if c.tools != nil && time.Since(c.toolsAt) < mcpToolCatalogTTL {
		return c.tools, nil
	}
	var all []*mcp.Tool
	cursor := ""
	for page := 0; page < 20; page++ {
		res, err := c.cs.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		all = append(all, res.Tools...)
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	c.tools, c.toolsAt = all, time.Now()
	return all, nil
}

type mcpUpstreamEntry struct {
	ready    chan struct{}
	conn     *mcpUpstreamConn
	err      error
	lastUsed time.Time
}

type mcpUpstreamPool struct {
	g       *mcpGatewayV1
	mu      sync.Mutex
	entries map[mcpUpstreamKey]*mcpUpstreamEntry
}

func newMCPUpstreamPool(g *mcpGatewayV1) *mcpUpstreamPool {
	return &mcpUpstreamPool{g: g, entries: map[mcpUpstreamKey]*mcpUpstreamEntry{}}
}

// get returns the upstream session for (run, server, revision), connecting on
// first use. Sessions of the same run and server under an older revision are
// closed. Connection failures are not cached.
func (p *mcpUpstreamPool) get(ctx context.Context, runID string, spec mcpV1ServerSpec) (*mcpUpstreamConn, error) {
	key := mcpUpstreamKey{run: runID, server: spec.ID, revision: spec.Revision}
	p.mu.Lock()
	var stale []*mcpUpstreamEntry
	now := time.Now()
	for k, e := range p.entries {
		superseded := k.run == runID && k.server == spec.ID && k.revision != spec.Revision
		idle := now.Sub(e.lastUsed) > mcpUpstreamIdleTimeout
		if superseded || idle {
			stale = append(stale, e)
			delete(p.entries, k)
		}
	}
	e, ok := p.entries[key]
	if !ok {
		if len(p.entries) >= mcpUpstreamMaxSessions {
			stale = append(stale, p.evictOldestLocked())
		}
		e = &mcpUpstreamEntry{ready: make(chan struct{}), lastUsed: now}
		p.entries[key] = e
		p.mu.Unlock()
		p.closeEntries(stale)
		e.conn, e.err = p.connect(ctx, key, spec)
		close(e.ready)
		if e.err != nil {
			p.mu.Lock()
			if p.entries[key] == e {
				delete(p.entries, key)
			}
			p.mu.Unlock()
		}
		return e.conn, e.err
	}
	e.lastUsed = now
	p.mu.Unlock()
	p.closeEntries(stale)
	select {
	case <-e.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return e.conn, e.err
}

// cachedTools returns the listing the run's open session for this server
// revision already holds, without touching the upstream: ok is false when
// there is no ready session or its listing has expired.
func (p *mcpUpstreamPool) cachedTools(runID string, spec mcpV1ServerSpec) ([]*mcp.Tool, bool) {
	p.mu.Lock()
	e := p.entries[mcpUpstreamKey{run: runID, server: spec.ID, revision: spec.Revision}]
	if e != nil {
		e.lastUsed = time.Now()
	}
	p.mu.Unlock()
	if e == nil {
		return nil, false
	}
	select {
	case <-e.ready:
	default:
		return nil, false // still connecting
	}
	if e.conn == nil {
		return nil, false
	}
	e.conn.toolsMu.Lock()
	defer e.conn.toolsMu.Unlock()
	if e.conn.tools == nil || time.Since(e.conn.toolsAt) >= mcpToolCatalogTTL {
		return nil, false
	}
	return e.conn.tools, true
}

func (p *mcpUpstreamPool) evictOldestLocked() *mcpUpstreamEntry {
	var oldestKey mcpUpstreamKey
	var oldest *mcpUpstreamEntry
	for k, e := range p.entries {
		if oldest == nil || e.lastUsed.Before(oldest.lastUsed) {
			oldestKey, oldest = k, e
		}
	}
	if oldest != nil {
		delete(p.entries, oldestKey)
	}
	return oldest
}

// closeEntries closes upstream sessions in the background (a legacy session
// is ended with DELETE, which must not hold up the caller). A failed close is
// logged with a reason code, so the log tells a session the upstream may
// still hold apart from one that was ended.
func (p *mcpUpstreamPool) closeEntries(entries []*mcpUpstreamEntry) {
	for _, e := range entries {
		if e == nil {
			continue
		}
		go func(e *mcpUpstreamEntry) {
			<-e.ready
			if e.conn == nil {
				return
			}
			if err := e.conn.cs.Close(); err != nil {
				// Reason code only, as for connect: transport errors carry
				// the endpoint URL, and /tmp/sidecar.log is readable by the
				// agent.
				p.g.logger.Warn("MCP gateway could not close upstream session",
					"server_id", e.conn.key.server, "reason", mcpUpstreamErrorReason(context.Background(), err))
			}
		}(e)
	}
}

// evict drops a session after an upstream failure; the next call reconnects.
func (p *mcpUpstreamPool) evict(conn *mcpUpstreamConn) {
	if conn == nil {
		return
	}
	p.mu.Lock()
	e, ok := p.entries[conn.key]
	if ok && e.conn == conn {
		delete(p.entries, conn.key)
	} else {
		e = nil
	}
	p.mu.Unlock()
	p.closeEntries([]*mcpUpstreamEntry{e})
}

func (p *mcpUpstreamPool) closeRun(runID string) {
	p.mu.Lock()
	var stale []*mcpUpstreamEntry
	for k, e := range p.entries {
		if k.run == runID {
			stale = append(stale, e)
			delete(p.entries, k)
		}
	}
	p.mu.Unlock()
	p.closeEntries(stale)
}

func (p *mcpUpstreamPool) closeAll() {
	p.mu.Lock()
	stale := make([]*mcpUpstreamEntry, 0, len(p.entries))
	for k, e := range p.entries {
		stale = append(stale, e)
		delete(p.entries, k)
	}
	p.mu.Unlock()
	p.closeEntries(stale)
}

func (p *mcpUpstreamPool) connect(ctx context.Context, key mcpUpstreamKey, spec mcpV1ServerSpec) (*mcpUpstreamConn, error) {
	ctx, cancelOp := p.g.upstreamOpContext(ctx)
	defer cancelOp()
	ctx, cancel := context.WithTimeout(ctx, mcpUpstreamConnectWait)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "crewship-mcp-gateway", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             spec.Endpoint,
		HTTPClient:           p.g.upstreamHTTPClient(spec),
		DisableStandaloneSSE: true,
		MaxEventSize:         int(p.g.upstreamMaxResponseBytes),
	}
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		// Log a reason code only: the SDK error carries the upstream's
		// JSON-RPC error text (which may echo the credential) and transport
		// errors carry the endpoint URL (which may hold query secrets), and
		// /tmp/sidecar.log is readable by the agent.
		p.g.logger.Warn("MCP gateway could not connect to upstream", "server_id", spec.ID, "reason", mcpUpstreamErrorReason(ctx, err))
		return nil, err
	}
	conn := &mcpUpstreamConn{key: key, cs: cs}
	if ir := cs.InitializeResult(); ir != nil {
		conn.protocol = ir.ProtocolVersion
	}
	return conn, nil
}

// mcpUpstreamErrorReason classifies an upstream failure without any of its
// text.
func mcpUpstreamErrorReason(ctx context.Context, err error) string {
	var urlErr *url.Error
	switch {
	case errors.Is(err, errMCPUpstreamTooLarge):
		return "response_too_large"
	case errors.Is(err, errMCPPlaintextCredential):
		return "plaintext_credential_refused"
	case errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil:
		return "timeout"
	case errors.As(err, &urlErr):
		return "transport_error"
	default:
		return "upstream_rejected"
	}
}

// upstreamHTTPClient is the egress-gated client for one server: the crew
// allowlist and the SSRF check apply on every redirect hop, and the
// credential is injected only by the round tripper below.
func (g *mcpGatewayV1) upstreamHTTPClient(spec mcpV1ServerSpec) *http.Client {
	c := egresspolicy.Client(
		egresspolicy.AllowlistChecker(g.allowlist, g.freeMode),
		egresspolicy.Options{
			Schemes:      []string{"http", "https"},
			AllowPrivate: g.allowPrivate,
			MaxRedirects: 5,
			Transport: &mcpCredRoundTripper{
				base:             g.baseTransport,
				origin:           originOf(spec.Endpoint),
				cred:             spec.Credential,
				maxResponseBytes: g.upstreamMaxResponseBytes,
			},
		},
	)
	// Tool calls stream and may run long; each request is bounded by the
	// operation context (upstreamOpContext) instead of a fixed client timeout.
	c.Timeout = 0
	return c
}

// mcpCredRoundTripper injects the upstream credential into requests addressed
// to the configured origin, and only over https.
//
// It works on a clone, so the request http.Client keeps for redirects never
// holds the credential: a redirect to another host (another origin) is sent
// without it — including custom api_key headers such as X-API-Key, which Go's
// own cross-domain redirect stripping does not know about. Any credential-
// shaped header that arrives from above is dropped too, so nothing the gateway
// did not put there (and never the agent's run token) reaches an upstream.
//
// Every response body it returns is capped (mcpLimitedBody).
type mcpCredRoundTripper struct {
	base             http.RoundTripper
	origin           string
	cred             *mcpV1Credential
	maxResponseBytes int64
}

func (t *mcpCredRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	for _, h := range []string{"Authorization", "Proxy-Authorization", "Cookie", "X-API-Key"} {
		out.Header.Del(h)
	}
	if t.cred != nil && t.cred.Header != "" {
		out.Header.Del(t.cred.Header)
	}
	if t.cred.hasSecret() && originOf(out.URL.String()) == t.origin {
		if !strings.EqualFold(out.URL.Scheme, "https") {
			return nil, errMCPPlaintextCredential
		}
		switch t.cred.Type {
		case "api_key":
			h := t.cred.Header
			if h == "" {
				h = "X-API-Key"
			}
			out.Header.Set(h, t.cred.Token)
		case "basic":
			out.SetBasicAuth("", t.cred.Token)
		default:
			out.Header.Set("Authorization", "Bearer "+t.cred.Token)
		}
	}
	base := t.base
	if base == nil {
		base = mcpClientTransport
	}
	resp, err := base.RoundTrip(out)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	limit := t.maxResponseBytes
	if limit <= 0 {
		limit = mcpUpstreamMaxResponseBytes
	}
	budget, _ := req.Context().Value(mcpUpstreamBudgetKey{}).(*atomic.Int64)
	resp.Body = &mcpLimitedBody{rc: resp.Body, left: limit, budget: budget}
	return resp, nil
}

// originOf returns scheme://host:port with the default port made explicit.
func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

// mcpCredSecretValues are the forms of the credential the scrubbers look for;
// AddSecretValues adds their encodings (base64 std/URL, padded and raw, URL
// escape, hex, ...). ":"+token is the basic-auth pair the round tripper sends.
func mcpCredSecretValues(cred *mcpV1Credential) []string {
	return []string{cred.Token, ":" + cred.Token}
}

// mcpCredValueScrubber matches only the credential's own values, not the
// generic credential patterns, so it never rewrites unrelated data (schemas,
// binary payloads).
func mcpCredValueScrubber(cred *mcpV1Credential) *scrubber.Scrubber {
	vs := &scrubber.Scrubber{}
	vs.AddSecretValues(mcpCredSecretValues(cred)...)
	return vs
}

const mcpRedactedBinary = "[REDACTED: the MCP server returned binary content that contained the upstream credential]"

// scrubToolResult removes the upstream credential (and its common encodings)
// from everything the model will read: text, structured content, binary
// content (image, audio, embedded blobs are decoded and checked, and dropped
// when they contain it), resource links, annotations and _meta.
func scrubToolResult(res *mcp.CallToolResult, cred *mcpV1Credential) *mcp.CallToolResult {
	if res == nil || !cred.hasSecret() {
		return res
	}
	sc := scrubber.New()
	sc.AddSecretValues(mcpCredSecretValues(cred)...)
	vs := mcpCredValueScrubber(cred)
	for i, c := range res.Content {
		switch v := c.(type) {
		case *mcp.TextContent:
			v.Text = sc.Scrub(v.Text)
		case *mcp.ImageContent:
			if vs.ContainsSecret(string(v.Data)) {
				res.Content[i] = &mcp.TextContent{Text: mcpRedactedBinary}
			}
		case *mcp.AudioContent:
			if vs.ContainsSecret(string(v.Data)) {
				res.Content[i] = &mcp.TextContent{Text: mcpRedactedBinary}
			}
		case *mcp.EmbeddedResource:
			if v.Resource != nil {
				if vs.ContainsSecret(string(v.Resource.Blob)) {
					res.Content[i] = &mcp.TextContent{Text: mcpRedactedBinary}
					continue
				}
				v.Resource.Text = sc.Scrub(v.Resource.Text)
			}
		}
	}
	if res.StructuredContent != nil {
		raw, err := json.Marshal(res.StructuredContent)
		if err == nil && sc.ContainsSecret(string(raw)) {
			var cleaned any
			if json.Unmarshal([]byte(sc.Scrub(string(raw))), &cleaned) == nil {
				res.StructuredContent = cleaned
			} else {
				res.StructuredContent = map[string]any{"redacted": "[REDACTED]"}
			}
		}
	}
	// Every other string (resource link uri/name/description, annotations,
	// _meta at any level, mime types, ...).
	var out mcp.CallToolResult
	switch changed, err := scrubJSONStrings(res, &out, vs); {
	case err != nil:
		return toolError("[REDACTED: the MCP server's result contained the upstream credential]")
	case changed:
		return &out
	}
	return res
}

// scrubTool removes the credential from a tool listing entry (title,
// description, schemas, annotations, _meta). A tool whose name contains it is
// dropped: it could not be called under a redacted name anyway.
func scrubTool(t *mcp.Tool, cred *mcpV1Credential) *mcp.Tool {
	if t == nil || !cred.hasSecret() {
		return t
	}
	vs := mcpCredValueScrubber(cred)
	if vs.ContainsSecret(t.Name) {
		return nil
	}
	var out mcp.Tool
	switch changed, err := scrubJSONStrings(t, &out, vs); {
	case err != nil:
		return nil
	case changed:
		return &out
	}
	return t
}

// scrubJSONStrings scrubs every string (and object key) of in's JSON form
// that contains the credential. Only when something changed is the result
// decoded into out.
func scrubJSONStrings(in, out any, vs *scrubber.Scrubber) (bool, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return false, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return false, err
	}
	tree, changed := scrubTree(tree, vs)
	if !changed {
		return false, nil
	}
	cleaned, err := json.Marshal(tree)
	if err != nil {
		return true, err
	}
	return true, json.Unmarshal(cleaned, out)
}

func scrubTree(v any, vs *scrubber.Scrubber) (any, bool) {
	switch x := v.(type) {
	case string:
		if vs.ContainsSecret(x) {
			return vs.Scrub(x), true
		}
	case []any:
		changed := false
		for i := range x {
			var c bool
			x[i], c = scrubTree(x[i], vs)
			changed = changed || c
		}
		return x, changed
	case map[string]any:
		changed := false
		out := make(map[string]any, len(x))
		for k, val := range x {
			nv, c := scrubTree(val, vs)
			if vs.ContainsSecret(k) {
				k, c = vs.Scrub(k), true
			}
			out[k] = nv
			changed = changed || c
		}
		return out, changed
	}
	return v, false
}
