//go:build linux

package main

import "strings"

// execHasHome tells the agent CLI exec (its env carries HOME) from privileged
// execs, which now carry a pinned PATH and loader overrides in Env too.
func execHasHome(env []string) bool {
	for _, v := range env {
		if strings.HasPrefix(v, "HOME=") {
			return true
		}
	}
	return false
}
