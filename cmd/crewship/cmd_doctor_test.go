//go:build !clionly

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/crashreport"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/update"
)

// openTestDB stands up a fully-migrated SQLite database. It must be the real
// migrated schema (not a hand-rolled subset) because the doctor checks read
// telemetry consent through crashreport.ReadStatus, which queries app_settings.
func openTestDB(t *testing.T) *database.DB {
	t.Helper()
	return testutil.MigratedDB(t)
}

func TestCheckTelemetryStatus(t *testing.T) {
	db := openTestDB(t)
	t.Setenv("CREWSHIP_SENTRY_DSN", "https://private@customer.example/42")
	for _, consent := range []bool{false, true, false} {
		if err := crashreport.SetOptIn(t.Context(), db.DB, consent); err != nil {
			t.Fatal(err)
		}
		got := checkTelemetryStatus(t.Context(), db.DB)
		if strings.Contains(got.detail, "confirmed") != consent || strings.Contains(got.detail, "private") || strings.Contains(got.detail, "customer.example") {
			t.Fatal(got)
		}
	}
}

func TestCheckDataDirPerms(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX perm bits don't apply on Windows")
	}

	t.Run("happy path: 0700 dir + 0600 file → PASS", func(t *testing.T) {
		root := t.TempDir()
		// t.TempDir defaults to 0700 already, but make it explicit so the
		// assertion is self-documenting.
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatalf("chmod dir: %v", err)
		}
		dbPath := filepath.Join(root, "crewship.db")
		if err := os.WriteFile(dbPath, []byte("sqlite-stub"), 0o600); err != nil {
			t.Fatalf("write db file: %v", err)
		}
		got := checkDataDirPerms(root, dbPath)
		if got.status != "PASS" {
			t.Errorf("status = %q, want PASS; detail=%q hint=%q", got.status, got.detail, got.hint)
		}
	})

	t.Run("dir mode loosened → WARN", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0o755); err != nil {
			t.Fatalf("chmod dir: %v", err)
		}
		dbPath := filepath.Join(root, "crewship.db")
		if err := os.WriteFile(dbPath, []byte("x"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		got := checkDataDirPerms(root, dbPath)
		if got.status != "WARN" {
			t.Errorf("status = %q, want WARN", got.status)
		}
		if !strings.Contains(got.detail, "0700") {
			t.Errorf("expected '0700' in detail, got %q", got.detail)
		}
		// Restore for cleanup
		_ = os.Chmod(root, 0o700)
	})

	t.Run("db file mode loosened → WARN", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatalf("chmod dir: %v", err)
		}
		dbPath := filepath.Join(root, "crewship.db")
		if err := os.WriteFile(dbPath, []byte("x"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		// A restrictive CI umask must not erase the permission drift fixture.
		if err := os.Chmod(dbPath, 0o644); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		got := checkDataDirPerms(root, dbPath)
		if got.status != "WARN" {
			t.Errorf("status = %q, want WARN", got.status)
		}
		if !strings.Contains(got.detail, "0600") {
			t.Errorf("expected '0600' in detail, got %q", got.detail)
		}
	})

	t.Run("db file missing → PASS (dir only)", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		got := checkDataDirPerms(root, filepath.Join(root, "crewship.db"))
		if got.status != "PASS" {
			t.Errorf("status = %q, want PASS", got.status)
		}
	})
}

func TestCheckUpdateAvailable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("dev build → INFO skipped", func(t *testing.T) {
		got := checkUpdateAvailable(ctx, "dev", func(context.Context, string) (*update.Result, error) {
			t.Fatal("update.Check must not be called for dev builds")
			return nil, nil
		})
		if got.status != "INFO" {
			t.Errorf("status = %q, want INFO", got.status)
		}
	})

	t.Run("newer available → WARN with hint", func(t *testing.T) {
		got := checkUpdateAvailable(ctx, "v0.1.0-beta.1", func(context.Context, string) (*update.Result, error) {
			return &update.Result{Current: "v0.1.0-beta.1", Latest: "v0.1.0", Newer: true}, nil
		})
		if got.status != "WARN" {
			t.Errorf("status = %q, want WARN", got.status)
		}
		if !strings.Contains(got.detail, "v0.1.0") || !strings.Contains(got.detail, "v0.1.0-beta.1") {
			t.Errorf("detail missing current/latest: %q", got.detail)
		}
		if got.hint == "" {
			t.Errorf("expected upgrade hint, got empty")
		}
	})

	t.Run("at latest → PASS", func(t *testing.T) {
		got := checkUpdateAvailable(ctx, "v0.1.0", func(context.Context, string) (*update.Result, error) {
			return &update.Result{Current: "v0.1.0", Latest: "v0.1.0", Newer: false}, nil
		})
		if got.status != "PASS" {
			t.Errorf("status = %q, want PASS", got.status)
		}
	})

	t.Run("network failure → INFO (not WARN)", func(t *testing.T) {
		got := checkUpdateAvailable(ctx, "v0.1.0", func(context.Context, string) (*update.Result, error) {
			return nil, errors.New("dial tcp: lookup api.github.com: no such host")
		})
		if got.status != "INFO" {
			t.Errorf("status = %q, want INFO (network failures are not health signals)", got.status)
		}
	})

	t.Run("nil result, nil err → INFO skipped", func(t *testing.T) {
		got := checkUpdateAvailable(ctx, "v0.1.0", func(context.Context, string) (*update.Result, error) {
			return nil, nil
		})
		if got.status != "INFO" {
			t.Errorf("status = %q, want INFO", got.status)
		}
	})
}

func TestDoctorCmdStructure(t *testing.T) {
	t.Parallel()
	if doctorCmd.Use != "doctor" {
		t.Errorf("doctorCmd.Use = %q, want 'doctor'", doctorCmd.Use)
	}
	if fix := doctorCmd.Flags().Lookup("fix"); fix == nil {
		t.Errorf("doctorCmd missing --fix flag")
	}
}

// installHintForOS must give each supported OS its own actionable install
// pointer — the generic get-docker URL is only acceptable as the fallback
// for platforms we don't specifically know about.
func TestInstallHintForOS(t *testing.T) {
	tests := []struct {
		goos string
		want string
	}{
		{"darwin", "orbstack"},
		{"darwin", "mac-install"},
		{"linux", "get.docker.com"},
		{"linux", "systemctl enable --now docker"},
		{"windows", "windows-install"},
		{"windows", "WSL 2"},
		{"freebsd", "https://docs.docker.com/get-docker/"},
	}
	for _, tt := range tests {
		t.Run(tt.goos+"_"+tt.want, func(t *testing.T) {
			got := installHintForOS(tt.goos)
			if !strings.Contains(got, tt.want) {
				t.Errorf("installHintForOS(%q) = %q, want it to contain %q", tt.goos, got, tt.want)
			}
		})
	}
}
