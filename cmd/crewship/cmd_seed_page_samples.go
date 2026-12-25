package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/pages"
)

// seedPageDefinition is the catalogue page as the document a person would author.
func seedPageDefinition(page seeddata.PageDef) (pages.Document, error) {
	// PagePanelDef has YAML tags only; use its validated API body for JSON fields.
	panels := make([]pages.PanelSpec, 0, len(page.Panels))
	for _, p := range page.Panels {
		body, err := seedPagePanelBody(p)
		if err != nil {
			return pages.Document{}, err
		}
		delete(body, "sla_seconds")
		body["sla"] = p.SLA
		raw, err := json.Marshal(body)
		if err != nil {
			return pages.Document{}, err
		}
		var spec pages.PanelSpec
		if err = json.Unmarshal(raw, &spec); err != nil {
			return pages.Document{}, err
		}
		panels = append(panels, spec)
	}
	return pages.Document{APIVersion: pages.DocumentAPIVersion, Kind: pages.DocumentKind, Metadata: pages.Metadata{Name: page.Name, Slug: page.Slug, Description: page.Description}, Spec: pages.Spec{Panels: panels}}, nil
}

// seedAuthoredOnly drops what a page carries beside its definition: the owner,
// the avatar (#2563) and the test origin. None of them is an authored edit.
func seedAuthoredOnly(live *pageWriteJSON) {
	live.Owner, live.Icon, live.Color, live.CreatedByTest = "", nil, nil, nil
}

type seedLivePage struct {
	definition pageWriteJSON
	panels     map[string]pagePanelJSON
}

func seedReadPage(client *cli.Client, wsID, slug string) (*seedLivePage, error) {
	resp, err := client.Get(fmt.Sprintf("/api/v1/pages/%s?workspace_id=%s", url.PathEscape(slug), wsID))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, seedPageError(resp)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	var state struct {
		Panels []pagePanelJSON `json:"panels" yaml:"panels"`
	}
	live := &seedLivePage{panels: map[string]pagePanelJSON{}}
	if err := errors.Join(json.Unmarshal(raw, &live.definition), json.Unmarshal(raw, &state)); err != nil {
		return nil, err
	}
	seedAuthoredOnly(&live.definition)
	for _, p := range state.Panels {
		live.panels[p.ID] = p
	}
	return live, nil
}

// seedPageDemo fills the panels of a page that hold nothing yet. What a run, a
// script or a person wrote stays.
//
// A script's panel takes the push of the page's owner. A routine's panel wants
// an explicit produce grant for that, so the owner gives themselves one for
// exactly the panels to fill and takes it back after the push. Both land in the
// audit log. (Lending the panel to a script does not work: the server drops a
// panel's data whenever its producer changes.)
//
// A produce grant the owner already holds is never changed or removed: one that
// an interrupted seed left cannot be told from one they gave themselves.
func seedPageDemo(client *cli.Client, wsID string, page seeddata.PageDef) (pushed int, err error) {
	live, err := seedReadPage(client, wsID, page.Slug)
	if err != nil {
		return 0, err
	}
	wants := func(p seeddata.PagePanelDef) bool {
		got, ok := live.panels[p.ID]
		if !ok || p.Demo == nil || got.Producer != p.Producer || got.Schema != p.Schema {
			return false // not the panel this example was made for
		}
		return got.State == string(pages.StateNeverProduced) || seedDemoWentStale(got, p.Demo)
	}
	var routines []string
	for _, p := range page.Panels {
		if !seedOwnerPushes(p) && wants(p) {
			routines = append(routines, p.ID)
		}
	}
	reach := func(string) bool { return false } // the routine panels a grant covers
	if len(routines) > 0 {
		grant := seedSampleGrant{client: client, wsID: wsID, slug: page.Slug, panels: routines}
		held, covers, e := grant.held()
		switch {
		case e != nil:
			err = e
		case held:
			fmt.Fprintf(os.Stderr, "  = page %s: you already hold a produce grant, left as it is (see `crewship page grants %s`)\n", page.Slug, page.Slug)
			reach = covers
		default:
			// Before the request: its answer can get lost after the server stored
			// the grant.
			defer func() {
				if e := grant.remove(); e != nil {
					err = errors.Join(err, fmt.Errorf("take back the produce grant: %w", e))
				}
			}()
			if e := grant.put(); e != nil {
				err = fmt.Errorf("produce grant: %w", e)
				break
			}
			reach = func(id string) bool { return slices.Contains(routines, id) }
			// A run may have finished in the meantime.
			again, e := seedReadPage(client, wsID, page.Slug)
			if e != nil {
				return 0, e
			}
			live = again
		}
	}
	for _, p := range page.Panels {
		if !wants(p) || !seedOwnerPushes(p) && !reach(p.ID) {
			continue
		}
		if e := seedPagePanelData(client, wsID, page.Slug, p); e != nil {
			err = errors.Join(err, fmt.Errorf("%s: %w", p.ID, e))
			continue
		}
		pushed++
	}
	return pushed, err
}

func seedOwnerPushes(p seeddata.PagePanelDef) bool {
	kind, _ := seedPanelProducer(p)
	return kind == pages.ProducerScript || kind == pages.ProducerWebhook
}

// seedSampleGrant is the caller's own produce grant on a page's routine panels.
type seedSampleGrant struct {
	client *cli.Client
	wsID   string
	slug   string
	panels []string
	userID string
}

func (g *seedSampleGrant) path() string {
	return fmt.Sprintf("/api/v1/pages/%s/grants?workspace_id=%s", url.PathEscape(g.slug), url.QueryEscape(g.wsID))
}

// held reports a produce grant the caller already has and which panels it covers.
func (g *seedSampleGrant) held() (bool, func(string) bool, error) {
	if g.userID = resolveCurrentUserID(g.client); g.userID == "" {
		return false, nil, errors.New("cannot tell who is seeding")
	}
	var list struct {
		Grants []struct {
			SubjectType string   `json:"subject_type" yaml:"subject_type"`
			SubjectID   string   `json:"subject_id" yaml:"subject_id"`
			Level       string   `json:"level" yaml:"level"`
			Panels      []string `json:"panels" yaml:"panels"`
			Live        bool     `json:"live" yaml:"live"`
		} `json:"grants" yaml:"grants"`
	}
	if err := getJSON(g.client, g.path(), &list); err != nil {
		return false, nil, err
	}
	for _, have := range list.Grants {
		if have.SubjectType == "user" && have.SubjectID == g.userID && have.Level == "produce" {
			// No list means every panel.
			return true, func(id string) bool {
				return have.Live && (len(have.Panels) == 0 || slices.Contains(have.Panels, id))
			}, nil
		}
	}
	return false, nil, nil
}

func (g *seedSampleGrant) put() error {
	resp, err := g.client.Put(g.path(), map[string]any{"subject_type": "user", "subject_id": g.userID, "level": "produce", "panels": g.panels})
	return seedGrantReply(resp, err)
}

// remove also runs after a cancelled seed, and is content when nothing is there.
func (g *seedSampleGrant) remove() error {
	resp, err := g.client.WithContext(context.Background()).Delete(g.path() + "&subject_type=user&level=produce&subject=" + url.QueryEscape(g.userID))
	if err == nil && resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil
	}
	return seedGrantReply(resp, err)
}

func seedGrantReply(resp *http.Response, err error) error {
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return seedPageError(resp)
	}
	return nil
}

// seedDemoWentStale reports the seed's own payload, unchanged but past its SLA.
// Pushing it again changes only its time.
func seedDemoWentStale(live pagePanelJSON, demo any) bool {
	if demo == nil || live.State != string(pages.StateStale) {
		return false
	}
	raw, err := json.Marshal(demo)
	if err != nil {
		return false
	}
	var want, got any
	return json.Unmarshal(raw, &want) == nil && json.Unmarshal(live.Data, &got) == nil && reflect.DeepEqual(want, got)
}
