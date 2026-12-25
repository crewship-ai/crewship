package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/cli"
)

var errAttemptState = errors.New("cannot verify local attempt state; no request sent")

func commandAttemptPath(client *cli.Client, parts ...string) (string, error) {
	dir, err := cli.DefaultConfigPath()
	if err != nil {
		return "", errAttemptState
	}
	dir = filepath.Join(filepath.Dir(dir), "attempts")
	if os.MkdirAll(dir, 0700) != nil {
		return "", errAttemptState
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return "", errAttemptState
	}
	scope, _ := json.Marshal(append([]string{client.BaseURL, client.GetWorkspaceID()}, parts...))
	sum := sha256.Sum256(scope)
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".json"), nil
}

// Publish a complete record without clobbering another CLI's attempt.
func saveCommandAttempt(path string, value any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".attempt-")
	if err != nil {
		return errAttemptState
	}
	defer os.Remove(f.Name())
	if json.NewEncoder(f).Encode(value) != nil || f.Sync() != nil {
		f.Close()
		return errAttemptState
	}
	if f.Close() != nil || os.Link(f.Name(), path) != nil {
		return errAttemptState
	}
	return nil
}
