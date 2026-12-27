package server

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftassets"
	"github.com/crewship-ai/crewship/internal/testutil"
)

func TestCraftRealtimeChatSheetRequiresTheExactEditorAndEngine(t *testing.T) {
	pilot := craftassets.Component{
		Application: "gridcraft", DocumentFormat: craftassets.DocumentFormatWorkbook,
		Engine: craftassets.File{SHA256: "ed771109af7ca790dbbeaa68d3e229e8c4555be0e812273f9729f58c3b4b7961"},
		Editor: craftassets.Editor{Digest: "9e7330f0e10aacc365eb89826981faa1fb224a2e0b01b20561354df4df989c1c"},
	}
	if !craftRealtimeChatSheetPin(pilot) {
		t.Fatal("the verified GridCraft pair should be admitted")
	}
	hosted := pilot
	hosted.Engine.SHA256 = "f97310d4b8f45e65a62bdf4d15bec9f720cd2561cb67683fe8eaf1f2697ba7d4"
	hosted.Editor.Digest = "e11f45e9f2ff64f656f74448fc3a5a6971c289a38d0d5dc6487b86fca8a2f42d"
	if !craftRealtimeChatSheetPin(hosted) {
		t.Fatal("the hosted GridCraft pair should be admitted")
	}
	clear := hosted
	clear.Engine.SHA256 = "c83efc475f252ad63b83ad3765fc3da40df31792d6682167aebf819e280c8451"
	clear.Editor.Digest = "1776c7506c2f9b155296637d839dd3f198bc8b4a35267f7466ff5c0d0cb84e16"
	if !craftRealtimeChatSheetPin(clear) {
		t.Fatal("the hosted clear_range pair should be admitted")
	}
	preserveLayout := clear
	preserveLayout.Engine.SHA256 = "ccca994f0afb0d791b71791cbb987fbd7cead16f239f395247a4197f5c7b40ee"
	preserveLayout.Editor.Digest = "aa85051db36c4d775f599b90d3555ff1e476f5b66c09666019accdb751fe96ea"
	if !craftRealtimeChatSheetPin(preserveLayout) {
		t.Fatal("the verified layout-preserving GridCraft pair should be admitted")
	}
	v020 := preserveLayout
	v020.Engine.SHA256 = "6f5ef422f156de49982900a75bd6a5e5072e85ddbf0796eb7cccd0685a8c7a85"
	v020.Editor.Digest = "d08b9a501895811c0d8e77a29d0989e5aa1ae0b00792d87a05bfb50d1481048d"
	if !craftRealtimeChatSheetPin(v020) {
		t.Fatal("the GridCraft 0.20.0 pair should be admitted")
	}
	formulaCache := v020
	formulaCache.Engine.SHA256 = "fa81b49466430e8e9ebd0b2764ca3370c186b0345a0eec8fe7b39189c18377d4"
	formulaCache.Editor.Digest = "beaaf1db06691eb4d01c136bd2f7c20866694874f630576af42b29ddbd719b78"
	if !craftRealtimeChatSheetPin(formulaCache) {
		t.Fatal("the GridCraft 0.20.0 formula-cache pair should be admitted")
	}
	oneDocument := formulaCache
	oneDocument.Engine.SHA256 = "ab85ccf02560cae606c5183ae1a6538138a729e4227f3e0608185fcad39c677d"
	oneDocument.Editor.Digest = "00588471e2ee1f1b18e85bf5e37f25c5db7cdfb9351ed393c69c04b7a373d9eb"
	if !craftRealtimeChatSheetPin(oneDocument) {
		t.Fatal("the GridCraft 0.20.0 one-document pair should be admitted")
	}
	everyStroke := oneDocument
	everyStroke.Engine.SHA256 = "4ba84c67948d91a374adba7e6865ee8964ad0782172ba55d8e632af81bcbca7c"
	everyStroke.Editor.Digest = "5b3d10bf860b88bd955783d62ae76ced707ab42522fce4756c2a5deecbf61d99"
	if !craftRealtimeChatSheetPin(everyStroke) {
		t.Fatal("the GridCraft 0.20.0 every-stroke pair should be admitted")
	}
	// A person edits with the pair; an agent needs its engine too. The pilot
	// engine has no tools for agents.
	for _, component := range []craftassets.Component{hosted, clear, preserveLayout, v020, formulaCache, oneDocument, everyStroke} {
		if !hostedGridCraftEngine(component.Engine.SHA256) {
			t.Fatalf("engine %s edits chat workbooks but gives agents no Sheet tools", component.Engine.SHA256)
		}
	}
	if hostedGridCraftEngine(pilot.Engine.SHA256) || hostedGridCraftEngine("") {
		t.Fatal("an engine without agent tools was admitted")
	}
	everyStrokeEngine, everyStrokeEditor := everyStroke, everyStroke
	everyStrokeEngine.Editor, everyStrokeEditor.Engine = oneDocument.Editor, oneDocument.Engine
	oneDocumentEngine, oneDocumentEditor := oneDocument, oneDocument
	oneDocumentEngine.Editor, oneDocumentEditor.Engine = formulaCache.Editor, formulaCache.Engine
	formulaCacheEngine, formulaCacheEditor := formulaCache, formulaCache
	formulaCacheEngine.Editor, formulaCacheEditor.Engine = v020.Editor, v020.Engine
	v020Engine, v020Editor := v020, v020
	v020Engine.Editor, v020Editor.Engine = preserveLayout.Editor, preserveLayout.Engine
	layoutEngine, layoutEditor := preserveLayout, preserveLayout
	layoutEngine.Editor, layoutEditor.Engine = clear.Editor, clear.Engine
	clearEngine, clearEditor := clear, clear
	clearEngine.Editor, clearEditor.Engine = hosted.Editor, hosted.Engine
	pilotEngine, hostedEngine := pilot, hosted
	pilotEngine.Editor, hostedEngine.Editor = hosted.Editor, pilot.Editor
	otherEngine, otherEditor, previous, native := pilot, pilot, pilot, pilot
	otherEngine.Engine.SHA256 = "9bdfd31575304e0ce9aac2c809449ed755621bea109cf155f526741d6d240f3b"
	otherEditor.Editor.Digest = "ed76427dd789894bd7401094508edd5bfbe33dd17c12596b7f6df69f5ccae5d2"
	previous.Engine, previous.Editor = otherEngine.Engine, otherEditor.Editor
	native.DocumentFormat = ""
	for name, component := range map[string]craftassets.Component{
		"previous engine with current editor":           otherEngine,
		"current engine with previous editor":           otherEditor,
		"previous pair serves preview only":             previous,
		"native document format":                        native,
		"pilot engine with hosted editor":               pilotEngine,
		"hosted engine with pilot editor":               hostedEngine,
		"clear engine with previous editor":             clearEngine,
		"previous engine with clear editor":             clearEditor,
		"layout-preserving engine with clear editor":    layoutEngine,
		"clear engine with layout-preserving editor":    layoutEditor,
		"0.20.0 engine with 0.19.1 editor":              v020Engine,
		"0.19.1 engine with 0.20.0 editor":              v020Editor,
		"formula-cache engine with 0.20.0 editor":       formulaCacheEngine,
		"0.20.0 engine with formula-cache editor":       formulaCacheEditor,
		"one-document engine with formula-cache editor": oneDocumentEngine,
		"formula-cache engine with one-document editor": oneDocumentEditor,
		"every-stroke engine with one-document editor":  everyStrokeEngine,
		"one-document engine with every-stroke editor":  everyStrokeEditor,
	} {
		t.Run(name, func(t *testing.T) {
			if craftRealtimeChatSheetPin(component) {
				t.Fatal("an unmatched package was admitted to realtime editing")
			}
		})
	}
}

func TestGridCraftMCPPilotSelectsExactIDs(t *testing.T) {
	db := testutil.MigratedDB(t)
	pilot := gridCraftMCPPilot(db.DB, &craftapps.Policy{})
	write := gridCraftMCPWritePilot(db.DB, &craftapps.Policy{})
	ctx := t.Context()
	if pilot(ctx, "agent-1", "crew-1") {
		t.Fatal("missing setting enabled the pilot")
	}
	set := func(key, value string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value); err != nil {
			t.Fatal(err)
		}
	}
	set(gridCraftMCPReadPilotSetting, `{"agent_id":"agent-1 "}`)
	if pilot(ctx, "agent-1", "crew-1") {
		t.Fatal("malformed setting enabled the pilot")
	}
	set(gridCraftMCPReadPilotSetting, `{"agent_id":"agent-1"}`)
	if !pilot(ctx, "agent-1", "crew-2") || pilot(ctx, "agent-2", "crew-1") {
		t.Fatal("agent target did not take effect")
	}
	set(gridCraftMCPReadPilotSetting, `{"crew_id":"crew-1"}`)
	if !pilot(ctx, "agent-2", "crew-1") || pilot(ctx, "agent-1", "crew-2") {
		t.Fatal("crew target did not take effect")
	}
	set(gridCraftMCPReadPilotSetting, `{"agent_id":"agent-1","crew_id":"crew-1"}`)
	if !pilot(ctx, "agent-1", "crew-1") || pilot(ctx, "agent-1", "crew-2") || pilot(ctx, "agent-2", "crew-1") {
		t.Fatal("combined selectors did not narrow the pilot")
	}
	if write(ctx, nil, "agent-1", "crew-1") {
		t.Fatal("read selector enabled writes")
	}
	set(gridCraftMCPWritePilotSetting, `{"agent_id":"agent-2"}`)
	if write(ctx, nil, "agent-1", "crew-1") || write(ctx, nil, "agent-2", "crew-1") {
		t.Fatal("write and read targets did not intersect")
	}
	set(gridCraftMCPWritePilotSetting, `{"agent_id":"agent-1"}`)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if !write(ctx, tx, "agent-1", "crew-1") {
		t.Fatal("eligible pilot denied in publishing transaction")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM app_settings WHERE key=?`, gridCraftMCPWritePilotSetting); err != nil {
		t.Fatal(err)
	}
	if write(ctx, tx, "agent-1", "crew-1") {
		t.Fatal("publishing transaction ignored write selector removal")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM app_settings WHERE key=?`, gridCraftMCPReadPilotSetting); err != nil {
		t.Fatal(err)
	}
	if pilot(ctx, "agent-1", "crew-1") {
		t.Fatal("pilot remained enabled after deletion")
	}
}

// With the instance administrator's agents in Word and Sheet on, a missing
// pilot row lets every agent in; a present row still narrows, and a
// malformed or oversized one is still off. With agents off nothing changes.
func TestGridCraftMCPPilotFollowsInstanceAgents(t *testing.T) {
	cases := []struct {
		name          string
		agents        bool
		read, write   string // "" = no row
		wantR, wantRW bool
	}{
		{name: "agents off, no rows", wantR: false, wantRW: false},
		{name: "agents off, read row for agent", read: `{"agent_id":"agent-1"}`, wantR: true, wantRW: false},
		{name: "agents on, no rows", agents: true, wantR: true, wantRW: true},
		{name: "agents on, read row for agent", agents: true, read: `{"agent_id":"agent-1"}`, wantR: true, wantRW: true},
		{name: "agents on, read row for another agent", agents: true, read: `{"agent_id":"agent-2"}`, wantR: false, wantRW: false},
		{name: "agents on, write row for another agent", agents: true, write: `{"agent_id":"agent-2"}`, wantR: true, wantRW: false},
		{name: "agents on, malformed read row", agents: true, read: `{"agent_id":"agent-1 "}`, wantR: false, wantRW: false},
		{name: "agents on, malformed write row", agents: true, write: `not json`, wantR: true, wantRW: false},
		{name: "agents on, oversized read row", agents: true, read: `{"agent_id":"agent-1","x":"` + strings.Repeat("a", 1100) + `"}`, wantR: false, wantRW: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := testutil.MigratedDB(t)
			ctx := t.Context()
			policy := &craftapps.Policy{}
			if c.agents {
				if _, _, err := policy.Set(ctx, db.DB, craftapps.Agents, craftapps.Enabled, "admin", 0); err != nil {
					t.Fatal(err)
				}
			}
			for key, value := range map[string]string{gridCraftMCPReadPilotSetting: c.read, gridCraftMCPWritePilotSetting: c.write} {
				if value == "" {
					continue
				}
				if _, err := db.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES(?,?)`, key, value); err != nil {
					t.Fatal(err)
				}
			}
			if got := gridCraftMCPPilot(db.DB, policy)(ctx, "agent-1", "crew-1"); got != c.wantR {
				t.Fatalf("read pilot = %v, want %v", got, c.wantR)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if got := gridCraftMCPWritePilot(db.DB, policy)(ctx, tx, "agent-1", "crew-1"); got != c.wantRW {
				t.Fatalf("write pilot (in transaction) = %v, want %v", got, c.wantRW)
			}
			// A lock in the server configuration wins over the stored choice.
			locked := &craftapps.Policy{Locked: map[string]bool{craftapps.Agents: false}}
			if c.read == "" && gridCraftMCPPilot(db.DB, locked)(ctx, "agent-1", "crew-1") {
				t.Fatal("agents locked off by configuration still opened a missing pilot row")
			}
		})
	}
}

// Agents on by default (no stored choice) open a missing pilot row like an
// administrator's on, a present row still narrows, and an administrator's
// stored off closes it again.
func TestGridCraftMCPPilotFollowsDefaultOnAgents(t *testing.T) {
	db := testutil.MigratedDB(t)
	ctx := t.Context()
	policy := &craftapps.Policy{DefaultOn: map[string]bool{craftapps.Agents: true}}
	if !gridCraftMCPPilot(db.DB, policy)(ctx, "agent-1", "crew-1") {
		t.Fatal("default-on agents did not open a missing pilot row")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO app_settings(key,value) VALUES(?,?)`, gridCraftMCPReadPilotSetting, `{"agent_id":"agent-2"}`); err != nil {
		t.Fatal(err)
	}
	if gridCraftMCPPilot(db.DB, policy)(ctx, "agent-1", "crew-1") {
		t.Fatal("a pilot row for another agent did not narrow default-on agents")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM app_settings WHERE key=?`, gridCraftMCPReadPilotSetting); err != nil {
		t.Fatal(err)
	}
	if _, _, err := policy.Set(ctx, db.DB, craftapps.Agents, craftapps.Disabled, "admin", 0); err != nil {
		t.Fatal(err)
	}
	if gridCraftMCPPilot(db.DB, policy)(ctx, "agent-1", "crew-1") {
		t.Fatal("an administrator's off did not close the pilot")
	}
}
