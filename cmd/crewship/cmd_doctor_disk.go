//go:build !clionly

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider/docker"
)

// A full disk stops Crewship in ways that read like other faults: SQLite
// refuses writes, an image pull or a crew build fails halfway. Doctor names
// it before that happens.
const (
	diskWarnFreeBytes = 5 << 30
	diskFailFreeBytes = 1 << 30
	diskWarnUsedPct   = 90
	diskFailUsedPct   = 98
)

// diskStats is the probe, swapped in tests.
var diskStats = diskusage.Usage

// daemonStorage asks the Docker daemon where it keeps images, swapped in tests.
var daemonStorage = func(ctx context.Context) (docker.DaemonStorageInfo, error) {
	d, err := docker.Detect(ctx)
	if err != nil {
		return docker.DaemonStorageInfo{}, err
	}
	return docker.DaemonStorageAt(ctx, d.Host)
}

// runCheckDiskSpace reports free space where Crewship keeps its data and,
// when the Docker daemon stores images on this machine's filesystem, where it
// keeps them. A daemon in a VM, behind a socket proxy or on another host
// stores images out of reach of statfs here, so that row is left out rather
// than guessed.
func runCheckDiskSpace(ctx context.Context) []checkResult {
	dataDir := doctorDataPath()
	rows := []checkResult{checkDiskAt("disk space (data)", dataDir)}
	if s, err := daemonStorage(ctx); err == nil && s.RootDir != "" && s.ClassicImageStore() {
		_, statErr := os.Stat(s.RootDir)
		if s.PodmanSocket != "" && (errors.Is(statErr, fs.ErrPermission) || errors.Is(statErr, fs.ErrNotExist)) {
			const name = "disk space (images)"
			st, err := dockerutil.PodmanDisk(ctx, s.PodmanSocket, s.RootDir, dataDir)
			if err != nil {
				return append(rows, checkResult{name: name, status: "WARN", detail: "Podman storage unknown: " + err.Error()})
			}
			return append(rows, diskResult(name, s.RootDir, st))
		}
		if statErr == nil || errors.Is(statErr, fs.ErrPermission) {
			rows = append(rows, checkDiskAt("disk space (images)", s.RootDir))
		}
	}
	return rows
}

// doctorDataPath is the directory holding the database doctor reads, or the
// default data directory when there is none yet.
func doctorDataPath() string {
	if target, err := resolveLocalDBTarget(); err == nil && target.Path != "" {
		return filepath.Dir(target.Path)
	}
	if dd, err := database.ResolveDefaultDataDir(); err == nil {
		return dd.Root
	}
	return ""
}

// checkDiskAt measures the filesystem holding path, walking up to the nearest
// directory that exists: a data dir not created yet still lands on a disk.
func checkDiskAt(name, path string) checkResult {
	if path == "" {
		return checkResult{name: name, status: "INFO", detail: "no data directory to measure"}
	}
	probe := path
	for {
		if _, err := os.Stat(probe); err == nil {
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	s, err := diskStats(probe)
	if err != nil {
		return checkResult{name: name, status: "INFO", detail: fmt.Sprintf("could not measure %s: %v", path, err)}
	}
	return diskResult(name, path, s)
}

func diskResult(name, path string, s diskusage.Stats) checkResult {
	detail := fmt.Sprintf("%s free of %s (%.0f%% used) — %s", humanBytes(int64(s.FreeBytes)), humanBytes(int64(s.TotalBytes)), s.UsedPct, path)
	switch {
	case s.FreeBytes < diskFailFreeBytes || s.UsedPct >= diskFailUsedPct:
		return checkResult{name: name, status: "FAIL", detail: detail, hint: "free space on this disk: writes, image pulls and crew builds fail when it is full"}
	case s.FreeBytes < diskWarnFreeBytes || s.UsedPct >= diskWarnUsedPct:
		return checkResult{name: name, status: "WARN", detail: detail, hint: "free space on this disk before it fills"}
	}
	return checkResult{name: name, status: "PASS", detail: detail}
}
