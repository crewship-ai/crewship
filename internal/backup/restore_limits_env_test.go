package backup

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

// A restore that runs out of an allowance says which setting raises it.
func TestRestoreLimitErrorNamesEnvVar(t *testing.T) {
	field := map[string]func(*RestoreLimits) int64{
		"decoded":   func(l *RestoreLimits) int64 { return l.DecodedBytes },
		"entries":   func(l *RestoreLimits) int64 { return l.Entries },
		"generated": func(l *RestoreLimits) int64 { return l.GeneratedBytes },
		"buffered":  func(l *RestoreLimits) int64 { return l.BufferedBytes },
		"headers":   func(l *RestoreLimits) int64 { return l.HeaderBytes },
		"sinks":     func(l *RestoreLimits) int64 { return l.SectionSinks },
	}
	for kind, env := range restoreLimitEnv {
		// The named variable is one RestoreLimitsFromEnv really reads.
		t.Setenv("CREWSHIP_BACKUP_RESTORE_"+env, "7")
		l, err := RestoreLimitsFromEnv()
		if err != nil {
			t.Fatalf("%s: %v", env, err)
		}
		if kind == "compressed" {
			if l.CompressedBytes != 7 {
				t.Errorf("CREWSHIP_BACKUP_RESTORE_%s does not set the compressed allowance", env)
			}
		} else {
			get, ok := field[kind]
			if !ok {
				t.Fatalf("no limit field for %s", kind)
			}
			if get(&l) != 7 {
				t.Errorf("CREWSHIP_BACKUP_RESTORE_%s does not set the %s allowance", env, kind)
			}
			b := &restoreBudget{limits: l}
			err := b.charge(kind, 8)
			if !errors.Is(err, ErrRestoreLimit) || !strings.Contains(err.Error(), "CREWSHIP_BACKUP_RESTORE_"+env) {
				t.Errorf("%s: err = %v, want one naming CREWSHIP_BACKUP_RESTORE_%s", kind, err, env)
			}
		}
		if err := restoreLimitError(kind, 7); !errors.Is(err, ErrRestoreLimit) || !strings.Contains(err.Error(), "CREWSHIP_BACKUP_RESTORE_"+env) {
			t.Errorf("restoreLimitError(%s) = %v", kind, err)
		}
	}
	if len(restoreLimitEnv) != len(field)+1 {
		t.Errorf("restoreLimitEnv names %d allowances, want %d", len(restoreLimitEnv), len(field)+1)
	}
}

// End to end: an extract that runs past the entry allowance names it.
func TestRestoreLimitErrorNamesEnvVar_Extract(t *testing.T) {
	t.Setenv("CREWSHIP_BACKUP_RESTORE_ENTRIES", "2")
	data := buildPayloadTarZst(t, []payloadEntry{
		{name: "memory/web/a", body: []byte("a")},
		{name: "memory/web/b", body: []byte("b")},
		{name: "memory/web/c", body: []byte("c")},
		{name: "memory/web/d", body: []byte("d")},
	})
	_, err := ExtractPayload(context.Background(), bytes.NewReader(data))
	if !errors.Is(err, ErrRestoreLimit) || !strings.Contains(err.Error(), "CREWSHIP_BACKUP_RESTORE_ENTRIES") {
		t.Fatalf("err = %v, want an entries limit naming CREWSHIP_BACKUP_RESTORE_ENTRIES", err)
	}
}
