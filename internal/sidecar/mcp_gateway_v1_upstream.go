package sidecar

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/egresspolicy"
	"github.com/crewship-ai/crewship/internal/scrubber"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	mcpUpstreamIdleTimeout = 10 * time.Minute
	mcpUpstreamMaxSessions = 64
	mcpUpstreamConnectWait = 30 * time.Second
)

var errMCPPlaintextCredential = errors.New("refusing to send an MCP credential over plaintext http")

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

func (c *mcpUpstreamConn) listTools(ctx context.Context) ([]*mcp.Tool, error) {
	ctx, cancel := upstreamContext(ctx)
	defer cancel()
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
		closeEntries(stale)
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
	closeEntries(stale)
	select {
	case <-e.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return e.conn, e.err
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
// is ended with DELETE, which must not hold up the caller).
func closeEntries(entries []*mcpUpstreamEntry) {
	for _, e := range entries {
		if e == nil {
			continue
		}
		go func(e *mcpUpstreamEntry) {
			<-e.ready
			if e.conn != nil {
				_ = e.conn.cs.Close()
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
	closeEntries([]*mcpUpstreamEntry{e})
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
	closeEntries(stale)
}

func (p *mcpUpstreamPool) closeAll() {
	p.mu.Lock()
	stale := make([]*mcpUpstreamEntry, 0, len(p.entries))
	for k, e := range p.entries {
		stale = append(stale, e)
		delete(p.entries, k)
	}
	p.mu.Unlock()
	closeEntries(stale)
}

func (p *mcpUpstreamPool) connect(ctx context.Context, key mcpUpstreamKey, spec mcpV1ServerSpec) (*mcpUpstreamConn, error) {
	ctx, cancelValues := upstreamContext(ctx)
	defer cancelValues()
	ctx, cancel := context.WithTimeout(ctx, mcpUpstreamConnectWait)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "crewship-mcp-gateway", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             spec.Endpoint,
		HTTPClient:           p.g.upstreamHTTPClient(spec),
		DisableStandaloneSSE: true,
	}
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		// The error names the endpoint at most; credentials travel in headers.
		p.g.logger.Warn("MCP gateway could not connect to upstream", "server_id", spec.ID, "error", err)
		return nil, err
	}
	conn := &mcpUpstreamConn{key: key, cs: cs}
	if ir := cs.InitializeResult(); ir != nil {
		conn.protocol = ir.ProtocolVersion
	}
	return conn, nil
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
				base:   g.baseTransport,
				origin: originOf(spec.Endpoint),
				cred:   spec.Credential,
			},
		},
	)
	// Tool calls stream and may run long; each request is bounded by the
	// agent's request context instead of a fixed client timeout.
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
type mcpCredRoundTripper struct {
	base   http.RoundTripper
	origin string
	cred   *mcpV1Credential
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
	return base.RoundTrip(out)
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

// scrubToolResult removes the upstream credential (and its common encodings)
// from everything the model will read.
func scrubToolResult(res *mcp.CallToolResult, cred *mcpV1Credential) *mcp.CallToolResult {
	if res == nil || !cred.hasSecret() {
		return res
	}
	sc := scrubber.New()
	sc.AddSecretValues(cred.Token, base64.StdEncoding.EncodeToString([]byte(":"+cred.Token)))
	for _, c := range res.Content {
		switch v := c.(type) {
		case *mcp.TextContent:
			v.Text = sc.Scrub(v.Text)
		case *mcp.EmbeddedResource:
			if v.Resource != nil {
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
	return res
}
