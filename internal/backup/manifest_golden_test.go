package backup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

// manifestGoldenRC4 is a MANIFEST.json whose every key is one that
// v0.1.0-rc.4 wrote, with every field set to a non-zero value so that no
// omitempty tag can hide it. It was written by hand from the Manifest
// struct tree at the v0.1.0-rc.4 tag (manifest.go, environment.go,
// scope_reconcile.go, instance_create.go and db_integrity.go) and must
// never be regenerated from today's struct: it stands for manifests that
// are already on operators' disks. It is a union of all scopes on purpose;
// it pins JSON tags, not a realistic bundle.
const manifestGoldenRC4 = "testdata/manifest-golden-rc4.json"

// TestManifestGoldenKeys guards the manifest's append-only rule. ReadManifest
// tolerates unknown keys (forward compatibility), so a renamed or dropped
// JSON tag would make every rc.4 manifest silently read the zero value:
// recorded gaps vanish from restore reports and, for instance bundles, the
// database digest check is skipped. Here every key rc.4 wrote must still
// decode into today's Manifest and come back out with the same value.
func TestManifestGoldenKeys(t *testing.T) {
	data, err := os.ReadFile(filepath.FromSlash(manifestGoldenRC4))
	if err != nil {
		t.Fatal(err)
	}

	m, err := ReadManifest(data)
	if err != nil {
		t.Fatalf("ReadManifest refuses the rc.4 golden manifest: %v", err)
	}

	// Strict decode: an rc.4 key with no field today is named here.
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var strict Manifest
	if err := dec.Decode(&strict); err != nil {
		t.Fatalf("an rc.4 manifest key no longer decodes into Manifest (renamed or dropped JSON tag? tags are append-only, removals need a FormatVersion bump): %v", err)
	}

	// Round trip: a key that decodes into a field of a different shape,
	// or that the writer no longer emits under the same name, is caught
	// by comparing every golden value with what today's Manifest writes.
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	var diffs []string
	compareGolden("", want, got, &diffs)
	sort.Strings(diffs)
	for _, d := range diffs {
		t.Errorf("rc.4 manifest key %s", d)
	}
}

// compareGolden records every path in want that got lacks or holds with a
// different value. Keys only in got are new, additive fields and allowed.
func compareGolden(path string, want, got any, diffs *[]string) {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			*diffs = append(*diffs, fmt.Sprintf("%s: want an object, today's Manifest writes %T", pathOrRoot(path), got))
			return
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok {
				*diffs = append(*diffs, fmt.Sprintf("%s.%s: decoded and re-encoded, the key is gone (renamed or dropped JSON tag)", pathOrRoot(path), k))
				continue
			}
			compareGolden(path+"."+k, wv, gv, diffs)
		}
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			*diffs = append(*diffs, fmt.Sprintf("%s: want %v, today's Manifest writes %v", pathOrRoot(path), want, got))
			return
		}
		for i := range w {
			compareGolden(fmt.Sprintf("%s[%d]", path, i), w[i], g[i], diffs)
		}
	default:
		if !reflect.DeepEqual(want, got) {
			*diffs = append(*diffs, fmt.Sprintf("%s: want %v, today's Manifest writes %v", pathOrRoot(path), want, got))
		}
	}
}

func pathOrRoot(p string) string {
	if p == "" {
		return "<root>"
	}
	return p
}
