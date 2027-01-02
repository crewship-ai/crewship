// Package craftengine runs the document engine of a bundled Craft application
// (WordCraft for Word, GridCraft for Sheet) on one private working directory
// (#5315).
//
// The release ships each engine as a WebAssembly (WASI) module that runs inside
// the Crewship process through a pure-Go runtime: the same bytes on every
// operating system and processor, no helper process, no file outside the
// working directory, no network, and bounded memory and time. A native
// command-line engine remains available only as a development override.
//
// An engine sees the working directory under the path its Root returns, and
// every argument that names a file uses that path. Callers create the
// directory, write the inputs, run the engine and read the outputs back.
package craftengine

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// Runtime names how an engine runs.
const (
	RuntimeWASM   = "wasm"
	RuntimeNative = "native"
)

// ErrUnavailable means the engine cannot run here at all.
var ErrUnavailable = errors.New("document engine unavailable")

// ErrFailed means one run did not complete (non-zero exit, trap, timeout or
// an output limit). It never carries the engine's own output.
var ErrFailed = errors.New("document engine run failed")

// ErrRefused is an ErrFailed that the engine itself ended with on this input,
// so the same run ends the same way. Without it the run was cut short: the
// process was killed, crashed or ran out of time.
var ErrRefused = fmt.Errorf("%w: refused by the engine", ErrFailed)

// Engine runs one engine command on a working directory.
type Engine interface {
	// Application is "wordcraft" or "gridcraft".
	Application() string
	// Runtime is RuntimeWASM or RuntimeNative.
	Runtime() string
	// SHA256 identifies the exact engine bytes (module or executable).
	SHA256() string
	// Root is the path under which the engine sees dir.
	Root(dir string) string
	// Run executes the engine with args (args[0] is the first argument, not
	// the program name). stdout and stderr receive its output; a writer that
	// refuses a write fails the run.
	Run(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) error
}

// Preparer is an engine whose one-time setup (loading and compiling its module)
// can run before a caller starts the clock on a command. A cold compile takes
// seconds, and many more on a loaded host; charged to the first command after a
// start or an installation, it could exhaust that command's deadline.
type Preparer interface {
	Prepare(ctx context.Context) error
}
