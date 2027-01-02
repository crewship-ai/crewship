package server

// Container lifecycle + in-container introspection (file listing,
// git log). Extracted from routes.go for readability.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/servicelifecycle"
)

// gitDiffSem bounds concurrent `git diff` container execs. Each exec blocks a
// goroutine + a docker exec slot for up to 10s; without a cap, many dashboard
// Changes tabs opening at once could saturate Docker and starve agent work.
var gitDiffSem = make(chan struct{}, 4)

// resolveCrewContainer looks up the crew's slug in the DB and derives the
// provider container name. The provider keys on the container name (Docker
// inspect/exec need the name/hash, not the crew ID), so passing the raw id
// silently misses a running crew. With fallbackToID the raw crew id is used
// when no slug resolves (works for Docker container hashes / tests that key
// on it directly) and ok is always true; without it, ok reports whether the
// crew was found. slug is returned for callers that need it beyond naming
// (e.g. sidecar teardown). Callers must have checked s.container != nil.
func (s *Server) resolveCrewContainer(ctx context.Context, crewID string, fallbackToID bool) (containerName, slug string, ok bool) {
	if s.db != nil {
		_ = s.db.QueryRowContext(ctx, "SELECT slug FROM crews WHERE id = ?", crewID).Scan(&slug)
	}
	if slug == "" {
		if fallbackToID {
			return crewID, "", true
		}
		return "", "", false
	}
	return s.container.CrewContainerName(crewID, slug), slug, true
}

func (s *Server) handleContainerStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	if s.container == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"crew_id": id, "status": "not_configured"})
		return
	}

	// Resolve the crew slug → container name before inspecting; falls back to
	// the raw id (mirrors handleContainerStop) so the provider can inspect a
	// running crew instead of silently reporting "unknown".
	containerName, _, _ := s.resolveCrewContainer(r.Context(), id, true)

	status, err := s.container.ContainerStatus(r.Context(), containerName)
	if err != nil {
		writeEmptyOK(w, s.logger, "container status failed", err,
			map[string]interface{}{"crew_id": id, "status": "unknown"},
			"crew_id", id, "container", containerName)
		return
	}

	payload := map[string]interface{}{
		"crew_id": id,
		"status":  status.State,
		"uptime":  status.Uptime,
	}
	// Whether this container was created with the container configuration
	// this build applies today (#1642). Omitted rather than defaulted when
	// the provider has no opinion — the Apple provider does not track it, and
	// a docker provider that could not compute its own contract says nothing
	// rather than claiming "current", which is the direction that would hide
	// the defect.
	if status.RuntimeContract != "" {
		payload["runtime_contract"] = status.RuntimeContract
	}
	// The limits this container was actually created with (#1681). Omitted on
	// the same rule as the contract verdict: a container that declares no
	// limit, or a provider that does not track them, says nothing rather than
	// zero — the workspace API compares these against the crews row, and a
	// zero would read there as "running under no memory at all".
	if status.MemoryMB > 0 {
		payload["effective_memory_mb"] = status.MemoryMB
	}
	if status.CPUs > 0 {
		payload["effective_cpus"] = status.CPUs
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleContainerStart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.logger.Info("container start request", "crew_id", id)

	if s.container == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "container provider not configured"})
		return
	}

	// The crew's own provisioned image, declared sidecars and slug are filled in
	// by the starter (#1717, #1708): this route used to hand the provider a
	// config with an id and two resource limits, which started the crew from the
	// global default image under a container name derived from an empty slug.
	containerID, err := s.startCrew(r.Context(), provider.CrewConfig{
		ID:       id,
		MemoryMB: s.cfg.Container.DefaultMemoryMB,
		CPUs:     s.cfg.Container.DefaultCPUs,
	})
	if err != nil {
		s.logger.Error("container start failed", "crew_id", id, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "container start failed"})
		return
	}

	s.ensureFileWatcher(id)

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"crew_id":      id,
		"container_id": containerID,
		"status":       "running",
	})
}

func (s *Server) handleContainerStop(w http.ResponseWriter, r *http.Request) {
	s.stopContainer(w, r, true)
}

// Recycling applies changed runtime configuration without changing the
// operator's durable service intent. The controller restores managed services.
func (s *Server) handleContainerRecycle(w http.ResponseWriter, r *http.Request) {
	s.stopContainer(w, r, false)
}

// containerStopAnswerWithin is how long a stop may take and still be answered.
// The IPC server's own 30 seconds are exactly the grace period a crew container
// gets, so a container that ignores the first signal (every one on rootful
// Podman whose AppArmor profile refuses it) was stopped, and the caller got EOF
// instead of the answer. Longer than the caller waits (crewStopIPCTimeout in
// internal/api), so the caller's limit is the one that decides.
const containerStopAnswerWithin = 170 * time.Second

func (s *Server) stopContainer(w http.ResponseWriter, r *http.Request, persistStop bool) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(containerStopAnswerWithin))
	// A caller who leaves does not end the stop half way, with the crew's
	// services still running.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), containerStopAnswerWithin)
	defer cancel()
	id := r.PathValue("id")
	s.logger.Info("container stop request", "crew_id", id)

	if s.container == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "container provider not configured"})
		return
	}

	// Resolve crew slug from DB so we can build the container name via
	// provider; falls back to the raw id (works for Docker container hashes).
	containerName, slug, _ := s.resolveCrewContainer(ctx, id, true)
	if persistStop {
		if err := servicelifecycle.StopCrew(ctx, s.db, id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not persist service stop"})
			return
		}
	}

	if err := s.container.StopCrewRuntime(ctx, containerName); err != nil {
		// "There is no container" is the state the caller asked for, not a
		// failure. Docker's stop is idempotent for an EXITED container but
		// 404s when the container object is gone entirely — a crew that was
		// never started, or one whose container `refresh-image` removed.
		// Reporting that as a 500 made `crewship crew stop <fresh-crew>`
		// exit non-zero, which breaks the start-then-stop bracketing the
		// command exists for and contradicts its own documentation.
		//
		// Sidecars are still swept below: the runtime container being
		// absent says nothing about them, and leaving a Postgres holding
		// its memory is exactly what "stopped" must not mean.
		if !containerGone(err) {
			s.logger.Error("container stop failed", "crew_id", id, "container", containerName, "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "container stop failed"})
			return
		}
		s.logger.Debug("container stop: nothing to stop", "crew_id", id, "container", containerName, "error", err)
	}
	// Stop sidecars on the same crew bridge. The provider's
	// SidecarProvider implementation is optional; providers without
	// it (Apple Containers today) silently skip. Sidecar stop is
	// best-effort — a failure here doesn't break the crew-stop
	// response, since the agent is already down and the only
	// remaining work is releasing some MB of Postgres memory.
	if sp, ok := s.container.(provider.SidecarProvider); ok && slug != "" {
		if err := sp.StopCrewServices(ctx, id, slug); err != nil {
			s.logger.Warn("sidecar stop failed", "crew_id", id, "error", err)
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"crew_id": id, "status": "stopped"})
}

func (s *Server) handleContainerFileList(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("id")
	subdir := r.URL.Query().Get("subdir")

	if s.container == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "container provider not configured"})
		return
	}

	containerName, _, ok := s.resolveCrewContainer(r.Context(), crewID, false)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "crew not found"})
		return
	}

	targetDir := "/home"
	if subdir != "" {
		cleaned := filepath.Clean(subdir)
		if strings.HasPrefix(cleaned, "..") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid subdir"})
			return
		}
		targetDir = filepath.Join("/home", cleaned)
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	result, err := s.container.Exec(ctx, provider.ExecConfig{
		ContainerID: containerName,
		Cmd:         []string{"find", targetDir, "-maxdepth", "3", "-printf", "%y %s %T@ %p\\n"},
		User:        "1001:1001",
	})
	if err != nil {
		writeEmptyOK(w, s.logger, "container file list exec failed", err,
			map[string]interface{}{"crew_id": crewID, "files": []interface{}{}},
			"crew_id", crewID)
		return
	}
	defer result.Reader.Close()

	output, _ := io.ReadAll(io.LimitReader(result.Reader, 512*1024)) // 512KB cap

	type fileEntry struct {
		Path  string `json:"path"`
		Name  string `json:"name"`
		Size  int64  `json:"size"`
		IsDir bool   `json:"is_dir"`
	}
	var files []fileEntry
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " ", 4)
		if len(parts) < 4 {
			continue
		}
		ftype := parts[0]
		var size int64
		fmt.Sscanf(parts[1], "%d", &size)
		fpath := parts[3]
		name := filepath.Base(fpath)
		if name == "." || name == ".." {
			continue
		}
		files = append(files, fileEntry{
			Path:  fpath,
			Name:  name,
			Size:  size,
			IsDir: ftype == "d",
		})
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"crew_id": crewID, "files": files})
}

// handleContainerGitLog runs `git log` inside a crew's container and returns recent commits.

func (s *Server) handleContainerGitLog(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("id")
	agentSlug := r.URL.Query().Get("agent_slug")

	if s.container == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "container provider not configured"})
		return
	}

	containerName, _, ok := s.resolveCrewContainer(r.Context(), crewID, false)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "crew not found"})
		return
	}

	workDir := "/home"
	if agentSlug != "" {
		clean := filepath.Base(agentSlug)
		if clean != "." && clean != ".." && !strings.ContainsAny(clean, `/\`) {
			workDir = filepath.Join("/output", clean)
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	result, err := s.container.Exec(ctx, provider.ExecConfig{
		ContainerID: containerName,
		Cmd:         []string{"git", "log", "--oneline", "-20", "--format=%H|%s|%an|%aI"},
		WorkingDir:  workDir,
		User:        "1001:1001",
	})
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"crew_id": crewID, "commits": []interface{}{}, "error": "git not available"})
		return
	}
	defer result.Reader.Close()

	output, _ := io.ReadAll(io.LimitReader(result.Reader, 64*1024))

	type gitCommit struct {
		Hash    string `json:"hash"`
		Message string `json:"message"`
		Author  string `json:"author"`
		Date    string `json:"date"`
	}
	var commits []gitCommit
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		if len(parts) < 4 {
			continue
		}
		commits = append(commits, gitCommit{
			Hash:    parts[0],
			Message: parts[1],
			Author:  parts[2],
			Date:    parts[3],
		})
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"crew_id": crewID, "commits": commits})
}

// gitDiffScript computes "what this branch changed against its base" inside
// a crew container. Chat attachments are never part of it: they belong to
// their chat's audience, not to everyone who may read the crew's diff, so
// every attachments/ folder, at any depth and in any letter case, is left
// out of the whole repository's diff. Base = merge-base with the default branch (origin/HEAD,
// falling back to main/master), so it shows everything the work produced —
// committed or not — not just the dirty working tree.
//
// Section markers carry a per-invocation random nonce ($CRW_NONCE, injected
// via Exec env) so they CANNOT collide with diff content. Without a nonce a
// source file containing the literal "__DIFF__" (e.g. this very file) would
// inject a fake marker and corrupt the parse / hide the changeset.
const gitDiffScript = `
N="${CRW_NONCE}"
if ! git rev-parse --is-inside-work-tree >/dev/null 2>&1; then echo "${N}NOTREPO"; exit 0; fi
def=$(git symbolic-ref --quiet --short refs/remotes/origin/HEAD 2>/dev/null | sed 's@^origin/@@')
[ -z "$def" ] && git show-ref --verify --quiet refs/remotes/origin/main && def=main
[ -z "$def" ] && git show-ref --verify --quiet refs/remotes/origin/master && def=master
[ -z "$def" ] && def=main
base=$(git merge-base "origin/$def" HEAD 2>/dev/null || git merge-base "$def" HEAD 2>/dev/null || echo "")
echo "${N}STATUS"
if [ -n "$base" ]; then git diff --name-status "$base" HEAD -- ':(top)' ':(top,exclude,icase,glob)**/attachments/**'; else git diff --name-status -- ':(top)' ':(top,exclude,icase,glob)**/attachments/**'; fi
echo "${N}NUMSTAT"
if [ -n "$base" ]; then git diff --numstat "$base" HEAD -- ':(top)' ':(top,exclude,icase,glob)**/attachments/**'; else git diff --numstat -- ':(top)' ':(top,exclude,icase,glob)**/attachments/**'; fi
echo "${N}DIFF"
if [ -n "$base" ]; then git diff "$base" HEAD -- ':(top)' ':(top,exclude,icase,glob)**/attachments/**'; else git diff -- ':(top)' ':(top,exclude,icase,glob)**/attachments/**'; fi
`

// gitDiffMaxBytes caps the patch we ship to the dashboard. A huge refactor
// shouldn't stream megabytes into a browser tab; past the cap we flag
// truncated:true and the UI says so.
const gitDiffMaxBytes = 256 * 1024

// handleContainerGitDiff runs `git diff <base>...HEAD` inside a crew's
// container and returns the changed-file summary + unified patch. Powers
// the dock's Changes tab.
func (s *Server) handleContainerGitDiff(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("id")
	agentSlug := r.URL.Query().Get("agent_slug")

	if s.container == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "container provider not configured"})
		return
	}

	containerName, _, ok := s.resolveCrewContainer(r.Context(), crewID, false)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "crew not found"})
		return
	}

	workDir := "/home"
	if agentSlug != "" {
		clean := filepath.Base(agentSlug)
		if clean != "." && clean != ".." && !strings.ContainsAny(clean, `/\`) {
			workDir = filepath.Join("/output", clean)
		}
	}

	// Bound concurrency — wait for an exec slot (or give up if the client
	// goes away) so a burst of Changes-tab opens can't exhaust docker exec.
	select {
	case gitDiffSem <- struct{}{}:
		defer func() { <-gitDiffSem }()
	case <-r.Context().Done():
		writeJSON(w, http.StatusOK, map[string]interface{}{"is_repo": false, "error": "busy"})
		return
	}

	// Random per-call nonce for the section markers — makes them
	// uncollidable with diff content. Fail CLOSED if rand fails: a zero
	// nonce would be a constant, predictable marker, defeating the guard.
	nb := make([]byte, 8)
	if _, rerr := rand.Read(nb); rerr != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"is_repo": false, "error": "diff unavailable"})
		return
	}
	nonce := "CRWDIFF" + hex.EncodeToString(nb)

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	result, err := s.container.Exec(ctx, provider.ExecConfig{
		ContainerID: containerName,
		Cmd:         []string{"sh", "-c", gitDiffScript},
		Env:         []string{"CRW_NONCE=" + nonce},
		WorkingDir:  workDir,
		User:        "1001:1001",
	})
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"is_repo": false, "error": "git not available"})
		return
	}
	defer result.Reader.Close()

	output, _ := io.ReadAll(io.LimitReader(result.Reader, gitDiffMaxBytes+1))
	writeJSON(w, http.StatusOK, parseGitDiff(string(output), nonce))
}

// gitChangedFile is one row of the Changes tab's file summary.
type gitChangedFile struct {
	Path      string `json:"path"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

// parseGitDiff turns the marker-delimited gitDiffScript output into the
// diffResponse shape the Changes tab consumes. nonce is the per-call random
// marker prefix; markers are matched EXACTLY (no TrimSpace) so a diff context
// line — always carrying a leading +/-/space — can never be mistaken for one.
// Kept pure (no I/O) so it's unit-testable against canned container output.
func parseGitDiff(output, nonce string) map[string]interface{} {
	mNotRepo := nonce + "NOTREPO"
	mStatus := nonce + "STATUS"
	mNumstat := nonce + "NUMSTAT"
	mDiff := nonce + "DIFF"
	if strings.Contains(output, mNotRepo) {
		return map[string]interface{}{"is_repo": false}
	}

	files := map[string]*gitChangedFile{}
	order := []string{}
	get := func(path string) *gitChangedFile {
		if f, ok := files[path]; ok {
			return f
		}
		f := &gitChangedFile{Path: path, Status: "modified"}
		files[path] = f
		order = append(order, path)
		return f
	}

	section := ""
	var diff strings.Builder
	for _, line := range strings.Split(output, "\n") {
		// Exact match (no TrimSpace) — diff body lines carry a leading
		// +/-/space so they can't equal a bare marker.
		switch line {
		case mStatus:
			section = "status"
			continue
		case mNumstat:
			section = "numstat"
			continue
		case mDiff:
			section = "diff"
			continue
		}
		switch section {
		case "status":
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			path := fields[len(fields)-1]
			switch fields[0][0] {
			case 'A':
				get(path).Status = "added"
			case 'D':
				get(path).Status = "deleted"
			case 'R':
				get(path).Status = "renamed"
			default:
				get(path).Status = "modified"
			}
		case "numstat":
			fields := strings.Fields(line)
			if len(fields) < 3 {
				continue
			}
			f := get(fields[2])
			fmt.Sscanf(fields[0], "%d", &f.Additions)
			fmt.Sscanf(fields[1], "%d", &f.Deletions)
		case "diff":
			diff.WriteString(line)
			diff.WriteString("\n")
		}
	}

	out := make([]gitChangedFile, 0, len(order))
	for _, p := range order {
		out = append(out, *files[p])
	}
	diffText := diff.String()
	truncated := len(diffText) > gitDiffMaxBytes
	if truncated {
		diffText = diffText[:gitDiffMaxBytes]
	}
	return map[string]interface{}{
		"is_repo":   true,
		"files":     out,
		"diff":      strings.TrimRight(diffText, "\n"),
		"truncated": truncated,
	}
}
