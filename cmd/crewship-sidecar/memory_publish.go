package main

import (
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/memory"
)

func runMemoryPublish(args []string) int {
	return runAuthorizedMemoryPublish(args, nil)
}

// Bound the entire exchange below the host's publication lease margin.
// This command runs once and exits on timeout, closing the stdin reader.
func requestPublication(in io.Reader, out io.Writer) error {
	const limit = 2 * time.Second
	start := time.Now()
	if _, err := io.WriteString(out, "?"); err != nil {
		return err
	}
	result := make(chan bool, 1)
	go func() {
		var b [1]byte
		_, err := io.ReadFull(in, b[:])
		result <- err == nil && b[0] == '!'
	}()
	select {
	case ok := <-result:
		if ok && time.Since(start) < limit {
			return nil
		}
	case <-time.After(limit):
	}
	return errors.New("publication approval unavailable")
}

func runAuthorizedMemoryPublish(args []string, fence func() error) int {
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
	err := memory.PublishRootedCASAuthorized(ctx, "/", path.Join(dest, rel), expectedSHA, []byte(content), fence)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, memory.ErrMemoryConflict):
		return 5
	default:
		return 3
	}
}
