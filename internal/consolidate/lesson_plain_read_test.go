//go:build !windows

package consolidate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A crew's lessons file is writable from its container. A link in its place
// must not copy another crew's lessons into this crew's file.
func TestWriteCrewLessonDoesNotReadAnotherCrew(t *testing.T) {
	base := t.TempDir()
	own := filepath.Join(base, "crews", "c1", "shared", ".memory")
	other := filepath.Join(base, "crews", "c2", "shared", ".memory")
	for _, dir := range []string{own, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	entry := func(id, rule string) LessonEntry {
		return LessonEntry{ID: id, Kind: LessonKindPositive, Source: LessonSourceMissionOutcome,
			CapturedAt: time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC), Rule: rule}
	}
	ctx := context.Background()
	if err := WriteCrewLesson(ctx, other, entry("theirs", "rule of the other crew")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(own, lessonsFilename)
	if err := os.Symlink("../../../c2/shared/.memory/"+lessonsFilename, link); err != nil {
		t.Fatal(err)
	}
	err := WriteCrewLesson(ctx, own, entry("ours", "our own rule"))
	if err == nil {
		t.Error("a linked lessons file was accepted")
	}
	if info, statErr := os.Lstat(link); statErr == nil && info.Mode().IsRegular() {
		body, _ := os.ReadFile(link)
		if strings.Contains(string(body), "rule of the other crew") {
			t.Error("the other crew's lesson was copied into this crew's file")
		}
	}
	if got, err := ReadLessons(ctx, own, ""); err == nil && len(got) > 0 {
		t.Errorf("read %d lessons through the link", len(got))
	}
}
