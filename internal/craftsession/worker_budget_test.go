package craftsession

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

func TestWorkerBudgetDisallowsHostedAndLegacyResidencyTogether(t *testing.T) {
	var budget WorkerBudget
	var workers []*craftengine.Worker
	legacyLaunch := fakeLauncher(1 << 20)
	launch := func(ctx context.Context, dir string, args []string) (*craftengine.Worker, error) {
		for _, worker := range workers {
			select {
			case <-worker.Done():
			default:
				t.Error("a worker in the other mode was still live at launch")
			}
		}
		worker, err := legacyLaunch(ctx, dir, args)
		if err == nil {
			workers = append(workers, worker)
		}
		return worker, err
	}
	makeManager := func(hosted bool) *Manager {
		return newMgr(t, func(c *Config) {
			c.HostedGridcraft, c.WorkerBudget, c.Launch = hosted, &budget, launch
		})
	}
	legacy, hosted := makeManager(false), makeManager(true)
	ctx := t.Context()
	key := HostedWorkbookKey{WorkspaceID: "w", PageID: "hosted-chat-sheet", Version: 1, EnginePin: "pin"}
	var workbook bytes.Buffer
	zipper := zip.NewWriter(&workbook)
	for name, body := range map[string]string{
		"[Content_Types].xml": `<Types><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/></Types>`,
		"xl/workbook.xml":     "<workbook/>",
	} {
		file, err := zipper.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = file.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}
	load := func() ([]byte, error) { return workbook.Bytes(), nil }

	legacySession, releaseLegacy, err := legacy.Acquire(ctx, "legacy-chat-sheet", doc(""))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLegacy()
	if _, release, err := hosted.OpenHostedWrite(ctx, key, load); !errors.Is(err, ErrBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("active legacy operation, wanted busy, got %v", err)
	}
	if !legacySession.Alive() {
		t.Fatal("hosted admission killed an active legacy worker")
	}
	releaseLegacy()

	write, releaseWrite, err := hosted.OpenHostedWrite(ctx, key, load)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseWrite()
	if legacySession.Alive() || !write.Alive() {
		t.Fatal("idle legacy worker was not replaced by the hosted writer")
	}
	if _, release, err := legacy.Acquire(ctx, "legacy-chat-sheet", doc("")); !errors.Is(err, ErrBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("active hosted operation, wanted busy, got %v", err)
	}
	releaseWrite()
	if write.Alive() {
		t.Fatal("hosted write release returned before worker exit")
	}

	read, releaseRead, err := hosted.AcquireHostedReader(ctx, key, load)
	if err != nil {
		t.Fatal(err)
	}
	releaseRead()
	again, releaseAgain, err := legacy.Acquire(ctx, "legacy-chat-sheet", doc(""))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseAgain()
	if read.Alive() || !again.Alive() || len(workers) != 4 {
		t.Fatal("legacy retry did not evict the idle hosted reader and open one worker")
	}
}
