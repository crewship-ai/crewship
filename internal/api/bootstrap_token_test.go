package api

import (
	"database/sql"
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
		if data, err := os.ReadFile(path); err != nil || string(data) != strings.ToLower(code)+"\n" {
			t.Fatal("setup file must contain one lowercase hex line ending in LF")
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

func TestAuthBootstrap_PreservesDatabaseAtTokenPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "bootstrap-token")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE users (id TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	h := NewAuthHandler(db, newTestLogger(), nil, nil, false)
	for _, initialized := range []bool{false, true} {
		if initialized {
			if _, err := db.Exec("INSERT INTO users VALUES ('owner')"); err != nil {
				t.Fatal(err)
			}
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		err = h.ArmDeployRaceWindow(t.Context(), root, time.Hour)
		if (err == nil) != initialized || h.bootstrap.active() {
			t.Fatalf("unexpected setup state for initialized=%t: %v", initialized, err)
		}
		if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
			t.Fatalf("startup changed the database for initialized=%t", initialized)
		}
		want := http.StatusServiceUnavailable
		if initialized {
			want = http.StatusGone
		}
		if rr := postBootstrapForTest(h, "", "owner@example.test"); rr.Code != want {
			t.Fatalf("bootstrap status %d, want %d", rr.Code, want)
		}
	}
}

func TestAuthBootstrap_PreservesUnknownFiles(t *testing.T) {
	t.Parallel()
	h, _, _ := covAuthHandler(t, false)
	code := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, data string
		mode       os.FileMode
	}{
		{"unrelated", "operator data", 0o600},
		{"wrong permissions", code + "\n", 0o640},
		{"uppercase", strings.ToUpper(code) + "\n", 0o600},
		{"nonhex", strings.Repeat("z", 64) + "\n", 0o600},
		{"missing newline", code, 0o600},
		{"trailing data", code + "\nextra\n", 0o600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "bootstrap-token")
			if err := os.WriteFile(path, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, tc.mode); err != nil {
				t.Fatal(err)
			}
			if err := h.ArmDeployRaceWindow(t.Context(), root, time.Hour); err == nil || h.bootstrap.armed {
				t.Fatal("unexpected file accepted as a prior setup code")
			}
			if info, err := os.Lstat(path); err != nil || info.Mode() != tc.mode {
				t.Fatal("existing file permissions changed")
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != tc.data {
				t.Fatal("unexpected file changed")
			}
		})
	}
}

func TestAuthBootstrap_InstallPreservesNewArrival(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "bootstrap-token")
	staged := filepath.Join(root, "new")
	old, err := publishBootstrapCode(path, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	// Keep the first inode alive while simulating a concurrent replacement.
	if err := os.Rename(path, filepath.Join(root, "old")); err != nil {
		t.Fatal(err)
	}
	arrival, err := publishBootstrapCode(path, strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte(strings.Repeat("c", 64)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []os.FileInfo{nil, old} {
		if err := installBootstrapCode(path, staged, expected); err == nil {
			t.Fatal("installed over a different file")
		}
		if current, err := os.Lstat(path); err != nil || !os.SameFile(current, arrival) {
			t.Fatal("lost concurrent replacement")
		}
	}
	// A writer can also change the file without changing the inode.
	if err := os.WriteFile(path, []byte("operator data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installBootstrapCode(path, staged, arrival); err == nil {
		t.Fatal("installed over changed contents")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "operator data" {
		t.Fatal("lost concurrent edits")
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
