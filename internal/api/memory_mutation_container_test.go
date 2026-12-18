//go:build unix

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/memory"
)

func TestMemoryMutationDeniedWriteExecsInTheCrewContainer(t *testing.T) {
	ops := &recordingInitOps{}
	h := &MemoryMutationHandler{}
	h.SetContainerWriter(ops, func(context.Context, string, string) (string, error) { return "crew-container", nil })
	if err := execMutationDocument(context.Background(), h, "crew-container", containerMemoryDest("alex"), "daily/2026-11-30.md", "expected", []byte("log\n"), nil); err != nil {
		t.Fatal(err)
	}
	if len(ops.calls) != 1 || ops.users[0] != mutationContainerUser {
		t.Fatalf("calls %q users %q", ops.calls, ops.users)
	}
	cmd := ops.calls[0]
	if len(cmd) != 6 || cmd[1] != "--memory-publish-v1" || cmd[2] != "/crew/agents/alex/.memory" || cmd[3] != "daily/2026-11-30.md" || cmd[4] != "expected" || cmd[5] != "log\n" {
		t.Fatalf("cmd = %q", cmd)
	}
	for _, bad := range []string{"", "/etc/passwd", "../x.md", "a/../../b"} {
		if err := execMutationDocument(context.Background(), h, "c", "/crew/shared/.memory", bad, "expected", []byte("x"), nil); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if err := execMutationDocument(context.Background(), h, "c", "/crew/shared/.memory", "AGENT.md", "expected", []byte("a\x00b"), nil); err == nil {
		t.Error("accepted NUL")
	}
	if h2 := (&MemoryMutationHandler{}); h2.deniedWrite(memoryMutationTarget{}) != nil {
		t.Error("deniedWrite without a container writer")
	}
}

type oldMemorySidecarOps struct {
	stubDockerOps
	code   int
	output string
	err    error
}

func (ops oldMemorySidecarOps) ExecAs(_ context.Context, _ string, _ string, _ []string) (int, []byte, error) {
	return ops.code, []byte(ops.output), ops.err
}

func TestOldMemorySidecarFailureIsNotReportedAsSuccessOrConflict(t *testing.T) {
	const unsupported = "flag provided but not defined: -memory-publish-v1\nUsage of crewship-sidecar:\n"
	for _, tc := range []struct {
		name    string
		ops     oldMemorySidecarOps
		status  int
		upgrade bool
	}{
		{"missing exact command", oldMemorySidecarOps{code: 2, output: unsupported}, http.StatusServiceUnavailable, true},
		{"unrelated flag", oldMemorySidecarOps{code: 2, output: "flag provided but not defined: -unrelated"}, http.StatusInternalServerError, false},
		{"different exit", oldMemorySidecarOps{code: 3, output: unsupported}, http.StatusInternalServerError, false},
		{"failed transport", oldMemorySidecarOps{code: 2, output: unsupported, err: errors.New("transport unavailable")}, http.StatusInternalServerError, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &MemoryMutationHandler{dockerOps: tc.ops}
			err := execMutationDocument(t.Context(), h, "fixture", "/crew/shared/.memory", "AGENT.md", "expected", []byte("test note\n"), nil)
			if err == nil || errors.Is(err, errMemorySidecarUpgradeRequired) != tc.upgrade {
				t.Fatalf("unexpected old sidecar error: %v", err)
			}
			w := httptest.NewRecorder()
			h.replyMutateError(w, httptest.NewRequest(http.MethodPost, "/", nil), memoryMutationTarget{}, memory.MutateResult{}, err)
			body := w.Body.String()
			if w.Code != tc.status || strings.Contains(body, memorySidecarUpgradeCode) != tc.upgrade ||
				strings.Contains(body, "flag provided") || strings.Contains(body, "memory_conflict") {
				t.Fatalf("unexpected wire error: %d %q", w.Code, body)
			}
			if tc.upgrade && (!strings.Contains(body, "Refresh the crew sidecar") || !strings.Contains(body, "Existing notes were preserved")) {
				t.Fatalf("missing actionable upgrade guidance: %q", body)
			}
		})
	}
}

func (ops oldMemorySidecarOps) ExecAsWithApproval(_ context.Context, _, _ string, cmd []string, _ func() error) (int, []byte, error) {
	if cmd[1] != "--memory-publish-v2" {
		return -1, nil, errors.New("missing approval handshake")
	}
	return ops.code, []byte(ops.output), ops.err
}

func TestOldMemorySidecarRejectsFencedPublication(t *testing.T) {
	h := &MemoryMutationHandler{dockerOps: oldMemorySidecarOps{code: 2, output: "flag provided but not defined: -memory-publish-v2\n"}}
	err := execMutationDocument(t.Context(), h, "fixture", "/crew/shared/.memory", "daily/note.md", "expected", []byte("note"), func() error { t.Fatal("unsupported command requested approval"); return nil })
	if !errors.Is(err, memory.ErrPublicationUnsupported) || !errors.Is(err, errMemorySidecarUpgradeRequired) {
		t.Fatal(err)
	}
}
