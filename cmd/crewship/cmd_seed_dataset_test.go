package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

func TestSeedDatasetFullPreflight(t *testing.T) {
	guardCLIState(t)
	dev := "https://dev.example.test"
	t.Setenv("SEED_DEV_SERVER", dev)
	for _, tc := range []struct {
		name, dataset, workspace, origin, conflict string
		ok                                         bool
	}{
		{"full", "full", "workspace", dev, "", true},
		{"loopback", "full", "workspace", "http://127.0.0.1:8080", "", true},
		{"workspace required", "full", "", dev, "", false},
		{"unknown dataset", "other", "workspace", dev, "", false},
		{"other server", "full", "workspace", "https://production.example.test", "", false},
		{"nuke", "full", "workspace", dev, "nuke", false},
		{"offline", "full", "workspace", dev, "offline-demo", false},
		{"early tour", "full", "workspace", dev, "ui-tour", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			cmd.Flags().String("dataset", tc.dataset, "")
			if tc.conflict != "" {
				cmd.Flags().Bool(tc.conflict, true, "")
			}
			flagWorkspace = tc.workspace
			u, err := url.Parse(tc.origin)
			if err != nil {
				t.Fatal(err)
			}
			if err := checkDatasetFlags(cmd, u); (err == nil) != tc.ok {
				t.Fatalf("preflight = %v, want success %t", err, tc.ok)
			}
		})
	}
}

func TestSeedDatasetFullResumesAfterFailure(t *testing.T) {
	var report bytes.Buffer
	serverHasBase := false
	phases := []datasetPhase{{"base", func() (bool, error) { created := !serverHasBase; serverHasBase = true; return created, nil }}, {"team-chat", func() (bool, error) { return false, errors.New("failed") }}, {"ui-tour", func() (bool, error) { t.Fatal("unexpected tour"); return false, nil }}}
	for _, status := range []string{"CREATED", "EXISTING", "CREATED"} {
		if status == "CREATED" {
			serverHasBase = false
		}
		report.Reset()
		if err := runDatasetPhases(&report, phases); err == nil || report.String() != status+" base\nFAILED team-chat\nSKIP ui-tour\n" {
			t.Fatalf("unexpected result: %s, %v", report.String(), err)
		}
	}
}

func TestSeedDatasetFullServerWorkspace(t *testing.T) {
	for _, tc := range []struct {
		value   string
		code    int
		allowed bool
	}{
		{"dev", 200, true}, {"another", 200, false}, {"", 404, false}, {"", 403, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/admin/security-posture" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(tc.code)
			json.NewEncoder(w).Encode(map[string]string{"environment": tc.value})
		}))
		err := checkDatasetEnvironment(cli.NewClient(server.URL, "", ""))
		server.Close()
		if (err == nil) != tc.allowed {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestSeedDatasetFullProducerRecoversLostReceipt(t *testing.T) {
	var starts int
	key := "seed-full-v1-sales"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if starts == 0 {
				w.Write([]byte("[]"))
				return
			}
			json.NewEncoder(w).Encode([]map[string]string{{"id": "run1", "idempotency_key": key, "status": "COMPLETED"}})
		case http.MethodPost:
			if r.Header.Get("Idempotency-Key") != key {
				t.Error("missing producer reservation")
			}
			starts++
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer server.Close()
	for _, want := range []string{"FAILED", "EXISTING"} {
		result, err := seedDatasetProducer(cli.NewClient(server.URL, "", ""), "ws", "sales")
		if result.Status != want || (err != nil) != (want == "FAILED") {
			t.Fatalf("%+v %v", result, err)
		}
	}
	if starts != 1 {
		t.Fatalf("submitted %d starts", starts)
	}
}

func TestSeedDatasetFullRequiresEveryShowcaseEditor(t *testing.T) {
	for _, stats := range []showcaseStats{{Unavailable: 1}, {Created: 3, Unavailable: 1}, {Skipped: 2, Incomplete: 1}} {
		var out bytes.Buffer
		err := runDatasetPhases(&out, []datasetPhase{{"showcase", func() (bool, error) { return datasetShowcaseOutcome(stats, nil) }}})
		if err == nil || out.String() != "FAILED showcase\n" {
			t.Fatalf("%+v produced %q, %v", stats, out.String(), err)
		}
	}
}

func TestSeedDatasetFullUnavailableFileEditor(t *testing.T) {
	for _, tc := range []struct {
		stats showcaseStats
		fail  bool
	}{
		{showcaseStats{Created: 9, Unavailable: 1, UnavailableFiles: 1}, false},
		{showcaseStats{Unavailable: 2, UnavailableFiles: 1}, true},
		{showcaseStats{Unavailable: 1, UnavailableFiles: 1, Incomplete: 1}, true},
	} {
		if _, err := datasetShowcaseOutcome(tc.stats, nil); (err != nil) != tc.fail {
			t.Errorf("%+v: %v", tc.stats, err)
		}
	}
}

func TestSeedDatasetFullClosedWordPolicy(t *testing.T) {
	for _, tc := range []struct {
		missing int
		fail    bool
	}{{4, false}, {5, true}} {
		_, err := datasetShowcaseOutcome(showcaseStats{Unavailable: tc.missing, ClosedWord: 4}, nil)
		if (err != nil) != tc.fail {
			t.Errorf("missing %d, error %v", tc.missing, err)
		}
	}
}

func TestSeedDatasetContinuesPageProducersAfterChatFailure(t *testing.T) {
	chatErr := errors.New("chat failed")
	pageErr := errors.New("producer failed")
	var calls []string
	err := finishDatasetPageProducers([]string{"first", "second"}, func(slug string) error {
		calls = append(calls, slug)
		if slug == "first" {
			return pageErr
		}
		return nil
	}, chatErr)
	if !errors.Is(err, chatErr) || !errors.Is(err, pageErr) || len(calls) != 2 || calls[1] != "second" {
		t.Fatalf("producer calls=%v, errors=%v", calls, err)
	}
}
