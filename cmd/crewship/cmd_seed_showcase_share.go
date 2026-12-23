package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/cli"
)

// showcaseShareWait bounds how long all documents together wait for a server
// that is still calculating a Sheet; showcaseShareRetry is the pause between.
var showcaseShareWait, showcaseShareRetry = 2 * time.Minute, time.Second

// showcaseMadeCraft is a document this run created.
type showcaseMadeCraft struct {
	seeddata.ShowcaseCraftDef
	pageID string
}

// untouched reports whether a document still is what the seed saved: the first
// version, or for a Sheet the second one, where the server filled in results.
func (m showcaseMadeCraft) untouched(pageID, version string) bool {
	return m.pageID != "" && pageID == m.pageID && (version == "1" || version == "2" && m.Application == "gridcraft")
}

// seedShowcaseShareCrafts opens the documents this run created to the whole
// workspace: it shares their saved version and lets members edit them. Read
// alone would not do: a drawing or a design opens only for people with Edit.
// A refusal leaves the document private to its owner and fails nothing.
func seedShowcaseShareCrafts(ctx context.Context, client *cli.Client, out io.Writer, items []showcaseMadeCraft) error {
	deadline := time.Now().Add(showcaseShareWait)
	for _, item := range items {
		for {
			busy, err := seedShowcaseShareCraft(client, item)
			if err == nil {
				break
			}
			if !busy || time.Now().After(deadline) {
				fmt.Fprintf(out, "  ! %s: created, but not shared with the workspace (%v); its owner can share it\n", item.Slug, err)
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(showcaseShareRetry):
			}
		}
	}
	return nil
}

// seedShowcaseShareCraft makes one attempt under a session of its own and gives
// the edit lease back. busy says that the refusal passes: the server is still
// calculating a Sheet, or holds its edit lease for that. What a person put in
// the meantime at the same address, or into the document, is not shared.
func seedShowcaseShareCraft(client *cli.Client, item showcaseMadeCraft) (busy bool, err error) {
	base := "/api/v1/pages/" + pagePathEscape(item.Slug)
	raw, status, err := seedShowcasePost(client, base+"/craft/sessions", struct{}{})
	if err != nil {
		return status == http.StatusConflict, err
	}
	var admission struct {
		Token string `json:"session_token" yaml:"session_token"`
		ID    string `json:"session_id" yaml:"session_id"`
		Page  string `json:"page_id" yaml:"page_id"`
	}
	if json.Unmarshal(raw, &admission) != nil || len(admission.Token) != 64 || admission.ID == "" || admission.Page == "" {
		return false, fmt.Errorf("unreadable session answer")
	}
	scoped := client.WithHeader("X-Craft-Session", admission.Token)
	// As in seedShowcaseReleaseLease: a redirect must not replay the header.
	httpClient := *scoped.HTTPClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	scoped.HTTPClient = &httpClient

	raw, status, err = seedShowcasePost(scoped, base+"/craft/lease", map[string]string{})
	if err != nil {
		return status == http.StatusConflict, err
	}
	var lease struct {
		Generation string `json:"generation" yaml:"generation"`
		Mine       bool   `json:"mine" yaml:"mine"`
	}
	if json.Unmarshal(raw, &lease) != nil || lease.Generation == "" {
		return false, fmt.Errorf("unreadable edit lease answer")
	}
	if !lease.Mine {
		return true, fmt.Errorf("it is being edited")
	}
	busy, err = seedShowcaseShareVersion(scoped, base, item, craftShareSelection{WorkspaceID: client.GetWorkspaceID(), PageID: admission.Page, SessionID: admission.ID, Generation: lease.Generation})
	// The lease goes back whether sharing worked or not. A server that took it
	// already, to calculate a Sheet, needs no answer here; otherwise it expires.
	_, _, _ = seedShowcasePost(scoped, base+"/craft/lease/release", map[string]string{"generation": lease.Generation})
	if err != nil {
		return busy, err
	}
	return false, teamSeedJSON(client, "PUT", base+"/grants", pageGrantWriteBody{SubjectType: "workspace", Level: "write"}, nil)
}

// seedShowcaseShareVersion shares the version that is saved now.
func seedShowcaseShareVersion(scoped *cli.Client, base string, item showcaseMadeCraft, share craftShareSelection) (busy bool, err error) {
	resp, err := scoped.Get(base + "/craft/document")
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode == http.StatusConflict, seedPageError(resp)
	}
	var doc struct {
		ApplicationID string `json:"applicationId" yaml:"applicationId"`
		EnginePin     string `json:"enginePin" yaml:"enginePin"`
		Version       string `json:"version" yaml:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, craftNativeJSONLimit)).Decode(&doc); err != nil || !craftPositiveVersion(doc.Version) {
		return false, fmt.Errorf("unreadable document answer")
	}
	if !item.untouched(share.PageID, doc.Version) {
		return false, fmt.Errorf("it was changed since")
	}
	share.ApplicationID, share.EnginePin, share.BaseVersion, share.TargetVersion = doc.ApplicationID, doc.EnginePin, doc.Version, doc.Version
	_, _, err = seedShowcasePost(scoped, base+"/craft/document/share", share)
	var refused *seedPageAPIError
	return errors.As(err, &refused) && refused.Code == api.CraftSheetReasonCalculating, err
}
