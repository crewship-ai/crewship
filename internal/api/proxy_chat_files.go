package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

// One chat is one folder to the person in it, however many runs it took: every
// message starts a run with its own output directory, so a long chat has
// hundreds of them. These bound what one listing reads and returns.
const (
	chatFilesMaxRuns     = 1000
	chatFilesMaxFiles    = 2000
	chatFilesConcurrency = 8
)

// chatFileNoiseDirs are folders tools fill by themselves. They are hidden like
// dot-folders: present with hidden=true, never in the way without it.
var chatFileNoiseDirs = map[string]bool{"node_modules": true, "__pycache__": true}

// chatFileInstructionNames are the instruction and tool configuration files the
// platform writes at the root of every run's folder before the agent starts.
var chatFileInstructionNames = map[string]bool{
	"AGENTS.md": true, "CLAUDE.md": true, "GEMINI.md": true, "opencode.json": true,
}

// chatFileHidden reports a path (relative to its run's folder) the chat's
// folder leaves out unless hidden files are asked for. The same instruction
// file name deeper in the tree is the agent's own work and stays.
func chatFileHidden(rel string) bool {
	if chatFileInstructionNames[rel] {
		return true
	}
	for _, segment := range strings.Split(rel, "/") {
		if strings.HasPrefix(segment, ".") || chatFileNoiseDirs[segment] {
			return true
		}
	}
	return false
}

// chatFileVersion is one file one run of the chat left: the crew file routes'
// item, plus its path inside that run.
type chatFileVersion struct {
	ID      string    `json:"id"`
	Path    string    `json:"path"`
	RelPath string    `json:"rel_path"`
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
	ETag    string    `json:"etag,omitempty"`
	Place   string    `json:"place"`
	Actions []string  `json:"actions"`
}

// chatFileItem is one file of the chat's folder: its newest version, and the
// older ones, newest first.
type chatFileItem struct {
	ID       string            `json:"id"`
	Path     string            `json:"path"`
	RelPath  string            `json:"rel_path"`
	Name     string            `json:"name"`
	Size     int64             `json:"size"`
	ModTime  time.Time         `json:"mod_time"`
	ETag     string            `json:"etag,omitempty"`
	Place    string            `json:"place"`
	Actions  []string          `json:"actions"`
	Versions []chatFileVersion `json:"versions"`
}

type chatFilesResponse struct {
	Files []chatFileItem `json:"files"`
	// Truncated says the chat has more files than one listing returns.
	Truncated bool `json:"truncated"`
}

func toChatFileItem(f chatFileVersion) chatFileItem {
	return chatFileItem{
		ID: f.ID, Path: f.Path, RelPath: f.RelPath, Name: f.Name, Size: f.Size, ModTime: f.ModTime,
		ETag: f.ETag, Place: f.Place, Actions: f.Actions, Versions: []chatFileVersion{},
	}
}

// chatFileFromListing reads one annotated listing entry.
func chatFileFromListing(entry map[string]any, rel string) chatFileVersion {
	f := chatFileVersion{RelPath: rel}
	f.ID, _ = entry["id"].(string)
	f.Path, _ = entry["path"].(string)
	f.Name, _ = entry["name"].(string)
	size, _ := entry["size"].(float64)
	f.Size = int64(size)
	modified, _ := entry["mod_time"].(string)
	f.ModTime, _ = time.Parse(time.RFC3339Nano, modified)
	f.ETag, _ = entry["etag"].(string)
	f.Place, _ = entry["place"].(string)
	f.Actions, _ = entry["actions"].([]string)
	return f
}

// ListAgentChatFiles returns the files the agent made in one chat as one
// folder.
//
// GET /api/v1/agents/{agentId}/chats/{chatId}/files
//
// Files of all the chat's runs are merged by their path inside the run: the
// newest is the item, the older ones are its versions, newest first. Nothing
// is moved or copied; every item and version keeps its own storage path and
// the actions the caller has on it. Scope and status codes are those of the
// chat's attachments, plus the crew file routes' own 403.
func (h *ProxyHandler) ListAgentChatFiles(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentId")
	chatID := r.PathValue("chatId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	if !canRole(RoleFromContext(r.Context()), "read") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if agentID == "" || chatID == "" {
		replyError(w, http.StatusBadRequest, "agentId and chatId required")
		return
	}
	scope, ok := h.resolveChatScope(w, r, agentID, chatID, workspaceID)
	if !ok {
		return
	}
	if _, ok := requireFileReach(w, r, h.db, scope.crewID); !ok {
		return
	}
	runIDs, truncated, err := h.chatRunIDs(r.Context(), workspaceID, agentID, chatID)
	if err != nil {
		replyInternalError(w, h.logger, "list chat runs", err)
		return
	}

	listings, err := h.listRunFolders(r.Context(), scope, runIDs)
	if err != nil {
		h.logger.Warn("chat files not listed", "chat_id", chatID, "error", err)
		replyError(w, http.StatusBadGateway, "Failed to fetch files")
		return
	}

	// Long listings can outlive crew membership or an individual grant.
	fa, ok := requireFileReach(w, r, h.db, scope.crewID)
	if !ok {
		return
	}
	withHidden := r.URL.Query().Get("hidden") == "true"
	var files []chatFileVersion
	for i, listing := range listings {
		visible, err := fa.annotate(listing)
		if err != nil {
			replyError(w, http.StatusInternalServerError, "Failed to check file access")
			return
		}
		root := scope.crewID + "/" + scope.slug + "/runs/" + runIDs[i] + "/"
		for _, item := range visible {
			entry := item.(map[string]any)
			path, _ := entry["path"].(string)
			rel, inRun := strings.CutPrefix(path, root)
			if isDir, _ := entry["is_dir"].(bool); isDir || !inRun || rel == "" {
				continue
			}
			if !withHidden && chatFileHidden(rel) {
				continue
			}
			files = append(files, chatFileFromListing(entry, rel))
		}
	}
	// Runs come newest first, so a stable sort keeps the newer run ahead on a tie.
	sort.SliceStable(files, func(i, j int) bool { return files[i].ModTime.After(files[j].ModTime) })
	if len(files) > chatFilesMaxFiles {
		files, truncated = files[:chatFilesMaxFiles], true
	}

	merged := []chatFileItem{}
	byPath := map[string]int{}
	for _, file := range files {
		at, seen := byPath[file.RelPath]
		if !seen {
			byPath[file.RelPath] = len(merged)
			merged = append(merged, toChatFileItem(file))
			continue
		}
		merged[at].Versions = append(merged[at].Versions, file)
	}
	// The listing took time; whoever lost the chat meanwhile gets nothing.
	if _, ok := h.resolveChatScope(w, r, agentID, chatID, workspaceID); !ok {
		return
	}
	writeJSON(w, http.StatusOK, chatFilesResponse{Files: merged, Truncated: truncated})
}

// chatRunIDs lists the chat's runs, newest first, and says whether older ones
// were left out.
func (h *ProxyHandler) chatRunIDs(ctx context.Context, workspaceID, agentID, chatID string) ([]string, bool, error) {
	const page = 100
	var ids []string
	seen := map[string]bool{}
	for offset := 0; offset < chatFilesMaxRuns; offset += page {
		runs, total, err := journal.ListRuns(ctx, h.db, journal.RunsQuery{
			WorkspaceID: workspaceID, AgentID: agentID, ChatID: chatID, Limit: page, Offset: offset,
		})
		if err != nil {
			return nil, false, err
		}
		for _, run := range runs {
			// A run that starts between two pages shifts the next one.
			if !seen[run.ID] {
				seen[run.ID] = true
				ids = append(ids, run.ID)
			}
		}
		if len(runs) == 0 || offset+len(runs) >= total {
			return ids, false, nil
		}
	}
	return ids, true, nil
}

// listRunFolders lists every run's folder, a few at a time, in the given
// order. One folder that cannot be listed fails the whole answer: a folder with
// silent holes would read as files that are gone.
func (h *ProxyHandler) listRunFolders(ctx context.Context, scope chatAttachmentScope, runIDs []string) ([][]any, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	listings := make([][]any, len(runIDs))
	next := make(chan int)
	var workers sync.WaitGroup
	for range min(chatFilesConcurrency, len(runIDs)) {
		workers.Go(func() {
			for i := range next {
				files, err := h.listRunFolder(ctx, scope, runIDs[i])
				if err != nil {
					cancel(err)
					continue
				}
				listings[i] = files
			}
		})
	}
	for i := range runIDs {
		next <- i
	}
	close(next)
	workers.Wait()
	return listings, context.Cause(ctx)
}

// listRunFolder asks crewshipd for everything one run left. A run that left
// nothing has no folder, which crewshipd answers with an empty list.
func (h *ProxyHandler) listRunFolder(ctx context.Context, scope chatAttachmentScope, runID string) ([]any, error) {
	resp, err := h.ipcGet(ctx, fmt.Sprintf("/crews/%s/files?recursive=true&subdir=%s",
		url.PathEscape(scope.crewID), url.QueryEscape(scope.slug+"/runs/"+runID)))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list run folder: status %d", resp.StatusCode)
	}
	var body struct {
		Files []any `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("list run folder: %w", err)
	}
	return body.Files, nil
}
