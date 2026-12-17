package crashreport

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

const exampleDSN = "https://public@customer.example/42"

func TestDefaultsAndLegacyUpgrade(t *testing.T) {
	db := testutil.MigratedDB(t)
	t.Cleanup(Stop)
	t.Setenv("CREWSHIP_SENTRY_DSN", exampleDSN)
	for _, legacy := range []string{"", "1", "0", "malformed"} {
		if legacy != "" {
			if _, err := db.Exec("INSERT OR REPLACE INTO app_settings(key,value,updated_at) VALUES('telemetry_opt_in',?,datetime('now'))", legacy); err != nil {
				t.Fatal(err)
			}
		}
		for _, version := range []string{"", "dev", "nightly", "v1.0.0-beta.3", "1.0.0-rc.2", "1.0.0", "custom"} {
			if err := Init(t.Context(), db.DB, version); err != nil {
				t.Fatal(err)
			}
			st, err := ReadStatus(t.Context(), db.DB)
			if err != nil || st.Active || !st.Configured || (st.Consent == "reconfirm") != (legacy == "1") {
				t.Fatalf("%s/%s: %+v %v", legacy, version, st, err)
			}
			RecordPanic("GET /api/v1/admin/private")
			if Counts()["admin"] != 1 {
				t.Fatal("missing local diagnostics")
			}
		}
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM app_settings WHERE key='telemetry_install_id'").Scan(&n); err != nil || n != 0 {
		t.Fatal("created installation id", err)
	}
}

func TestDestinationChangeAndFailure(t *testing.T) {
	db := testutil.MigratedDB(t)
	t.Cleanup(Stop)
	t.Setenv("SENTRY_DSN", exampleDSN)
	for _, raw := range []string{"", "invalid", "http://key@example.com/42", "https://customer.example/1", "https://key:password@example.com/42", "https://key@example.com/a", "https://key@example.com/42?token=bad", "https://key@example.com:99999/42"} {
		t.Setenv("CREWSHIP_SENTRY_DSN", raw)
		if err := SetOptIn(t.Context(), db.DB, true); err != ErrNoDestination {
			t.Fatalf("invalid destination accepted: %v", err)
		}
	}
	t.Setenv("CREWSHIP_SENTRY_DSN", exampleDSN)
	if err := SetOptIn(t.Context(), db.DB, true); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{exampleDSN, "", "https://public@customer.example/99"} {
		t.Setenv("CREWSHIP_SENTRY_DSN", raw)
		if err := Init(t.Context(), db.DB, "dev"); err != nil {
			t.Fatal(err)
		}
		st, err := ReadStatus(t.Context(), db.DB)
		if err != nil || st.Active != (raw == exampleDSN) {
			t.Fatal(st, err)
		}
	}
	if err := SetOptIn(t.Context(), db.DB, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP TABLE app_settings"); err != nil {
		t.Fatal(err)
	}
	if err := Init(t.Context(), db.DB, "dev"); err == nil || live.target != nil {
		t.Fatal("read error left reporting enabled")
	}
}

func TestSafeVersion(t *testing.T) {
	for _, v := range []string{"dev", "v1.0.0-rc.3", "nightly-20260101-r1234", "1.2.3"} {
		if SafeVersion(v) != v {
			t.Fatal("missing release label")
		}
	}
	for _, v := range []string{"1.0.0+private", "nightly-private", "/private/host", "1.0.0-rc.private"} {
		if SafeVersion(v) != "custom" {
			t.Fatal("untrusted build metadata exposed")
		}
	}
}
