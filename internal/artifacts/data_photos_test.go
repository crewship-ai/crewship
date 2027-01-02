package artifacts

import (
	"strings"
	"testing"
)

func testPhoto(large, small string) EntryPhoto {
	return EntryPhoto{SHA256: strings.Repeat(large, 64), SmallSHA256: strings.Repeat(small, 64), MediaType: "image/jpeg", Alt: "Beds", Width: 200, Height: 100, SmallWidth: 20, SmallHeight: 10, Size: 7, SmallSize: 3}
}

// A photo's bytes are held for as long as an entry, a proposal or a version has
// them, and given up with the last one, however it goes.
func TestEntryPhotosGiveUpWhatNothingUses(t *testing.T) {
	g := newDiaryRig(t, true)
	blobs := func(want string) {
		t.Helper()
		var got string
		if err := g.db.QueryRow(`SELECT COALESCE(group_concat(c,''),'') FROM (SELECT substr(sha256,1,1) c FROM artifact_file_blobs ORDER BY 1)`).Scan(&got); err != nil || got != want {
			t.Fatalf("kept %q %v, want %q", got, err, want)
		}
	}
	g.added("Beds", []EntryPhoto{testPhoto("a", "b"), testPhoto("c", "c")})
	blobs("abc")
	// One waits with another description: both hold the same bytes.
	g.must(photoID(g), DecisionShow)
	blobs("abc")
	again := testPhoto("a", "b")
	again.Alt = "Other words"
	g.added("Beds", []EntryPhoto{again})
	blobs("ab")
	g.must(g.waiting("Other words").ID, DecisionDiscard)
	blobs("ab")
	g.added("Beds", []EntryPhoto{again})
	g.must(g.waiting("Other words").ID, DecisionShow)
	blobs("ab")

	for _, q := range []string{`UPDATE artifact_entry_photos SET alt='x'`, `UPDATE artifact_entry_photos SET sha256=small_sha256`, `UPDATE artifact_entry_photos SET added_by='somebody'`, `UPDATE artifact_entry_photos SET source_sha256=sha256`, `UPDATE artifact_data_documents SET shown_by_user_id='owner',shown_at=NULL`, `UPDATE artifact_data_documents SET awaits_show=1`, `UPDATE artifact_data_documents SET client_state='hidden'`} {
		if _, err := g.db.Exec(q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}

	// A version of the App with the same picture keeps it.
	d := testPhoto("d", "e")
	g.added("Beds", []EntryPhoto{d})
	if _, err := g.v.ApplyFiles(t.Context(), g.k, FilesRequest{BaseVersion: 1, Add: []AttachedFile{{Path: "photos/d.jpg", SHA256: d.SHA256, Size: d.Size, MediaType: d.MediaType}}}, g.owner); err != nil {
		t.Fatal(err)
	}
	blobs("abde")
	g.must(photoID(g), DecisionDiscard)
	blobs("abd")
	g.exec(`DELETE FROM artifact_data_documents`)
	blobs("d")
	g.exec(`DELETE FROM pages`)
	blobs("")
}
