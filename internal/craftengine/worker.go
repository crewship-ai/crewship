package craftengine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/sys"
)

// ProbeFlag makes a worker answer ProbeAnswer and exit, so a caller can tell a
// binary that really runs as a worker from one that only looks like it.
const (
	ProbeFlag   = "--probe"
	ProbeAnswer = "craft-engine-worker 1"
)

// Worker exit codes (WorkerMain).
const (
	workerExitUsage  = 2
	workerExitModule = 3
	workerExitRun    = 4
	// workerExitRefused stands for every way the engine itself can fail, with
	// --mark-refusal: its own codes overlap with those above and with the 2 a
	// crashed Go process ends with.
	workerExitRefused = 10
)

// WorkerMain is the body of the engine worker process: one WASI module runs
// with this process's stdin and stdout as its own, so a parent talks to a
// long-lived engine (for example `gridcraft-cli mcp --in FILE`) over pipes.
//
//	--app NAME --module PATH --sha HEX [--mem MiB] --dir DIR -- ENGINE ARGS...
//
// With --args-stdin the engine's arguments come on stdin (writeWorkerArgs)
// instead of after "--", and the engine's own stdin is empty. A system bounds
// the arguments of a process (Linux: 128 KiB for one), and an argument can be a
// whole document.
//
// The module bytes must hash to --sha or the worker exits without running
// anything. The guest sees DIR (as GuestRoot) and nothing else: no network,
// minimal environment. Unlike Run, a worker does not poll its context: a
// parent that wants it stopped kills the process, which is the only way that
// also stops a guest stuck in a loop, and costs nothing while it runs (the
// close-on-context-done checks made a real 235 000 cell workbook open 4.6
// times slower).
func WorkerMain(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == ProbeFlag {
		fmt.Fprintln(stdout, ProbeAnswer)
		return 0
	}
	fs := flag.NewFlagSet("craft-engine-worker", flag.ContinueOnError)
	fs.SetOutput(stderr)
	app := fs.String("app", "", "application name")
	modulePath := fs.String("module", "", "path of the verified engine module")
	sha := fs.String("sha", "", "expected SHA-256 of the module")
	mem := fs.Int("mem", 1024, "linear memory limit in MiB")
	dir := fs.String("dir", "", "working directory the engine sees")
	readOnlyDir := fs.Bool("read-only-dir", false, "mount the guest working directory read-only")
	argsStdin := fs.Bool("args-stdin", false, "read the engine's arguments from stdin")
	markRefusal := fs.Bool("mark-refusal", false, "end with one code of its own when the engine fails")
	cacheEntry := fs.String("cache-entry", "", "compiled module from the server's compilation cache")
	cacheRel := fs.String("cache-rel", "", "its path inside the cache directory")
	cacheSHA := fs.String("cache-sha", "", "its SHA-256")
	if err := fs.Parse(args); err != nil {
		return workerExitUsage
	}
	if *app == "" || *modulePath == "" || len(*sha) != 64 || *dir == "" {
		fmt.Fprintln(stderr, "craft-engine-worker: --app, --module, --sha and --dir are required")
		return workerExitUsage
	}
	engineArgs := fs.Args()
	if *argsStdin {
		var err error
		if engineArgs, err = readWorkerArgs(stdin); err != nil {
			fmt.Fprintln(stderr, "craft-engine-worker: engine arguments unreadable")
			return workerExitUsage
		}
		stdin = strings.NewReader("")
	}
	module, err := os.ReadFile(*modulePath)
	if err != nil {
		fmt.Fprintln(stderr, "craft-engine-worker: module unreadable")
		return workerExitModule
	}
	sum := sha256.Sum256(module)
	if hex.EncodeToString(sum[:]) != *sha {
		fmt.Fprintln(stderr, "craft-engine-worker: module digest mismatch")
		return workerExitModule
	}
	limits := Limits{MemoryMiB: *mem}.resolved()
	ctx := context.Background()
	// From the server's compilation cache when it names a verified entry; otherwise, and on any
	// problem with that entry, compiled here (compilecache.go).
	config := wazero.NewRuntimeConfig().WithMemoryLimitPages(uint32(limits.MemoryMiB) * 16)
	if *app == "gridcraft" && runtime.GOOS == "linux" && strconv.IntSize == 64 {
		// Reserve the virtual capacity up front so memory.grow does not copy
		// the workbook's entire linear buffer and keep the old one until GC.
		config = config.WithMemoryCapacityFromMax(true)
	}
	rt, compiled, err := workerCompile(ctx, config, module, *cacheEntry, *cacheRel, *cacheSHA)
	if err != nil {
		fmt.Fprintln(stderr, "craft-engine-worker: module does not compile")
		return workerExitModule
	}
	defer rt.Close(ctx)
	files := wazero.NewFSConfig()
	if *readOnlyDir {
		files = files.WithReadOnlyDirMount(*dir, GuestRoot)
	} else {
		files = files.WithDirMount(*dir, GuestRoot)
	}
	cfg := wazero.NewModuleConfig().
		WithName("").
		WithArgs(append([]string{*app + "-cli"}, engineArgs...)...).
		WithFSConfig(files).
		WithEnv("LANG", "C.UTF-8").WithEnv("HOME", GuestRoot).WithEnv("TMPDIR", GuestRoot).
		WithStdin(stdin).WithStdout(stdout).WithStderr(stderr).
		WithSysWalltime().WithSysNanotime().WithRandSource(rand.Reader)
	mod, err := rt.InstantiateModule(ctx, compiled, cfg)
	if mod != nil {
		_ = mod.Close(ctx)
	}
	if err == nil {
		return 0
	}
	exit, ended := err.(*sys.ExitError)
	switch {
	case ended && exit.ExitCode() == 0:
		return 0
	case *markRefusal:
		return workerExitRefused
	case ended:
		return int(exit.ExitCode())
	}
	return workerExitRun
}

// writeWorkerArgs and readWorkerArgs carry the engine's arguments to a worker
// started with --args-stdin, byte for byte.
func writeWorkerArgs(w io.Writer, args []string) error { return gob.NewEncoder(w).Encode(args) }

func readWorkerArgs(r io.Reader) (args []string, err error) {
	err = gob.NewDecoder(r).Decode(&args)
	return args, err
}
