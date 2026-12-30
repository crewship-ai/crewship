package server

import (
	"encoding/json"
	"os"
	"path/filepath"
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
	// What the last signed release wrote documents with.
	rc5 := parse("wordcraft=0.20.2+683cf4f8c89b=b350b87b1606dddd6f4247fa8ca826fee15efee478052a32873b876ab2451eee")
	// The first Word 0.21.0, pinned on main before this one.
	first021 := parse("wordcraft=0.21.0+261c6192c03d=3b6fff65ff11aa9cbcad9faf03e31b19e0d83f1583874c91d06f3e69549bcf17")
	newer := parse("wordcraft=9.9.9+683cf4f8c89b=" + strings.Repeat("ab", 32))
	release := craftassets.Catalog{Pins: map[string]craftassets.Pin{"wordcraft": newer}}

	got, err := retainedWordPackagePins("", release)
	if err != nil || len(got) != 4 || got[0] != old || got[1] != prev || got[2] != rc5 || got[3] != first021 {
		t.Fatalf("release defaults = %v, %v; want 0.11.0, 0.18.1, 0.20.2 and the first 0.21.0", got, err)
	}
	// The package that is current is never retained as well.
	got, err = retainedWordPackagePins("", craftassets.Catalog{Pins: map[string]craftassets.Pin{"wordcraft": rc5}})
	if err != nil || len(got) != 3 || got[0] != old || got[1] != prev || got[2] != first021 {
		t.Fatalf("with 0.20.2 current = %v, %v; want 0.11.0, 0.18.1 and the first 0.21.0", got, err)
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

// releasedWordPackages are the Word packages that releases and nightlies
// published, oldest first; the last one is the one this commit pins. archive is
// the SHA-256 of the package a nightly publishes again, "" for the others.
// Append here when the Word pin in tools/craft-components/catalog.txt changes,
// and never remove a line: customers keep documents these packages wrote.
var releasedWordPackages = []struct{ pin, archive string }{
	{pin: "wordcraft=0.11.0+b0fb5cb571b6=50a30fdc4bb6ffc9c040cdeca2af4930a2cdbfecf0cbd18c5fdf7624bc7636e4"},
	{pin: "wordcraft=0.18.1+5796c665b9fe=a8d3fbb8646dcf4360cdbac46329f392cc1456fe917aea8cf5f188d33881b7ac"},
	{pin: "wordcraft=0.20.2+683cf4f8c89b=b350b87b1606dddd6f4247fa8ca826fee15efee478052a32873b876ab2451eee",
		archive: "be2aeac75b45ddf80393fd3a572a0b9baa5c9e1017a1b332a88c2df457aa049e"},
	{pin: "wordcraft=0.21.0+261c6192c03d=3b6fff65ff11aa9cbcad9faf03e31b19e0d83f1583874c91d06f3e69549bcf17"},
	{pin: "wordcraft=0.21.0+261c6192c03d=f832292d24ef785464b4f7d309e89bf3cb487e3da253e0dc2dcf8902702a8911",
		archive: "ed78f00d5e37d5eba9545c024ce5d5bff399a88f96fe770066c17ab868c01baa"},
}

// A Word document opens only with the package that wrote it. When the catalog
// moves to another Word, every package published before must stay on the list
// this server serves, or its documents stop opening after the upgrade.
func TestEveryReleasedWordPackageKeepsItsDocuments(t *testing.T) {
	components := filepath.Join("..", "..", "tools", "craft-components")
	raw, err := os.ReadFile(filepath.Join(components, "catalog.txt"))
	if err != nil {
		t.Fatal(err)
	}
	pins, err := craftassets.ParsePins(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	current := pins["wordcraft"]
	kept, err := retainedWordPackagePins("", craftassets.Catalog{Pins: pins})
	if err != nil {
		t.Fatal(err)
	}
	served := map[craftassets.Pin]bool{current: true}
	for _, pin := range kept {
		served[pin] = true
	}
	archives := map[string]bool{}
	var last craftassets.Pin
	for _, released := range releasedWordPackages {
		one, err := craftassets.ParsePins(released.pin)
		if err != nil {
			t.Fatal(err)
		}
		last = one["wordcraft"]
		if !served[last] {
			t.Errorf("documents written by Word %s would not open: add its pin to previousWordPackagePins", last.Version)
		}
		archives[released.archive] = true
	}
	if last != current {
		t.Errorf("the catalog pins Word %s: append it to releasedWordPackages, keep the earlier lines, and add the replaced pin to previousWordPackagePins", current.Version)
	}

	var nightly struct {
		Tag      string            `json:"tag"`
		Archives map[string]string `json:"archives"`
	}
	raw, err = os.ReadFile(filepath.Join(components, "nightly-source.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &nightly); err != nil {
		t.Fatal(err)
	}
	if archive := nightly.Archives["crewship-craft-wordcraft.craftpkg"]; archive == "" || !archives[archive] {
		t.Errorf("the Word package of %s is not in releasedWordPackages: record its pin and archive %q", nightly.Tag, archive)
	}
}
