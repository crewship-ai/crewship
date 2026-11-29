package craftsession

import (
	"context"
	"os"
	"slices"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

// WorkerFlag is the first argument that makes the server binary behave as an
// engine worker (see craftengine.WorkerMain) instead of starting the server.
const WorkerFlag = "--internal-craft-engine-worker"

const hostedGridCraftMemoryMiB = 1024

// ExecLauncher starts the engine by re-executing the server binary. The
// worker gets an empty environment (nothing of the server's secrets or
// configuration), one working directory, the verified module path and the
// module's expected digest; it needs no writable root file system.
func ExecLauncher(application, modulePath, sha256Hex string, memoryMiB int) Launcher {
	return func(_ context.Context, dir string, engineArgs []string) (*craftengine.Worker, error) {
		exe, err := os.Executable()
		if err != nil {
			return nil, craftengine.ErrUnavailable
		}
		hosted := application == "gridcraft" && slices.Contains(engineArgs, "--crewship-hosted")
		hostedWord := application == "wordcraft" && slices.Contains(engineArgs, wordCraftReadRoot)
		hostedWordReader := hostedWord && !slices.Contains(engineArgs, wordCraftWriteRoot)
		memory, maxLine := memoryMiB, 256<<20
		if hostedWord {
			maxLine = maxHostedResult + 1024
		}
		if hosted && memory > hostedGridCraftMemoryMiB {
			memory = hostedGridCraftMemoryMiB
		}
		return craftengine.StartWorker(craftengine.WorkerSpec{
			Exe: exe, Args: []string{WorkerFlag}, Env: []string{"LANG=C.UTF-8"},
			Application: application, ModulePath: modulePath, SHA256: sha256Hex, Dir: dir,
			ReadOnlyDir: hosted || hostedWordReader,
			MemoryMiB:   memory, MaxLineBytes: maxLine, EngineArgs: engineArgs,
		})
	}
}
