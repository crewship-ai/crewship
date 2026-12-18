package crashreport

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/testutil"
)

func TestConsentLiveRevocationAndWirePayload(t *testing.T) {
	db := testutil.MigratedDB(t)
	events := make(chan string, 8)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/42/envelope/" || r.Method != "POST" || !strings.Contains(r.Header.Get("X-Sentry-Auth"), "sentry_key=public") {
			t.Error("wrong envelope destination")
		}
		body, _ := io.ReadAll(r.Body)
		events <- string(body)
		w.WriteHeader(200)
	}))
	defer srv.Close()
	prev := client
	client = srv.Client()
	defer func() { Stop(); client = prev }()
	t.Setenv("CREWSHIP_SENTRY_DSN", strings.Replace(srv.URL, "https://", "https://public@", 1)+"/42")
	if _, err := db.Exec("INSERT INTO app_settings(key,value,updated_at) VALUES('telemetry_opt_in','1',datetime('now')),('telemetry_install_id','private-id',datetime('now'))"); err != nil {
		t.Fatal(err)
	}
	if err := Init(t.Context(), db.DB, "v1.0.0-rc.2"); err != nil {
		t.Fatal(err)
	}
	RecordPanic("GET /api/v1/admin/old")
	if err := SetOptIn(t.Context(), db.DB, true); err != nil {
		t.Fatal(err)
	}
	RecordPanic("GET /api/v1/runs/private-path")
	select {
	case event := <-events:
		parts := strings.Split(strings.TrimSpace(event), "\n")
		if len(parts) != 3 || strings.Contains(event, "private") || strings.Contains(event, "public") {
			t.Fatal("unexpected envelope")
		}
		var body map[string]any
		if json.Unmarshal([]byte(parts[2]), &body) != nil || len(body) != 7 || body["timestamp"] == nil || body["release"] != "v1.0.0-rc.2" || body["message"] != "HTTP_HANDLER_PANIC" || body["tags"].(map[string]any)["area"] != "runs" {
			t.Fatal("unexpected event or replay")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing report")
	}
	if err := SetOptIn(t.Context(), db.DB, false); err != nil {
		t.Fatal(err)
	}
	if st, err := ReadStatus(t.Context(), db.DB); err != nil || st.Active || st.Consent != "off" {
		t.Fatalf("live opt-out failed: %v %v", st, err)
	}
	RecordPanic("GET /api/v1/admin/after-stop")
	if err := Init(t.Context(), db.DB, "dev"); err != nil {
		t.Fatal(err)
	}
	RecordPanic("GET /private")
	st, err := ReadStatus(t.Context(), db.DB)
	if err != nil || st.Active || st.Consent != "off" {
		t.Fatal(st, err)
	}
	select {
	case <-events:
		t.Fatal("sent without consent")
	case <-time.After(50 * time.Millisecond):
	}
}
