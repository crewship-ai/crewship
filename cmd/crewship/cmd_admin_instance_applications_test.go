//go:build !clionly

package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An administrator sees that an application has no worker process, and why.
func TestApplicationsDoctorNamesAMissingWorker(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/applications/wordcraft/diagnostics") {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"wordcraft","passed":true,"runtime":"wasm","degraded":true,"degraded_reason":"slow start","version":"wordcraft 1","duration_ms":5,"editor":"ok"}`)
	}))
	defer server.Close()
	setStubCLI(t, server.URL)
	cmd := adminInstanceApplicationsDoctorCmd
	for format, want := range map[string]string{"table": "no worker process (slow start)", "json": `"degraded_reason": "slow start"`} {
		flagFormat = format
		var out bytes.Buffer
		cmd.SetOut(&out)
		got, err := captureStdout(t, func() error { return cmd.RunE(cmd, []string{"word"}) })
		cmd.SetOut(nil)
		if err != nil {
			t.Fatal(err)
		}
		if got += out.String(); !strings.Contains(got, want) {
			t.Errorf("format %q: %s", format, got)
		}
	}
}
