package artifacts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
)

func attached(path, digit string, size int64) AttachedFile {
	return AttachedFile{Path: path, SHA256: strings.Repeat(digit, 64), Size: size, MediaType: "image/jpeg", SourceCrewID: "crew", SourcePath: "shared/" + path, SourceUserID: "person"}
}

func viewAs(selection VersionSelection) VersionViewAuthorize {
	return func(context.Context, *sql.Tx) (string, VersionSelection, error) { return "owner", selection, nil }
}

func attachedPaths(t *testing.T, s *VersionStore, k VersionKey, version int64) string {
	t.Helper()
	v, err := s.ViewFiles(t.Context(), k, 0, viewAs(VersionSelection{Version: version, IncludeHistory: true}))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range v.Files {
		out = append(out, f.Path+":"+f.SHA256[:1])
	}
	return strings.Join(out, " ")
}

func TestAttachedFilesFollowSourceSavesAndRestores(t *testing.T) {
	s, k, a, db := versionFixture(t, VersionOptions{})
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ApplyFiles(ctx, k, FilesRequest{Add: []AttachedFile{attached("a.jpg", "a", 1)}}, a); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("files without a project: %v", err)
	}
	_, err := s.Apply(ctx, k, versionRequest(0, "one"), a)
	must(err)
	r, err := s.ApplyFiles(ctx, k, FilesRequest{BaseVersion: 1, Add: []AttachedFile{attached("photos/a.jpg", "a", 10), attached("photos/b.jpg", "b", 20)}, Message: "photos"}, a)
	if err != nil || r.Version != 2 || r.Added != 2 || r.Unchanged || r.Replayed {
		t.Fatalf("add %+v %v", r, err)
	}
	// A client that knows nothing about files must not drop them.
	_, err = s.Apply(ctx, k, versionRequest(2, "three"), a)
	must(err)
	r, err = s.ApplyFiles(ctx, k, FilesRequest{BaseVersion: 3, Add: []AttachedFile{attached("photos/a.jpg", "c", 30)}, Remove: []string{"photos/b.jpg"}}, a)
	if err != nil || r.Version != 4 || r.Added != 1 || r.Removed != 1 {
		t.Fatalf("replace %+v %v", r, err)
	}
	_, err = s.Restore(ctx, k, 4, 3, a)
	must(err)
	_, err = s.Restore(ctx, k, 5, 1, a)
	must(err)
	for version, want := range map[int64]string{1: "", 2: "photos/a.jpg:a photos/b.jpg:b", 3: "photos/a.jpg:a photos/b.jpg:b", 4: "photos/a.jpg:c", 5: "photos/a.jpg:a photos/b.jpg:b", 6: ""} {
		if got := attachedPaths(t, s, k, version); got != want {
			t.Errorf("version %d files = %q, want %q", version, got, want)
		}
	}
	m, err := s.ReadVersion(ctx, k, 4, a)
	if err != nil || string(m.Files["index.html"].Content) != "three" || len(m.Files) != 3 {
		t.Fatalf("file change altered sources: %+v %v", m, err)
	}
	v, err := s.ViewFiles(ctx, k, 2, viewAs(VersionSelection{Version: 4, IncludeHistory: true}))
	if err != nil || !reflect.DeepEqual(v.Diff, &FilesDiff{Since: 2, Added: []string{}, Changed: []string{"photos/a.jpg"}, Removed: []string{"photos/b.jpg"}}) {
		t.Fatalf("diff %+v %v", v.Diff, err)
	}
	for _, q := range []string{`UPDATE artifact_version_files SET path='x'`, `UPDATE artifact_version_files SET path='x',source_crew_id=NULL,source_path=NULL,source_user_id=NULL`, `UPDATE artifact_version_files SET source_path='x'`, `UPDATE artifact_version_files SET source_crew_id=NULL,source_path=NULL`, `UPDATE artifact_file_blobs SET size_bytes=0`} {
		if _, err = db.Exec(q); err == nil {
			t.Errorf("%s was accepted", q)
		}
	}
	_, err = db.Exec(`UPDATE artifact_version_files SET source_crew_id=NULL,source_path=NULL,source_user_id=NULL WHERE version=2`)
	must(err)
	// The per-row charges and the recompute agree, and deletion returns them.
	u, err := RecomputeStorage(ctx, db.DB, true, nil)
	if err != nil || u.Changed {
		t.Fatalf("charges drifted: %+v %v", u, err)
	}
	_, err = db.Exec(`DELETE FROM pages WHERE id='page'`)
	must(err)
	var left, used int64
	must(db.QueryRow(`SELECT (SELECT count(*) FROM artifact_file_blobs)+(SELECT count(*) FROM artifact_version_files),(SELECT used_bytes FROM artifact_storage_workspaces WHERE workspace_id='ws')`).Scan(&left, &used))
	if left != 0 || used != 0 {
		t.Fatalf("page delete left rows=%d bytes=%d", left, used)
	}
}

func TestAttachedFilesRepeatAndConflict(t *testing.T) {
	published := 0
	s, k, a, _ := versionFixture(t, VersionOptions{Published: func(context.Context, VersionKey, VersionReceipt) { published++ }})
	ctx := t.Context()
	if _, err := s.Apply(ctx, k, versionRequest(0, "one"), a); err != nil {
		t.Fatal(err)
	}
	req := FilesRequest{BaseVersion: 1, Add: []AttachedFile{attached("a.jpg", "a", 10)}, Message: "add"}
	if _, err := s.ApplyFiles(ctx, k, req, a); err != nil {
		t.Fatal(err)
	}
	if r, err := s.ApplyFiles(ctx, k, req, a); err != nil || !r.Replayed || r.Version != 2 {
		t.Fatalf("lost response repeat %+v %v", r, err)
	}
	other := req
	other.Add = []AttachedFile{attached("a.jpg", "b", 10)}
	if _, err := s.ApplyFiles(ctx, k, other, a); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("different content on a stale base: %v", err)
	}
	stranger := func(context.Context, *sql.Tx) (string, error) { return "someone-else", nil }
	if _, err := s.ApplyFiles(ctx, k, req, stranger); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("another actor claimed the receipt: %v", err)
	}
	same := req
	same.BaseVersion = 2
	if r, err := s.ApplyFiles(ctx, k, same, a); err != nil || !r.Unchanged || r.Version != 2 {
		t.Fatalf("no-op %+v %v", r, err)
	}
	if published != 2 {
		t.Fatalf("published %d versions, want 2", published)
	}
	// Two imports from one base: exactly one wins.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = s.ApplyFiles(ctx, k, FilesRequest{BaseVersion: 2, Add: []AttachedFile{attached(fmt.Sprintf("race%d.jpg", i), "d", 5)}}, a)
		}()
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs...), ErrVersionConflict) {
		t.Fatalf("race results %v", errs)
	}
}

func TestAttachedFilesRefusals(t *testing.T) {
	s, k, a, db := versionFixture(t, VersionOptions{MaxAttachedFiles: 2, MaxAttachedVersionBytes: 100, MaxAttachedHistoryBytes: 150})
	ctx := t.Context()
	if _, err := s.Apply(ctx, k, versionRequest(0, "one"), a); err != nil {
		t.Fatal(err)
	}
	bad := attached("x.jpg", "a", 1)
	bad.SHA256 = strings.Repeat("A", 64)
	for name, c := range map[string]struct {
		add    []AttachedFile
		remove []string
		want   error
	}{
		"parent path":       {add: []AttachedFile{attached("../a.jpg", "a", 1)}, want: ErrVersionInvalid},
		"absolute path":     {add: []AttachedFile{attached("/a.jpg", "a", 1)}, want: ErrVersionInvalid},
		"unclean path":      {add: []AttachedFile{attached("a//b.jpg", "a", 1)}, want: ErrVersionInvalid},
		"bad digest":        {add: []AttachedFile{bad}, want: ErrVersionInvalid},
		"repeated path":     {add: []AttachedFile{attached("a.jpg", "a", 1), attached("a.jpg", "b", 1)}, want: ErrVersionInvalid},
		"source path":       {add: []AttachedFile{attached("index.html", "a", 1)}, want: ErrVersionInvalid},
		"under a source":    {add: []AttachedFile{attached("index.html/a.jpg", "a", 1)}, want: ErrVersionInvalid},
		"file as folder":    {add: []AttachedFile{attached("p", "a", 1), attached("p/a.jpg", "b", 1)}, want: ErrVersionInvalid},
		"missing removal":   {remove: []string{"none.jpg"}, want: ErrVersionInvalid},
		"empty":             {want: ErrVersionInvalid},
		"too many":          {add: []AttachedFile{attached("a", "a", 1), attached("b", "b", 1), attached("c", "c", 1)}, want: ErrAttachedFileQuota},
		"version too large": {add: []AttachedFile{attached("a", "a", 60), attached("b", "b", 60)}, want: ErrAttachedFileQuota},
		"file too large":    {add: []AttachedFile{attached("a", "a", MaxAttachedFileBytes+1)}, want: ErrAttachedFileQuota},
	} {
		if _, err := s.ApplyFiles(ctx, k, FilesRequest{BaseVersion: 1, Add: c.add, Remove: c.remove}, a); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	if _, err := s.ApplyFiles(ctx, k, FilesRequest{BaseVersion: 1, Add: []AttachedFile{attached("p/a", "a", 90)}}, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyFiles(ctx, k, FilesRequest{BaseVersion: 2, Add: []AttachedFile{attached("p/a", "b", 90)}}, a); !errors.Is(err, ErrAttachedFileQuota) {
		t.Fatalf("history limit: %v", err)
	}
	clash := versionRequest(2, "two")
	clash.Files["p"] = VersionFile{Content: []byte("x"), MediaType: "text/plain"}
	if _, err := s.Apply(ctx, k, clash, a); !errors.Is(err, ErrVersionInvalid) {
		t.Fatalf("source over an attached folder: %v", err)
	}
	var latest, files int
	if err := db.QueryRow(`SELECT (SELECT latest_version FROM artifact_version_heads),(SELECT count(*) FROM artifact_version_files)`).Scan(&latest, &files); err != nil || latest != 2 || files != 1 {
		t.Fatalf("refusals wrote data: latest=%d files=%d %v", latest, files, err)
	}
}

func TestAttachedFilesAreVisibleOnlyInTheSelectedVersion(t *testing.T) {
	s, k, a, db := versionFixture(t, VersionOptions{})
	ctx := t.Context()
	if _, err := s.Apply(ctx, k, versionRequest(0, "one"), a); err != nil {
		t.Fatal(err)
	}
	for i, f := range []AttachedFile{attached("a.jpg", "a", 1), attached("b.jpg", "b", 1)} {
		if _, err := s.ApplyFiles(ctx, k, FilesRequest{BaseVersion: int64(i + 1), Add: []AttachedFile{f}}, a); err != nil {
			t.Fatal(err)
		}
	}
	guest := viewAs(VersionSelection{SharedOnly: true})
	if _, err := s.ViewFiles(ctx, k, 0, guest); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("unshared artifact: %v", err)
	}
	if err := s.Share(ctx, k, 3, 2, a); err != nil {
		t.Fatal(err)
	}
	if v, err := s.ViewFiles(ctx, k, 0, guest); err != nil || v.Version != 2 || len(v.Files) != 1 {
		t.Fatalf("shared list %+v %v", v, err)
	}
	if f, version, err := s.ViewFile(ctx, k, strings.Repeat("a", 64), guest); err != nil || f.Path != "a.jpg" || version != 2 {
		t.Fatalf("shared file %+v %v", f, err)
	}
	for name, sha := range map[string]string{"later version": strings.Repeat("b", 64), "unknown": strings.Repeat("e", 64), "malformed": "../../x"} {
		if _, _, err := s.ViewFile(ctx, k, sha, guest); !errors.Is(err, ErrVersionNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, view := range map[string]VersionViewAuthorize{"guest": guest, "editor": viewAs(VersionSelection{})} {
		if _, err := s.ViewFiles(ctx, k, 1, view); !errors.Is(err, ErrVersionNotFound) {
			t.Errorf("%s compared versions: %v", name, err)
		}
	}
	if _, err := s.ViewFiles(ctx, k, 0, viewAs(VersionSelection{SharedOnly: true, Version: 3})); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("guest chose a version: %v", err)
	}
	calls := 0
	downgraded := func(context.Context, *sql.Tx) (string, VersionSelection, error) {
		calls++
		return "owner", VersionSelection{SharedOnly: calls > 1}, nil
	}
	if _, err := s.ViewFiles(ctx, k, 0, downgraded); !errors.Is(err, ErrVersionAuthority) {
		t.Fatalf("authority lost during the read: %v", err)
	}
	// The list survives a restart.
	path := db.Path()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := database.Open(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if got := attachedPaths(t, NewVersionStore(reopened.DB, VersionOptions{Enabled: true}), k, 3); got != "a.jpg:a b.jpg:b" {
		t.Fatalf("after restart %q", got)
	}
}

// A page of photos reads one database snapshot: a writer that holds the lock
// for the whole time delays none of 256 files.
func TestAttachedFilesReadWhileAWriterHoldsTheLock(t *testing.T) {
	s, k, a, db := versionFixture(t, VersionOptions{})
	if _, err := s.Apply(t.Context(), k, versionRequest(0, "one"), a); err != nil {
		t.Fatal(err)
	}
	add := make([]AttachedFile, 256)
	for i := range add {
		add[i] = attached(fmt.Sprintf("photos/%03d.jpg", i), "a", 1)
		add[i].SHA256 = fmt.Sprintf("%064x", i+1)
	}
	if _, err := s.ApplyFiles(t.Context(), k, FilesRequest{BaseVersion: 1, Add: add}, a); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE pages SET name='held' WHERE id='page'`); err != nil {
		t.Fatal(err)
	}
	// Shorter than the database's own wait for the lock.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	owner, reads := viewAs(VersionSelection{}), s.SnapshotReads()
	var wait sync.WaitGroup
	for _, f := range add {
		wait.Add(1)
		go func() {
			defer wait.Done()
			if got, version, err := reads.ViewFile(ctx, k, f.SHA256, owner); err != nil || version != 2 || got.Path != f.Path {
				t.Errorf("%s: %+v version %d: %v", f.Path, got, version, err)
			}
		}()
	}
	wait.Wait()
	if v, err := reads.ViewFiles(ctx, k, 0, owner); err != nil || len(v.Files) != 256 {
		t.Fatalf("list: %d files, %v", len(v.Files), err)
	}
}

// What the paths alone make impossible is refused before any byte is copied.
func TestCheckFilesRefusesUnusablePaths(t *testing.T) {
	s, k, a, _ := versionFixture(t, VersionOptions{MaxAttachedFiles: 2})
	if _, err := s.Apply(t.Context(), k, versionRequest(0, "one"), a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyFiles(t.Context(), k, FilesRequest{BaseVersion: 1, Add: []AttachedFile{attached("a.jpg", "a", 1)}}, a); err != nil {
		t.Fatal(err)
	}
	check := func(base int64, remove []string, paths ...string) error {
		r := FilesRequest{BaseVersion: base, Remove: remove}
		for _, p := range paths {
			r.Add = append(r.Add, AttachedFile{Path: p})
		}
		return s.CheckFiles(t.Context(), k, r, a)
	}
	for _, paths := range [][]string{{"../a.jpg"}, {"/a.jpg"}, {"x//a.jpg"}, {""}, {"b.jpg", "b.jpg"}, {"index.html"}, {"index.html/b.jpg"}, {"a.jpg/b.jpg"}, {"x\u202egpj.exe"}} {
		if err := check(2, nil, paths...); !errors.Is(err, ErrVersionInvalid) {
			t.Errorf("%q: %v", paths, err)
		}
	}
	if err := check(2, []string{"none.jpg"}, "b.jpg"); !errors.Is(err, ErrVersionInvalid) {
		t.Errorf("removing an absent file: %v", err)
	}
	if err := check(2, nil, "b.jpg", "c.jpg"); !errors.Is(err, ErrAttachedFileQuota) {
		t.Errorf("too many files: %v", err)
	}
	if err := check(4, nil, "b.jpg"); !errors.Is(err, ErrVersionConflict) {
		t.Errorf("stale base: %v", err)
	}
	// Usable, and a possible repeat of the request that made version 2.
	for base, name := range map[int64]string{2: "b.jpg", 1: "a.jpg"} {
		if err := check(base, nil, name); err != nil {
			t.Errorf("base %d: %v", base, err)
		}
	}
}

func TestSameBytesUnderTwoNamesKeepTheKnownType(t *testing.T) {
	s, k, a, _ := versionFixture(t, VersionOptions{})
	if _, err := s.Apply(t.Context(), k, versionRequest(0, "one"), a); err != nil {
		t.Fatal(err)
	}
	opaque, image := attached("a.bin", "a", 1), attached("b.jpg", "a", 1)
	opaque.MediaType = "application/octet-stream"
	if _, err := s.ApplyFiles(t.Context(), k, FilesRequest{BaseVersion: 1, Add: []AttachedFile{opaque, image}}, a); err != nil {
		t.Fatal(err)
	}
	if f, _, err := s.ViewFile(t.Context(), k, image.SHA256, viewAs(VersionSelection{})); err != nil || f.Path != "b.jpg" {
		t.Fatalf("served as %+v: %v", f, err)
	}
	if _, err := s.ApplyFiles(t.Context(), k, FilesRequest{BaseVersion: 2, Remove: []string{"b.jpg"}}, a); err != nil {
		t.Fatal(err)
	}
	if f, _, err := s.ViewFile(t.Context(), k, image.SHA256, viewAs(VersionSelection{})); err != nil || f.Path != "a.bin" {
		t.Fatalf("the other name lost the bytes: %+v: %v", f, err)
	}
}

func TestAttachedPathCharacters(t *testing.T) {
	for _, name := range []string{"a.jpg", "fotky/Příliš žluťoučký kůň.jpg", "旅行/写真.png", "صورة.png", "🏖️ beach 👨‍👩‍👧.jpg", "a - b (1).pdf"} {
		if err := checkAttachedPath(name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	bad := []rune{0x00, '\t', '\n', '\r', 0x1B, 0x7F, 0x85, 0x061C, 0x200E, 0x200F, 0x202A, 0x202B, 0x202C, 0x202D, 0x202E, 0x2066, 0x2067, 0x2068, 0x2069}
	for _, r := range bad {
		for _, name := range []string{"photos/x" + string(r) + "gpj.exe", "dir" + string(r) + "/a.jpg"} {
			err := checkAttachedPath(name)
			if !errors.Is(err, ErrVersionInvalid) {
				t.Errorf("%q: %v, want ErrVersionInvalid", name, err)
				continue
			}
			// The message names the file and does not repeat the character.
			if !strings.Contains(err.Error(), strconv.Quote(name)) || strings.ContainsRune(err.Error(), r) {
				t.Errorf("%q: message %q", name, err)
			}
		}
	}
}
