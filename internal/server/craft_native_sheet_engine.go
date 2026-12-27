package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// sheetSessions keeps one persistent engine session manager per pinned engine
// executable, created on first use. Documents are keyed by content, so a
// session that holds the last saved version is found again without opening it.
type sheetSessions struct {
	mu       sync.Mutex
	budget   craftsession.WorkerBudget
	managers map[string]*craftsession.Manager
	adapters map[*craftsession.Manager]*goapi.CraftNativeSheetAgentAdapter
	// editors run changes to a whole workbook, see craft_sheet_edit.go.
	editors map[string]*sheetEditor
	// editing holds one token: one workbook is changed at a time, whatever the engine.
	editing chan struct{}
	// dirs hold the engine modules of installed packages; removed on Close.
	dirs []string
	// closed: the server stops. A request still being answered starts no other
	// worker, which nothing would end, and writes no other module.
	closed bool
}

func (s *sheetSessions) manager(profile goapi.CraftNativeDocumentProfile) *craftsession.Manager {
	return s.managerMode(profile, false)
}

// hostedGridCraftEngine: the engine modules that answer an agent's Sheet tools.
func hostedGridCraftEngine(sha256 string) bool {
	switch sha256 {
	case hostedGridCraftEngineSHA256, hostedGridCraftClearEngineSHA256, hostedGridCraftPreserveLayoutEngineSHA256,
		hostedGridCraft020EngineSHA256, hostedGridCraft020FormulaCacheEngineSHA256, hostedGridCraft020OneDocumentEngineSHA256,
		hostedGridCraft020EveryStrokeEngineSHA256:
		return true
	}
	return false
}

func (s *sheetSessions) hostedGridCraftManager(profile goapi.CraftNativeDocumentProfile) *craftsession.Manager {
	if profile.Application != "gridcraft" || !profile.Workbook || (!profile.GridCraftStructural && !hostedGridCraftEngine(profile.CLISHA256)) {
		return nil
	}
	return s.managerMode(profile, true)
}

// structuralGridCraftManager opens the hosted worker with the structural profile, only for an
// engine module known to carry it.
func (s *sheetSessions) structuralGridCraftManager(profile goapi.CraftNativeDocumentProfile) *craftsession.Manager {
	if profile.Application != "gridcraft" || !profile.Workbook || !profile.GridCraftStructural || !profile.Bundled || profile.ChatSheetPreviewOnly {
		return nil
	}
	return s.managerKind(profile, true, true)
}

func (s *sheetSessions) managerMode(profile goapi.CraftNativeDocumentProfile, hosted bool) *craftsession.Manager {
	return s.managerKind(profile, hosted, false)
}

// recalculate is CraftNativeHTTPConfig.SheetRecalculate. Its worker has a place
// of its own, so an agent never waits for a recalculation. The caller runs one
// at a time.
func (s *sheetSessions) recalculate(ctx context.Context, profile goapi.CraftNativeDocumentProfile, file []byte, report sheetresults.Report) ([]byte, sheetresults.Written, error) {
	m := s.recalculationManager(profile)
	if m == nil {
		return nil, sheetresults.Written{}, craftsession.ErrLost
	}
	return m.Recalculate(ctx, file, report, goapi.CraftFormulaComputed, goapi.CraftFormulaKnown, goapi.CraftFunctionUnsure)
}

func (s *sheetSessions) recalculationManager(profile goapi.CraftNativeDocumentProfile) *craftsession.Manager {
	if profile.Application != "gridcraft" || profile.CLISHA256 == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	key := "recalculate:" + profile.CLISHA256
	if m := s.managers[key]; m != nil {
		return m
	}
	path, ok := s.engineLocked(profile)
	if !ok {
		return nil
	}
	m := craftsession.NewManager(craftsession.Config{
		Launch:      craftsession.ExecLauncher("gridcraft", path, profile.CLISHA256, sheetRecalculationMemoryMiB),
		MaxSessions: 1,
	})
	if s.managers == nil {
		s.managers = map[string]*craftsession.Manager{}
	}
	s.managers[key] = m
	return m
}

// sheetRecalculationMemoryMiB bounds the one recalculation at a time. A client
// workbook with 95 000 formulas took about 1 GiB.
const sheetRecalculationMemoryMiB = 2048

func (s *sheetSessions) managerKind(profile goapi.CraftNativeDocumentProfile, hosted, structural bool) *craftsession.Manager {
	if profile.CLISHA256 == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	// One manager per engine digest. An operator profile names its module by
	// path; an installed package carries it as verified bytes, written once to
	// a private file for the workers (as the import does).
	key := profile.CLISHA256
	if hosted {
		key = "hosted:" + key
	}
	if structural {
		key = "structural:" + key
	}
	if s.managers == nil {
		s.managers = map[string]*craftsession.Manager{}
	}
	if m := s.managers[key]; m != nil {
		return m
	}
	path, ok := s.engineLocked(profile)
	if !ok {
		return nil
	}
	m := craftsession.NewManager(craftsession.Config{
		Launch: craftsession.ExecLauncher("gridcraft", path, profile.CLISHA256, 4096),
		// Share one worker across the hosted and legacy paths and all pins.
		HostedGridcraft:           hosted,
		HostedGridcraftStructural: structural,
		WorkerBudget:              &s.budget,
		// Formulas stay off until the owner enables them: the policy is the
		// same rule the command validation applies, a second line of defence.
		InputPolicy: craftsession.InputPolicy(goapi.CraftNativeAgentInputPolicy(false)),
		// Only an engine module known to keep saved values exactly (the
		// measured list, by digest) opens the server's own computed documents
		// without recalculating; every other engine recalculates as before.
		OpenSavedValues: craftsession.SavedValuesFor(profile.CLISHA256),
	})
	s.managers[key] = m
	return m
}

// engineLocked is the path of the profile's engine module. The caller holds s.mu.
func (s *sheetSessions) engineLocked(profile goapi.CraftNativeDocumentProfile) (string, bool) {
	if profile.CLIPath != "" {
		return profile.CLIPath, true
	}
	if profile.EngineModule == nil || profile.EngineModule.Load == nil {
		return "", false
	}
	module, err := profile.EngineModule.Load()
	if err != nil || len(module) == 0 {
		return "", false
	}
	dir, err := os.MkdirTemp("", "crewship-sheet-engine-")
	if err != nil {
		return "", false
	}
	path := filepath.Join(dir, "engine.wasm")
	if err = os.WriteFile(path, module, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", false
	}
	s.dirs = append(s.dirs, dir)
	return path, true
}

// computed is CraftNativeHTTPConfig.SheetComputed: doc was written by this
// profile's engine with every value recalculated (an import).
func (s *sheetSessions) computed(profile goapi.CraftNativeDocumentProfile, doc []byte) {
	if s == nil || profile.Application != "gridcraft" {
		return
	}
	if m := s.manager(profile); m != nil {
		m.Computed(doc)
	}
}

// trusted is CraftNativeHTTPConfig.SheetTrusted: doc is exactly a document
// this profile's session manager recorded as computed by its own engine.
func (s *sheetSessions) trusted(profile goapi.CraftNativeDocumentProfile, doc []byte) bool {
	if s == nil || profile.Application != "gridcraft" {
		return false
	}
	m := s.manager(profile)
	return m != nil && m.IsComputed(doc)
}

func (s *sheetSessions) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.managers {
		m.Close()
	}
	for _, e := range s.editors {
		e.close()
	}
	for _, dir := range s.dirs {
		_ = os.RemoveAll(dir)
	}
	s.managers, s.adapters, s.editors, s.dirs, s.closed = nil, nil, nil, nil, true
}

// sheetEngine adapts a craftsession.Manager to the narrow interface the Sheet
// agent commands use.
type sheetEngine struct{ m *craftsession.Manager }

func contentKey(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (e sheetEngine) Open(ctx context.Context, base []byte) (goapi.CraftNativeSheetSession, func(), error) {
	var (
		s       *craftsession.Session
		release func()
	)
	// Agent operations can wait. Interactive saves retry before their
	// transport deadline with the same capture rather than reconciling.
	wait := sheetSlotWait
	if goapi.CraftNativeSheetRealtimeSave(ctx) {
		wait = 0
	}
	err := waitForSlot(ctx, wait, 250*time.Millisecond, func(err error) bool { return errors.Is(err, craftsession.ErrBusy) }, func() (err error) {
		s, release, err = e.m.Acquire(ctx, contentKey(base), func() ([]byte, error) { return base, nil })
		return err
	})
	if errors.Is(err, craftsession.ErrBusy) {
		return nil, nil, goapi.ErrCraftNativeSheetBusy
	}
	if err != nil {
		return nil, nil, err
	}
	return sheetSession{s}, release, nil
}

// Retain moves the warm session to the key of the content it now holds.
func (e sheetEngine) Retain(session goapi.CraftNativeSheetSession, snapshot []byte) {
	if s, ok := session.(sheetSession); ok {
		e.m.Retain(s.Session, contentKey(snapshot))
	}
}

// Discard closes a session that may hold changes that were never saved.
func (e sheetEngine) Discard(session goapi.CraftNativeSheetSession) {
	if s, ok := session.(sheetSession); ok {
		s.Session.Close()
	}
}

type sheetSession struct{ *craftsession.Session }

// Apply writes the batch with one re-calculation (craftsession.Session.Apply).
func (s sheetSession) Apply(ctx context.Context, ops []goapi.CraftNativeSheetWrite) (int, error) {
	converted := make([]craftsession.WriteOp, len(ops))
	for i, op := range ops {
		converted[i] = craftsession.WriteOp{Cell: op.Cell, Input: op.Input, Range: op.Range, Values: op.Values}
	}
	return s.Session.Apply(ctx, converted)
}

func (s sheetSession) ReadRange(ctx context.Context, rng string, formulas bool) (goapi.CraftNativeSheetValues, error) {
	v, err := s.Session.ReadRangeWith(ctx, rng, craftsession.ReadOptions{Formulas: formulas})
	if err != nil {
		return goapi.CraftNativeSheetValues{}, err
	}
	return goapi.CraftNativeSheetValues{Range: v.Range, Sheet: v.Sheet, Values: v.Values, HeldValues: v.HeldValues}, nil
}

func (s sheetSession) GetCell(ctx context.Context, cell string) (goapi.CraftNativeSheetCell, error) {
	c, err := s.Session.GetCell(ctx, cell)
	if err != nil {
		return goapi.CraftNativeSheetCell{}, err
	}
	return goapi.CraftNativeSheetCell{Cell: c.Cell, Input: c.Input, Formula: c.Formula, Value: c.Value}, nil
}

func (s sheetSession) Sheets(ctx context.Context) ([]goapi.CraftNativeSheetInfo, error) {
	infos, err := s.Session.Sheets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]goapi.CraftNativeSheetInfo, 0, len(infos))
	for _, i := range infos {
		out = append(out, goapi.CraftNativeSheetInfo{Name: i.Name, Used: i.Used})
	}
	return out, nil
}

// nativeCraftAgentEngine routes the agent's apply and inspect: every agent
// change of a Sheet (a chat run's and a native Craft task's) goes through a
// persistent session, so a large workbook is opened once and recalculated once
// per batch, not opened and recalculated again for every call. A Word document
// and a Sheet without an engine keep the one-shot adapter and its input
// validation, unchanged. The session adapter checks a version
// once, after the session opened it, that the engine's own serialisation of it
// is the same document (no separate full open just for validation).
func nativeCraftAgentEngine(sessions *sheetSessions) (goapi.CraftNativeAgentApply, goapi.CraftNativeAgentInspect) {
	oneShot := goapi.NewCraftNativeAgentCLIAdapter()
	adapterFor := func(ctx context.Context, p goapi.CraftNativeDocumentProfile) *goapi.CraftNativeSheetAgentAdapter {
		if p.Application != "gridcraft" {
			return nil
		}
		if m := sessions.manager(p); m != nil {
			sessions.mu.Lock()
			defer sessions.mu.Unlock()
			if sessions.adapters == nil {
				sessions.adapters = map[*craftsession.Manager]*goapi.CraftNativeSheetAgentAdapter{}
			}
			if a := sessions.adapters[m]; a != nil {
				return a
			}
			a := goapi.NewCraftNativeSheetAgentAdapter(sheetEngine{m}, goapi.WithCraftNativeSheetOpenCheck(goapi.CraftNativeSheetSnapshotKeepsEverything))
			sessions.adapters[m] = a
			return a
		}
		return nil
	}
	apply := func(ctx context.Context, p goapi.CraftNativeDocumentProfile, raw []byte, commands json.RawMessage) ([]byte, error) {
		if a := adapterFor(ctx, p); a != nil {
			return a.Apply(ctx, p, raw, commands)
		}
		return oneShot.Apply(ctx, p, raw, commands)
	}
	inspect := func(ctx context.Context, p goapi.CraftNativeDocumentProfile, raw []byte, query json.RawMessage) (json.RawMessage, error) {
		if a := adapterFor(ctx, p); a != nil {
			return a.Inspect(ctx, p, raw, query)
		}
		return oneShot.Inspect(ctx, p, raw, query)
	}
	return apply, inspect
}

// closeWithin ends every session. Each engine worker closes its input, waits
// two seconds and is then killed; this bounds the whole shutdown too and
// reports whether it finished in time.
func (s *sheetSessions) closeWithin(limit time.Duration) bool {
	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(limit):
		return false
	}
}
