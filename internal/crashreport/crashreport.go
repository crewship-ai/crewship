// Package crashreport counts recovered HTTP panics locally. Only an explicit
// administrator choice bound to a customer destination enables reporting.
package crashreport

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/getsentry/sentry-go"
)

const SettingOptIn = "telemetry_opt_in"

// Use the existing key so an old explicit off wins, and so older binaries
// (which require exactly "1") cannot treat customer consent as vendor consent.
func approval(raw string) string { return fmt.Sprintf("customer-v1:%x", sha256.Sum256([]byte(raw))) }

var ErrNoDestination = errors.New("configure a valid customer HTTPS DSN in CREWSHIP_SENTRY_DSN first")

type Status struct {
	Configured bool   `json:"configured"`
	Consent    string `json:"consent"`
	Active     bool   `json:"active"`
}

func inspect(ctx context.Context, db *sql.DB) (Status, *sentry.Dsn, error) {
	raw := os.Getenv("CREWSHIP_SENTRY_DSN")
	dsn := destination(raw)
	st := Status{Configured: dsn != nil, Consent: "off"}
	var val string
	err := db.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key = ?", SettingOptIn).Scan(&val)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, nil, err
	}
	switch {
	case val == "1":
		st.Consent = "reconfirm"
	case strings.HasPrefix(val, "customer-v1:"):
		st.Consent = "reconfirm"
		if dsn != nil && val == approval(raw) {
			st.Consent = "confirmed"
			return st, dsn, nil
		}
	}
	return st, nil, nil
}

// The daemon owns one DB. Offline commands can inspect consent, but cannot
// claim that another process is running with their environment or settings.
var live struct {
	sync.Mutex
	db      *sql.DB
	version string
	target  *sentry.Dsn
	cancel  context.CancelFunc
	busy    bool
	counts  map[string]uint64
}

func ReadStatus(ctx context.Context, db *sql.DB) (Status, error) {
	live.Lock()
	defer live.Unlock()
	st, _, err := inspect(ctx, db)
	if db == live.db {
		if err != nil || st.Consent != "confirmed" {
			stopLocked()
		}
		st.Active = live.target != nil
	}
	return st, err
}

func stopLocked() {
	live.target = nil
	if live.cancel != nil {
		live.cancel()
		live.cancel = nil
	}
}

func Stop() {
	live.Lock()
	defer live.Unlock()
	stopLocked()
	live.db = nil
}

var releasePattern = regexp.MustCompile(`^(nightly-[0-9]{8}-r[0-9]{3,10}|v?[0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}(-(alpha|beta|rc|nightly)(\.[0-9]{1,10})?)?)$`)

func SafeVersion(version string) string {
	if releasePattern.MatchString(version) || version == "dev" || version == "nightly" {
		return version
	}
	return "custom"
}

func Init(ctx context.Context, db *sql.DB, version string) error {
	live.Lock()
	defer live.Unlock()
	stopLocked()
	live.db = db
	live.version = SafeVersion(version)
	live.counts = nil
	_, target, err := inspect(ctx, db)
	live.target = target
	return err
}

// SetOptIn is called only after the instance gate or under the local
// exclusive writer lease. Serialize the write with live revocation.
func SetOptIn(ctx context.Context, db *sql.DB, enabled bool) error {
	live.Lock()
	defer live.Unlock()
	if db == live.db {
		stopLocked()
	}
	val := "0"
	var target *sentry.Dsn
	if enabled {
		raw := os.Getenv("CREWSHIP_SENTRY_DSN")
		target = destination(raw)
		if target == nil {
			return ErrNoDestination
		}
		val = approval(raw)
	}
	_, err := db.ExecContext(ctx, `INSERT INTO app_settings(key,value,updated_at)
 VALUES(?,?,datetime('now')) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, SettingOptIn, val)
	if err == nil && db == live.db {
		live.target = target
	}
	return err
}

// RecordPanic accepts only a server route pattern. Neither request values
// nor panic text enter the report. Unknown routes share one fixed bucket.
func RecordPanic(pattern string) {
	area := "other"
	_, path, _ := strings.Cut(pattern, " ")
	path = strings.TrimPrefix(path, "/api/v1/")
	segment, _, _ := strings.Cut(path, "/")
	switch segment {
	case "admin", "auth", "agents", "crews", "chats", "runs", "pipelines", "workspaces", "system", "onboarding", "documents":
		area = segment
	}
	live.Lock()
	defer live.Unlock()
	if live.counts == nil {
		live.counts = make(map[string]uint64)
	}
	live.counts[area]++
	if live.target == nil || live.busy {
		return
	}
	// One in-flight event at most. No queue, retries or backfill. Revocation
	// cancels the request even if the destination is unresponsive.
	ctx, cancel := context.WithCancel(context.Background())
	live.cancel = cancel
	live.busy = true
	go func(target *sentry.Dsn, version string) {
		defer cancel()
		send(ctx, target, version, area)
		live.Lock()
		live.busy = false
		live.cancel = nil
		live.Unlock()
	}(live.target, live.version)
}

func Counts() map[string]uint64 {
	live.Lock()
	defer live.Unlock()
	out := make(map[string]uint64, len(live.counts))
	for k, v := range live.counts {
		out[k] = v
	}
	return out
}
