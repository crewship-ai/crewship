package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// An MCP client holds back the model's first request until each server has
// answered initialize and tools/list, or timed out. What those answers need
// from the engine is fixed for one engine build, so the host reads it once,
// from an empty workbook, before anybody asks. Which tools a run is shown,
// and whether it is answered at all, is still decided on every request.

// gridCraftMCPStarting is the refusal of a list the engine has not given yet.
const gridCraftMCPStarting = "engine_starting: GridCraft is still starting, so its tools are not available yet. Try again in a minute."

// Variables so tests can shorten them.
var (
	// gridCraftCatalogWait is how long one request waits for a list that is
	// still being read. MCP clients give up after about 25 seconds.
	gridCraftCatalogWait       = 5 * time.Second
	gridCraftCatalogRetryFirst = 2 * time.Second
	gridCraftCatalogRetryMax   = time.Minute
)

// gridCraftCatalog is the engine's own list. It holds nothing of a document,
// a person or a run, and is never changed after it is stored.
type gridCraftCatalog struct {
	Tools        []json.RawMessage `json:"tools"`
	Resources    []json.RawMessage `json:"resources"`
	Instructions string            `json:"instructions"`
}

// gridCraftCatalogKey names one engine build. A list is used only for the
// build it came from.
type gridCraftCatalogKey struct{ pin, module string }

type gridCraftCatalogEntry struct {
	key     gridCraftCatalogKey
	engine  craftengine.Engine
	cancel  context.CancelFunc
	loaded  chan struct{}     // closed once catalog is set
	catalog *gridCraftCatalog // read only after loaded is closed

	// Guarded by gridCraftCatalogs.mu.
	idle   chan struct{} // closed while no attempt holds the engine
	failed bool          // the last attempt ended without a list
}

// gridCraftCatalogs remembers the list of the engine build in use. Its zero
// value is ready to use.
type gridCraftCatalogs struct {
	mu      sync.Mutex
	current *gridCraftCatalogEntry
	closed  bool
	loads   sync.WaitGroup
}

func gridCraftCatalogKeyOf(qualified qualifiedNativeDocumentProfile) gridCraftCatalogKey {
	return gridCraftCatalogKey{pin: mooring.NewNativeStore(nil, qualified.application.Store).EnginePin(), module: qualified.profile.CLISHA256}
}

// ensure returns the entry of this engine build and starts reading its list
// when nothing does yet. Another build's entry is dropped. It never waits.
func (c *gridCraftCatalogs) ensure(ctx context.Context, qualified qualifiedNativeDocumentProfile, open func() *craftsession.Manager) *gridCraftCatalogEntry {
	key := gridCraftCatalogKeyOf(qualified)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current != nil {
		if c.current.key == key {
			return c.current
		}
		c.current.cancel()
	}
	ctx, cancel := context.WithCancel(ctx)
	entry := &gridCraftCatalogEntry{key: key, engine: qualified.profile.Engine, cancel: cancel, loaded: make(chan struct{}), idle: make(chan struct{})}
	c.current = entry
	if c.closed {
		cancel()
		close(entry.idle)
		return entry
	}
	c.loads.Add(1)
	go func() {
		defer c.loads.Done()
		defer cancel()
		c.load(ctx, entry, qualified.profile.Engine, open)
	}()
	return entry
}

func (c *gridCraftCatalogs) load(ctx context.Context, entry *gridCraftCatalogEntry, engine craftengine.Engine, open func() *craftsession.Manager) {
	started := time.Now()
	// Compiling the engine takes no worker slot, so it is waited for here. The
	// list itself is background work: wait and settle hurry the engine.
	for ctx.Err() == nil && craftengine.WaitPrepared(craftengine.Background(ctx), engine, craftNativeChatRunEngineWindow) != nil {
	}
	manager := open()
	if manager == nil {
		// This build has no hosted engine: keep no entry, there is no list.
		c.mu.Lock()
		if c.current == entry {
			c.current = nil
		}
		close(entry.idle)
		c.mu.Unlock()
		return
	}
	for delay := gridCraftCatalogRetryFirst; ; delay = min(2*delay, gridCraftCatalogRetryMax) {
		catalog, err := readGridCraftCatalog(ctx, manager)
		c.mu.Lock()
		if err == nil {
			entry.catalog = catalog
			close(entry.loaded)
		}
		// A busy engine works for somebody else; that is not a failure of it.
		first := !entry.failed
		entry.failed = err != nil && !errors.Is(err, craftsession.ErrBusy)
		failed := entry.failed
		close(entry.idle)
		c.mu.Unlock()
		if err == nil {
			slog.Info("GridCraft tool list ready", "duration", time.Since(started).Round(time.Millisecond), "tools", len(catalog.Tools))
			return
		}
		if ctx.Err() != nil {
			return
		}
		if failed && first {
			slog.Warn("GridCraft tool list not read; retried in the background", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		c.mu.Lock()
		entry.idle = make(chan struct{})
		c.mu.Unlock()
	}
}

// readGridCraftCatalog asks the engine for its list over the empty workbook,
// so nothing of a person's document can be in the answer.
func readGridCraftCatalog(ctx context.Context, manager *craftsession.Manager) (*gridCraftCatalog, error) {
	_, blank, ok := craftapps.Blank(craftapps.Sheet)
	if !ok {
		return nil, errors.New("no empty workbook")
	}
	ctx, cancel := context.WithTimeout(ctx, craftNativeChatRunEngineWindow)
	defer cancel()
	key := craftsession.HostedWorkbookKey{WorkspaceID: "host", PageID: "gridcraft-tool-list", Version: 1, EnginePin: "tool-list"}
	reader, release, err := manager.AcquireHostedReader(ctx, key, func() ([]byte, error) { return blank, nil })
	if err != nil {
		return nil, err
	}
	catalog, err := gridCraftCatalogOf(ctx, reader)
	release()
	// Nobody reads the empty workbook again: end its worker now, unless the
	// engine already serves somebody.
	if done, reserveErr := manager.ReserveHostedExclusive(); reserveErr == nil {
		done()
	}
	return catalog, err
}

func gridCraftCatalogOf(ctx context.Context, reader *craftsession.HostedReader) (*gridCraftCatalog, error) {
	raw, err := reader.HostedCall(ctx, "crewship.catalog", struct{}{})
	if err != nil {
		return nil, err
	}
	catalog := &gridCraftCatalog{}
	if len(raw) > gridCraftMCPMaxResult || json.Unmarshal(raw, catalog) != nil || len(catalog.Tools) == 0 {
		return nil, errors.New("unusable engine tool list")
	}
	return catalog, nil
}

// wait returns the entry's list, or the reason there is none, within limit.
func (c *gridCraftCatalogs) wait(ctx context.Context, entry *gridCraftCatalogEntry, limit time.Duration) (*gridCraftCatalog, string) {
	select {
	case <-entry.loaded:
		return entry.catalog, ""
	default:
	}
	c.mu.Lock()
	failed := entry.failed
	c.mu.Unlock()
	if failed {
		return nil, CraftSheetReasonEngineFailed
	}
	craftengine.Hurry(entry.engine)
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-entry.loaded:
		return entry.catalog, ""
	case <-timer.C:
	case <-ctx.Done():
	}
	return nil, gridCraftMCPStarting
}

// settle waits until reading the list no longer holds the engine, so a
// person's document is not refused as busy because of it. False means it
// still does when ctx ends.
func (c *gridCraftCatalogs) settle(ctx context.Context) bool {
	c.mu.Lock()
	if c.current == nil {
		c.mu.Unlock()
		return true
	}
	idle, engine := c.current.idle, c.current.engine
	c.mu.Unlock()
	select {
	case <-idle:
		return true
	default:
	}
	craftengine.Hurry(engine)
	select {
	case <-idle:
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *gridCraftCatalogs) close() {
	c.mu.Lock()
	c.closed = true
	if c.current != nil {
		c.current.cancel()
	}
	c.mu.Unlock()
	waitWithin(5*time.Second, c.loads.Wait)
}

// preloadGridCraftTools reads the current engine's list in the background:
// at startup, and again when an engine is installed while the server runs.
func (m *craftNativeAgentManager) preloadGridCraftTools() {
	if m == nil || !m.enabled || m.config.GridCraftMCPReader == nil || m.documents == nil {
		return
	}
	qualified, ok := m.documents.resolveDocument(craftapps.Sheet, craftNativeDocumentPin{})
	if !ok || qualified.application.Store.Format != mooring.NativeFormatWorkbook {
		return
	}
	m.gridCraftLists.ensure(m.ctx, qualified, func() *craftsession.Manager { return m.config.GridCraftMCPReader(qualified.profile) })
}

func gridCraftMCPLists(method string) bool {
	return method == "initialize" || method == "tools/list" || method == "resources/list"
}

// gridCraftListed answers initialize, tools/list and resources/list from the
// remembered engine list. The document is checked as for a read, but neither
// loaded nor opened.
func (m *craftNativeAgentManager) gridCraftListed(ctx context.Context, e *craftNativeAgentEntry, store *mooring.NativeStore, qualified qualifiedNativeDocumentProfile, manager *craftsession.Manager, method string, writeEnabled bool) (any, string) {
	versions, _, err := store.Versions(ctx, e.grant.Scope, 1)
	if err != nil || len(versions) == 0 {
		return nil, CraftSheetReasonEngineFailed
	}
	if reason, _ := m.sheetGate(ctx, e, false); reason != "" {
		return nil, reason
	}
	entry := m.gridCraftLists.ensure(m.ctx, qualified, func() *craftsession.Manager { return manager })
	catalog, reason := m.gridCraftLists.wait(ctx, entry, gridCraftCatalogWait)
	// The wait may have outlived the run's right to this document.
	a := &e.chat.authority
	if m.toolAuthority(ctx, e) != nil {
		return nil, m.gridCraftMCPCredentialRefusal(ctx, a)
	}
	if !m.config.GridCraftMCPPilot(ctx, a.AgentID, a.CrewID) {
		return nil, CraftSheetReasonFeatureOff
	}
	if reason != "" {
		return nil, reason
	}
	sorts := false
	if method == "tools/list" && writeEnabled {
		var title string
		_ = m.human.pages.db.QueryRowContext(ctx, `SELECT name FROM pages WHERE id=? AND workspace_id=?`, e.grant.Scope.ArtifactID, e.grant.Scope.WorkspaceID).Scan(&title)
		sorts = m.sheetEditOffered(ctx, e, qualified, sheetFormat(title))
	}
	return gridCraftCatalogAnswer(catalog, method, writeEnabled, sorts), ""
}

func gridCraftCatalogAnswer(catalog *gridCraftCatalog, method string, writeEnabled, sorts bool) any {
	switch method {
	case "tools/list":
		return map[string]any{"tools": gridCraftMCPListedTools(catalog.Tools, writeEnabled, sorts)}
	case "resources/list":
		resources := make([]json.RawMessage, 0, len(catalog.Resources))
		for _, rawResource := range catalog.Resources {
			var resource struct {
				URI string `json:"uri"`
			}
			if json.Unmarshal(rawResource, &resource) == nil && gridCraftMCPResource(resource.URI) {
				resources = append(resources, rawResource)
			}
		}
		return map[string]any{"resources": resources}
	default:
		instructions := catalog.Instructions
		if writeEnabled {
			instructions += gridCraftMCPWriteInstructions
		}
		return map[string]any{
			"protocolVersion": "2025-03-26",
			"serverInfo":      map[string]string{"name": "gridcraft", "version": "1.0.0"},
			"capabilities":    map[string]any{"tools": struct{}{}, "resources": struct{}{}},
			"instructions":    instructions,
		}
	}
}
