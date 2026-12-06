package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/provider"
)

var crewHomeScanSlots = make(chan struct{}, 4)

type crewHomeFolder struct {
	Path           string    `json:"path"`
	SizeBytes      int64     `json:"size_bytes"`
	ModifiedAt     time.Time `json:"modified_at"`
	BackupExcluded bool      `json:"backup_excluded"`
}

func (s *Server) handleCrewHomeFolders(w http.ResponseWriter, r *http.Request) {
	const maxOutput = 512 * 1024
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	fail := func(status int, message string) {
		writeJSON(w, status, map[string]string{"error": message})
	}
	if s.container == nil {
		fail(http.StatusServiceUnavailable, "Container provider not configured")
		return
	}
	id, _, ok := s.resolveCrewContainer(ctx, r.PathValue("id"), false)
	if !ok {
		fail(http.StatusNotFound, "Crew not found")
		return
	}
	select {
	case crewHomeScanSlots <- struct{}{}:
		defer func() { <-crewHomeScanSlots }()
	default:
		fail(http.StatusServiceUnavailable, "Home folder scans are busy")
		return
	}
	result, err := s.container.Exec(ctx, provider.ExecConfig{
		ContainerID: id,
		User:        "1001:1001",
		// du's complaints (an unreadable 0700 folder, a file deleted while an
		// agent writes) go to /dev/null: exec output carries stderr too, and
		// it would corrupt the NUL-separated listing. The path is a constant.
		Cmd: []string{"/bin/sh", "-c", `exec /usr/bin/timeout --kill-after=1s 8s /usr/bin/du --no-dereference --one-file-system --time --time-style=+%s --null --block-size=1 --apparent-size --count-links --max-depth=3 -- "$0" 2>/dev/null`, backup.ContainerHomePath},
	})
	if err != nil {
		fail(http.StatusConflict, "A running crew container is required to list its home folders")
		return
	}
	defer result.Reader.Close()
	output, err := io.ReadAll(io.LimitReader(result.Reader, maxOutput+1))
	if err != nil || len(output) > maxOutput {
		fail(http.StatusServiceUnavailable, "Home folder scan could not complete within its limits")
		return
	}
	code, err := provider.WaitExecExit(ctx, s.container, result.ExecID, time.Second)
	// du exits 1 when it could not read part of the tree; it still printed
	// everything it could, root included. A timeout (124/137) is no listing.
	if err != nil || (code != 0 && code != 1) {
		fail(http.StatusServiceUnavailable, "Home folder scan could not complete")
		return
	}
	folders, err := parseCrewHomeFolders(string(output))
	if err != nil {
		fail(http.StatusServiceUnavailable, "Home folder scan did not return directory metadata")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": folders, "partial": code == 1})
}

func parseCrewHomeFolders(output string) ([]crewHomeFolder, error) {
	folders := make([]crewHomeFolder, 0)
	rootSeen := false
	for _, line := range strings.Split(strings.TrimSuffix(output, "\x00"), "\x00") {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 {
			return nil, fmt.Errorf("invalid directory metadata")
		}
		if fields[2] == backup.ContainerHomePath {
			rootSeen = true
			continue
		}
		relative, ok := strings.CutPrefix(fields[2], backup.ContainerHomePath+"/")
		if !ok {
			return nil, fmt.Errorf("directory outside crew home")
		}
		// Show the first level, and the contents of common XDG directories.
		// Omit deeper rows already represented by their parent folder size.
		parent, _, nested := strings.Cut(relative, "/")
		if nested && parent != ".config" && parent != ".local" {
			continue
		}
		if strings.Count(relative, "/") >= 2 &&
			!strings.HasPrefix(relative, ".local/share/") &&
			!strings.HasPrefix(relative, ".local/state/") {
			continue
		}
		size, sizeErr := strconv.ParseInt(fields[0], 10, 64)
		seconds, timeErr := strconv.ParseInt(fields[1], 10, 64)
		if sizeErr != nil || size < 0 || timeErr != nil {
			return nil, fmt.Errorf("invalid directory size or timestamp")
		}
		folders = append(folders, crewHomeFolder{
			Path: relative, SizeBytes: size, ModifiedAt: time.Unix(seconds, 0).UTC(),
			BackupExcluded: backup.CrewHomePathExcluded(relative),
		})
	}
	if !rootSeen {
		return nil, fmt.Errorf("crew home root missing from scan")
	}
	sort.Slice(folders, func(i, j int) bool { return folders[i].Path < folders[j].Path })
	return folders, nil
}
