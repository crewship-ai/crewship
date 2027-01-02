package backup_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"golang.org/x/sys/unix"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/database"
)

// Watch the existing empty destination, or its private parent if absent.
// An empty directory after recovery alone cannot rule out write-and-delete.
func TestRecoverSchemaRefusalNoTransientWrites(t *testing.T) {
	max := database.MaxKnownMigrationVersion()
	gap := max - 1
	for gap > 0 && len(database.UnknownVersions([]int{gap})) == 0 {
		gap--
	}
	if gap == 0 {
		t.Fatal("no unknown version below maximum")
	}
	for _, tc := range []struct {
		name    string
		version int
	}{{"gap", gap}, {"higher", max + 1}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInstanceFixture(t)
			if _, err := f.db.ExecContext(t.Context(), "INSERT INTO _migrations(version,name) VALUES (?, 'unknown_fixture')", tc.version); err != nil {
				t.Fatal(err)
			}
			bundle := f.create(t, true)
			for _, existing := range []bool{false, true} {
				t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
					checkRefusalWatch(t, backup.RecoverOptions{BundlePath: bundle.Path, Identities: []age.Identity{f.identity}}, tc.version, existing)
				})
			}
		})
	}
}

func checkRefusalWatch(t *testing.T, opts backup.RecoverOptions, version int, existing bool) {
	t.Helper()
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	watched := parent
	if existing {
		if err := os.Mkdir(target, 0700); err != nil {
			t.Fatal(err)
		}
		watched = target
	}
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	const changes = unix.IN_CREATE | unix.IN_DELETE | unix.IN_MODIFY | unix.IN_CLOSE_WRITE | unix.IN_ATTRIB | unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_MOVE_SELF | unix.IN_DELETE_SELF
	if _, err := unix.InotifyAddWatch(fd, watched, changes); err != nil {
		t.Fatal(err)
	}
	// The synchronous call returns after filesystem notifications have
	// been queued. Reject any event, including overflow and watch loss.
	opts.DataDir = target
	_, err = backup.RecoverInstance(t.Context(), opts)
	if !errors.Is(err, backup.ErrSchemaTooNew) || !strings.Contains(err.Error(), fmt.Sprintf("v%d", version)) {
		t.Fatalf("expected refusal naming v%d, got %v", version, err)
	}
	entries, err := os.ReadDir(watched)
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected empty watched directory, got %d entries, err=%v", len(entries), err)
	}
	var buf [4096]byte
	if n, err := unix.Read(fd, buf[:]); !errors.Is(err, unix.EAGAIN) || n > 0 {
		t.Fatalf("expected quiet watch, got %d bytes, err=%v", n, err)
	}

	// Positive control on the same watch. Read only after removal.
	probe := filepath.Join(watched, "probe")
	if err := os.WriteFile(probe, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}

	n, err := unix.Read(fd, buf[:])
	if err != nil {
		t.Fatal(err)
	}
	var seen uint32
	for off := 0; off < n; {
		if n-off < unix.SizeofInotifyEvent {
			t.Fatal("short inotify event")
		}
		var event unix.InotifyEvent
		if _, err := binary.Decode(buf[off:n], binary.NativeEndian, &event); err != nil {
			t.Fatal(err)
		}
		off += unix.SizeofInotifyEvent + int(event.Len)
		if off > n || event.Mask & ^uint32(changes) != 0 {
			t.Fatalf("unexpected control event %+v", event)
		}
		seen |= event.Mask
	}
	const want = unix.IN_CREATE | unix.IN_MODIFY | unix.IN_CLOSE_WRITE | unix.IN_DELETE
	if seen&want != want {
		t.Fatalf("incomplete transient write control: mask=%#x", seen)
	}
	t.Logf("refused v%d, no target changes, control mask=%#x", version, seen)
}
