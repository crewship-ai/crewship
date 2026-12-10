package server

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftassets"
)

// Every earlier release package keeps serving the Word documents it wrote: the
// defaults are all earlier pins except the current one; an operator may name
// one instead, or turn them off.
func TestRetainedWordPackagePinsKeepEveryEarlierRelease(t *testing.T) {
	parse := func(s string) craftassets.Pin {
		t.Helper()
		pins, err := craftassets.ParsePins(s)
		if err != nil {
			t.Fatal(err)
		}
		return pins["wordcraft"]
	}
	old, prev := parse(previousWordPackagePins[0]), parse(previousWordPackagePins[1])
	newer := parse("wordcraft=0.20.2+683cf4f8c89b=" + strings.Repeat("ab", 32))
	release := craftassets.Catalog{Pins: map[string]craftassets.Pin{"wordcraft": newer}}

	got, err := retainedWordPackagePins("", release)
	if err != nil || len(got) != 2 || got[0] != old || got[1] != prev {
		t.Fatalf("release defaults = %v, %v; want 0.11.0 and 0.18.1", got, err)
	}
	// The package that is current is never retained as well.
	got, err = retainedWordPackagePins("", craftassets.Catalog{Pins: map[string]craftassets.Pin{"wordcraft": prev}})
	if err != nil || len(got) != 1 || got[0] != old {
		t.Fatalf("with 0.18.1 current = %v, %v; want only 0.11.0", got, err)
	}
	if got, err = retainedWordPackagePins("off", release); err != nil || got != nil {
		t.Fatalf("off = %v, %v", got, err)
	}
	if got, err = retainedWordPackagePins("", craftassets.Catalog{Pins: release.Pins, Operator: true}); err != nil || got != nil {
		t.Fatalf("operator catalog = %v, %v", got, err)
	}
	if got, err = retainedWordPackagePins(previousWordPackagePins[1], release); err != nil || len(got) != 1 || got[0] != prev {
		t.Fatalf("operator setting = %v, %v", got, err)
	}
	if _, err = retainedWordPackagePins("gridcraft=1="+newer.ManifestSHA256, release); err == nil {
		t.Fatal("a non-Word pin was accepted")
	}
}
