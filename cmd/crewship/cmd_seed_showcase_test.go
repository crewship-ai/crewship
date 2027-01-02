package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// A 64-hex session value built at run time, so no literal resembles a credential.
var showcaseTestToken, showcaseShareToken = strings.Repeat("5a", 32), strings.Repeat("7b", 32)

const showcaseTestWS = "cshowcasewsabcdefghi"

// showcaseKnobs turn one capability off the way a real server refuses it.
type showcaseKnobs struct {
	wordNative, gridNative bool
	gridMode               string
	statusCode             int            // documents/status; 0 = 200
	initializeStatus       int            // 0 = 201
	edited                 string         // version a person saved before the sharing
	sharePage              string         // another page took the address
	calculating            int            // how often a new Sheet refuses to be shared
	releaseStatus          map[string]int // application -> lease release refusal
	releaseMessage         string         // its sentence
	flagStatus             int            // override PUT; 0 = 200
	artifactStatus         map[string]int // slug -> create refusal
	dataStatus             int            // data batch POST; 0 = 200
	filesStatus            int            // attaching files; 0 = 200
	shareStatus            int            // artifact share; 0 = 200
	shareOpens             bool           // the share would let somebody in
	grantStatus            int            // Read for the workspace; 0 = 200
	fileApps               bool           // documents/status craft_files: PDF, CAD and FigCraft installed
	deck                   bool           // with fileApps: DeckCraft installed too
}

type fakeShowcasePage struct {
	native   string
	artifact bool
	panels   int
	data     map[string]int
	version  int
	files    []string
	sources  any // the files of the manifest
	shared   int
	readers  string
	// Sharing a document: its edit lease is held, and how often it still refuses.
	leased      bool
	calculating int
}

type fakeShowcaseFlag struct {
	enabled  bool
	override *bool
}

// showcaseServer is a stateful fake of the routes the showcase phase uses, so
// a second run sees what the first one left behind.
type showcaseServer struct {
	mu       *sync.Mutex
	knobs    showcaseKnobs
	pages    map[string]*fakeShowcasePage
	flags    map[string]*fakeShowcaseFlag
	calls    []string
	released map[string]string // slug -> generation
	session  map[string]bool   // slug -> X-Craft-Session matched on release
	// The first initialization takes this long: its editor is being prepared.
	slowInitialize time.Duration
}

func newShowcaseServer(k showcaseKnobs) *showcaseServer {
	s := &showcaseServer{mu: &sync.Mutex{}, knobs: k, pages: map[string]*fakeShowcasePage{},
		flags: map[string]*fakeShowcaseFlag{}, released: map[string]string{}, session: map[string]bool{}}
	for _, key := range seeddata.ShowcaseFeatureFlags {
		if key != "craft_version_history" { // undefined on a fresh install
			s.flags[key] = &fakeShowcaseFlag{}
		}
	}
	return s
}

func (s *showcaseServer) setKnobs(k showcaseKnobs) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.knobs, s.calls = k, nil
}

// fill makes every catalogue slug hold complete content.
func (s *showcaseServer) fill() {
	for _, c := range seeddata.ShowcaseCrafts {
		s.pages[c.Slug] = &fakeShowcasePage{native: c.Application}
	}
	for _, a := range seeddata.ShowcaseApps {
		p := &fakeShowcasePage{artifact: true, version: 1, data: map[string]int{}}
		for collection := range a.Files().Rows {
			p.data[collection] = 3
		}
		if len(a.Files().Attached) > 0 {
			p.version, p.files = 2, []string{"one.jpg"}
		}
		s.pages[a.Slug] = p
	}
}

func (s *showcaseServer) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		path := r.URL.Path
		s.mu.Lock()
		defer s.mu.Unlock()
		k := s.knobs
		s.calls = append(s.calls, r.Method+" "+path)
		if r.URL.Query().Get("workspace_id") != showcaseTestWS {
			t.Errorf("%s %s outside the seeded workspace (workspace_id=%q)", r.Method, path, r.URL.Query().Get("workspace_id"))
		}
		reply := func(status int, body any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(body)
		}
		refuse := func(status int) { reply(status, map[string]string{"error": "refused by test"}) }
		switch {
		case r.Method == "GET" && path == "/api/v1/documents/status":
			if k.statusCode != 0 {
				refuse(k.statusCode)
				return
			}
			body := map[string]any{"enabled": false, "wordcraft_native": k.wordNative, "gridcraft_native": k.gridNative, "applications": map[string]string{"gridcraft": k.gridMode}}
			if k.fileApps {
				body["craft_files"] = map[string]bool{"pdfcraft": true, "cadcraft": true, "figcraft": true, "deckcraft": k.deck}
			}
			reply(200, body)
		case r.Method == "GET" && path == "/api/v1/feature-flags":
			var list []map[string]any
			for key, f := range s.flags {
				item := map[string]any{"key": key, "enabled": f.enabled}
				if f.override != nil {
					item["override_enabled"] = *f.override
				}
				list = append(list, item)
			}
			reply(200, list)
		case r.Method == "POST" && path == "/api/v1/feature-flags":
			var body struct {
				Key     string `json:"key"`
				Enabled bool   `json:"enabled"`
			}
			_ = json.Unmarshal(raw, &body)
			if body.Enabled {
				t.Errorf("flag %s defined ON instance-wide; the seed may only define it OFF", body.Key)
			}
			if _, ok := s.flags[body.Key]; ok {
				refuse(409)
				return
			}
			s.flags[body.Key] = &fakeShowcaseFlag{}
			reply(201, map[string]any{"key": body.Key})
		case r.Method == "PUT" && strings.HasPrefix(path, "/api/v1/feature-flags/") && strings.HasSuffix(path, "/override"):
			key := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v1/feature-flags/"), "/override")
			f, ok := s.flags[key]
			if k.flagStatus != 0 || !ok {
				refuse(map[bool]int{true: k.flagStatus, false: 404}[k.flagStatus != 0])
				return
			}
			on := true
			f.override = &on
			reply(200, map[string]bool{"enabled": true})
		case r.Method == "POST" && path == "/api/v1/pages":
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			if body["allow_empty"] != true {
				t.Errorf("craft page %v created without allow_empty", body["slug"])
			}
			s.pages[body["slug"].(string)] = &fakeShowcasePage{}
			reply(201, map[string]any{"slug": body["slug"]})
		case r.Method == "POST" && path == "/api/v1/pages/artifacts":
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			slug, _ := body["slug"].(string)
			if st := k.artifactStatus[slug]; st != 0 {
				refuse(st)
				return
			}
			if body["name"] == "" || body["entrypoint"] == nil || body["files"] == nil {
				t.Errorf("artifact %s: incomplete manifest %v", slug, body)
			}
			s.pages[slug] = &fakeShowcasePage{artifact: true, version: 1, data: map[string]int{}, sources: body["files"]}
			reply(201, map[string]any{"slug": slug, "version": 1})
		case strings.HasPrefix(path, "/api/v1/pages/"):
			slug, tail, _ := strings.Cut(strings.TrimPrefix(path, "/api/v1/pages/"), "/")
			p := s.pages[slug]
			if p == nil {
				refuse(404)
				return
			}
			switch {
			case r.Method == "GET" && tail == "":
				panels := make([]any, p.panels)
				reply(200, map[string]any{"slug": slug, "native_craft_application": p.native, "has_artifact_project": p.artifact, "panels": panels})
			case r.Method == "POST" && tail == "craft/initialize":
				if s.slowInitialize > 0 {
					time.Sleep(s.slowInitialize)
					s.slowInitialize = 0
				}
				if k.initializeStatus != 0 {
					refuse(k.initializeStatus)
					return
				}
				if p.native != "" || p.artifact || p.panels > 0 {
					t.Errorf("initialize %s on a Page that already holds content", slug)
				}
				var body struct {
					Application string `json:"application_id"`
					Bytes       []byte `json:"bytes"`
				}
				if err := json.Unmarshal(raw, &body); err != nil || len(body.Bytes) == 0 {
					t.Errorf("initialize %s: missing document bytes", slug)
				} else if body.Application == "gridcraft" && !bytes.HasPrefix(body.Bytes, []byte("PK\x03\x04")) {
					t.Errorf("initialize %s: a Sheet must start from an xlsx workbook", slug)
				} else if craftapps.IsFileApp(body.Application) {
					if app, _ := craftapps.Lookup(body.Application); len(app.Files) == 0 {
						t.Errorf("initialize %s: %s has no file kind", slug, body.Application)
					}
				} else if body.Application != "gridcraft" && !json.Valid(body.Bytes) {
					t.Errorf("initialize %s: bytes are not the native JSON document", slug)
				}
				p.native, p.calculating = body.Application, k.calculating
				reply(201, map[string]string{"session_token": showcaseTestToken, "session_id": "sess-" + slug,
					"application_id": body.Application, "page_id": "pg-" + slug, "generation": "3", "version": "1"})
			case r.Method == "POST" && tail == "craft/sessions":
				reply(201, map[string]string{"session_token": showcaseShareToken, "session_id": "share-" + slug, "page_id": k.sharePage + "pg-" + slug, "application_id": p.native})
			case r.Method == "POST" && tail == "craft/lease":
				p.leased = r.Header.Get("X-Craft-Session") == showcaseShareToken
				reply(200, map[string]any{"mine": true, "generation": "4"})
			case r.Method == "GET" && tail == "craft/document":
				version := "1"
				if p.native == "gridcraft" {
					version = "2" // with the results the server filled in
				}
				if k.edited != "" {
					version = k.edited
				}
				reply(200, map[string]any{"version": version, "applicationId": p.native, "enginePin": "pin", "bytes": []byte("x")})
			case r.Method == "POST" && tail == "craft/document/share":
				if k.shareStatus != 0 {
					refuse(k.shareStatus)
					return
				}
				if p.native == "gridcraft" && p.calculating > 0 {
					p.calculating--
					reply(409, map[string]string{"error": "being calculated", "code": api.CraftSheetReasonCalculating})
					return
				}
				var got craftShareSelection
				version := "1"
				if p.native == "gridcraft" {
					version = "2"
				}
				if want := (craftShareSelection{showcaseTestWS, "pg-" + slug, p.native, "pin", "share-" + slug, "4", version, version}); json.Unmarshal(raw, &got) != nil || got != want || !p.leased {
					t.Errorf("share of %s = %+v, want %+v", slug, got, want)
				}
				p.shared = 2
				reply(200, map[string]any{})
			case r.Method == "POST" && tail == "craft/lease/release" && r.Header.Get("X-Craft-Session") == showcaseShareToken:
				s.calls[len(s.calls)-1] = "POST lease release after sharing"
				p.leased = false
				reply(200, map[string]any{})
			case r.Method == "POST" && tail == "craft/lease/release":
				var body map[string]string
				_ = json.Unmarshal(raw, &body)
				s.released[slug] = body["generation"]
				s.session[slug] = r.Header.Get("X-Craft-Session") == showcaseTestToken
				if status := k.releaseStatus[p.native]; status != 0 {
					message := k.releaseMessage
					if message == "" {
						message = "refused by test"
					}
					reply(status, map[string]string{"error": message})
					return
				}
				reply(200, map[string]any{})
			case strings.HasPrefix(tail, "artifact/data/"):
				coll := strings.TrimPrefix(tail, "artifact/data/")
				if r.Method == "GET" {
					if r.URL.Query().Get("version") != "1" {
						t.Errorf("data read %s without the batch's code version", path)
					}
					reply(200, map[string]any{"documents": make([]map[string]any, p.data[coll])})
					return
				}
				if k.dataStatus != 0 {
					refuse(k.dataStatus)
					return
				}
				batch, err := artifacts.DecodeDataBatch(raw)
				if err != nil {
					t.Errorf("data batch %s: %v", path, err)
				}
				if p.data[coll] > 0 {
					t.Errorf("data batch %s over existing documents", path)
				}
				p.data[coll] = len(batch.Documents)
				reply(200, map[string]any{})
			case r.Method == "GET" && tail == "artifact":
				reply(200, map[string]any{"latest_version": p.version, "can_write": true, "attached_files": make([]map[string]any, len(p.files)), "manifest": map[string]any{"files": p.sources}})
			case r.Method == "POST" && tail == "artifact/share":
				var share struct {
					Base    int    `json:"base_version"`
					Version int    `json:"version"`
					DryRun  bool   `json:"dry_run"`
					Confirm bool   `json:"confirm"`
					Token   string `json:"review_token"`
				}
				if k.shareStatus != 0 {
					refuse(k.shareStatus)
					return
				}
				if json.Unmarshal(raw, &share) != nil || share.Base != p.version || share.Version != p.version {
					t.Errorf("share of %s at version %d: %s", slug, p.version, raw)
				}
				if share.DryRun {
					reply(200, map[string]any{"ends_private": true, "version": share.Version, "subjects": []any{}, "folder_agents": "none", "withheld_crews": k.shareOpens, "review_token": "read-" + slug})
					return
				}
				if !share.Confirm || share.Token != "read-"+slug || k.shareOpens {
					t.Errorf("share of %s without its list: %s", slug, raw)
				}
				p.shared = share.Version
				reply(200, map[string]any{"shared_version": share.Version})
			case r.Method == "PUT" && tail == "grants":
				if p.shared == 0 {
					t.Errorf("%s opened to readers before a version is shared", slug)
				}
				if k.grantStatus != 0 {
					refuse(k.grantStatus)
					return
				}
				p.readers = string(bytes.TrimSpace(raw))
				reply(200, map[string]any{})
			case r.Method == "POST" && tail == "artifact/files":
				if k.filesStatus != 0 {
					refuse(k.filesStatus)
					return
				}
				s.attach(t, slug, p, r.Header.Get("Content-Type"), raw)
				reply(200, map[string]any{"version": p.version, "added": len(p.files)})
			default:
				t.Errorf("unexpected %s %s", r.Method, path)
				refuse(404)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, path)
			refuse(404)
		}
	})
}

// attach reads the form as the server does: the change first, then the files in
// the order it names them.
func (s *showcaseServer) attach(t *testing.T, slug string, p *fakeShowcasePage, contentType string, raw []byte) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Errorf("files of %s: %v", slug, err)
		return
	}
	form := multipart.NewReader(bytes.NewReader(raw), params["boundary"])
	var change struct {
		BaseVersion int `json:"base_version"`
		Add         []struct{ Path string }
	}
	part, err := form.NextPart()
	if err != nil || part.FormName() != "change" || json.NewDecoder(part).Decode(&change) != nil || change.BaseVersion != p.version {
		t.Errorf("files of %s: change %+v for version %d: %v", slug, change, p.version, err)
		return
	}
	for collection, n := range p.data {
		if n == 0 {
			t.Errorf("files of %s attached before the rows of %s", slug, collection)
		}
	}
	for _, f := range change.Add {
		part, err := form.NextPart()
		if err != nil || part.FormName() != "file" || part.FileName() != path.Base(f.Path) {
			t.Errorf("files of %s: no file for %s: %v", slug, f.Path, err)
			return
		}
		if content, _ := io.ReadAll(part); len(content) == 0 {
			t.Errorf("files of %s: %s is empty", slug, f.Path)
		}
		p.files = append(p.files, f.Path)
	}
	if _, err := form.NextPart(); err != io.EOF {
		t.Errorf("files of %s: more files than names", slug)
	}
	p.version++
}

func (s *showcaseServer) count(match func(string) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if match(c) {
			n++
		}
	}
	return n
}

func exactly(call string) func(string) bool { return func(c string) bool { return c == call } }
func postSuffix(suffix string) func(string) bool {
	return func(c string) bool { return strings.HasPrefix(c, "POST ") && strings.HasSuffix(c, suffix) }
}
func prefixed(prefix string) func(string) bool {
	return func(c string) bool { return strings.HasPrefix(c, prefix) }
}

// showcaseWant is one run's expected outcome and request counts.
type showcaseWant struct {
	stats                                                                          showcaseStats
	pageCreates, initializes, releases, appCreates, dataWrites, uploads, overrides int
	lines                                                                          []string
}

func runShowcaseOnce(t *testing.T, s *showcaseServer, url string, want showcaseWant) {
	t.Helper()
	var out bytes.Buffer
	stats, err := seedShowcase(context.Background(), cli.NewClient(url, "tok", showcaseTestWS), &out)
	if err != nil {
		t.Fatalf("seedShowcase returned %v; the phase is fail-soft\n%s", err, out.String())
	}
	if stats != want.stats {
		t.Errorf("stats = %+v, want %+v\n%s", stats, want.stats, out.String())
	}
	checks := []struct {
		what      string
		got, want int
	}{
		{"page creates", s.count(exactly("POST /api/v1/pages")), want.pageCreates},
		{"initializes", s.count(postSuffix("/craft/initialize")), want.initializes},
		{"lease releases", s.count(postSuffix("/craft/lease/release")), want.releases},
		{"App creates", s.count(exactly("POST /api/v1/pages/artifacts")), want.appCreates},
		{"data writes", s.count(func(c string) bool { return strings.HasPrefix(c, "POST ") && strings.Contains(c, "/artifact/data/") }), want.dataWrites},
		{"uploads", s.count(postSuffix("/artifact/files")), want.uploads},
		{"flag overrides", s.count(prefixed("PUT /api/v1/feature-flags/")), want.overrides},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d\ncalls: %v", c.what, c.got, c.want, s.calls)
		}
	}
	for _, line := range want.lines {
		if !strings.Contains(out.String(), line) {
			t.Errorf("output lacks %q\n%s", line, out.String())
		}
	}
	for slug, gen := range s.released {
		if gen != "3" || !s.session[slug] {
			t.Errorf("%s: release sent generation %q, session header ok=%v; want the admission's generation and token", slug, gen, s.session[slug])
		}
	}
	if strings.Contains(out.String(), showcaseTestToken) || strings.Contains(out.String(), showcaseShareToken) {
		t.Error("the native session token was printed")
	}
}

var allOn = showcaseKnobs{wordNative: true, gridNative: true}

// showcaseFileCrafts counts the showcase files of file applications (PDF, CAD, FigCraft, presentation).
func showcaseFileCrafts() int {
	n := 0
	for _, c := range seeddata.ShowcaseCrafts {
		if c.Application != "wordcraft" && c.Application != "gridcraft" {
			n++
		}
	}
	return n
}

func TestSeedShowcase_Phase(t *testing.T) {
	// What the catalogue holds: documents are Word and Sheet, files the other applications.
	count := map[string]int{}
	for _, c := range seeddata.ShowcaseCrafts {
		count[c.Application]++
	}
	word, grid, deck := count["wordcraft"], count["gridcraft"], count["deckcraft"]
	docs, files, all := word+grid, showcaseFileCrafts(), len(seeddata.ShowcaseApps)
	rows, uploads, officeRows := 0, 0, 0
	for _, a := range seeddata.ShowcaseApps {
		content := a.Files()
		rows += len(content.Rows)
		if len(content.Attached) > 0 {
			uploads++
		}
		if a.Slug == "harbour-office" {
			officeRows = len(content.Rows)
		}
	}
	apps := func(w showcaseWant) showcaseWant {
		w.stats.Created += all
		w.appCreates, w.dataWrites, w.uploads, w.overrides = all, rows, uploads, 5
		return w
	}
	full := apps(showcaseWant{stats: showcaseStats{Created: docs}, pageCreates: docs, initializes: docs, releases: docs,
		lines: []string{"+ feature flag craft_version_history enabled for workspace " + showcaseTestWS, "+ first-week", "+ meet-crewship"}})
	appsOnly := apps(showcaseWant{stats: showcaseStats{Unavailable: docs}})
	cases := []struct {
		name  string
		setup func(*showcaseServer)
		runs  []showcaseKnobs
		want  []showcaseWant
	}{
		{name: "administrator closed GridCraft", runs: []showcaseKnobs{{wordNative: true, gridMode: "closed"}},
			want: []showcaseWant{apps(showcaseWant{stats: showcaseStats{Created: word, Unavailable: grid, ClosedGrid: grid}, pageCreates: word, initializes: word, releases: word})}},
		{name: "administrator opened GridCraft", runs: []showcaseKnobs{{wordNative: true, gridNative: true, gridMode: "open"}}, want: []showcaseWant{full}},
		{name: "everything available", runs: []showcaseKnobs{allOn}, want: []showcaseWant{full}},
		{
			name: "file applications installed seed a PDF, a CAD drawing and a FigCraft file", runs: []showcaseKnobs{{wordNative: true, gridNative: true, fileApps: true}},
			want: []showcaseWant{apps(showcaseWant{stats: showcaseStats{Created: docs + files - deck, Unavailable: deck, UnavailableFiles: deck}, pageCreates: docs + files - deck, initializes: docs + files - deck, releases: docs + files - deck,
				lines: []string{"+ crewship-on-one-page", "+ harbour-office-plan", "+ crewship-on-your-phone",
					"= meet-crewship-presentation: skipped (Presentation (DeckCraft) is not available on this server)"}})},
		},
		{
			name: "DeckCraft installed later adds the presentation only",
			runs: []showcaseKnobs{{wordNative: true, gridNative: true, fileApps: true}, {wordNative: true, gridNative: true, fileApps: true, deck: true}},
			want: []showcaseWant{
				apps(showcaseWant{stats: showcaseStats{Created: docs + files - deck, Unavailable: deck, UnavailableFiles: deck}, pageCreates: docs + files - deck, initializes: docs + files - deck, releases: docs + files - deck}),
				{stats: showcaseStats{Created: deck, Skipped: docs + files - deck + all}, pageCreates: deck, initializes: deck, releases: deck, lines: []string{"+ meet-crewship-presentation"}},
			},
		},
		{
			name: "native craft unavailable skips documents only", runs: []showcaseKnobs{{}},
			want: []showcaseWant{func() showcaseWant {
				w := appsOnly
				w.lines = []string{"= first-week: skipped (native Word (WordCraft) is not available on this server)"}
				return w
			}()},
		},
		{
			name: "status check failure is not reported as unavailable", runs: []showcaseKnobs{{statusCode: 500}},
			want: []showcaseWant{func() showcaseWant {
				w := appsOnly
				w.lines = []string{"= crew-cost-plan: skipped (native document status check failed: 500"}
				return w
			}()},
		},
		{
			name: "a refused App is skipped alone", runs: []showcaseKnobs{{artifactStatus: map[string]int{"harbour-office": 404}}},
			want: []showcaseWant{{stats: showcaseStats{Created: all - 1, Unavailable: docs + 1}, appCreates: all, dataWrites: rows - officeRows, uploads: uploads - 1, overrides: 5}},
		},
		{
			name: "feature flags forbidden does not stop the phase", runs: []showcaseKnobs{{flagStatus: 403}},
			want: []showcaseWant{func() showcaseWant {
				w := appsOnly
				w.lines = []string{"! showcase feature flags not enabled: "}
				return w
			}()},
		},
		{
			name: "a workspace that switched a flag off keeps it off",
			setup: func(s *showcaseServer) {
				off := false
				s.flags["artifact_interactive"].override = &off
				s.flags["gridcraft_editor"].enabled = true
			},
			runs: []showcaseKnobs{allOn},
			want: []showcaseWant{func() showcaseWant {
				w := full
				w.overrides, w.lines = 3, []string{"= feature flags left off (this workspace disabled them): artifact_interactive"}
				return w
			}()},
		},
		{
			name: "existing content is never touched", setup: func(s *showcaseServer) { s.fill() },
			runs: []showcaseKnobs{allOn},
			want: []showcaseWant{{stats: showcaseStats{Skipped: docs + all}, overrides: 5}},
		},
		{
			name: "somebody's own App at the address of a sample gets nothing",
			setup: func(s *showcaseServer) {
				for _, a := range seeddata.ShowcaseApps {
					own := []map[string]string{{"path": "app.json", "content": `{"title":"Mine"}`}, {"path": "dashboard.json", "content": string(a.Files().Sources["dashboard.json"])}}
					s.pages[a.Slug] = &fakeShowcasePage{artifact: true, version: 1, data: map[string]int{}, sources: own}
				}
			},
			runs: []showcaseKnobs{{}},
			want: []showcaseWant{{stats: showcaseStats{Skipped: all, Unavailable: docs}, overrides: 5,
				lines: []string{"= harbour-office: left as it is (another App has this address)"}}},
		},
		{
			name: "an App somebody changed is not finished again",
			setup: func(s *showcaseServer) {
				for _, a := range seeddata.ShowcaseApps {
					s.pages[a.Slug] = &fakeShowcasePage{artifact: true, version: 3, data: map[string]int{}}
				}
			},
			runs: []showcaseKnobs{{}},
			want: []showcaseWant{{stats: showcaseStats{Skipped: all, Unavailable: docs}, overrides: 5}},
		},
		{
			// A refused step is retried by the next run, which finishes the
			// item instead of skipping its slug forever.
			name: "refused steps are completed by the next run",
			runs: []showcaseKnobs{
				{wordNative: true, gridNative: true, initializeStatus: 503, dataStatus: 503},
				{wordNative: true, gridNative: true, filesStatus: 503},
				allOn,
				allOn,
			},
			want: []showcaseWant{
				{stats: showcaseStats{Incomplete: docs + all}, pageCreates: docs, initializes: docs, appCreates: all, dataWrites: all, overrides: 5,
					lines: []string{"! first-week: incomplete (native Word (WordCraft) refused initialization", "! crew-at-work: incomplete (data crews not written"}},
				{stats: showcaseStats{Completed: docs + all - uploads, Incomplete: uploads}, initializes: docs, releases: docs, dataWrites: rows, uploads: uploads,
					lines: []string{"+ first-week: completed (an earlier seed left it incomplete)", "! harbour-office: incomplete (files not attached"}},
				{stats: showcaseStats{Completed: uploads, Skipped: docs + all - uploads}, uploads: uploads},
				{stats: showcaseStats{Skipped: docs + all}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newShowcaseServer(tc.runs[0])
			if tc.setup != nil {
				tc.setup(s)
			}
			srv := httptest.NewServer(s.handler(t))
			defer srv.Close()
			for i, knobs := range tc.runs {
				s.setKnobs(knobs)
				want := tc.want[i]
				if !knobs.fileApps {
					// Without craft_files the PDF, CAD, FigCraft and presentation files are skipped as unavailable.
					want.stats.Unavailable += showcaseFileCrafts()
					if knobs.statusCode == 0 || knobs.statusCode == http.StatusOK {
						want.stats.UnavailableFiles = showcaseFileCrafts()
					}
				}
				runShowcaseOnce(t, s, srv.URL, want)
			}
		})
	}
}

// The flags have to be created before the first override: craft_version_history
// has no instance-wide definition on a fresh install.
func TestSeedShowcase_CreatesFlagDefinitionBeforeOverride(t *testing.T) {
	t.Parallel()
	s := newShowcaseServer(showcaseKnobs{})
	srv := httptest.NewServer(s.handler(t))
	defer srv.Close()
	if _, err := seedShowcase(context.Background(), cli.NewClient(srv.URL, "tok", showcaseTestWS), io.Discard); err != nil {
		t.Fatal(err)
	}
	created, overridden := -1, -1
	for i, c := range s.calls {
		if c == "POST /api/v1/feature-flags" && created < 0 {
			created = i
		}
		if c == "PUT /api/v1/feature-flags/craft_version_history/override" {
			overridden = i
		}
	}
	if created < 0 || overridden < 0 || created > overridden {
		t.Errorf("create at %d, override at %d; want the definition created first\n%v", created, overridden, s.calls)
	}
}

func TestSeedShowcase_CancelledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := seedShowcase(ctx, cli.NewClient("http://127.0.0.1:1", "tok", showcaseTestWS), io.Discard); err != context.Canceled {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// WordCraft formatting runs partition each paragraph into UTF-8 byte slices.
func TestShowcaseWordRunLengths(t *testing.T) {
	type block struct {
		Kind string
		Text string
		Runs []struct{ Len int }
		Rows []struct{ Cells []struct{ Blocks []block } }
	}
	var check func(*testing.T, []block)
	check = func(t *testing.T, blocks []block) {
		t.Helper()
		for _, b := range blocks {
			if b.Kind == "para" {
				remaining := b.Text
				for _, run := range b.Runs {
					if run.Len < 0 || run.Len > len(remaining) || !utf8.ValidString(remaining[:run.Len]) {
						t.Fatalf("invalid run of %d bytes in %q", run.Len, b.Text)
					}
					remaining = remaining[run.Len:]
				}
				if remaining != "" {
					t.Errorf("formatting runs leave %q uncovered in %q", remaining, b.Text)
				}
			}
			for _, row := range b.Rows {
				for _, cell := range row.Cells {
					check(t, cell.Blocks)
				}
			}
		}
	}
	for _, c := range seeddata.ShowcaseCrafts {
		if c.Application != "wordcraft" {
			continue
		}
		t.Run(c.File, func(t *testing.T) {
			var doc struct{ Body []block }
			if err := json.Unmarshal(seeddata.ShowcaseFile(c.File), &doc); err != nil {
				t.Fatal(err)
			}
			check(t, doc.Body)
		})
	}
}

// The catalogue is the contract with seed-showcase.sh: the same slugs, names
// and files, every file embedded and shaped as its endpoint takes it.
func TestShowcaseCatalogue_FilesExist(t *testing.T) {
	t.Parallel()
	wantSlugs := []string{
		"template-weekly-report", "template-meeting-notes", "margins-and-stock", "spring-catalogue", "cloud-costs", "incident-report", "it-quarter",
		"campaign-budget", "spring-banners", "campaign-pitch", "quote-calculation", "bracket-quote", "motor-bracket", "payment-matching", "papers-request",
		"client-month-summary", "handover-protocol", "how-to-share",
		"first-week", "crew-cost-plan", "cenova-nabidka", "crewship-on-one-page", "harbour-office-plan", "crewship-on-your-phone",
		"meet-crewship-presentation",
		"product-lamp", "shop-morning", "service-status", "client-report", "part-bracket", "month-close", "app-blocks", "showroom", "crew-watch",
		"harbour-office", "crew-at-work", "crewship-explained", "meet-crewship",
	}
	var got []string
	seen := map[string]bool{}
	for _, c := range seeddata.ShowcaseCrafts {
		got = append(got, c.Slug)
		if _, ok := craftapps.Lookup(c.Application); !ok {
			t.Errorf("%s: application %q", c.Slug, c.Application)
		}
		raw := seeddata.ShowcaseFile(c.File)
		switch c.Application {
		case "pdfcraft", "cadcraft", "figcraft", "deckcraft":
			// A file application keeps the file itself; it must be a kind its application opens.
			app, _ := craftapps.Lookup(c.Application)
			if _, ok := app.FileKindOf(c.File); !ok || len(raw) > craftNativeBytesLimit {
				t.Errorf("%s: %s is not a %s file within the limit", c.Slug, c.File, app.Label)
			}
		case "gridcraft":
			// The server keeps Sheets as workbook files and refuses native JSON.
			if !bytes.HasPrefix(raw, []byte("PK\x03\x04")) || !strings.HasSuffix(c.File, ".xlsx") || len(raw) > craftNativeBytesLimit {
				t.Errorf("%s: %s is not an xlsx workbook within the limit", c.Slug, c.File)
			}
		default:
			if !json.Valid(raw) || len(raw) > craftNativeBytesLimit {
				t.Errorf("%s: %s is not a native JSON document within the limit", c.Slug, c.File)
			}
		}
	}
	for _, a := range seeddata.ShowcaseApps {
		got = append(got, a.Slug)
		checkShowcaseApp(t, a)
	}
	if !slices.Equal(got, wantSlugs) {
		t.Errorf("slugs = %v, want %v", got, wantSlugs)
	}
	for _, s := range got {
		if seen[s] {
			t.Errorf("duplicate slug %s", s)
		}
		seen[s] = true
	}
	for _, p := range seeddata.Pages {
		if seen[p.Slug] {
			t.Errorf("showcase slug %s collides with a demo Page", p.Slug)
		}
	}
}

// An App this run finished is open to the workspace at its last version; one
// that was there keeps what its owner chose, and a refusal fails nothing.
func TestSeedShowcase_SharesOnlyWhatItMade(t *testing.T) {
	run := func(s *showcaseServer) string {
		t.Helper()
		srv := httptest.NewServer(s.handler(t))
		defer srv.Close()
		var out bytes.Buffer
		if stats, err := seedShowcase(t.Context(), cli.NewClient(srv.URL, "tok", showcaseTestWS), &out); err != nil || stats.Incomplete != 0 {
			t.Fatalf("%+v %v", stats, err)
		}
		return out.String()
	}
	s := newShowcaseServer(showcaseKnobs{})
	mine := seeddata.ShowcaseApps[1].Slug
	s.pages[mine] = &fakeShowcasePage{artifact: true, version: 3, data: map[string]int{}}
	run(s)
	for _, a := range seeddata.ShowcaseApps {
		p := s.pages[a.Slug]
		if a.Slug == mine {
			if p.shared != 0 || p.readers != "" {
				t.Errorf("%s was there before and got shared", a.Slug)
			}
			continue
		}
		if p.shared != p.version || p.readers != `{"subject_type":"workspace","subject":"","level":"read"}` {
			t.Errorf("%s: version %d, shared %d, readers %s", a.Slug, p.version, p.shared, p.readers)
		}
	}
	// Refused, or it would let in somebody the seed did not choose.
	for _, knobs := range []showcaseKnobs{{shareStatus: 403}, {shareOpens: true}} {
		s = newShowcaseServer(knobs)
		out := run(s)
		for _, a := range seeddata.ShowcaseApps {
			if p := s.pages[a.Slug]; p.shared != 0 || p.readers != "" || !strings.Contains(out, a.Slug+": created, but not shared with the workspace") {
				t.Errorf("%s: %+v\n%s", a.Slug, p, out)
			}
		}
	}
}

// A document this run created is shared at its saved version and everybody may
// edit it: a drawing or a design opens for nobody with Read alone.
func TestSeedShowcase_SharesTheDocumentsItMade(t *testing.T) {
	wait, retry := showcaseShareWait, showcaseShareRetry
	showcaseShareRetry = time.Millisecond
	t.Cleanup(func() { showcaseShareWait, showcaseShareRetry = wait, retry })
	all := showcaseKnobs{wordNative: true, gridNative: true, fileApps: true, deck: true}
	refused, never := all, all
	refused.shareStatus = 403
	never.calculating = 1 << 30
	edited, replaced := all, all
	edited.edited = "3"
	replaced.sharePage = "other-"
	for name, tc := range map[string]struct {
		knobs  showcaseKnobs
		wait   time.Duration
		shared func(application string) bool
	}{
		"ready":              {all, time.Minute, func(string) bool { return true }},
		"refused":            {refused, time.Minute, func(string) bool { return false }},
		"edited since":       {edited, time.Minute, func(string) bool { return false }},
		"replaced since":     {replaced, time.Minute, func(string) bool { return false }},
		"never calculated":   {never, 20 * time.Millisecond, func(application string) bool { return application != "gridcraft" }},
		"calculated in time": {func() showcaseKnobs { k := all; k.calculating = 3; return k }(), time.Minute, func(string) bool { return true }},
	} {
		t.Run(name, func(t *testing.T) {
			showcaseShareWait = tc.wait
			s := newShowcaseServer(tc.knobs)
			mine := seeddata.ShowcaseCrafts[0].Slug
			s.pages[mine] = &fakeShowcasePage{native: "wordcraft"}
			srv := httptest.NewServer(s.handler(t))
			defer srv.Close()
			for run := range 2 {
				var out bytes.Buffer
				if _, err := seedShowcase(t.Context(), cli.NewClient(srv.URL, "tok", showcaseTestWS), &out); err != nil {
					t.Fatal(err)
				}
				for _, c := range seeddata.ShowcaseCrafts {
					p, want := s.pages[c.Slug], tc.shared(c.Application) && c.Slug != mine
					readers := ""
					if want {
						readers = `{"subject_type":"workspace","subject":"","level":"write"}`
					}
					said := strings.Contains(out.String(), c.Slug+": created, but not shared with the workspace")
					if (p.shared == 2) != want || p.readers != readers || p.leased || said != (run == 0 && !want && c.Slug != mine) {
						t.Errorf("run %d, %s: %+v, said %v", run, c.Slug, p, said)
					}
				}
			}
		})
	}
}

// A server that has just started prepares an editor during the first request
// for it. That document is created and shared like the others.
func TestSeedShowcase_WaitsForAnEditorBeingPrepared(t *testing.T) {
	s := newShowcaseServer(showcaseKnobs{wordNative: true})
	s.slowInitialize = 1500 * time.Millisecond
	srv := httptest.NewServer(s.handler(t))
	defer srv.Close()
	client := cli.NewClient(srv.URL, "tok", showcaseTestWS).WithTimeout(time.Second)
	var out bytes.Buffer
	if stats, err := seedShowcase(t.Context(), client, &out); err != nil || stats.Incomplete != 0 {
		t.Fatalf("%+v %v\n%s", stats, err, out.String())
	}
	for _, c := range seeddata.ShowcaseCrafts {
		if c.Application == "wordcraft" && s.pages[c.Slug].shared == 0 {
			t.Errorf("%s was not shared\n%s", c.Slug, out.String())
		}
	}
}

// A private App with the very content of a sample may be somebody's own copy.
// The seed finishes it, as it does its own, but never opens it to others.
func TestSeedShowcase_NeverSharesAnAppThatWasThere(t *testing.T) {
	s := newShowcaseServer(showcaseKnobs{})
	for _, a := range seeddata.ShowcaseApps {
		sources := []map[string]string{}
		for name, content := range a.Files().Sources {
			sources = append(sources, map[string]string{"path": name, "content": string(content)})
		}
		s.pages[a.Slug] = &fakeShowcasePage{artifact: true, version: 1, data: map[string]int{}, sources: sources}
	}
	srv := httptest.NewServer(s.handler(t))
	defer srv.Close()
	var out bytes.Buffer
	stats, err := seedShowcase(t.Context(), cli.NewClient(srv.URL, "tok", showcaseTestWS), &out)
	if err != nil || stats.Completed != len(seeddata.ShowcaseApps) {
		t.Fatalf("%+v %v", stats, err)
	}
	for _, a := range seeddata.ShowcaseApps {
		if p := s.pages[a.Slug]; p.shared != 0 || p.readers != "" || !strings.Contains(out.String(), a.Slug+": finished; its sharing was not changed") {
			t.Errorf("%s: shared %d, readers %q\n%s", a.Slug, p.shared, p.readers, out.String())
		}
	}
}

// The version is shared and Read for the workspace is refused: the App stays
// private, the output says so, and the next run leaves it to its owner.
func TestSeedShowcase_ReadRefusedAfterSharing(t *testing.T) {
	s := newShowcaseServer(showcaseKnobs{grantStatus: 403})
	srv := httptest.NewServer(s.handler(t))
	defer srv.Close()
	for run := range 2 {
		var out bytes.Buffer
		stats, err := seedShowcase(t.Context(), cli.NewClient(srv.URL, "tok", showcaseTestWS), &out)
		if err != nil || stats.Incomplete != 0 || run == 0 && stats.Created != len(seeddata.ShowcaseApps) || run == 1 && stats.Skipped != len(seeddata.ShowcaseApps) {
			t.Fatalf("run %d: %+v %v", run, stats, err)
		}
		for _, a := range seeddata.ShowcaseApps {
			p := s.pages[a.Slug]
			if said := strings.Contains(out.String(), a.Slug+": created, but not shared with the workspace"); p.shared != p.version || p.readers != "" || said != (run == 0) {
				t.Errorf("run %d, %s: %+v\n%s", run, a.Slug, p, out.String())
			}
		}
		s.setKnobs(showcaseKnobs{})
	}
}

// checkShowcaseApp: the App passes the server's own check without a warning,
// every file it shows is there and every other one is shown, and each
// collection it declares has rows.
func checkShowcaseApp(t *testing.T, a seeddata.ShowcaseAppDef) {
	t.Helper()
	app := a.Files()
	sources := map[string]artifacts.VersionFile{}
	for name, content := range app.Sources {
		sources[name] = artifacts.VersionFile{Content: content, MediaType: "application/json"}
	}
	result := appkit.CheckFiles(sources)
	has := func(name string) bool { return len(app.Attached[name]) > 0 }
	for _, problem := range slices.Concat(result.Errors, result.Warnings, result.MissingWarnings(has)) {
		t.Errorf("%s: %+v", a.Slug, problem)
	}
	shown := map[string]bool{}
	for _, file := range result.Files {
		shown[file.Path] = true
	}
	for name := range app.Attached {
		if !shown[name] {
			t.Errorf("%s: %s is attached but not shown", a.Slug, name)
		}
	}
	collections, err := artifacts.ParseDashboardCollections(app.Sources["dashboard.json"])
	if err != nil {
		t.Errorf("%s: %v", a.Slug, err)
	}
	for _, collection := range collections {
		if collection == "steps-done" {
			continue // the person who opens it ticks the first step
		}
		batch, err := artifacts.DecodeDataBatch(app.Rows[collection])
		if err != nil || batch.BaseVersion != 1 || len(batch.Documents) == 0 {
			t.Errorf("%s/%s: %v", a.Slug, collection, err)
		}
	}
	for collection := range app.Rows {
		if !slices.Contains(collections, collection) {
			t.Errorf("%s: rows of the undeclared collection %s", a.Slug, collection)
		}
	}
}

func TestSeedShowcase_SkipFlagRegistered(t *testing.T) {
	t.Parallel()
	f := seedCmd.Flags().Lookup("skip-showcase")
	if f == nil || f.DefValue != "false" {
		t.Fatalf("--skip-showcase must exist and default to false (showcase on), got %+v", f)
	}
	found := false
	for _, name := range uiTourExclusiveFlags {
		found = found || name == "skip-showcase"
	}
	if !found {
		t.Error("--skip-showcase is a default-phase flag and must be refused together with --ui-tour")
	}
}

// P3-4: the flag gates the phase inside runSeed, not just in flag parsing.
func TestRunSeed_SkipShowcaseGatesThePhase(t *testing.T) {
	for _, tc := range []struct {
		name     string
		skip     string
		wantHits bool
	}{
		{"default runs the showcase", "false", true},
		{"--skip-showcase leaves it out", "true", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := covSeedStub(t)
			covSetupRunSeed(t, s)
			covSetFlag(t, seedCmd, "skip-issues", "true")
			covSetFlag(t, seedCmd, "skip-showcase", tc.skip)
			out, err := covCaptureStdout(t, func() error { return seedCmd.RunE(seedCmd, nil) })
			if err != nil {
				t.Fatalf("runSeed: %v\n%s", err, out)
			}
			hits := 0
			for _, c := range s.Calls() {
				if c.Path == "/api/v1/documents/status" || strings.HasPrefix(c.Path, "/api/v1/feature-flags") ||
					c.Path == "/api/v1/pages/artifacts" || c.Path == "/api/v1/pages/design" {
					hits++
				}
			}
			if (hits > 0) != tc.wantHits {
				t.Errorf("showcase requests = %d, want any=%v\n%s", hits, tc.wantHits, out)
			}
			if got := strings.Contains(out, "Creating showcase documents and artifacts..."); got != tc.wantHits {
				t.Errorf("showcase banner printed = %v, want %v", got, tc.wantHits)
			}
		})
	}
}

// The server takes the lease of a workbook back when it calculates it first,
// and answers a release of it with 409. Nothing failed, so nothing is said.
func TestSeedShowcase_LeaseTakenBackForACalculation(t *testing.T) {
	for name, tc := range map[string]struct {
		refusals map[string]int
		message  string
		said     bool
	}{
		"Sheet, lease changed": {map[string]int{"gridcraft": 409}, api.CraftLeaseChanged, false},
		"Sheet, another 409":   {map[string]int{"gridcraft": 409}, "native document or lease changed; keep the local draft", true},
		"Sheet, 500":           {map[string]int{"gridcraft": 500}, api.CraftLeaseChanged, true},
		"Word, lease changed":  {map[string]int{"wordcraft": 409}, api.CraftLeaseChanged, true},
	} {
		knobs := allOn
		knobs.releaseStatus, knobs.releaseMessage = tc.refusals, tc.message
		srv := httptest.NewServer(newShowcaseServer(knobs).handler(t))
		var out bytes.Buffer
		if _, err := seedShowcase(context.Background(), cli.NewClient(srv.URL, "tok", showcaseTestWS), &out); err != nil {
			t.Fatal(err)
		}
		srv.Close()
		if said := strings.Contains(out.String(), "releasing the edit lease failed"); said != tc.said {
			t.Errorf("%s: said %v, want %v\n%s", name, said, tc.said, out.String())
		}
	}
}
