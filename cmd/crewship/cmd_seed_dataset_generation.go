package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// datasetGenerationFile records which server data the private seed state in
// a dataset directory belongs to: the ID of the board crew the base seed
// created. Reservations, saved accounts and receipts in that directory name
// server objects. When the server no longer has that crew (a restored or
// rebuilt development instance), those records describe data that is gone,
// and keeping them would block every later seed.
const datasetGenerationFile = "server-generation"

// datasetCheckGeneration compares the recorded generation with crewID. A
// different or missing generation moves every earlier record, except the run
// lock, into stale-<time> for inspection; nothing is deleted.
func datasetCheckGeneration(dir, crewID string, now time.Time) (datasetStepResult, error) {
	r := datasetStepResult{Step: "local-state", Status: "EXISTING", ID: crewID}
	if crewID == "" {
		return r, errors.New("board crew ID unknown")
	}
	r.Step = "local-state." + filepath.Base(filepath.Dir(dir))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return r, err
	}
	path := filepath.Join(dir, datasetGenerationFile)
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return r, err
	}
	if err == nil && strings.TrimSpace(string(raw)) == crewID {
		return r, nil
	}
	// No recorded generation (state written by an earlier CLI) cannot be
	// matched to this server's data either, so it is set aside as well.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return r, err
	}
	var stale []string
	for _, e := range entries {
		if name := e.Name(); name != "full.lock" && !strings.HasPrefix(name, "stale-") {
			stale = append(stale, name)
		}
	}
	r.Status = "CREATED"
	if len(stale) > 0 {
		archive := filepath.Join(dir, "stale-"+now.UTC().Format("20060102T150405Z"))
		if err := os.Mkdir(archive, 0o700); err != nil {
			return r, err
		}
		for _, name := range stale {
			if err := os.Rename(filepath.Join(dir, name), filepath.Join(archive, name)); err != nil {
				return r, err
			}
		}
		r.Detail = fmt.Sprintf("private state of other server data moved to %s", archive)
	}
	return r, os.WriteFile(path, []byte(crewID+"\n"), 0o600)
}

// datasetPrivateStateDirs lists every directory where the full seed keeps
// private state for one server and workspace: the team accounts and chat
// reservations (teamDir), the inbox producers' reservations, and the
// operations recovery data.
func datasetPrivateStateDirs(server, ws, teamDir string) ([]string, error) {
	config, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	producers, err := teamSeedPrivateState(filepath.Join(config, "crewship", "inbox-producers"), server, ws)
	if err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	key := sha256.Sum256([]byte(server + "\x00" + ws))
	ops := filepath.Join(home, ".crewship", "dataset", hex.EncodeToString(key[:16]))
	return []string{teamDir, filepath.Dir(producers), ops}, nil
}
