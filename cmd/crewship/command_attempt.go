package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/writerlease"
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
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("attempt directory %q must be private (mode 0700); no request sent", dir)
	}
	// The CLI has the credential, not a verified user ID. Keep each
	// credential's confirmations separate without persisting the credential.
	scope := hmac.New(sha256.New, []byte(client.Token))
	_ = json.NewEncoder(scope).Encode(append([]string{client.BaseURL, client.GetWorkspaceID()}, parts...))
	return filepath.Join(dir, hex.EncodeToString(scope.Sum(nil))+".json"), nil
}

// Keep the lock across selection, POST, response handling and cleanup.
// The lock anchor must survive replacement or removal of the JSON record.
func lockCommandAttempt(client *cli.Client, parts ...string) (string, *writerlease.Lease, error) {
	path, err := commandAttemptPath(client, parts...)
	if err != nil {
		return "", nil, err
	}
	lease, err := writerlease.Acquire(path + ".lock")
	if err != nil {
		return "", nil, errors.New("cannot lock attempt state; check for another running command")
	}
	return path, lease, nil
}

func invalidCommandAttempt(path string) error {
	return fmt.Errorf("invalid local attempt record %q; nothing sent. Check the original outcome before removing this file", path)
}

func clearCommandAttempt(path, status string) error {
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("%s, but could not remove %q; verify the outcome before removing this file or repeating the command", status, path)
	}
	return nil
}

// The caller holds lockCommandAttempt. Atomically replace the warning
// so a crash cannot leave a confirmed repeat with no marker.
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
	if f.Close() != nil || os.Rename(f.Name(), path) != nil {
		return errAttemptState
	}
	return nil
}
