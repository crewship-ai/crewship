//go:build linux && real_gridcraft_engine

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/craftsession"
)

func TestHostedGridcraftWorkerBudgetReal(t *testing.T) {
	engine := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(engine)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(module)
	pin := hex.EncodeToString(digest[:])
	var budget craftsession.WorkerBudget
	var worker *craftengine.Worker
	launchWorker := craftsession.ExecLauncher("gridcraft", engine, pin, 4096)
	launch := func(ctx context.Context, dir string, args []string) (*craftengine.Worker, error) {
		if worker != nil {
			select {
			case <-worker.Done():
			default:
				t.Error("budgeted worker processes overlapped")
			}
		}
		next, err := launchWorker(ctx, dir, args)
		if err == nil {
			worker = next
		}
		return next, err
	}
	legacy := craftsession.NewManager(craftsession.Config{Launch: launch, WorkerBudget: &budget})
	defer legacy.Close()
	// A second legacy manager stands in for a retained engine pin.
	otherLegacy := craftsession.NewManager(craftsession.Config{Launch: launch, WorkerBudget: &budget})
	defer otherLegacy.Close()
	hosted := craftsession.NewManager(craftsession.Config{Launch: launch, WorkerBudget: &budget, HostedGridcraft: true, MaxSessions: 1})
	defer hosted.Close()

	ctx := t.Context()
	legacyWorkbook := realSheetTestWorkbook(t, sitCells{"B8": "8"})
	hostedWorkbook := realSheetTestWorkbook(t, sitCells{"B8": "9"})
	loadLegacy := func() ([]byte, error) { return legacyWorkbook, nil }
	loadHosted := func() ([]byte, error) { return hostedWorkbook, nil }
	key := craftsession.HostedWorkbookKey{WorkspaceID: "workspace", PageID: "hosted-chat", Version: 1, EnginePin: pin}

	logWorkerMemory := func(name string) {
		t.Helper()
		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", worker.Pid()))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(status), "\n") {
			if strings.HasPrefix(line, "VmHWM:") {
				t.Logf("%s worker %s", name, line)
				return
			}
		}
		t.Fatal("worker high-water RSS unavailable")
	}

	old, releaseOld, err := legacy.Acquire(ctx, "legacy-chat", loadLegacy)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOld()
	logWorkerMemory("legacy")
	shared, releaseShared, err := legacy.Acquire(ctx, "legacy-chat", loadLegacy)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseShared()
	if shared != old {
		t.Fatal("two reads of the same key did not share the worker")
	}
	for _, manager := range []*craftsession.Manager{legacy, otherLegacy} {
		if _, release, err := manager.Acquire(ctx, "second-legacy-chat", loadHosted); !errors.Is(err, craftsession.ErrBusy) {
			if release != nil {
				release()
			}
			t.Fatalf("second legacy document during active work: %v", err)
		}
	}
	releaseShared()
	if _, release, err := hosted.OpenHostedWrite(ctx, key, loadHosted); !errors.Is(err, craftsession.ErrBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("hosted write during active legacy chat: %v", err)
	}
	releaseOld()
	second, releaseSecond, err := legacy.Acquire(ctx, "second-legacy-chat", loadHosted)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSecond()
	if old.Alive() || !second.Alive() {
		t.Fatal("same manager did not retire the idle worker before opening the next workbook")
	}
	releaseSecond()
	peer, releasePeer, err := otherLegacy.Acquire(ctx, "retained-pin", loadLegacy)
	if err != nil {
		t.Fatal(err)
	}
	defer releasePeer()
	if second.Alive() || !peer.Alive() {
		t.Fatal("other legacy manager did not evict the idle worker")
	}
	releasePeer()

	write, releaseWrite, err := hosted.OpenHostedWrite(ctx, key, loadHosted)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseWrite()
	if peer.Alive() || !write.Alive() {
		t.Fatal("idle legacy worker survived hosted write admission")
	}
	if _, release, err := legacy.Acquire(ctx, "legacy-chat", loadLegacy); !errors.Is(err, craftsession.ErrBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("legacy request during active hosted write: %v", err)
	}
	logWorkerMemory("hosted")
	releaseWrite()

	_, releaseRetry, err := legacy.Acquire(ctx, "legacy-chat", loadLegacy)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseRetry()
	if write.Alive() {
		t.Fatal("closed hosted worker survived legacy retry")
	}
}
