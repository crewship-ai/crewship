package artifacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func as(actor string) VersionAuthorize {
	return func(context.Context, *sql.Tx) (string, error) { return actor, nil }
}

func (g *diaryRig) read(collection string) (docs []DataDocument, set *WaitingSet) {
	g.t.Helper()
	docs, err := NewDataStore(g.db.DB, DataOptions{Enabled: true, ReadSet: &set}).Read(g.t.Context(), g.k, collection, g.owner)
	if err != nil {
		g.t.Fatal(err)
	}
	return docs, set
}

// batch writes these rows, each over its present version. The owner is signed
// in; "owner's token" is the owner without a session.
func (g *diaryRig) batch(actor, collection string, rows map[string]string) (held []string, err error) {
	g.t.Helper()
	versions := map[string]int64{}
	docs, _ := g.read(collection)
	for _, d := range docs {
		versions[d.ID] = d.Version
	}
	var writes []DataWrite
	for id, value := range rows {
		writes = append(writes, DataWrite{ID: id, IfVersion: versions[id], Value: json.RawMessage(value)})
	}
	opts := DataOptions{Enabled: true, SignedIn: actor == "owner", HeldBack: func(_ context.Context, _ *sql.Tx, _, _, id string) error { held = append(held, id); return nil }}
	if actor == "agent:a:run" {
		opts.Waits = func(context.Context, *sql.Tx) (bool, error) { return g.waits, nil }
	}
	if actor == "owner's token" {
		actor = "owner"
	}
	_, err = NewDataStore(g.db.DB, opts).Batch(g.t.Context(), g.k, collection, writes, as(actor))
	return held, err
}

func (g *diaryRig) wrote(actor, collection string, rows map[string]string) []string {
	g.t.Helper()
	held, err := g.batch(actor, collection, rows)
	if err != nil {
		g.t.Fatalf("%s writes %s: %v", actor, collection, err)
	}
	return held
}

func (g *diaryRig) sees(when, collection, want string) {
	g.t.Helper()
	if got := g.clients(collection); got != want {
		g.t.Errorf("%s clients see %q, want %q", when, got, want)
	}
}

func (g *diaryRig) approvedForms() (n int) {
	g.t.Helper()
	if err := g.db.QueryRow(`SELECT count(*) FROM artifact_entry_approved`).Scan(&n); err != nil {
		g.t.Fatal(err)
	}
	return n
}

func noAudit(context.Context, *sql.Tx, string, int64) error { return nil }

// An entry clients saw before anybody had to approve it stays with them as it
// was, whoever changes it, however often. Nobody has to show it first.
func TestClientsKeepTheFormApprovedLast(t *testing.T) {
	const beds, photo = `{"title":"Beds"}`, "A"
	for _, first := range []string{"agent:a:run", "editor", "owner's token"} {
		for _, shown := range []bool{false, true} {
			if first != "agent:a:run" && !shown {
				continue // what was never held back goes on at once, as before
			}
			t.Run(fmt.Sprintf("%s, shown before %t", first, shown), func(t *testing.T) {
				g := newDiaryRig(t, true)
				g.waits = true
				g.wrote("owner", "diary", map[string]string{day: beds})
				if _, err := g.store().AddPhoto(t.Context(), g.k, "diary", day, sentPic("a", photo), g.owner, noAudit); err != nil {
					t.Fatal(err)
				}
				if !shown {
					g.exec(`UPDATE artifact_data_documents SET shown_at=NULL,shown_by_user_id=NULL`)
				}
				g.sees("before,", "diary", "Beds:A")
				if held := g.wrote(first, "diary", map[string]string{day: `{"title":"Second"}`}); len(held) != 1 {
					t.Errorf("recorded: %v", held)
				}
				g.sees("after a change", "diary", "Beds:A")
				if held := g.wrote("editor", "diary", map[string]string{day: `{"title":"Third"}`}); len(held) != 0 {
					t.Errorf("recorded again: %v", held)
				}
				g.sees("after another change", "diary", "Beds:A")
				docs, set := g.read("diary")
				if string(docs[0].Value) != `{"title":"Third"}` || docs[0].Show != ShowWaits || !docs[0].Earlier || set != nil {
					t.Errorf("the team: %+v %+v", docs[0], set)
				}
				out, err := g.store().ShowEntry(t.Context(), g.k, "diary", day, docs[0].Version, true, g.owner, func(context.Context, *sql.Tx, string, int) error { return nil })
				if err != nil || out.Earlier {
					t.Fatalf("show: %+v %v", out, err)
				}
				g.sees("shown,", "diary", "Third:A")
				if n := g.approvedForms(); n != 0 {
					t.Errorf("%d earlier forms are left", n)
				}
			})
		}
	}
}

func sentPic(sha, alt string) EntryPhoto {
	p := pic(sha, alt)
	p.SourceSHA256 = sha
	return p
}

// A photo somebody else adds waits, and one that is taken away is gone for
// clients at once. So is a deleted or hidden entry.
func TestWhatIsTakenAwayIsGoneForClients(t *testing.T) {
	start := func(t *testing.T) *diaryRig {
		g := newDiaryRig(t, true)
		g.wrote("owner", "diary", map[string]string{day: `{"title":"Beds"}`})
		for _, p := range []EntryPhoto{sentPic("a", "A"), sentPic("b", "B")} {
			if _, err := g.store().AddPhoto(t.Context(), g.k, "diary", day, p, g.owner, noAudit); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := NewDataStore(g.db.DB, DataOptions{Enabled: true}).AddPhoto(t.Context(), g.k, "diary", day, sentPic("c", "C"), as("editor"), noAudit); err != nil {
			t.Fatal(err)
		}
		g.sees("a photo of an editor waits,", "diary", "Beds:AB")
		return g
	}
	version := func(g *diaryRig) int64 { docs, _ := g.read("diary"); return docs[0].Version }
	remove := func(g *diaryRig, sha string) {
		t.Helper()
		if _, err := NewDataStore(g.db.DB, DataOptions{Enabled: true}).RemovePhoto(g.t.Context(), g.k, "diary", day, pic(sha, "").SHA256, version(g), as("editor"), noAudit); err != nil {
			g.t.Fatal(err)
		}
	}
	t.Run("photos", func(t *testing.T) {
		g := start(t)
		blobs := g.blobs()
		remove(g, "a")
		g.sees("one removed,", "diary", "Beds:B")
		if g.blobs() != blobs-1 {
			t.Errorf("%d files of %d", g.blobs(), blobs)
		}
		// Clients see no new thing, so nothing else changes for them.
		if _, err := g.store().ShowEntry(t.Context(), g.k, "diary", day, version(g), true, g.owner, func(context.Context, *sql.Tx, string, int) error { return nil }); err != nil {
			t.Fatal(err)
		}
		remove(g, "c")
		g.sees("one removed from what is shown,", "diary", "Beds:B")
		if docs, _ := g.read("diary"); docs[0].Show != ShowShown {
			t.Errorf("a removed photo holds the entry back: %+v", docs[0])
		}
	})
	t.Run("only what the team has", func(t *testing.T) {
		g := start(t)
		blobs := g.blobs()
		g.exec(`DELETE FROM artifact_entry_photos WHERE alt IN ('A','C')`)
		g.sees("the file is still needed,", "diary", "Beds:AB")
		if g.blobs() != blobs-1 {
			t.Errorf("%d files of %d", g.blobs(), blobs)
		}
	})
	t.Run("the entry", func(t *testing.T) {
		g := start(t)
		if err := g.store().DeleteRow(t.Context(), g.k, "diary", day, version(g), as("editor"), func(context.Context, *sql.Tx, string) error { return nil }); err != nil {
			t.Fatal(err)
		}
		g.sees("deleted,", "diary", "")
		if g.blobs() != 0 || g.approvedForms() != 0 {
			t.Errorf("left: %d files, %d forms", g.blobs(), g.approvedForms())
		}
	})
	t.Run("hidden", func(t *testing.T) {
		g := start(t)
		if _, err := g.store().ShowEntry(t.Context(), g.k, "diary", day, version(g), false, g.owner, func(context.Context, *sql.Tx, string, int) error { return nil }); err != nil {
			t.Fatal(err)
		}
		g.sees("hidden,", "diary", "")
		g.wrote("editor", "diary", map[string]string{day: `{"title":"New"}`})
		g.sees("hidden and changed,", "diary", "")
	})
}

// The owner shows one thing an agent proposed on top of what clients see.
func TestShowingOneThingOverAnEarlierForm(t *testing.T) {
	g := newDiaryRig(t, true)
	g.added("Beds", []EntryPhoto{pic("a", "A")})
	g.must(g.waiting("A").ID, DecisionShow)
	g.state("team Beds:A, clients Beds:A, 0 waiting")
	g.wrote("owner's token", "diary", map[string]string{day: string(words("Private"))})
	g.exec(`UPDATE artifact_data_documents SET updated_by='agent:a:run'`)
	g.added("Private", []EntryPhoto{pic("a", "A"), pic("b", "B")})
	g.must(g.waiting("B").ID, DecisionShow)
	g.state("team Private:AB, clients Beds:AB, 0 waiting")
	g.added("Private", []EntryPhoto{pic("a", "Better"), pic("b", "B")})
	g.must(g.waiting("Better").ID, DecisionShow)
	g.state("team Private:BetterB, clients Beds:BetterB, 0 waiting")
	// Once clients see all of it, nothing waits any more.
	g.waits = true
	g.exec(`INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,base_sha256,run_id,proposed_at) VALUES('t','ws','page','diary',?,'text',99,?,?,'r','now')`, day, string(words("Public")), valueDigest(words("Private")))
	g.must("t", DecisionShow)
	g.state("team Public:BetterB, clients Public:BetterB, 0 waiting")
	if docs, _ := g.read("diary"); docs[0].Show != ShowShown || g.approvedForms() != 0 {
		t.Errorf("still waits: %+v", docs[0])
	}
}

// newChartRig has a chart of sales that clients see with two rows.
func newChartRig(t *testing.T, blocks string) *diaryRig {
	t.Helper()
	g := newDiaryRig(t, true)
	if blocks == "" {
		blocks = `{"type":"section","blocks":[{"type":"chart","source":{"collection":"sales"}}]},{"type":"table","source":{"collection":"sales"}}`
	}
	g.release(1, blocks)
	g.wrote("owner", "sales", map[string]string{"a": `{"n":1}`, "b": `{"n":2}`})
	g.waits = true
	return g
}

func (g *diaryRig) release(base int64, blocks string) {
	g.t.Helper()
	if _, err := g.v.Apply(g.t.Context(), g.k, VersionRequest{BaseVersion: base, EntryPoint: "app.json", Files: map[string]VersionFile{
		"app.json":       {Content: []byte(`{"title":"Sales","screens":[{"blocks":[` + blocks + `]}]}`), MediaType: "application/json"},
		"dashboard.json": {Content: []byte(`{"schema_version":1,"collections":["diary","sales"]}`), MediaType: "application/json"}}}, g.owner); err != nil {
		g.t.Fatal(err)
	}
	g.exec(`UPDATE artifact_client_releases SET version=?`, base+1)
}

func (g *diaryRig) show(collection string, shown bool) error {
	g.t.Helper()
	_, set := g.read(collection)
	digest := ""
	if set != nil {
		digest = set.Digest
	}
	return g.store().ShowSet(g.t.Context(), g.k, collection, digest, shown, g.owner, noAudit)
}

// Clients see one state of a chart: the approved one, until the owner shows
// the next.
func TestAChartWaitsAsAWhole(t *testing.T) {
	const agent = "agent:a:run"
	t.Run("two refreshes and a change of the owner between them", func(t *testing.T) {
		g := newChartRig(t, "")
		g.wrote(agent, "sales", map[string]string{"a": `{"n":10}`})
		g.sees("in the middle of a refresh", "sales", "1: 2:")
		g.wrote(agent, "sales", map[string]string{"b": `{"n":20}`, "c": `{"n":30}`})
		g.sees("after a refresh", "sales", "1: 2:")
		// The link is no longer public: the set goes on waiting.
		g.waits = false
		g.wrote("owner", "sales", map[string]string{"c": `{"n":31}`, "d": `{"n":41}`})
		if _, _, err := g.store().AddFormRow(t.Context(), g.k, 2, g.owner, func([]byte, string) (FormRow, error) {
			return FormRow{Collection: "sales", ID: "e", Value: json.RawMessage(`{"n":51}`)}, nil
		}, func(context.Context, *sql.Tx, string, FormRow) error { return nil }); err != nil {
			t.Fatal(err)
		}
		g.wrote(agent, "sales", map[string]string{"a": `{"n":11}`})
		g.sees("after everything", "sales", "1: 2:")
		if n := g.approvedForms(); n != 2 {
			t.Errorf("%d earlier forms, want one of each row", n)
		}
		docs, set := g.read("sales")
		if set == nil || set.Waiting != 5 || set.Hidden || !set.Earlier || set.Refresh != "" {
			t.Fatalf("%+v", set)
		}
		if _, err := g.store().ShowEntry(t.Context(), g.k, "sales", "a", docs[0].Version, true, g.owner, func(context.Context, *sql.Tx, string, int) error { return nil }); !errors.Is(err, ErrEntryInSet) {
			t.Errorf("one row of it: %v", err)
		}
		// The owner decides about what they looked at.
		g.wrote(agent, "sales", map[string]string{"b": `{"n":21}`})
		if err := g.store().ShowSet(t.Context(), g.k, "sales", set.Digest, true, g.owner, noAudit); !errors.Is(err, ErrDataConflict) {
			t.Errorf("a set that changed: %v", err)
		}
		g.sees("refused,", "sales", "1: 2:")
		if err := g.show("sales", true); err != nil {
			t.Fatal(err)
		}
		g.sees("shown,", "sales", "11: 21: 31: 41: 51:")
		if _, set = g.read("sales"); set != nil || g.approvedForms() != 0 {
			t.Errorf("still waits: %+v", set)
		}
		// Shown once, the next refresh by somebody else waits from its first row.
		g.exec(`UPDATE artifact_data_documents SET shown_at=NULL,shown_by_user_id=NULL WHERE id='a'`)
		g.wrote("editor", "sales", map[string]string{"a": `{"n":12}`})
		g.wrote("editor", "sales", map[string]string{"b": `{"n":22}`})
		g.sees("the next refresh,", "sales", "11: 21: 31: 41: 51:")
	})
	t.Run("hidden", func(t *testing.T) {
		g := newChartRig(t, "")
		g.wrote(agent, "sales", map[string]string{"a": `{"n":10}`})
		if err := g.show("sales", false); err != nil {
			t.Fatal(err)
		}
		g.sees("hidden,", "sales", "")
		g.exec(`DELETE FROM artifact_data_documents WHERE id='a'`)
		g.wrote("owner", "sales", map[string]string{"d": `{"n":40}`})
		g.wrote(agent, "sales", map[string]string{"b": `{"n":20}`, "c": `{"n":30}`})
		g.sees("refreshed while hidden,", "sales", "")
		if _, set := g.read("sales"); set == nil || !set.Hidden || set.Earlier || set.Waiting != 3 {
			t.Errorf("%+v", set)
		}
		if err := g.show("sales", true); err != nil {
			t.Fatal(err)
		}
		g.sees("shown again,", "sales", "20: 30: 40:")
		g.waits = false
		g.exec(`UPDATE artifact_data_documents SET shown_at=NULL,shown_by_user_id=NULL`)
		g.wrote("editor", "sales", map[string]string{"e": `{"n":50}`})
		g.sees("a new row then,", "sales", "20: 30: 40: 50:")
	})
	t.Run("a refresh that runs or failed", func(t *testing.T) {
		g := newChartRig(t, "")
		g.exec(`INSERT INTO artifact_data_runs(id,workspace_id,page_id,collection,state,started_by,started_at,code_version,start_generation,idempotency_key) VALUES('run_1','ws','page','sales','running','agent:a:run',strftime('%Y-%m-%dT%H:%M:%SZ','now'),2,2,'k')`)
		g.wrote(agent, "sales", map[string]string{"a": `{"n":10}`})
		if err := g.show("sales", true); !errors.Is(err, ErrDataRefreshing) {
			t.Errorf("show during a refresh: %v", err)
		}
		if _, set := g.read("sales"); set == nil || set.Refresh != "running" {
			t.Errorf("%+v", set)
		}
		if refreshing := g.refreshing(2, 0); !refreshing {
			t.Error("clients would start to see a chart in the middle of a refresh")
		}
		if g.refreshing(2, 2) {
			t.Error("clients see this chart already")
		}
		// Its producer crashed: nobody ends the run, and it blocks nothing.
		g.exec(`UPDATE artifact_data_runs SET started_at=strftime('%Y-%m-%dT%H:%M:%SZ','now','-31 minutes')`)
		if _, set := g.read("sales"); set == nil || set.Refresh != "failed" || g.refreshing(2, 0) {
			t.Errorf("a stalled refresh: %+v", set)
		}
		g.exec(`UPDATE artifact_data_runs SET state='failed',finished_at='2026-12-23T00:01:00Z',finished_by='agent:a:run',end_generation=3`)
		if _, set := g.read("sales"); set == nil || set.Refresh != "failed" {
			t.Errorf("%+v", set)
		}
		g.sees("a failed refresh,", "sales", "1: 2:")
		if err := g.show("sales", true); err != nil {
			t.Error(err)
		}
		g.sees("shown all the same,", "sales", "10: 2:")
	})
	t.Run("hidden twice", func(t *testing.T) {
		g := newChartRig(t, "")
		g.wrote(agent, "sales", map[string]string{"a": `{"n":10}`})
		n := 0
		for range 2 {
			if err := g.store().ShowSet(t.Context(), g.k, "sales", "", false, g.owner, func(context.Context, *sql.Tx, string, int64) error { n++; return nil }); err != nil {
				t.Fatal(err)
			}
		}
		if n != 1 || g.approvedForms() != 0 {
			t.Errorf("%d records, %d earlier forms", n, g.approvedForms())
		}
	})
	t.Run("a row the owner hid by itself", func(t *testing.T) {
		g := newChartRig(t, "")
		g.exec(`UPDATE artifact_data_documents SET awaits_show=1,client_state='hidden' WHERE id='b'`)
		g.wrote(agent, "sales", map[string]string{"a": `{"n":10}`})
		if docs, set := g.read("sales"); set == nil || set.Waiting != 1 || !docs[1].KeptHidden || docs[0].KeptHidden {
			t.Errorf("%+v %+v", set, docs)
		}
		if err := g.show("sales", true); err != nil {
			t.Fatal(err)
		}
		g.sees("shown,", "sales", "10:")
	})
	t.Run("no room for the earlier form", func(t *testing.T) {
		g := newChartRig(t, "")
		g.exec(`DELETE FROM artifact_data_documents`)
		g.waits = false
		// More than the reserve every write needs, so only what is kept is too much.
		big := func(n int) string { return fmt.Sprintf(`{"n":%d,"t":%q}`, n, strings.Repeat("x", 250<<10)) }
		all := map[string]string{}
		for i := range 6 {
			id := string(rune('a' + i))
			g.wrote("editor", "sales", map[string]string{id: big(i + 1)})
			all[id] = `{"n":0}`
		}
		g.waits = true
		g.exec(`UPDATE artifact_storage_workspaces SET max_bytes=used_bytes+` + fmt.Sprint(MaxDataBatchBytes+1000))
		if _, err := g.batch(agent, "sales", all); !errors.Is(err, ErrStorageQuota) {
			t.Fatalf("without room for what clients see: %v", err)
		}
		g.sees("refused,", "sales", "1: 2: 3: 4: 5: 6:")
		if docs, set := g.read("sales"); set != nil || docs[0].Version != docs[1].Version || g.approvedForms() != 0 {
			t.Errorf("half of it was written: %+v", set)
		}
	})
	t.Run("nothing waits", func(t *testing.T) {
		g := newChartRig(t, "")
		g.waits = false
		if held := g.wrote("editor", "sales", map[string]string{"a": `{"n":10}`, "c": `{"n":30}`}); len(held) != 0 {
			t.Errorf("recorded: %v", held)
		}
		g.sees("a refresh as before,", "sales", "10: 2: 30:")
		if err := g.show("sales", false); !errors.Is(err, ErrVersionNotFound) {
			t.Errorf("there is nothing to decide: %v", err)
		}
	})
}

// Cards are decided about row by row, also when a chart draws the same rows,
// and the version approved for clients says which it is.
func TestTheApprovedVersionSaysWhatIsAWhole(t *testing.T) {
	const chart, cards = `{"type":"chart","source":{"collection":"sales"}}`, `{"type":"cards","source":{"collection":"sales"}}`
	g := newChartRig(t, chart+","+cards)
	g.wrote("agent:a:run", "sales", map[string]string{"a": `{"n":10}`})
	g.wrote("owner", "sales", map[string]string{"b": `{"n":20}`})
	g.sees("rows of cards,", "sales", "1: 20:")
	if _, set := g.read("sales"); set != nil {
		t.Errorf("cards as a whole: %+v", set)
	}
	if err := g.show("sales", true); !errors.Is(err, ErrVersionNotFound) {
		t.Errorf("show cards as a whole: %v", err)
	}
	g.release(2, chart)
	g.wrote("owner", "sales", map[string]string{"b": `{"n":21}`})
	g.sees("a chart alone now,", "sales", "1: 20:")
	if err := g.show("sales", true); err != nil {
		t.Fatal(err)
	}
	g.sees("shown,", "sales", "10: 21:")
}

// What an agent proposed for a chart that waits cannot reach clients by itself.
func TestAProposalForAChartThatWaits(t *testing.T) {
	g := newChartRig(t, "")
	g.exec(`INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,run_id,proposed_at) VALUES('t','ws','page','sales','c','text',1,'{"n":3}','r','now')`)
	g.wrote("agent:a:run", "sales", map[string]string{"a": `{"n":10}`})
	if p := g.waiting("text"); p.CanShow || !p.CanAccept {
		t.Errorf("offered: %+v", p)
	}
	if err := g.decide("t", DecisionShow); !errors.Is(err, ErrProposalShowsMore) {
		t.Errorf("show: %v", err)
	}
	g.must("t", DecisionAccept)
	g.sees("accepted for the team,", "sales", "1: 2:")
}

func (g *diaryRig) refreshing(version, seen int64) bool {
	g.t.Helper()
	tx, err := g.db.BeginTx(g.t.Context(), nil)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	running, err := g.store().ChartRefreshingTx(g.t.Context(), tx, g.k, version, seen)
	if err != nil {
		g.t.Fatal(err)
	}
	return running
}

// Clients can have a version without data while the team works on the next one.
func TestAnApprovedVersionWithoutDataStopsNothing(t *testing.T) {
	g := newChartRig(t, "")
	g.wrote("agent:a:run", "sales", map[string]string{"a": `{"n":10}`})
	if _, err := g.v.Apply(t.Context(), g.k, VersionRequest{BaseVersion: 2, EntryPoint: "app.json", Files: map[string]VersionFile{
		"app.json": {Content: []byte(`{"title":"Sales","screens":[]}`), MediaType: "application/json"}}}, g.owner); err != nil {
		t.Fatal(err)
	}
	g.exec(`UPDATE artifact_client_releases SET version=3`)
	if _, set := g.read("sales"); set != nil {
		t.Errorf("%+v", set)
	}
	g.wrote("agent:a:run", "sales", map[string]string{"b": `{"n":20}`})
	if g.refreshing(3, 2) {
		t.Error("a version without data is refreshing")
	}
}

// Without clients there is nobody to keep an earlier form for.
func TestNoEarlierFormWithoutClients(t *testing.T) {
	g := newDiaryRig(t, false)
	g.waits = true
	g.wrote("owner", "diary", map[string]string{day: `{"title":"Beds"}`})
	g.wrote("agent:a:run", "diary", map[string]string{day: `{"title":"Second"}`})
	if docs, _ := g.read("diary"); docs[0].Show != ShowWaits || docs[0].Earlier || g.approvedForms() != 0 {
		t.Errorf("%+v, %d forms", docs[0], g.approvedForms())
	}
}

// What the owner hid stays hidden when the version for clients draws it in
// another way or not at all, also what is added in the meantime.
func TestAHiddenChartStaysHiddenInEveryVersion(t *testing.T) {
	const chart, table, cards = `{"type":"chart","source":{"collection":"sales"}}`, `{"type":"table","source":{"collection":"sales"}}`, `{"type":"cards","source":{"collection":"sales"}}`
	for name, blocks := range map[string]string{"table": table, "cards": cards, "none": `{"type":"text"}`} {
		t.Run(name, func(t *testing.T) {
			g := newChartRig(t, chart)
			g.wrote("agent:a:run", "sales", map[string]string{"a": `{"n":10}`})
			if err := g.show("sales", false); err != nil {
				t.Fatal(err)
			}
			g.release(2, blocks)
			g.wrote("owner", "sales", map[string]string{"b": `{"n":20}`, "c": `{"n":30}`})
			g.sees("added by the owner,", "sales", "")
			if _, set := g.read("sales"); set == nil || !set.Hidden || set.Waiting != 3 {
				t.Errorf("the owner reads %+v", set)
			}
			docs, _ := g.read("sales")
			if _, err := g.store().ShowEntry(t.Context(), g.k, "sales", "c", docs[2].Version, true, g.owner, func(context.Context, *sql.Tx, string, int) error { return nil }); !errors.Is(err, ErrEntryInSet) {
				t.Errorf("one row alone: %v", err)
			}
			g.release(3, chart)
			g.sees("the chart is back,", "sales", "")
			g.release(4, blocks)
			if err := g.show("sales", true); err != nil {
				t.Fatal(err)
			}
			g.sees("shown,", "sales", "10: 20: 30:")
			if _, set := g.read("sales"); set != nil {
				t.Errorf("after that %+v", set)
			}
		})
	}
}

// What was kept together counts row by row again once nothing of it waits.
func TestDataIsKeptAsAWholeOnlyWhileItWaits(t *testing.T) {
	const cards = `{"type":"cards","source":{"collection":"sales"}}`
	g := newChartRig(t, "")
	g.exec(`UPDATE artifact_data_documents SET shown_at='2026-12-22T00:00:00Z',shown_by_user_id='owner' WHERE id='b'`)
	g.wrote("editor", "sales", map[string]string{"a": `{"n":10}`})
	tx, err := g.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(KeepSetsTx(t.Context(), tx, g.k), tx.Commit()); err != nil {
		t.Fatal(err)
	}
	g.release(2, cards)
	if _, set := g.read("sales"); set == nil {
		t.Fatal("cards took the chart apart")
	}
	g.exec(`DELETE FROM artifact_data_documents WHERE id='a'`)
	g.wrote("editor", "sales", map[string]string{"c": `{"n":30}`})
	g.sees("a new card,", "sales", "2: 30:")
}

// A chart waits, the owner approves cards instead, and the rows that waited are
// deleted. A card that waits later holds back nothing else.
func TestAWaitingCardHoldsBackNothingElse(t *testing.T) {
	g := newChartRig(t, "")
	g.wrote("agent:a:run", "sales", map[string]string{"a": `{"n":10}`, "c": `{"n":30}`})
	tx, err := g.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(KeepSetsTx(t.Context(), tx, g.k), tx.Commit()); err != nil {
		t.Fatal(err)
	}
	g.release(2, `{"type":"cards","source":{"collection":"sales"}}`)
	remove := func(id string) {
		t.Helper()
		docs, _ := g.read("sales")
		for _, d := range docs {
			if d.ID == id {
				if err := g.store().DeleteRow(t.Context(), g.k, "sales", id, d.Version, g.owner, func(context.Context, *sql.Tx, string) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	remove("a")
	if _, set := g.read("sales"); set == nil {
		t.Error("one row still waits, and the data is not whole any more")
	}
	remove("c")
	g.wrote("agent:a:run", "sales", map[string]string{"d": `{"n":40}`})
	g.wrote("editor", "sales", map[string]string{"e": `{"n":50}`})
	g.sees("one card waits,", "sales", "2: 50:")
	if _, set := g.read("sales"); set != nil {
		t.Errorf("all of it waits: %+v", set)
	}
}

// The owner's App asks every few seconds. Nothing waits most of the time, and
// then it does not stand in the way of a write.
func TestNothingWaitsIsReadBesideAWrite(t *testing.T) {
	g := newDiaryRig(t, true)
	tx, err := g.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`UPDATE document_writer_fence SET seq=seq WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if none, err := g.store().NothingProposed(ctx, g.k, g.owner); err != nil || !none {
		t.Errorf("nothing waits: %t %v", none, err)
	}
	if none, err := g.store().NothingProposed(ctx, g.k, as("editor")); err != nil || none {
		t.Errorf("somebody else is told %t %v", none, err)
	}
	_ = tx.Rollback()
	g.exec(`INSERT INTO artifact_entry_proposals(id,workspace_id,page_id,collection,document_id,kind,version,value_json,run_id,proposed_at) VALUES('t','ws','page','diary','c','text',1,'{}','r','now')`)
	if none, err := g.store().NothingProposed(t.Context(), g.k, g.owner); err != nil || none {
		t.Errorf("one waits: %t %v", none, err)
	}
}
