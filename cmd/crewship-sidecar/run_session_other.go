//go:build !linux

package main

import (
	"fmt"
	"io"
)

func runInSession(_ []string, diagnostics io.Writer) int {
	fmt.Fprintln(diagnostics, "start in session: unsupported on this platform")
	return 126
}
