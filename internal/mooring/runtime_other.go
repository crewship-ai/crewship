//go:build !linux

package mooring

import (
	"context"
	"errors"
	"os/exec"
)

// RuntimeSupported: the managed Rust runtime of live sessions needs Linux.
const RuntimeSupported = false

func startRuntime(context.Context, RuntimeConfig, *exec.Cmd) (*Runtime, error) {
	return nil, errors.New("mooring managed runtime requires Linux inherited sockets")
}
