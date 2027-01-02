package backup

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

type restoreReferenceRecorder struct {
	refs []resourcelifecycle.ImageReference
	err  error
}

// Preserve records refs and, like a runtime that has every image, resolves
// each one unless err is set.
func (p *restoreReferenceRecorder) Preserve(_ context.Context, refs []resourcelifecycle.ImageReference) (map[string]string, error) {
	p.refs = append(p.refs, refs...)
	if p.err != nil {
		return nil, p.err
	}
	resolved := map[string]string{}
	for _, ref := range refs {
		if ref.Ref != "" {
			resolved[ref.Ref] = ref.Ref
		}
	}
	return resolved, nil
}

func TestRestorePreservesTransactionSelectionsBeforeCommitAndRollsBackOnFailure(t *testing.T) {
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "pin-before-commit")
	id := "sha256:" + strings.Repeat("a", 64)
	if _, err := source.Exec(`UPDATE crews SET cached_image=? WHERE id=?`, id, crew); err != nil {
		t.Fatal(err)
	}
	dump, err := DumpWorkspace(t.Context(), source, ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, fail := range []bool{false, true} {
		target := openMigratedDBCov(t)
		target.SetMaxOpenConns(1) // a callback rereading target DB would deadlock
		recorder := &restoreReferenceRecorder{}
		if fail {
			recorder.err = errors.New("exact environment unavailable")
		}
		gate := resourcelifecycle.Images(target)
		gate.SetReferenceProtector(recorder)
		_, err := RestoreDumpTxHooks(t.Context(), target, dump, nil)
		if fail != (err != nil) {
			t.Fatalf("restore failed=%t: %v", fail, err)
		}
		// No PreCommit lands an environment here, so the current image is
		// kept if present rather than required (see
		// TestRestoreWithLandedEnvironmentStillRequiresItsImage for the
		// exact case). It is still enrolled before commit, and a protector
		// failure still rolls the restore back.
		found := false
		for _, ref := range recorder.refs {
			found = found || (ref.Ref == id && ref.IfPresent)
		}
		if !found {
			t.Fatal("restored current image was not enrolled before commit")
		}
		if !fail {
			var kept string
			if err := target.QueryRow(`SELECT COALESCE(cached_image,'') FROM crews WHERE id=?`, crew).Scan(&kept); err != nil || kept != id {
				t.Fatalf("a present environment was dropped: %q %v", kept, err)
			}
		}
		var count int
		if err := target.QueryRow(`SELECT count(*) FROM crews WHERE id=?`, crew).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if (count == 0) != fail {
			t.Fatalf("failed admission left published crew: count=%d failure=%t", count, fail)
		}
	}
}

func TestRestoreDoesNotEnrollIgnoredCrewSelections(t *testing.T) {
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "pin-ignored")
	dump, err := DumpWorkspace(t.Context(), source, ws)
	if err != nil {
		t.Fatal(err)
	}
	target := openMigratedDBCov(t)
	if _, err := RestoreDumpTxHooks(t.Context(), target, dump, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := target.Exec(`UPDATE crews SET cached_image='unrelated-target-selection' WHERE id=?`, crew); err != nil {
		t.Fatal(err)
	}
	recorder := &restoreReferenceRecorder{err: errors.New("must not inspect ignored rows")}
	resourcelifecycle.Images(target).SetReferenceProtector(recorder)
	if _, err := RestoreDumpTxHooks(t.Context(), target, dump, nil); err != nil {
		t.Fatal(err)
	}
	if len(recorder.refs) != 0 {
		t.Fatal("restore enrolled existing rows it did not insert")
	}
}

// emptyDaemon behaves like a runtime that no longer has any image: an exact
// requirement fails, an optional one is skipped.
type emptyDaemon struct {
	refs []resourcelifecycle.ImageReference
}

func (p *emptyDaemon) Preserve(_ context.Context, refs []resourcelifecycle.ImageReference) (map[string]string, error) {
	p.refs = append(p.refs, refs...)
	for _, ref := range refs {
		if ref.Required {
			return nil, errors.New("selected environment " + ref.Ref + " unavailable")
		}
	}
	return nil, nil
}

func TestRestoreWithADeletedCrewWhoseEnvironmentIsGone(t *testing.T) {
	for _, deleted := range []bool{true, false} {
		source := openMigratedDBCov(t)
		ws, crew := seedCovWorkspace(t, source, "reclaimed")
		id := "sha256:" + strings.Repeat("d", 64)
		var deletedAt any
		if deleted {
			deletedAt = time.Now().Add(-2 * 24 * time.Hour).UTC().Format(time.RFC3339Nano)
		}
		if _, err := source.Exec(`UPDATE crews SET cached_image=?, deleted_at=? WHERE id=?`, id, deletedAt, crew); err != nil {
			t.Fatal(err)
		}
		dump, err := DumpWorkspace(t.Context(), source, ws)
		if err != nil {
			t.Fatal(err)
		}
		target := openMigratedDBCov(t)
		target.SetMaxOpenConns(1)
		daemon := &emptyDaemon{}
		resourcelifecycle.Images(target).SetReferenceProtector(daemon)
		stats, err := RestoreDumpTxHooks(t.Context(), target, dump, nil)
		if deleted && err != nil {
			t.Fatalf("a deleted crew's reclaimed environment refused the workspace restore: %v", err)
		}
		// A live crew whose environment this restore did not land used to
		// refuse the whole workspace. It now commits and is marked for a
		// rebuild; a landed environment still refuses
		// (TestRestoreWithLandedEnvironmentStillRequiresItsImage).
		if !deleted {
			if err != nil {
				t.Fatalf("a live crew's missing, unlanded environment refused the restore: %v", err)
			}
			var cached sql.NullString
			if err := target.QueryRow(`SELECT cached_image FROM crews WHERE id=?`, crew).Scan(&cached); err != nil || cached.Valid {
				t.Fatalf("live crew not marked for rebuild: %v %v", cached, err)
			}
			if len(stats.EnvironmentRebuilds) != 1 {
				t.Fatalf("rebuild not reported: %v", stats.EnvironmentRebuilds)
			}
		}
		seen := false
		for _, ref := range daemon.refs {
			if ref.Ref == id {
				seen = true
				if ref.Required || !ref.IfPresent {
					t.Fatalf("an unlanded environment must be kept only if present: %+v", ref)
				}
			}
		}
		if !seen {
			t.Fatalf("restore did not ask to keep the crew's environment (deleted=%t)", deleted)
		}
		var got string
		err = target.QueryRow(`SELECT COALESCE(cached_image,'') FROM crews WHERE id=?`, crew).Scan(&got)
		if deleted && (err != nil || got != id) {
			t.Fatalf("restored deleted crew lost its selection: %q %v", got, err)
		}
	}
}
