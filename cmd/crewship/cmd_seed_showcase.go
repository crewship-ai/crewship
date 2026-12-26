package main

// Seeding the showcase: the content a demo is opened for rather than read
// about — Apps with data, native Word and Sheet documents, PDF files, CAD
// drawings, FigCraft designs and presentations.
//
// Everything goes through the same REST routes the CLI commands use
// (`page create --allow-empty` + `craft initialize`, `page artifact create`,
// `page artifact data batch`, `page artifact files add --upload`,
// `feature-flag create|enable`), so a refusal here is the refusal a person
// would get.
//
// The phase is fail-soft per item. Each surface sits behind its own server
// capability (native Craft engines, artifact projects, data for Apps, file
// storage), and a server without one is a normal
// configuration, not a broken seed. Such an item gets one line and is skipped;
// the rest of the showcase and the rest of the seed carry on. Only a cancelled
// context stops the phase.
//
// Idempotent by slug, and self-completing. An item whose Page already holds
// content is left untouched, so a re-seed never overwrites a document somebody
// has since edited. An item a previous run left INCOMPLETE — a Page whose
// native initialization was refused, an App whose data or files were — is still
// empty in exactly the part that failed, and the next run fills that part and
// nothing else.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// showcaseStats counts items by outcome. Every catalogue item lands in exactly
// one bucket.
type showcaseStats struct {
	// Created: made complete by this run. Completed: an incomplete item from an
	// earlier run, finished by this one. Skipped: already present and complete,
	// or holding content the seed did not write. Incomplete: created, but a
	// later step was refused; the next run retries that step. Unavailable: the
	// server cannot hold it right now; nothing was created.
	Created, Completed, Skipped, Incomplete, Unavailable int
	ClosedWord, ClosedGrid, UnavailableFiles             int
}

var showcaseCraftLabel = map[string]string{"wordcraft": "native Word (WordCraft)", "gridcraft": "native Sheet (GridCraft)",
	"pdfcraft": "PDF (PdfCraft)", "cadcraft": "CAD (CADCraft)", "figcraft": "FigCraft", "deckcraft": "Presentation (DeckCraft)"}

func seedShowcase(ctx context.Context, client *cli.Client, out io.Writer) (showcaseStats, error) {
	var stats showcaseStats
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	client = client.WithContext(ctx)
	fmt.Fprintln(out, "Creating showcase documents and artifacts...")

	seedShowcaseFlags(client, out)

	available, closed, statusErr := seedShowcaseCraftAvailability(client)
	var fresh []showcaseMadeCraft
	for _, item := range seeddata.ShowcaseCrafts {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if statusErr != nil {
			fmt.Fprintf(out, "  = %s: skipped (native document status check failed: %v)\n", item.Slug, statusErr)
			stats.Unavailable++
			continue
		}
		if !available[item.Application] {
			if item.Application == "wordcraft" && closed["wordcraft"] {
				stats.ClosedWord++
			} else if item.Application == "gridcraft" && closed["gridcraft"] {
				stats.ClosedGrid++
			} else if craftapps.IsFileApp(item.Application) {
				stats.UnavailableFiles++
			}
			fmt.Fprintf(out, "  = %s: skipped (%s is not available on this server)\n", item.Slug, showcaseCraftLabel[item.Application])
			stats.Unavailable++
			continue
		}
		outcome, pageID := seedShowcaseCraft(client, out, item)
		if outcome == showcaseCreated {
			fresh = append(fresh, showcaseMadeCraft{item, pageID})
		}
		seedShowcaseCount(&stats, out, item.Slug, outcome)
	}
	for _, item := range seeddata.ShowcaseApps {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		seedShowcaseCount(&stats, out, item.Slug, seedShowcaseApp(ctx, client, out, item))
	}
	// Last, so that the server had time to calculate the Sheets.
	if err := seedShowcaseShareCrafts(ctx, client, out, fresh); err != nil {
		return stats, err
	}

	fmt.Fprintf(out, "  showcase: %d created, %d completed, %d already present, %d incomplete (retried next seed), %d unavailable on this server\n",
		stats.Created, stats.Completed, stats.Skipped, stats.Incomplete, stats.Unavailable)
	return stats, nil
}

type showcaseOutcome int

const (
	showcaseCreated showcaseOutcome = iota
	showcaseCompleted
	showcaseExists
	showcaseIncomplete
	showcaseUnavailable
)

// seedShowcaseCount prints the success lines; refusals print their own line
// where the server's sentence is at hand.
func seedShowcaseCount(stats *showcaseStats, out io.Writer, slug string, o showcaseOutcome) {
	switch o {
	case showcaseCreated:
		fmt.Fprintf(out, "  + %s\n", slug)
		stats.Created++
	case showcaseCompleted:
		fmt.Fprintf(out, "  + %s: completed (an earlier seed left it incomplete)\n", slug)
		stats.Completed++
	case showcaseExists:
		fmt.Fprintf(out, "  = %s: already exists, left unchanged\n", slug)
		stats.Skipped++
	case showcaseIncomplete:
		stats.Incomplete++
	default:
		stats.Unavailable++
	}
}

// showcaseFlag is the part of GET /api/v1/feature-flags the seed reads; the
// list is resolved for the workspace on the request.
type showcaseFlag struct {
	Key             string `json:"key" yaml:"key"`
	Enabled         bool   `json:"enabled" yaml:"enabled"`
	OverrideEnabled *bool  `json:"override_enabled,omitempty" yaml:"override_enabled,omitempty"`
}

// seedShowcaseFlags turns on, for the seeded workspace only, the flags the
// showcase surfaces need. Every write is a per-workspace override
// (PUT …/override, which needs workspace OWNER/ADMIN) on the client's own
// workspace; nothing here changes an instance default. The one exception is a
// missing definition, created OFF instance-wide so it can be overridden — and
// that needs an instance administrator.
//
// A flag this workspace has explicitly switched off is left off: that override
// is somebody's decision. Each flag actually turned on gets its own line, and
// refusals are reported once; the items behind them then report their own.
func seedShowcaseFlags(client *cli.Client, out io.Writer) {
	wsID := client.GetWorkspaceID()
	if wsID == "" {
		fmt.Fprintln(out, "  ! showcase feature flags: no workspace selected; none changed")
		return
	}
	current := map[string]showcaseFlag{}
	if resp, err := client.Get("/api/v1/feature-flags"); err == nil {
		var list []showcaseFlag
		if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&list) == nil {
			for _, f := range list {
				current[f.Key] = f
			}
		}
		_ = resp.Body.Close()
	}
	for _, key := range seeddata.ShowcaseFeatureFlagsCreateFirst {
		if _, defined := current[key]; defined {
			continue
		}
		resp, err := client.Post("/api/v1/feature-flags", map[string]any{"key": key, "enabled": false, "percentage": 0})
		if err == nil {
			_ = resp.Body.Close()
		}
		// 409 is the normal answer once the definition exists; any other
		// refusal shows up as the override failing below.
	}
	var failed, kept []string
	for _, key := range seeddata.ShowcaseFeatureFlags {
		if f, ok := current[key]; ok {
			if f.OverrideEnabled != nil && !*f.OverrideEnabled {
				kept = append(kept, key)
				continue
			}
			if f.OverrideEnabled != nil || f.Enabled {
				continue // already on here
			}
		}
		resp, err := client.Put("/api/v1/feature-flags/"+url.PathEscape(key)+"/override", map[string]bool{"enabled": true})
		if err != nil {
			failed = append(failed, key)
			continue
		}
		if resp.StatusCode >= 400 {
			failed = append(failed, fmt.Sprintf("%s (%s)", key, resp.Status))
		} else {
			fmt.Fprintf(out, "  + feature flag %s enabled for workspace %s\n", key, wsID)
		}
		_ = resp.Body.Close()
	}
	if len(kept) > 0 {
		fmt.Fprintf(out, "  = feature flags left off (this workspace disabled them): %s\n", strings.Join(kept, ", "))
	}
	if len(failed) > 0 {
		fmt.Fprintf(out, "  ! showcase feature flags not enabled: %s; items behind them may be skipped\n", strings.Join(failed, ", "))
	}
}

// seedShowcaseCraftAvailability asks which native engines this server runs, so
// an unavailable one is skipped before an empty Page is created for it. An
// unanswered question is an error, not a "no": the line then says the check
// failed rather than that the engine is missing.
func seedShowcaseCraftAvailability(client *cli.Client) (map[string]bool, map[string]bool, error) {
	resp, err := client.Get("/api/v1/documents/status")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, seedPageError(resp)
	}
	var status struct {
		Applications map[string]string `json:"applications" yaml:"applications"`
		Word         bool              `json:"wordcraft_native" yaml:"wordcraft_native"`
		Grid         *bool             `json:"gridcraft_native" yaml:"gridcraft_native"`
		Files        map[string]bool   `json:"craft_files" yaml:"craft_files"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&status); err != nil {
		return nil, nil, fmt.Errorf("unreadable answer: %w", err)
	}
	available := map[string]bool{"wordcraft": status.Word, "gridcraft": status.Grid != nil && *status.Grid}
	// A file application (PDF, CAD, FigCraft) is offered only where its package is installed and allowed.
	for app, ok := range status.Files {
		available[app] = ok
	}
	return available, map[string]bool{"wordcraft": status.Applications["wordcraft"] == "closed", "gridcraft": status.Grid != nil && !*status.Grid && status.Applications["gridcraft"] == "closed"}, nil
}

// showcasePage is the part of GET /api/v1/pages/{slug} that says whether the
// Page already holds content of any kind.
type showcasePage struct {
	NativeCraftApplication string `json:"native_craft_application" yaml:"native_craft_application"`
	HasDocument            bool   `json:"has_document" yaml:"has_document"`
	HasWorkbook            bool   `json:"has_workbook" yaml:"has_workbook"`
	HasMooring             bool   `json:"has_mooring" yaml:"has_mooring"`
	HasCollaboration       bool   `json:"has_collaboration" yaml:"has_collaboration"`
	HasProject             bool   `json:"has_project" yaml:"has_project"`
	HasApplication         bool   `json:"has_application" yaml:"has_application"`
	HasArtifactProject     bool   `json:"has_artifact_project" yaml:"has_artifact_project"`
	HasSlides              bool   `json:"has_slides" yaml:"has_slides"`
	Panels                 []any  `json:"panels" yaml:"panels"`
}

// emptyShell is an allow-empty Page with nothing attached: what a native item
// looks like after its Page was created and its initialization refused.
func (p showcasePage) emptyShell() bool {
	return p.NativeCraftApplication == "" && len(p.Panels) == 0 && !p.HasDocument && !p.HasWorkbook &&
		!p.HasMooring && !p.HasCollaboration && !p.HasProject && !p.HasApplication && !p.HasArtifactProject && !p.HasSlides
}

var errShowcaseLookup = errors.New("lookup failed")

// seedShowcaseLookup reads the Page holding slug. nil with a nil error means no
// such Page. Any other answer is reported and treated as "do not touch".
func seedShowcaseLookup(client *cli.Client, out io.Writer, slug string) (*showcasePage, error) {
	resp, err := client.Get("/api/v1/pages/" + pagePathEscape(slug))
	if err != nil {
		fmt.Fprintf(out, "  = %s: skipped (cannot check whether it exists: %v)\n", slug, err)
		return nil, errShowcaseLookup
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusNotFound:
		return nil, nil
	case http.StatusOK:
		var page showcasePage
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&page); err != nil {
			fmt.Fprintf(out, "  = %s: skipped (unreadable Page answer: %v)\n", slug, err)
			return nil, errShowcaseLookup
		}
		return &page, nil
	}
	fmt.Fprintf(out, "  = %s: skipped (cannot check whether it exists: %v)\n", slug, seedPageError(resp))
	return nil, errShowcaseLookup
}

// seedShowcaseGet returns the bytes of a 200 answer, or the server's sentence.
func seedShowcaseGet(client *cli.Client, path string) ([]byte, error) {
	resp, err := client.Get(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, seedPageError(resp)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

// seedShowcasePost posts body and returns the response bytes of a 2xx answer,
// or the server's own sentence.
func seedShowcasePost(client *cli.Client, path string, body any) ([]byte, int, error) {
	resp, err := client.Post(path, body)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return nil, resp.StatusCode, seedPageError(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return raw, resp.StatusCode, err
}

// showcaseInitializeWait bounds one initialization. The first document of a
// kind can wait while a server that has just started prepares its editor. One
// given up on is finished by the next seed, but then opens for its owner only.
const showcaseInitializeWait = 3 * time.Minute

func seedShowcaseCraft(client *cli.Client, out io.Writer, item seeddata.ShowcaseCraftDef) (outcome showcaseOutcome, pageID string) {
	page, err := seedShowcaseLookup(client, out, item.Slug)
	if err != nil {
		return showcaseUnavailable, ""
	}
	success := showcaseCreated
	if page != nil {
		if !page.emptyShell() {
			return showcaseExists, ""
		}
		// The shell an earlier run created before initialization was refused.
		// The server initializes only an empty Page its caller owns, so this
		// cannot convert anybody's content.
		success = showcaseCompleted
	} else {
		_, status, err := seedShowcasePost(client, "/api/v1/pages", map[string]any{
			"slug": item.Slug, "name": item.Name, "panels": []any{}, "allow_empty": true,
		})
		if status == http.StatusConflict {
			return showcaseExists, ""
		}
		if err != nil {
			fmt.Fprintf(out, "  = %s: skipped (page create: %v)\n", item.Slug, err)
			return showcaseUnavailable, ""
		}
	}
	raw, _, err := seedShowcasePost(client.WithTimeout(showcaseInitializeWait), "/api/v1/pages/"+pagePathEscape(item.Slug)+"/craft/initialize", struct {
		Application string `json:"application_id" yaml:"application_id"`
		Bytes       []byte `json:"bytes" yaml:"bytes"`
	}{item.Application, seeddata.ShowcaseFile(item.File)})
	if err != nil {
		fmt.Fprintf(out, "  ! %s: incomplete (%s refused initialization: %v); the empty Page is kept and the next seed initializes it\n", item.Slug, showcaseCraftLabel[item.Application], err)
		return showcaseIncomplete, ""
	}
	seedShowcaseReleaseLease(client, out, item, raw)
	var made struct {
		Page string `json:"page_id" yaml:"page_id"`
	}
	_ = json.Unmarshal(raw, &made) // without it the document is not shared
	return success, made.Page
}

// seedShowcaseReleaseLease closes what initialization opened. The initialize
// answer admits a native session that holds the edit lease; the CLI leaves it
// to expire, but a seed that did the same would make the first person to open
// the document wait for, or take over, a lease nobody is using. The token is
// used for this one request and never printed.
func seedShowcaseReleaseLease(client *cli.Client, out io.Writer, item seeddata.ShowcaseCraftDef, raw []byte) {
	slug := item.Slug
	var admission struct {
		Token      string `json:"session_token" yaml:"session_token"`
		Generation string `json:"generation" yaml:"generation"`
	}
	if json.Unmarshal(raw, &admission) != nil || len(admission.Token) != 64 || admission.Generation == "" {
		fmt.Fprintf(out, "  ! %s: initialized, but the session answer was unreadable; its lease expires on its own\n", slug)
		return
	}
	scoped := client.WithHeader("X-Craft-Session", admission.Token)
	// Same one-attempt transport as `crewship craft`: a redirect must not
	// replay the private session header elsewhere.
	httpClient := *scoped.HTTPClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	scoped.HTTPClient = &httpClient
	_, status, err := seedShowcasePost(scoped, "/api/v1/pages/"+pagePathEscape(slug)+"/craft/lease/release",
		map[string]string{"generation": admission.Generation})
	refused := (*seedPageAPIError)(nil)
	if status == http.StatusConflict && item.Application == "gridcraft" && errors.As(err, &refused) && refused.Message == api.CraftLeaseChanged {
		// The server took the lease back itself to calculate the workbook.
		return
	}
	if err != nil {
		fmt.Fprintf(out, "  ! %s: initialized, but releasing the edit lease failed (%v); it expires on its own\n", slug, err)
	}
}

// showcaseAppState is the part of GET /api/v1/pages/{slug}/artifact that says
// how far an earlier run got.
type showcaseAppState struct {
	LatestVersion int64             `json:"latest_version" yaml:"latest_version"`
	CanWrite      bool              `json:"can_write" yaml:"can_write"`
	AttachedFiles []json.RawMessage `json:"attached_files" yaml:"attached_files"`
	Manifest      struct {
		Files []struct {
			Path    string `json:"path" yaml:"path"`
			Content string `json:"content" yaml:"content"`
		} `json:"files" yaml:"files"`
	} `json:"manifest" yaml:"manifest"`
}

// isSample reports whether an App still has exactly the sources of the sample.
// Another one at the same address is somebody's own.
func (s showcaseAppState) isSample(app seeddata.ShowcaseApp) bool {
	for _, file := range s.Manifest.Files {
		if source, ok := app.Sources[file.Path]; !ok || string(source) != file.Content {
			return false
		}
	}
	return len(s.Manifest.Files) == len(app.Sources)
}

// seedShowcaseApp creates an App, writes its rows and attaches its files. Rows
// are written for the latest version, and attaching makes a new one, so the
// files come last: an App with files is complete.
func seedShowcaseApp(ctx context.Context, client *cli.Client, out io.Writer, item seeddata.ShowcaseAppDef) showcaseOutcome {
	page, err := seedShowcaseLookup(client, out, item.Slug)
	if err != nil {
		return showcaseUnavailable
	}
	base, app := "/api/v1/pages/"+pagePathEscape(item.Slug), item.Files()
	success := showcaseCreated
	if page != nil {
		if !page.HasArtifactProject {
			return showcaseExists
		}
		var state showcaseAppState
		raw, err := seedShowcaseGet(client, base+"/artifact")
		if err != nil || json.Unmarshal(raw, &state) != nil || !state.CanWrite || state.LatestVersion != 1 ||
			len(state.AttachedFiles) > 0 || len(app.Attached) == 0 && seedShowcaseHasRows(client, base, app) {
			return showcaseExists
		}
		if !state.isSample(app) {
			fmt.Fprintf(out, "  = %s: left as it is (another App has this address)\n", item.Slug)
			return showcaseExists
		}
		success = showcaseCompleted
	} else {
		files := []map[string]string{}
		for _, name := range slices.Sorted(maps.Keys(app.Sources)) {
			files = append(files, map[string]string{"path": name, "content": string(app.Sources[name]), "media_type": "application/json"})
		}
		_, status, err := seedShowcasePost(client, "/api/v1/pages/artifacts", map[string]any{
			"slug": item.Slug, "name": item.Name, "entrypoint": "app.json", "files": files, "message": "Demo content",
		})
		if status == http.StatusConflict {
			return showcaseExists
		}
		if err != nil {
			fmt.Fprintf(out, "  = %s: skipped (Apps unavailable: %v)\n", item.Slug, err)
			return showcaseUnavailable
		}
	}
	// An App that was there before may be somebody's own copy of the sample, so
	// only one that this run created is opened to the workspace.
	share := func(version int) {
		if page == nil {
			seedShowcaseShare(client, out, item.Slug, base, version)
		} else {
			fmt.Fprintf(out, "  = %s: finished; its sharing was not changed\n", item.Slug)
		}
	}
	now := time.Now()
	for _, collection := range slices.Sorted(maps.Keys(app.Rows)) {
		if err := seedShowcaseRows(client, base, collection, appkit.MoveSampleDates(app.Rows[collection], now)); err != nil {
			fmt.Fprintf(out, "  ! %s: incomplete (data %s not written: %v); the next seed writes it\n", item.Slug, collection, err)
			return showcaseIncomplete
		}
	}
	if len(app.Attached) == 0 {
		share(1)
		return success
	}
	if err := seedShowcaseAttach(ctx, client, base, app.Attached); err != nil {
		fmt.Fprintf(out, "  ! %s: incomplete (files not attached: %v); the next seed attaches them\n", item.Slug, err)
		return showcaseIncomplete
	}
	share(2)
	return success
}

// seedShowcaseShare lets the whole workspace read an App this run created. A
// refusal of either step leaves the App private to its owner and fails nothing:
// a shared version alone opens it to nobody, and one that would is not shared here.
func seedShowcaseShare(client *cli.Client, out io.Writer, slug, base string, version int) {
	raw, _, err := seedShowcasePost(client, base+"/artifact/share", map[string]any{"base_version": version, "version": version, "dry_run": true})
	var review artifactShareReview
	if err == nil {
		err = json.Unmarshal(raw, &review)
	}
	if err == nil && (!review.opensNothing() || len(review.PublicLinks)+len(review.ClientLinks) > 0) {
		err = errors.New("somebody else could open it already")
	}
	if err == nil {
		body := map[string]any{"base_version": version, "version": version}
		if review.EndsPrivate {
			body["confirm"], body["review_token"] = true, review.ReviewToken
		}
		_, _, err = seedShowcasePost(client, base+"/artifact/share", body)
	}
	if err == nil {
		err = teamSeedJSON(client, "PUT", base+"/grants", pageGrantWriteBody{SubjectType: "workspace", Level: "read"}, nil)
	}
	if err != nil {
		fmt.Fprintf(out, "  ! %s: created, but not shared with the workspace (%v); its owner can share it\n", slug, err)
	}
}

// seedShowcaseHasRows reports whether every collection of an App holds rows. An
// unanswered question counts as yes: what cannot be read is left alone.
func seedShowcaseHasRows(client *cli.Client, base string, app seeddata.ShowcaseApp) bool {
	for collection := range app.Rows {
		if n, err := seedShowcaseRowCount(client, base, collection); err == nil && n == 0 {
			return false
		}
	}
	return true
}

func seedShowcaseRowCount(client *cli.Client, base, collection string) (int, error) {
	raw, err := seedShowcaseGet(client, base+"/artifact/data/"+pagePathEscape(collection)+"?version=1")
	if err != nil {
		return 0, err
	}
	var current struct {
		Documents []json.RawMessage `json:"documents" yaml:"documents"`
	}
	err = json.Unmarshal(raw, &current)
	return len(current.Documents), err
}

// seedShowcaseRows writes the rows of one collection, unless it holds any.
func seedShowcaseRows(client *cli.Client, base, collection string, rows []byte) error {
	batch, err := artifacts.DecodeDataBatch(rows)
	if err != nil {
		return err
	}
	if n, err := seedShowcaseRowCount(client, base, collection); err != nil || n > 0 {
		return err
	}
	raw, err := artifacts.MarshalDataJSON(batch)
	if err != nil {
		return err
	}
	_, _, err = seedShowcasePost(client, base+"/artifact/data/"+pagePathEscape(collection), bytes.NewReader(raw))
	return err
}

// seedShowcaseAttach uploads the files as one new version, the way a person
// attaches files from their own computer.
func seedShowcaseAttach(ctx context.Context, client *cli.Client, base string, files map[string][]byte) error {
	names := slices.Sorted(maps.Keys(files))
	add := make([]map[string]string, 0, len(names))
	for _, name := range names {
		add = append(add, map[string]string{"path": name})
	}
	change, err := json.Marshal(map[string]any{"base_version": 1, "add": add, "message": "Demo files"})
	if err != nil {
		return err
	}
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	if err := mw.WriteField("change", string(change)); err != nil {
		return err
	}
	for _, name := range names {
		part, err := mw.CreateFormFile("file", path.Base(name))
		if err != nil {
			return err
		}
		if _, err := part.Write(files[name]); err != nil {
			return err
		}
	}
	if err := mw.Close(); err != nil {
		return err
	}
	resp, err := postMultipart(ctx, client, base+"/artifact/files", mw.FormDataContentType(), &form)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return seedPageError(resp)
	}
	return nil
}
