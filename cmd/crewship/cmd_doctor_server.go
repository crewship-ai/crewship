//go:build !clionly

package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
)

// serverDoctorResponse is GET /api/v1/doctor's document (internal/api/doctor.go).
type serverDoctorResponse struct {
	Schema int `json:"schema" yaml:"schema"`
	Checks []struct {
		Code    string   `json:"code" yaml:"code"`
		Status  string   `json:"status" yaml:"status"`
		Scope   string   `json:"scope" yaml:"scope"`
		Name    string   `json:"name" yaml:"name"`
		Message string   `json:"message" yaml:"message"`
		Next    []string `json:"next" yaml:"next"`
	} `json:"checks" yaml:"checks"`
}

// runServerDoctorChecks asks the server the CLI is signed in to for its own
// checks — the runtime it dials, its disks, stuck work, agents without a
// model credential, pending network requests, the audit chain, crew
// containers — and returns them as rows of the doctor table, named
// "server: …". The server decides what the caller may see: instance checks
// for an instance administrator, workspace checks for a workspace OWNER or
// ADMIN. A server that cannot be asked yields one INFO row saying why, never
// a FAIL: the local "server reachable" check already reports a dead server.
func runServerDoctorChecks(ctx context.Context) []checkResult {
	return serverDoctorChecks(ctx, newAPIClient())
}

// serverDoctorTimeout bounds the whole server mode, workspace lookup
// included. The server answers within its own 8 s budget.
const serverDoctorTimeout = 10 * time.Second

func serverDoctorChecks(ctx context.Context, client *cli.Client) []checkResult {
	const name = "server checks"
	ctx, cancel := context.WithTimeout(ctx, serverDoctorTimeout)
	defer cancel()
	resp, err := client.WithContext(ctx).Get("/api/v1/doctor")
	if err != nil {
		var wsErr *cli.WorkspaceNotFoundError
		if errors.As(err, &wsErr) {
			return []checkResult{{name: name, status: "INFO", code: "SERVER_WORKSPACE_NOT_FOUND",
				detail: "skipped (the selected workspace was not found)", next: []string{"crewship workspace list"}}}
		}
		return []checkResult{{name: name, status: "INFO", code: "SERVER_UNREACHABLE", detail: "skipped (the server did not answer in time)"}}
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		resp.Body.Close()
		return []checkResult{{name: name, status: "INFO", code: "SERVER_NOT_SIGNED_IN", detail: "skipped (not signed in)", next: []string{"crewship login"}}}
	case http.StatusForbidden:
		resp.Body.Close()
		return []checkResult{{name: name, status: "INFO", code: "SERVER_ROLE_REQUIRED", detail: "skipped (needs an instance administrator, or a workspace OWNER or ADMIN)"}}
	case http.StatusNotFound:
		resp.Body.Close()
		return []checkResult{{name: name, status: "INFO", code: "SERVER_TOO_OLD", detail: "skipped (this server has no doctor endpoint; upgrade it)"}}
	}
	if err := cli.CheckError(resp); err != nil {
		return []checkResult{{name: name, status: "INFO", code: "SERVER_ERROR", detail: "skipped (" + sanitizeTerminal(err.Error()) + ")"}}
	}
	var doc serverDoctorResponse
	if err := cli.ReadJSON(resp, &doc); err != nil {
		return []checkResult{{name: name, status: "INFO", code: "SERVER_ERROR", detail: "skipped (could not read the server's answer)"}}
	}
	if len(doc.Checks) == 0 {
		return []checkResult{{name: name, status: "INFO", code: "SERVER_NO_CHECKS", detail: "the server reported no checks for this account"}}
	}
	out := make([]checkResult, 0, len(doc.Checks))
	for _, c := range doc.Checks {
		status := strings.ToUpper(c.Status)
		switch status {
		case "PASS", "WARN", "FAIL", "INFO":
		default:
			status = "INFO"
		}
		next := make([]string, 0, len(c.Next))
		for _, n := range c.Next {
			next = append(next, sanitizeTerminal(n))
		}
		out = append(out, checkResult{
			name:   "server: " + sanitizeTerminal(c.Name),
			status: status,
			detail: sanitizeTerminal(c.Message),
			code:   c.Code,
			next:   next,
		})
	}
	return out
}
