package main

import (
	"bytes"
	"errors"
	"net/url"
	"strings"
	"testing"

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
	dir := t.TempDir()
	var report bytes.Buffer
	var calls []string
	fail := true
	makePhase := func(name string) datasetPhase {
		return datasetPhase{name, func() error {
			calls = append(calls, name)
			if name == "team-chat" && fail {
				return errors.New("producer failed")
			}
			return nil
		}}
	}
	phases := []datasetPhase{makePhase("base-with-memory"), makePhase("team-chat"), makePhase("ui-tour")}
	if err := runDatasetPhases(dir, "owner", &report, phases); err == nil || !strings.Contains(report.String(), "SKIP ui-tour") {
		t.Fatalf("first attempt: %s, %v", report.String(), err)
	}
	fail = false
	report.Reset()
	if err := runDatasetPhases(dir, "owner", &report, phases); err != nil ||
		!strings.Contains(report.String(), "EXISTING base-with-memory") || !strings.Contains(report.String(), "CREATED ui-tour") {
		t.Fatalf("resume: %s, %v", report.String(), err)
	}
	if err := runDatasetPhases(dir, "owner", &report, phases); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls, ","); got != "base-with-memory,team-chat,team-chat,ui-tour" {
		t.Fatalf("producer calls = %s", got)
	}
}
