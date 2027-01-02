package backup

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// A backup taken while somebody saves a file has the file, not the half of it
// that is still being written.
func TestBackupsLeaveOutUnfinishedSaves(t *testing.T) {
	const half = ".crewship-save.ABC"
	src := t.TempDir()
	for _, name := range []string{"crewA/alex/a.md", "crewA/alex/" + half, ".crewship-save.pending/" + half} {
		full := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sc, err := newStagingCipher()
	if err != nil {
		t.Fatal(err)
	}
	entries, _, _, err := copyTreeNoting(t.Context(), src, t.TempDir(), nil, sc, nil, StoreOutput)
	if err != nil || len(entries) != 1 || entries[0].Path != "crewA/alex/a.md" {
		t.Errorf("instance backup has %v, %v", entries, err)
	}

	var in bytes.Buffer
	tw := tar.NewWriter(&in)
	for _, name := range []string{"output/", "output/alex/a.md", "output/alex/" + half} {
		h := &tar.Header{Name: name, Mode: 0o600, Typeflag: tar.TypeReg}
		if name == "output/" {
			h.Typeflag = tar.TypeDir
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	dst, err := NewTarZstWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	res, err := RepackTarWithExcludes(&in, dst, "output/crewA", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	if res.Files != 1 {
		t.Errorf("crew backup has %+v, want one file", res)
	}
}
