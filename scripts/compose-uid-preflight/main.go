//go:build linux || darwin

// Command compose-uid-preflight inspects an offline copy. It has no apply mode.
package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	root := flag.String("snapshot", "", "read-only offline export")
	instance := flag.String("instance-id", "", "expected installation ID from the source runtime")
	fingerprint := flag.String("ipc-fingerprint", "", "expected managed IPC fingerprint from the source")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := preflight(*root, *instance, *fingerprint); err != nil {
		fmt.Fprintln(os.Stderr, "STOP:", err)
		os.Exit(1)
	}
	fmt.Println("Offline layout and identity checks passed. Restore rehearsal and host checks are still required. No migration performed.")
}
