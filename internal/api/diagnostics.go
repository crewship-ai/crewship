package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"

	"github.com/crewship-ai/crewship/internal/crashreport"
)

func (r *Router) diagnosticsStatus(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	status, err := crashreport.ReadStatus(req.Context(), r.db)
	if err != nil {
		replyError(w, 500, "Could not read diagnostics settings")
		return
	}
	writeJSON(w, 200, status)
}

func (r *Router) configureDiagnostics(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// A single, unambiguous bit. Reject duplicates, extra destination fields
	// and trailing JSON instead of letting the last occurrence win.
	raw, err := readBodyLimit(req, 1024)
	var compact bytes.Buffer
	if err != nil || json.Compact(&compact, raw) != nil ||
		(compact.String() != `{"enabled":true}` && compact.String() != `{"enabled":false}`) {
		replyError(w, 400, "Send only an explicit enabled boolean")
		return
	}
	if err := crashreport.SetOptIn(req.Context(), r.db, compact.String() == `{"enabled":true}`); err != nil {
		if errors.Is(err, crashreport.ErrNoDestination) {
			replyError(w, 400, err.Error())
			return
		}
		replyError(w, 500, "Could not save diagnostics settings")
		return
	}
	r.diagnosticsStatus(w, req)
}

// Only these fields enter the downloadable file. Never serialize a runtime
// probe, environment, settings object, request, exception or log entry.
type supportBundle struct {
	Schema   int               `json:"schema"`
	Version  string            `json:"version"`
	OS       string            `json:"os"`
	Arch     string            `json:"arch"`
	HTTP     string            `json:"http"`
	Database string            `json:"database"`
	Runtime  string            `json:"container_runtime"`
	Codes    []string          `json:"codes"`
	Panics   map[string]uint64 `json:"http_panics_by_area_since_start"`
	Excluded []string          `json:"excluded"`
}

func (r *Router) diagnosticsPreview(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	b := supportBundle{
		Schema: 1, Version: crashreport.SafeVersion(r.version), OS: runtime.GOOS, Arch: runtime.GOARCH,
		HTTP: "responding", Database: "responding", Runtime: "none",
		Codes: []string{}, Panics: crashreport.Counts(),
		Excluded: []string{"logs and error text", "secrets and credentials", "names and identifiers", "network addresses and paths", "environment variables", "prompts and chats", "files and database content"},
	}
	if err := r.db.PingContext(req.Context()); err != nil {
		b.Database = "unavailable"
		b.Codes = append(b.Codes, "DATABASE_PING_FAILED")
	}
	detected, apple, active := activeRuntimeFrom(r.activeContainer())()
	switch {
	case !active:
		b.Codes = append(b.Codes, "NO_ACTIVE_RUNTIME")
	case apple:
		b.Runtime = "apple"
	case detected.Runtime == "docker" || detected.Runtime == "podman":
		b.Runtime = detected.Runtime
	default:
		b.Runtime = "other"
	}
	if len(b.Panics) > 0 {
		b.Codes = append(b.Codes, "HTTP_HANDLER_PANIC")
	}
	// Return canonical bytes as a string so clients never have to reconstruct
	// or refetch the file between preview and download.
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		replyError(w, 500, "Could not build diagnostics preview")
		return
	}
	writeJSON(w, 200, map[string]string{"preview": string(data) + "\n"})
}
