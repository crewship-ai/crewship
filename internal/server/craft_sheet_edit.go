package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/sheetedit"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

const (
	// sheetEditMemoryMiB bounds the engine's own memory in one change to a whole
	// workbook. The process needs more: its compiled code and runtime. One
	// change runs at a time in the whole server, one process after the other.
	sheetEditMemoryMiB = 1024
	sheetEditTimeout   = 60 * time.Second
	sheetEditMaxFile   = 24 << 20
	sheetEditMaxText   = 64 << 10
)

// sheetEditor is the engine sheetedit runs on, for one engine module.
type sheetEditor struct {
	process *craftengine.Process
	// calculator opens the changed workbook anew. It is not the background
	// recalculation's: that one knows a single document at a time.
	calculator *craftsession.Manager
	editing    chan struct{} // shared by the editors of all engine modules
}

func (e *sheetEditor) Turn(ctx context.Context) (func(), error) {
	wait := time.NewTimer(sheetEditTimeout)
	defer wait.Stop()
	select {
	case e.editing <- struct{}{}:
		return func() { <-e.editing }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-wait.C:
		return nil, craftsession.ErrBusy
	}
}

// editor is CraftNativeHTTPConfig.SheetEdit. Nil: this server can't run one.
func (s *sheetSessions) editor(profile goapi.CraftNativeDocumentProfile) sheetedit.Engine {
	if profile.Application != "gridcraft" || !profile.Workbook || !profile.GridCraftStructural || !profile.Bundled || profile.ChatSheetPreviewOnly {
		return nil
	}
	if e := s.sheetEditor(profile); e != nil {
		return e
	}
	return nil
}

func (s *sheetSessions) sheetEditor(profile goapi.CraftNativeDocumentProfile) *sheetEditor {
	if profile.CLISHA256 == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if e := s.editors[profile.CLISHA256]; e != nil {
		return e
	}
	path, ok := s.engineLocked(profile)
	if !ok {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	process, err := craftengine.NewProcess("gridcraft", profile.CLISHA256, exe, []string{craftsession.WorkerFlag}, func() ([]byte, error) { return os.ReadFile(path) },
		craftengine.Limits{MemoryMiB: sheetEditMemoryMiB, Timeout: sheetEditTimeout, Concurrency: 1})
	if err != nil {
		return nil
	}
	if s.editing == nil {
		s.editing = make(chan struct{}, 1)
	}
	e := &sheetEditor{process: process, editing: s.editing, calculator: craftsession.NewManager(craftsession.Config{
		Launch: craftsession.ExecLauncher("gridcraft", path, profile.CLISHA256, sheetEditMemoryMiB), MaxSessions: 1})}
	if s.editors == nil {
		s.editors = map[string]*sheetEditor{}
	}
	s.editors[profile.CLISHA256] = e
	return e
}

// capped keeps the first bytes of what the engine says and refuses the rest.
type capped struct {
	bytes.Buffer
	left int
}

func (c *capped) Write(b []byte) (int, error) {
	if len(b) > c.left {
		return 0, io.ErrShortWrite
	}
	c.left -= len(b)
	return c.Buffer.Write(b)
}

var sheetEditStep = regexp.MustCompile(`step ([0-9]{1,5}) \(--cmd, [A-Za-z.]{1,40}\): ([^\n]*)`)

func (e *sheetEditor) Run(ctx context.Context, file []byte, commands []sheetedit.Command) ([]byte, error) {
	dir, err := os.MkdirTemp("", "craft-sheet-edit-")
	if err != nil {
		return nil, craftsession.ErrExportFailed
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "in.xlsx"), file, 0o600); err != nil {
		return nil, craftsession.ErrExportFailed
	}
	args := []string{"run", "--in", craftengine.GuestRoot + "/in.xlsx"}
	for _, c := range commands {
		params, err := json.Marshal(c.Params)
		if err != nil {
			return nil, err
		}
		args = append(args, "--cmd", c.ID+"="+string(params))
	}
	args = append(args, "--out", craftengine.GuestRoot+"/out.xlsx", "--quiet")
	said := &capped{left: sheetEditMaxText}
	if err := e.process.Run(ctx, dir, args, io.Discard, said); err != nil {
		if m := sheetEditStep.FindStringSubmatch(said.String()); m != nil && errors.Is(err, craftengine.ErrRefused) {
			step, _ := strconv.Atoi(m[1])
			why := strings.ToValidUTF8(m[2], "")
			if r := []rune(why); len(r) > 200 {
				why = string(r[:200])
			}
			return nil, &sheetedit.StepError{Step: step, Why: why}
		}
		return nil, err
	}
	info, err := os.Lstat(filepath.Join(dir, "out.xlsx"))
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > sheetEditMaxFile {
		return nil, craftsession.ErrInvalidOutput
	}
	return os.ReadFile(filepath.Join(dir, "out.xlsx"))
}

func (e *sheetEditor) Calculate(ctx context.Context, file []byte, report sheetresults.Report) ([]byte, sheetresults.Written, error) {
	ctx, cancel := context.WithTimeout(ctx, sheetEditTimeout)
	defer cancel()
	return e.calculator.Recalculate(ctx, file, report, goapi.CraftFormulaComputed, goapi.CraftFormulaKnown, goapi.CraftFunctionUnsure)
}

func (e *sheetEditor) close() {
	e.calculator.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = e.process.Close(ctx)
}
