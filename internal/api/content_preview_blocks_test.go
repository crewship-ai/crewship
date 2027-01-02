package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
)

const blocksApp = `{"schema_version":1,"title":"Work","lang":"en","screens":[
	{"id":"week","title":"Week","blocks":[
		{"id":"top","type":"hero","title":"%s","image":{"file":"photos/a.png","alt":"A"}},
		{"id":"open","type":"table","title":"Open","source":{"collection":"jobs"},"columns":[{"field":"name","label":"Name"}]}]},
	{"id":"costs","title":"Costs","blocks":[
		{"id":"price","type":"table","title":"Secret heading","source":{"collection":"costs"},"columns":[{"field":"price","label":"Price"}]},
		{"id":"other","type":"hero","title":"Other","image":{"file":"photos/b.png","alt":"B"}}]}]}`

func (rig contentPreviewRig) publishBlocks(t *testing.T, base int64, title string) {
	t.Helper()
	in := map[string]artifacts.VersionFile{
		appkit.EntryPoint: {Content: fmt.Appendf(nil, blocksApp, title), MediaType: "application/json"},
		"dashboard.json":  {Content: []byte(`{"schema_version":1,"collections":["jobs","costs"]}`), MediaType: "application/json"},
	}
	if check := appkit.CheckFiles(in); len(check.Errors) > 0 {
		t.Fatalf("%+v", check.Errors)
	}
	if _, err := rig.projects().Apply(t.Context(), artifacts.VersionKey{WorkspaceID: rig.wsID, PageID: "native-page"}, artifacts.VersionRequest{BaseVersion: base, EntryPoint: appkit.EntryPoint, Files: in}, rig.allow); err != nil {
		t.Fatal(err)
	}
}

func (rig contentPreviewRig) addRow(t *testing.T, collection, id, value string) {
	t.Helper()
	mustExec(t, rig.db, `INSERT OR IGNORE INTO artifact_data_collections(workspace_id,page_id,name) VALUES(?,'native-page',?)`, rig.wsID, collection)
	mustExec(t, rig.db, `INSERT INTO artifact_data_documents(workspace_id,page_id,collection,id,version,value_json,updated_by,updated_at) VALUES(?,'native-page',?,?,1,?,?,'2026-12-01T00:00:00Z')`, rig.wsID, collection, id, value, rig.userID)
}

// newBlocksRig has an App made of blocks: version 3 shared, version 4 not.
func newBlocksRig(t *testing.T) contentPreviewRig {
	t.Helper()
	t.Setenv("CREWSHIP_ARTIFACT_DASHBOARD_DATA_ENABLED", "true")
	rig := newAppPreviewRig(t)
	rig.publishBlocks(t, 2, "Shared title")
	if err := rig.projects().Share(t.Context(), artifacts.VersionKey{WorkspaceID: rig.wsID, PageID: "native-page"}, 3, 3, rig.allow); err != nil {
		t.Fatal(err)
	}
	rig.publishBlocks(t, 3, "Private title")
	for _, version := range []int64{3, 4} {
		rig.attach(t, version, "photos/a.png", "image/png", fmt.Sprint("a", version), 0)
		rig.attach(t, version, "photos/b.png", "image/png", fmt.Sprint("b", version), 0)
	}
	rig.addRow(t, "jobs", "one", `{"name":"Paint","note":"not on the screen"}`)
	rig.addRow(t, "costs", "one", `{"price":90125}`)
	return rig
}

// A card gets the opening screen with its own picture, rows and fields, in the
// version of its reader, and nothing from the other screens but their titles.
func TestBlocksPreviewIsTheOpeningScreen(t *testing.T) {
	rig := newBlocksRig(t)
	before := rig.auditRows(t)
	reader := craftNativePreviewPeer(t, rig.pagesTransferRig, "read")
	for _, c := range []struct{ who, version, title, picture string }{{"reader", "3", "Shared title", "a3"}, {"owner", "4", "Private title", "a4"}} {
		ctx := rig.owner
		if c.who == "reader" {
			ctx = reader
		}
		code, out := rig.get(t, ctx)
		var body appPreviewBody
		if code != 200 || out.State != "ready" || out.Kind != "app" || out.Version != c.version || json.Unmarshal(out.Body, &body) != nil {
			t.Fatalf("%s: %d %+v", c.who, code, out)
		}
		if body.Entrypoint != appkit.EntryPoint || len(body.Files) != 2 || len(body.Images) != 1 || string(body.Images[0].Content) != c.picture || len(body.Data) != 1 {
			t.Fatalf("%s: %+v", c.who, body)
		}
		if rows := body.Data[0]; rows.Collection != "jobs" || len(rows.Documents) != 1 || len(rows.Documents[0].Value) != 1 || string(rows.Documents[0].Value["name"]) != `"Paint"` {
			t.Errorf("%s: rows %+v", c.who, rows)
		}
		if app := body.Files[0].Content; !strings.Contains(app, c.title) || !strings.Contains(app, `"Costs"`) {
			t.Errorf("%s: %s", c.who, app)
		}
		for _, hidden := range []string{"90125", "Secret heading", "not on the screen", "photos/b.png"} {
			if strings.Contains(string(out.Body), hidden) {
				t.Errorf("%s: the card got %q", c.who, hidden)
			}
		}
		in := map[string]artifacts.VersionFile{}
		for _, f := range body.Files {
			in[f.Path] = artifacts.VersionFile{Content: []byte(f.Content), MediaType: f.MediaType}
		}
		if check := appkit.CheckFiles(in); len(check.Errors) > 0 {
			t.Errorf("%s: the screen cannot be drawn: %+v", c.who, check.Errors)
		}
	}
	mustExec(t, rig.db, `DELETE FROM page_grants WHERE page_id='native-page'`)
	if code, _ := rig.get(t, reader); code != 404 {
		t.Errorf("after revocation: %d", code)
	}
	admin := craftNativeVersionsMember(t, rig.pagesTransferRig, "blocks-admin", "Admin", "ADMIN", "")
	if code, _ := rig.get(t, admin); code != 404 {
		t.Errorf("an administrator: %d", code)
	}
	if after := rig.auditRows(t); after != before {
		t.Errorf("previews wrote %d audit rows", after-before)
	}
}

func TestBlocksPreviewLimits(t *testing.T) {
	for name, change := range map[string]func(*testing.T, contentPreviewRig){
		"too many rows": func(t *testing.T, rig contentPreviewRig) {
			for i := range appPreviewMaxRows {
				rig.addRow(t, "jobs", fmt.Sprint("row-", i), `{"name":"x"}`)
			}
		},
		"too much data": func(t *testing.T, rig contentPreviewRig) {
			rig.addRow(t, "jobs", "big", `{"name":"`+strings.Repeat("x", appPreviewMaxDataBytes)+`"}`)
		},
		"data switched off": func(t *testing.T, rig contentPreviewRig) {
			t.Setenv("CREWSHIP_ARTIFACT_DASHBOARD_DATA_ENABLED", "false")
			mustExec(t, rig.db, `UPDATE feature_flags SET enabled=0 WHERE key='artifact_dashboard_data'`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newBlocksRig(t)
			change(t, rig)
			if code, out := rig.get(t, rig.owner); code != 200 || out.State != "unsupported" || out.Body != nil {
				t.Errorf("%d %s %d bytes", code, out.State, len(out.Body))
			}
		})
	}
	t.Run("a large collection of another screen", func(t *testing.T) {
		rig := newBlocksRig(t)
		rig.addRow(t, "costs", "big", `{"price":"`+strings.Repeat("x", appPreviewMaxDataBytes)+`"}`)
		if _, out := rig.get(t, rig.owner); out.State != "ready" {
			t.Errorf("%+v", out.State)
		}
	})
	t.Run("a large picture", func(t *testing.T) {
		rig := newBlocksRig(t)
		rig.publishBlocks(t, 4, "Large")
		mustExec(t, rig.db, `DELETE FROM artifact_version_files WHERE page_id='native-page' AND version=5 AND path='photos/a.png'`)
		rig.attach(t, 5, "photos/a.png", "image/png", "large", artifacts.OpeningPageMaxImages+1)
		if _, out := rig.get(t, rig.owner); out.State != "ready" || strings.Contains(string(out.Body), `"images"`) {
			t.Errorf("%s", out.State)
		}
	})
}
