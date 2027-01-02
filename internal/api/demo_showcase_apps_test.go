package api

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
)

// The demo's Apps are accepted by the real routes in the order the seed uses:
// sources, rows, files. Nothing is missing in the version that people open.
func TestDemoAppsAreAcceptedWhole(t *testing.T) {
	m, _ := filesMatrix(t)
	for _, item := range seeddata.ShowcaseApps {
		app := item.Files()
		sources := []map[string]string{}
		for name, content := range app.Sources {
			sources = append(sources, map[string]string{"path": name, "content": string(content), "media_type": "application/json"})
		}
		body, err := json.Marshal(map[string]any{"slug": item.Slug, "name": item.Name, "entrypoint": appkit.EntryPoint, "files": sources, "message": "Demo content"})
		if err != nil {
			t.Fatal(err)
		}
		wantCode(t, m.do("wsowner", "POST", "/api/v1/pages/artifacts", string(body)), 201, item.Slug)
		page, version := "/api/v1/pages/"+item.Slug+"/artifact", 1
		for collection, rows := range app.Rows {
			wantCode(t, m.do("wsowner", "POST", page+"/data/"+collection, string(appkit.MoveSampleDates(rows, time.Now()))), 200, item.Slug+" "+collection)
		}
		if len(app.Attached) > 0 {
			var pairs []string
			for name, content := range app.Attached {
				pairs = append(pairs, name, string(content))
			}
			form, contentType := uploadForm(t, 1, pairs...)
			wantCode(t, m.uploadTo("wsowner", page+"/files", form, contentType), 200, item.Slug+" files")
			version = 2
		}
		var state struct {
			LatestVersion int `json:"latest_version"`
			Manifest      struct {
				Files []struct{ Path, Content string }
			}
			AttachedFiles []artifactFileEntry `json:"attached_files"`
		}
		rr := m.do("wsowner", "GET", page, "")
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &state) != nil || state.LatestVersion != version || len(state.AttachedFiles) != len(app.Attached) {
			t.Errorf("%s: %d, version %d with %d files", item.Slug, rr.Code, state.LatestVersion, len(state.AttachedFiles))
		}
		// The seed knows its own App by these sources.
		for _, file := range state.Manifest.Files {
			if string(app.Sources[file.Path]) != file.Content {
				t.Errorf("%s: %s came back changed", item.Slug, file.Path)
			}
		}
		for collection := range app.Rows {
			var data struct{ Documents []json.RawMessage }
			rr := m.do("wsowner", "GET", fmt.Sprintf("%s/data/%s?version=%d", page, collection, version), "")
			if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &data) != nil || len(data.Documents) == 0 {
				t.Errorf("%s: %s in version %d: %d, %d rows", item.Slug, collection, version, rr.Code, len(data.Documents))
			}
		}
		// Measure the prepared card. A cold request may legitimately return
		// originals when its shared deadline expires under -race. The timeout
		// and recovery paths are covered by TestCardTriesASlowPictureAgainLater.
		for _, file := range state.AttachedFiles {
			if file.Size <= cardPictureWorth || !file.Inline {
				continue
			}
			if _, final := m.f.r.pages.cardPicture(t.Context(), rbacWS, file.AttachedFile); !final {
				t.Fatalf("%s: could not prepare %s", item.Slug, file.Path)
			}
		}
		rr = m.do("wsowner", "GET", "/api/v1/pages/"+item.Slug+"/preview", "")
		var preview contentPreviewResponse
		var shown appPreviewBody
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &preview) != nil || preview.State != "ready" || json.Unmarshal(preview.Body, &shown) != nil {
			t.Fatalf("%s: preview %d", item.Slug, rr.Code)
		}
		if item.Slug == "meet-crewship" && len(shown.Images) != 8 {
			t.Fatalf("%s: expected all eight pictures, got %d", item.Slug, len(shown.Images))
		}
		originals := 0
		for _, image := range shown.Images {
			originals += (len(app.Attached[image.Path]) + 2) / 3 * 4
			// A logo of a few kilobytes is sent as it is.
			if image.Width == 0 && len(app.Attached[image.Path]) > cardPictureWorth {
				t.Errorf("%s: %s is not made smaller", item.Slug, image.Path)
			}
		}
		t.Logf("%s: preview of %d bytes; its %d pictures alone would have %d", item.Slug, rr.Body.Len(), len(shown.Images), originals)
		// Seven small pictures, a logo and the text; the originals have 700 kB.
		if rr.Body.Len() > 210_000 {
			t.Errorf("%s: a card downloads %d bytes", item.Slug, rr.Body.Len())
		}
	}
}
