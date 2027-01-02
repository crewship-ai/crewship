//go:build linux

package docker

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

func TestHostCaptureQualificationTrustedPath(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "crewship-helper-trust-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	helper := filepath.Join(root, "helper")
	if err := os.WriteFile(helper, []byte("fixture"), 0755); err != nil {
		t.Fatal(err)
	}
	if !trustedHostHelperPath(helper) {
		t.Fatal("private owned executable rejected")
	}
	for _, mode := range []os.FileMode{0644, 0775, 0777} {
		if err := os.Chmod(helper, mode); err != nil {
			t.Fatal(err)
		}
		if trustedHostHelperPath(helper) {
			t.Fatalf("unsafe helper mode %o admitted", mode)
		}
	}
	if err := os.Chmod(helper, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0775); err != nil {
		t.Fatal(err)
	}
	if trustedHostHelperPath(helper) {
		t.Fatal("group writable ancestor admitted")
	}
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(helper, alias); err != nil {
		t.Fatal(err)
	}
	if trustedHostHelperPath(alias) {
		t.Fatal("uncanonical symlink admitted")
	}
	for _, path := range []string{"relative", helper + "/../helper", root, filepath.Join(root, "missing")} {
		if trustedHostHelperPath(path) {
			t.Fatalf("invalid helper path %q admitted", path)
		}
	}
}

func TestCaptureRefusalIsExplainedOncePerContainerStart(t *testing.T) {
	var logs bytes.Buffer
	p := &Provider{logger: slog.New(slog.NewTextHandler(&logs, nil))}
	const why = "protected capture unsupported: signal another process: permission denied"
	for range 3 {
		p.explainCaptureRefusal("c1", "monday", 125, []byte(why+"\n"))
	}
	p.explainCaptureRefusal("c1", "tuesday", 125, []byte(strings.Repeat("x", 257)))
	if got := logs.String(); strings.Count(got, "\n") != 2 || strings.Count(got, why) != 1 {
		t.Fatal(got)
	}
}

// A container that outlived an upgrade holds the older helper, which neither
// has the new digest nor says anything of its session.
func TestCaptureProbeAnswerAdmitsOnlyThisHelper(t *testing.T) {
	for _, tc := range []struct {
		answer string
		want   provider.HostCapture
	}{
		{"crewship-run-stop-process-v1 new leads-session\n", provider.HostCapture{Qualified: true}},
		{"crewship-run-stop-process-v1 new starts-session\n", provider.HostCapture{Qualified: true, StartSession: true}},
		{"crewship-run-stop-process-v1 old\n", provider.HostCapture{}},
		{"crewship-run-stop-process-v1 new\n", provider.HostCapture{}},
		{"crewship-run-stop-process-v1 old leads-session\n", provider.HostCapture{}},
		{"crewship-run-stop-process-v1 new unknown\n", provider.HostCapture{}},
		{"", provider.HostCapture{}},
	} {
		if got := captureProbeAnswer([]byte(tc.answer), "new"); got != tc.want {
			t.Errorf("%q: %+v, want %+v", tc.answer, got, tc.want)
		}
	}
}
