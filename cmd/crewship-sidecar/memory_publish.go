package main

import (
	"context"
	"errors"
	"path"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/memory"
)

func runMemoryPublish(args []string) int {
	if len(args) != 4 {
		return 3
	}
	dest, rel, expectedSHA, content := args[0], args[1], args[2], args[3]
	parts := strings.Split(dest, "/")
	shared := dest == "/crew/shared/.memory"
	agent := len(parts) == 5 && parts[0] == "" && parts[1] == "crew" && parts[2] == "agents" &&
		parts[3] != "" && parts[3] != "." && parts[3] != ".." && parts[4] == ".memory"
	if (!shared && !agent) || rel == "" || rel == "." || path.IsAbs(rel) || path.Clean(rel) != rel || strings.HasPrefix(rel, "..") {
		return 3
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	// Open from / so that even /crew and the .memory path components are
	// checked and pinned as directories by the shared publication routine.
	err := memory.PublishRootedCAS(ctx, "/", path.Join(dest, rel), expectedSHA, []byte(content))
	switch {
	case err == nil:
		return 0
	case errors.Is(err, memory.ErrMemoryConflict):
		return 5
	default:
		return 3
	}
}
