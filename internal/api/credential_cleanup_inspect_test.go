package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/moby/moby/client"
)

type cleanupInspectTransport struct{ base http.RoundTripper }

func (tr cleanupInspectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := tr.base.RoundTrip(req)
	if err != nil || req.Method != http.MethodGet || !strings.Contains(req.URL.Path, "/exec/") || !strings.HasSuffix(req.URL.Path, "/json") {
		return resp, err
	}
	// Moby folds a null or missing ExitCode into zero. Check the same response
	// before that conversion, without issuing a second, potentially racing GET.
	defer resp.Body.Close()
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	var state struct {
		Running  *bool
		ExitCode *int
	}
	if resp.StatusCode != http.StatusOK || len(raw) > limit || json.Unmarshal(raw, &state) != nil || state.Running == nil || (!*state.Running && (state.ExitCode == nil || *state.ExitCode < 0)) {
		return nil, errors.New("incomplete cleanup exec inspection")
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}

// Inspect only the invocation issued to the expected sandbox.
type cleanupInvocation struct {
	cli             *client.Client
	containerID, id string
}

func (e *cleanupInvocation) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id != e.id {
		return false, -1, errors.New("unexpected cleanup exec ID")
	}
	r, err := e.cli.ExecInspect(ctx, id, client.ExecInspectOptions{})
	if err != nil {
		return false, -1, err
	}
	if r.ID != id || r.ContainerID != e.containerID {
		return false, -1, errors.New("exec belongs to a different container")
	}
	if r.Running {
		return true, -1, nil
	}
	return false, r.ExitCode, nil
}

type cleanupInspectReply string

func (body cleanupInspectReply) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/exec/probe/json") {
		return nil, errors.New("unexpected request")
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewBufferString(string(body))), Request: req}, nil
}

func TestCleanupExecInspectTerminalEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, body      string
		reject, running bool
		code            int
	}{
		{"null", `{"Running":false,"ExitCode":null}`, true, false, 0},
		{"missing", `{"Running":false}`, true, false, 0},
		{"negative", `{"Running":false,"ExitCode":-1}`, true, false, 0},
		{"unknown_state", `{"ExitCode":0}`, true, false, 0},
		{"running", `{"Running":true,"ExitCode":null}`, false, true, -1},
		{"running_zero", `{"Running":true,"ExitCode":0}`, false, true, -1},
		{"zero", `{"Running":false,"ExitCode":0}`, false, false, 0},
		{"denied", `{"Running":false,"ExitCode":1}`, false, false, 1},
		{"identity_failure", `{"Running":false,"ExitCode":125}`, false, false, 125},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := cleanupInspectReply(`{"ID":"probe","ContainerID":"owned",` + tc.body[1:])
			cli, err := client.New(client.WithAPIVersion("1.45"), client.WithHTTPClient(&http.Client{
				Transport: cleanupInspectTransport{base: reply},
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			invocation := cleanupInvocation{cli: cli, containerID: "owned", id: "probe"}
			running, code, err := invocation.ExecInspect(t.Context(), "probe")
			if tc.reject {
				if err == nil || code == 0 {
					t.Fatal("accepted incomplete terminal evidence")
				}
				return
			}
			if err != nil || running != tc.running || code != tc.code {
				t.Fatalf("inspect running=%v code=%d: %v", running, code, err)
			}
			invocation.containerID = "foreign"
			if _, code, err := invocation.ExecInspect(t.Context(), "probe"); err == nil || code == 0 {
				t.Fatal("accepted foreign sandbox")
			}
		})
	}
}
