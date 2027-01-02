package artifacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// diaryRig is an App with a diary, an agent that writes into it and the owner
// who decides.
type diaryRig struct {
	t     *testing.T
	db    *database.DB
	v     *VersionStore
	k     VersionKey
	owner VersionAuthorize
	waits bool // the text of the agent waits
	team  bool
	by    Proposer
}

func newDiaryRig(t *testing.T, clients bool) *diaryRig {
	t.Helper()
	v, k, owner, db := versionFixture(t, VersionOptions{})
	g := &diaryRig{t: t, db: db, v: v, k: k, owner: owner, by: Proposer{AgentID: "a", RunID: "run", ChatID: "chat", HumanUserID: "owner"}}
	if _, err := v.Apply(t.Context(), k, VersionRequest{EntryPoint: "app.json", Files: map[string]VersionFile{"app.json": {Content: []byte(`{"title":"Garden"}`), MediaType: "application/json"}, "dashboard.json": {Content: []byte(`{"schema_version":1,"collections":["diary"]}`), MediaType: "application/json"}}}, owner); err != nil {
		t.Fatal(err)
	}
	g.exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew','ws','Crew','crew')`)
	for _, agent := range []string{"a", "b"} {
		g.exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES(?,'ws','crew',?,?)`, agent, agent, agent)
	}
	for _, chat := range []string{"chat", "chat2"} {
		g.exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES(?,'ws','a','owner')`, chat)
	}
	if clients {
		g.exec(`INSERT INTO artifact_client_releases(page_id,workspace_id,release,version,view_json,forms_json,files_json,approved_by_user_id,approved_at) VALUES('page','ws',1,1,'{}','[]','[]','owner','2026-12-23T00:00:00.000Z')`)
	}
	return g
}

func (g *diaryRig) exec(q string, args ...any) {
	g.t.Helper()
	if _, err := g.db.Exec(q, args...); err != nil {
		g.t.Fatalf("%v: %s", err, q)
	}
}

func (g *diaryRig) store() *DataStore {
	return NewDataStore(g.db.DB, DataOptions{Enabled: true, SignedIn: true, TeamPhotos: g.team, Waits: func(context.Context, *sql.Tx) (bool, error) { return g.waits, nil }})
}

const (
	day    = "2026-12-23"
	dayRow = `{"date":"2026-12-23"}`
)

func words(title string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"date":"2026-12-23","title":%q}`, title))
}

// write is the agent's tool; nil photos say nothing about photos.
func (g *diaryRig) write(title string, version int64, photos []EntryPhoto) (state string, at int64, entry Entry, err error) {
	entry = Entry{Collection: "diary", ID: day, Value: words(title), Day: json.RawMessage(dayRow)}
	if photos != nil {
		entry.Photos = &photos
	}
	state, at, err = g.store().WriteEntry(g.t.Context(), g.k, version, func(context.Context, *sql.Tx) (string, error) { return g.by.actor(), nil }, g.by,
		func([]byte) (Entry, error) { return entry, nil }, func(_ context.Context, _ *sql.Tx, _ string, e Entry) error { entry = e; return nil })
	return state, at, entry, err
}

// added writes as an agent does: when the entry exists it names its version.
func (g *diaryRig) added(title string, photos []EntryPhoto) (int64, Entry) {
	g.t.Helper()
	_, at, entry, err := g.write(title, 0, photos)
	var exists *EntryExistsError
	if errors.As(err, &exists) {
		_, at, entry, err = g.write(title, exists.Version, photos)
	}
	if err != nil {
		g.t.Fatalf("write %q: %v", title, err)
	}
	return at, entry
}

// waiting finds what waits by the text, the description of a photo or its kind.
func (g *diaryRig) waiting(what string) Proposal {
	g.t.Helper()
	all, _, err := g.store().Proposals(g.t.Context(), g.k, g.owner)
	if err != nil {
		g.t.Fatal(err)
	}
	for _, p := range all {
		if p.Kind == what || p.Photo.Alt == what && what != "" || strings.Contains(string(p.Value), `"`+what+`"`) {
			return p
		}
	}
	g.t.Fatalf("%q does not wait in %+v", what, all)
	return Proposal{}
}

func (g *diaryRig) decide(id string, d Decision) error {
	return g.store().Decide(g.t.Context(), g.k, id, d, g.owner, func(context.Context, *sql.Tx, string, Proposal) error { return nil })
}

func (g *diaryRig) must(id string, d Decision) {
	g.t.Helper()
	if err := g.decide(id, d); err != nil {
		g.t.Fatalf("%s: %v", d, err)
	}
}

// clients is what clients see of a collection: titles or amounts, and photos.
func (g *diaryRig) clients(collection string) string {
	g.t.Helper()
	var out sql.NullString
	if err := g.db.QueryRow(`SELECT group_concat(COALESCE(json_extract(value_json,'$.title'),json_extract(value_json,'$.n'),'')||':'||(SELECT COALESCE(group_concat(alt,''),'') FROM (SELECT alt FROM artifact_client_photos p WHERE p.collection=d.collection AND p.document_id=d.id ORDER BY position)),' ') FROM (SELECT * FROM artifact_client_documents WHERE collection=? ORDER BY id) d`, collection).Scan(&out); err != nil {
		g.t.Fatal(err)
	}
	return out.String
}

// state is the entry for the team, for clients, and how much waits.
func (g *diaryRig) state(want string) {
	g.t.Helper()
	docs, err := g.store().Read(g.t.Context(), g.k, "diary", g.owner)
	if err != nil {
		g.t.Fatal(err)
	}
	team, clients := "none", "none"
	for _, d := range docs {
		var value struct{ Title string }
		if err := json.Unmarshal(d.Value, &value); err != nil {
			g.t.Fatal(err)
		}
		team = value.Title + ":"
		for _, p := range d.Photos {
			team += p.Alt
		}
	}
	if seen := g.clients("diary"); seen != "" {
		clients = seen
	}
	var n int
	if err := g.db.QueryRow(`SELECT count(*) FROM artifact_entry_proposals`).Scan(&n); err != nil {
		g.t.Fatal(err)
	}
	if got := fmt.Sprintf("team %s, clients %s, %d waiting", team, clients, n); got != want {
		g.t.Errorf("got  %s\nwant %s", got, want)
	}
}

func pic(sha, alt string) EntryPhoto {
	p := testPhoto(sha, sha)
	p.Alt = alt
	return p
}

// What only the team has got does not reach clients along with something else.
func TestShowingOneThingShowsNothingElse(t *testing.T) {
	photos := []EntryPhoto{pic("a", "A"), pic("b", "B")}
	t.Run("the text for the team, then one photo for clients", func(t *testing.T) {
		g := newDiaryRig(t, true)
		g.waits = true
		g.added("Beds", photos)
		g.state("team none, clients none, 3 waiting")
		g.must(g.waiting("text").ID, DecisionAccept)
		g.state("team Beds:, clients none, 2 waiting")
		if p := g.waiting("A"); !p.CanShow || !p.CanAccept {
			t.Errorf("offered: %+v", p)
		}
		g.must(g.waiting("B").ID, DecisionAccept)
		g.must(g.waiting("A").ID, DecisionShow)
		g.state("team Beds:BA, clients :A, 0 waiting")
	})
	t.Run("one photo for the team, then the text for clients", func(t *testing.T) {
		g := newDiaryRig(t, true)
		g.waits = true
		g.added("Beds", photos)
		g.must(g.waiting("A").ID, DecisionAccept)
		g.state("team :A, clients none, 2 waiting")
		g.must(g.waiting("Beds").ID, DecisionShow)
		g.state("team Beds:A, clients Beds:, 1 waiting")
	})
	t.Run("one of two photos, while the text waits", func(t *testing.T) {
		g := newDiaryRig(t, true)
		g.waits = true
		g.added("Beds", photos)
		g.must(g.waiting("B").ID, DecisionShow)
		g.state("team :B, clients :B, 2 waiting")
		// Nothing is only with the team, so the text may follow.
		g.must(g.waiting("Beds").ID, DecisionShow)
		g.state("team Beds:B, clients Beds:B, 1 waiting")
	})
	t.Run("an entry the owner hid", func(t *testing.T) {
		g := newDiaryRig(t, true)
		g.added("Beds", photos)
		g.must(g.waiting("A").ID, DecisionShow)
		docs, err := g.store().Read(t.Context(), g.k, "diary", g.owner)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.store().ShowEntry(t.Context(), g.k, "diary", day, docs[0].Version, false, g.owner, func(context.Context, *sql.Tx, string, int) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if err := g.decide(g.waiting("B").ID, DecisionShow); !errors.Is(err, ErrProposalShowsMore) {
			t.Errorf("show a photo: %v", err)
		}
		g.must(g.waiting("B").ID, DecisionAccept)
		g.state("team Beds:AB, clients none, 0 waiting")
	})
}

// Clients keep what they see until the owner lets them see the next.
func TestAProposalLeavesTheEntryAsItIs(t *testing.T) {
	g := newDiaryRig(t, true)
	v, entry := g.added("Beds", []EntryPhoto{pic("a", "A")})
	if v != 1 || entry.TextWaits || entry.PhotosWait != 1 {
		t.Errorf("version %d, %+v", v, entry)
	}
	g.state("team Beds:, clients Beds:, 1 waiting")
	if p := g.waiting("A"); p.CanAccept || !p.CanShow {
		t.Errorf("offered: %+v", p)
	}
	if err := g.decide(g.waiting("A").ID, DecisionAccept); !errors.Is(err, ErrProposalHides) {
		t.Errorf("accept for the team: %v", err)
	}
	g.must(g.waiting("A").ID, DecisionShow)
	g.state("team Beds:A, clients Beds:A, 0 waiting")

	// The owner has decided about it, so other words wait, and so does another
	// description, which takes the place of the first.
	v, entry = g.added("Pond", []EntryPhoto{pic("a", "A2")})
	if !entry.TextWaits || entry.PhotosWait != 1 {
		t.Errorf("%+v", entry)
	}
	g.state("team Beds:A, clients Beds:A, 2 waiting")
	if state, again, _, err := g.write("Pond", 0, []EntryPhoto{pic("a", "A2")}); state != EntryUnchanged || again != v || err != nil {
		t.Errorf("the same again: %s %d %v", state, again, err)
	}
	var exists *EntryExistsError
	if _, _, _, err := g.write("Lawn", 0, nil); !errors.As(err, &exists) || exists.Version != v || !strings.Contains(string(exists.Value), "Pond") || exists.Waits {
		t.Errorf("other words without a version: %v %+v", err, exists)
	}
	old := g.waiting("Pond").ID
	v, _ = g.added("Lawn", nil)
	if err := g.decide(old, DecisionShow); !errors.Is(err, ErrVersionNotFound) {
		t.Errorf("a decision about earlier words: %v", err)
	}
	g.must(g.waiting("Lawn").ID, DecisionShow)
	g.must(g.waiting("A2").ID, DecisionShow)
	g.state("team Lawn:A2, clients Lawn:A2, 0 waiting")
	if _, again, _, err := g.write("Lawn", 0, nil); again < v || err != nil {
		t.Errorf("the version went back: %d after %d, %v", again, v, err)
	}

	// A photo the team has stays; one that waits is withdrawn.
	g.added("Lawn", []EntryPhoto{pic("a", "A2"), pic("c", "C")})
	if _, entry := g.added("Lawn", []EntryPhoto{}); entry.Kept != 1 {
		t.Errorf("without photos: %+v", entry)
	}
	g.state("team Lawn:A2, clients Lawn:A2, 0 waiting")
	g.added("Lawn", []EntryPhoto{pic("a", "A2"), pic("c", "C")})
	g.must(g.waiting("C").ID, DecisionDiscard)
	g.state("team Lawn:A2, clients Lawn:A2, 0 waiting")
}

func TestAProposalAndOtherPeople(t *testing.T) {
	g := newDiaryRig(t, true)
	person := func(title string) {
		t.Helper()
		docs, err := g.store().Read(t.Context(), g.k, "diary", g.owner)
		if err != nil {
			t.Fatal(err)
		}
		var at int64
		if len(docs) > 0 {
			at = docs[0].Version
		}
		if _, err := g.store().Batch(t.Context(), g.k, "diary", []DataWrite{{ID: day, IfVersion: at, Value: words(title)}}, g.owner); err != nil {
			t.Fatal(err)
		}
	}
	g.added("Beds", []EntryPhoto{pic("a", "A"), pic("b", "B")})
	g.must(g.waiting("A").ID, DecisionShow)
	g.added("Pond", nil)
	person("Mine")
	if p := g.waiting("text"); !p.Stale || p.CanShow || p.CanAccept {
		t.Errorf("offered over the words of a person: %+v", p)
	}
	if err := g.decide(g.waiting("text").ID, DecisionShow); !errors.Is(err, ErrDataConflict) {
		t.Errorf("over the words of a person: %v", err)
	}
	// A photo takes nothing from them, and leaves them theirs.
	g.must(g.waiting("B").ID, DecisionShow)
	g.state("team Mine:AB, clients Mine:AB, 1 waiting")
	if _, _, _, err := g.write("Again", 9, nil); !errors.Is(err, ErrEntryOfOthers) {
		t.Errorf("the agent writes over a person: %v", err)
	}
	g.must(g.waiting("text").ID, DecisionDiscard)

	// Another chat or agent learns nothing of what waits, and cannot change it.
	g = newDiaryRig(t, true)
	g.waits = true
	g.added("Secret", []EntryPhoto{pic("a", "A")})
	for _, by := range []Proposer{{"a", "run2", "chat2", "owner"}, {"b", "run3", "chat", "owner"}} {
		g.by = by
		if _, _, _, err := g.write("Secret", 0, nil); !errors.Is(err, ErrEntryOfOthers) || strings.Contains(err.Error(), "Secret") {
			t.Errorf("%+v: %v", by, err)
		}
	}
	g.state("team none, clients none, 2 waiting")
}

// A decision fits only what its owner saw, also when the entry comes again with
// the same words.
func TestDeletingAnEntryEndsItsProposals(t *testing.T) {
	g := newDiaryRig(t, true)
	g.added("Beds", []EntryPhoto{pic("a", "A")})
	g.must(g.waiting("A").ID, DecisionShow)
	g.added("Pond", []EntryPhoto{pic("a", "A"), pic("b", "B")})
	text, photo := g.waiting("Pond").ID, g.waiting("B").ID
	docs, err := g.store().Read(t.Context(), g.k, "diary", g.owner)
	if err != nil {
		t.Fatal(err)
	}
	was := docs[0].Version
	if err := g.store().DeleteRow(t.Context(), g.k, "diary", day, was, g.owner, func(context.Context, *sql.Tx, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	g.state("team none, clients none, 0 waiting")
	if n := g.blobs(); n != 0 {
		t.Errorf("%d files are kept", n)
	}
	v, _ := g.added("Beds", nil)
	if v <= was {
		t.Errorf("the entry comes again as version %d, it was deleted as %d", v, was)
	}
	for _, id := range []string{text, photo} {
		for _, d := range []Decision{DecisionShow, DecisionAccept, DecisionDiscard} {
			if err := g.decide(id, d); !errors.Is(err, ErrVersionNotFound) {
				t.Errorf("an old decision, %s: %v", d, err)
			}
		}
	}
	g.exec(`UPDATE artifact_data_documents SET awaits_show=1,client_state='pending'`)
	if _, err := g.store().ShowEntry(t.Context(), g.k, "diary", day, was, true, g.owner, nil); !errors.Is(err, ErrDataConflict) {
		t.Errorf("an old Show: %v", err)
	}
	g.state("team Beds:, clients none, 0 waiting")
}

func (g *diaryRig) blobs() (n int) {
	g.t.Helper()
	if err := g.db.QueryRow(`SELECT count(*) FROM artifact_file_blobs`).Scan(&n); err != nil {
		g.t.Fatal(err)
	}
	return n
}

func TestProposalsOfAnAppWithoutClients(t *testing.T) {
	g := newDiaryRig(t, false)
	g.added("Beds", []EntryPhoto{pic("a", "A"), pic("b", "B")})
	g.state("team Beds:, clients Beds:, 2 waiting")
	if err := g.decide(g.waiting("A").ID, DecisionShow); !errors.Is(err, ErrProposalNoClients) {
		t.Errorf("show without clients: %v", err)
	}
	g.must(g.waiting("A").ID, DecisionAccept)
	// Clients who come later see it when the owner shows the entry.
	g.state("team Beds:A, clients none, 1 waiting")

	// The other default: the team has the photos at once, stored the same way.
	g.team = true
	g.added("Beds", []EntryPhoto{pic("a", "A"), pic("b", "B"), pic("c", "C")})
	g.state("team Beds:ABC, clients none, 0 waiting")
	g.exec(`INSERT INTO artifact_client_releases(page_id,workspace_id,release,version,view_json,forms_json,files_json,approved_by_user_id,approved_at) VALUES('page','ws',1,1,'{}','[]','[]','owner','2026-12-23T00:00:00.000Z')`)
	g.added("Beds", []EntryPhoto{pic("d", "D")})
	g.state("team Beds:ABC, clients none, 1 waiting")
}

func TestWhoReadsProposals(t *testing.T) {
	g := newDiaryRig(t, true)
	g.exec(`INSERT INTO users(id,email) VALUES('next','next@example.test'),('reader','reader@example.test')`)
	g.waits = true
	g.added("Beds", []EntryPhoto{pic("a", "A")})
	as := func(user string) VersionAuthorize {
		return func(context.Context, *sql.Tx) (string, error) { return user, nil }
	}
	reads := func(user string, want int, owner bool) {
		t.Helper()
		all, own, err := g.store().Proposals(t.Context(), g.k, as(user))
		if err != nil || len(all) != want || own != owner {
			t.Errorf("%s: %d proposals, owner %t, %v", user, len(all), own, err)
		}
		_, err = g.store().ProposalPhotoFile(t.Context(), g.k, photoID(g), strings.Repeat("a", 64), as(user))
		if (err == nil) != (want > 0) {
			t.Errorf("%s: photo %v", user, err)
		}
	}
	reads("owner", 2, true)
	reads("reader", 0, false)
	g.exec(`UPDATE pages SET owner_user_id='next'`)
	reads("next", 2, true)
	reads("owner", 2, false)
	g.exec(`UPDATE artifact_entry_proposals SET human_user_id='reader' WHERE kind='text'`)
	all, _, err := g.store().Proposals(t.Context(), g.k, as("owner"))
	if err != nil || len(all) != 1 || all[0].Kind != ProposalPhoto {
		t.Errorf("the owner before reads what others proposed: %+v %v", all, err)
	}
	if err := g.store().Decide(t.Context(), g.k, all[0].ID, DecisionDiscard, as("owner"), nil); !errors.Is(err, ErrVersionNotFound) {
		t.Errorf("the owner before decides: %v", err)
	}
}

// Later words never overtake earlier ones that the owner has not looked at.
func TestAProposalIsNotOvertaken(t *testing.T) {
	g := newDiaryRig(t, true)
	g.waits = true
	g.added("Read from a client", nil)
	first := g.waiting(ProposalText)
	g.waits = false
	g.added("Other words", nil)
	g.state("team none, clients none, 1 waiting")
	if next := g.waiting("Other words"); next.ID == first.ID || !errors.Is(g.decide(first.ID, DecisionShow), ErrVersionNotFound) {
		t.Error("a decision about the first words fits the later ones")
	}
}

// The owner's App asks for the list again and again, so its length must not
// show in the number of statements.
func TestProposalsAreReadInOneGo(t *testing.T) {
	counts := map[int]int64{}
	for _, n := range []int{0, 10, MaxProposals} {
		g := newDiaryRig(t, true)
		g.added("Beds", nil)
		g.exec(`INSERT INTO artifact_data_documents(workspace_id,page_id,collection,id,version,value_json,updated_by,updated_at,awaits_show) SELECT 'ws','page','diary','d'||value,1,'{}','u','now',value%2 FROM (WITH RECURSIVE n(value) AS (SELECT 1 UNION ALL SELECT value+1 FROM n WHERE value<200) SELECT value FROM n) WHERE value<=?`, n)
		g.exec(`INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,base_sha256,run_id,proposed_at) SELECT 'x'||value,'ws','page','diary','d'||value,'text',1,'{}',?,'r','now' FROM (WITH RECURSIVE n(value) AS (SELECT 1 UNION ALL SELECT value+1 FROM n WHERE value<200) SELECT value FROM n) WHERE value<=?`, valueDigest([]byte(`{}`)), n)
		db, counter := testutil.CountingSQLDB(t, g.db.Path(), 1)
		all, _, err := NewDataStore(db, DataOptions{Enabled: true}).Proposals(t.Context(), g.k, g.owner)
		if err != nil || len(all) != n {
			t.Fatalf("%d of %d: %v", len(all), n, err)
		}
		for _, p := range all {
			hidden := strings.TrimLeft(p.Document, "d")
			if odd := (hidden[len(hidden)-1]-'0')%2 == 1; p.Stale || p.CanAccept != odd || p.CanShow == odd {
				t.Errorf("%s: %+v", p.Document, p)
			}
		}
		counts[n] = counter.Count()
	}
	if counts[0] == 0 || counts[0] >= counts[10] || counts[MaxProposals] != counts[10] {
		t.Errorf("statements by length: %v", counts)
	}
	t.Logf("statements by length: %v", counts)
}

func photoID(g *diaryRig) (id string) {
	g.t.Helper()
	if err := g.db.QueryRow(`SELECT id FROM artifact_entry_proposals WHERE kind='photo'`).Scan(&id); err != nil {
		g.t.Fatal(err)
	}
	return id
}

func TestProposalLimits(t *testing.T) {
	g := newDiaryRig(t, true)
	photos := make([]EntryPhoto, MaxEntryPhotos)
	for i := range photos {
		photos[i] = pic(string("0123456789"[i]), fmt.Sprint("P", i))
	}
	v, _ := g.added("Beds", photos)
	if _, _, _, err := g.write("Beds", v, append(photos[:MaxEntryPhotos:MaxEntryPhotos], pic("a", "A"))); !errors.Is(err, ErrEntryPhotosFull) {
		t.Errorf("eleven photos: %v", err)
	}
	g.state("team Beds:, clients Beds:, 10 waiting")
	g.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<191) INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,run_id,proposed_at) SELECT 'x'||i,'ws','page','diary','d'||i,'text',1,'{}','r','now' FROM n`)
	if _, _, _, err := g.write("Pond", v, append(photos[:9:9], pic("a", "A"))); err == nil || !errors.Is(err, ErrProposalsFull) {
		t.Errorf("too many: %v", err)
	}
	for _, q := range []string{`UPDATE artifact_entry_proposals SET alt='x'`, `UPDATE artifact_entry_proposals SET value_json='{}'`, `UPDATE artifact_entry_proposals SET sha256=small_sha256`} {
		if _, err := g.db.Exec(q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
	// The counter of storage agrees with what is stored.
	var used, stored int64
	if err := g.db.QueryRow(`SELECT used_bytes FROM artifact_storage_workspaces WHERE workspace_id='ws'`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if err := g.db.QueryRow(`SELECT bytes FROM (` + storageSourceBytesSQL + `) WHERE workspace_id='ws'`).Scan(&stored); err != nil || used != stored {
		t.Errorf("charged %d, stored %d %v", used, stored, err)
	}
	g.exec(`DELETE FROM pages`)
	var left int
	if err := g.db.QueryRow(`SELECT (SELECT count(*) FROM artifact_entry_proposals)+(SELECT count(*) FROM artifact_file_blobs)`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows outlive the App, %v", left, err)
	}
}
