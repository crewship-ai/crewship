package api

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func postBootstrapForTest(h *AuthHandler, code, email string) *httptest.ResponseRecorder {
	body := map[string]string{"full_name": "First Owner", "email": email, "password": "synthetic-password"}
	if code != "" {
		body["setup_token"] = code
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/bootstrap", jsonBody(body))
	rr := httptest.NewRecorder()
	h.Bootstrap(rr, req)
	return rr
}

func TestAuthBootstrap_PrivateCodeAndRestart(t *testing.T) {
	t.Parallel()
	h, db, _ := covAuthHandler(t, true)
	root := t.TempDir()
	path := filepath.Join(root, "bootstrap-token")
	var logs strings.Builder
	h.logger = slog.New(slog.NewTextHandler(&logs, nil))
	arm := func() string {
		t.Helper()
		if err := h.ArmDeployRaceWindow(t.Context(), root, 0); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected a private regular setup file: %v", err)
		}
		code := readBootstrapCodeForTest(t, root)
		if raw, err := hex.DecodeString(code); err != nil || len(raw) != 32 {
			t.Fatal("expected a 256-bit hex setup code")
		}
		return code
	}
	first := arm()
	current := arm()
	if first == current {
		t.Fatal("restart did not rotate the setup code")
	}

	const email = "owner@example.test"
	for _, supplied := range []string{"", first, "incorrect"} {
		rr := postBootstrapForTest(h, supplied, email)
		if rr.Code != http.StatusForbidden || len(rr.Result().Cookies()) != 0 {
			t.Fatalf("invalid setup request: status %d, want 403 without cookies", rr.Code)
		}
		if strings.Contains(rr.Body.String(), current) || strings.Contains(rr.Body.String(), first) {
			t.Fatal("response contains a setup code")
		}
	}

	status := httptest.NewRecorder()
	NewSetupStatusHandler(db, h.logger, true).Status(status, httptest.NewRequest("GET", "/", nil))
	var state setupStatusResponse
	if err := json.Unmarshal(status.Body.Bytes(), &state); err != nil || !state.NeedsBootstrap || state.AllowSignup || strings.Contains(status.Body.String(), current) {
		t.Fatal("unexpected first-run status")
	}
	if rr := signupForEnumTest(t, h, "member@example.test"); rr.Code != http.StatusForbidden {
		t.Fatalf("signup before setup: got %d", rr.Code)
	}
	if rr := postBootstrapForTest(h, current, email); rr.Code != http.StatusCreated {
		t.Fatalf("bootstrap: got %d, want 201", rr.Code)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("consumed code file still exists")
	}
	if rr := postBootstrapForTest(h, current, email); rr.Code != http.StatusGone {
		t.Fatalf("second bootstrap: got %d, want 410", rr.Code)
	}
	if err := h.ArmDeployRaceWindow(t.Context(), "", time.Hour); err != nil || h.bootstrap.active() {
		t.Fatalf("an initialized installation should not require a setup file: %v", err)
	}
	if strings.Contains(logs.String(), first) || strings.Contains(logs.String(), current) {
		t.Fatal("setup code in logs")
	}
	if rr := signupForEnumTest(t, h, "member@example.test"); rr.Code != http.StatusAccepted {
		t.Fatalf("signup after setup: got %d, want 202", rr.Code)
	}
}

func TestAuthBootstrap_FileUnavailable(t *testing.T) {
	t.Parallel()
	h, _, _ := covAuthHandler(t, false)
	root := t.TempDir()
	path := filepath.Join(root, "bootstrap-token")
	if err := h.ArmDeployRaceWindow(t.Context(), root, time.Hour); err != nil {
		t.Fatal(err)
	}
	code := readBootstrapCodeForTest(t, root)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if rr := postBootstrapForTest(h, code, "owner@example.test"); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing file: got %d, want 503", rr.Code)
	}
	target := filepath.Join(root, "operator-file")
	if err := os.WriteFile(target, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := h.ArmDeployRaceWindow(t.Context(), root, 0); err == nil {
		t.Fatal("accepted a symlink as the destination")
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "unchanged" {
		t.Fatal("operator file changed")
	}
	if rr := postBootstrapForTest(h, code, "owner@example.test"); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed renewal: got %d, want 503", rr.Code)
	}
}

func TestAuthBootstrap_RollbackAndConcurrentCommit(t *testing.T) {
	t.Parallel()
	h, db, _ := covAuthHandler(t, false)
	code := armBootstrapForTest(t, h)
	cov2AuthAbortTrigger(t, db, "abort_first_setup", "INSERT", "workspace_members")
	if rr := postBootstrapForTest(h, code, "initial@example.test"); rr.Code != http.StatusInternalServerError {
		t.Fatalf("failed transaction: got %d, want 500", rr.Code)
	}
	if _, err := db.Exec("DROP TRIGGER abort_first_setup"); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	status := make(chan int, 2)
	for _, email := range []string{"admin-a@example.test", "admin-b@example.test"} {
		go func() {
			<-start
			status <- postBootstrapForTest(h, code, email).Code
		}()
	}
	close(start)
	got := map[int]int{}
	for range 2 {
		got[<-status]++
	}
	if got[http.StatusCreated] != 1 || got[http.StatusGone] != 1 {
		t.Fatalf("concurrent responses: %v, want one 201 and one 410", got)
	}
	var users, owners, credentials int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM users),
		(SELECT count(*) FROM workspace_members WHERE role = 'OWNER'),
		(SELECT count(*) FROM cli_tokens)`).Scan(&users, &owners, &credentials); err != nil {
		t.Fatal(err)
	}
	if users != 1 || owners != 1 || credentials != 1 {
		t.Fatalf("users=%d owners=%d cli_tokens=%d, want one each", users, owners, credentials)
	}
}
