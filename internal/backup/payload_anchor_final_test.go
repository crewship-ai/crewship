package backup

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// cloneDumpTables copies dump with its own table map so a test can add rows
// without touching the original slices.
func cloneDumpTables(dump *DBDump) *DBDump {
	out := *dump
	out.Tables = make(map[string][]map[string]any, len(dump.Tables))
	for table, rows := range dump.Tables {
		out.Tables[table] = append([]map[string]any(nil), rows...)
	}
	return &out
}

// A row scoped to a workspace only through its crew (crew_members) that
// names another workspace's crew is refused before anything is written,
// on a dry run and on a real restore.
func TestPayloadParentAnchor_RefusesForeignCrewRow(t *testing.T) {
	ctx := context.Background()
	target := openMigratedDBCov(t)
	mineWS, _ := seedCovWorkspace(t, target, "mine")
	_, victimCrew := seedCovWorkspace(t, target, "victim")
	dump, err := DumpWorkspace(ctx, target, mineWS)
	if err != nil {
		t.Fatal(err)
	}
	forged := cloneDumpTables(dump)
	forged.Tables["crew_members"] = append(forged.Tables["crew_members"], map[string]any{
		"id": "cm_forged", "crew_id": victimCrew, "user_id": "u_cov_mine",
	})
	p := plaintextBundleFromDump(t, forged, nil)
	for _, dry := range []bool{true, false} {
		_, err := RestoreConfirmed(ctx, target, RestoreOptions{Path: p, Actor: covAdminActor(), DryRun: dry})
		if !errors.Is(err, ErrPayloadWorkspaceMismatch) {
			t.Fatalf("dry=%v: err = %v, want ErrPayloadWorkspaceMismatch", dry, err)
		}
		if !strings.Contains(err.Error(), "crews: 1 id(s), e.g. "+victimCrew) {
			t.Errorf("dry=%v: refusal does not name the foreign crew: %v", dry, err)
		}
	}
	if n := countRows(t, target, `SELECT COUNT(*) FROM crew_members WHERE crew_id = ?`, victimCrew); n != 0 {
		t.Fatalf("the other workspace's crew gained %d member row(s)", n)
	}

	// The same forgery is refused on a fork too: the foreign crew is not
	// carried, so RemapIDs would leave the row pointing at it.
	_, err = RestoreConfirmed(ctx, target, RestoreOptions{Path: p, Actor: covAdminActor(), DryRun: true, AsWorkspace: "forked-mine"})
	if !errors.Is(err, ErrPayloadWorkspaceMismatch) {
		t.Fatalf("fork: err = %v, want ErrPayloadWorkspaceMismatch", err)
	}
}

// Agent-scoped and carried-id variants, checked directly.
func TestPayloadParentAnchor_AgentAndCarriedIDs(t *testing.T) {
	ctx := context.Background()
	target := openMigratedDBCov(t)
	mineWS, _ := seedCovWorkspace(t, target, "mine")
	_, victimCrew := seedCovWorkspace(t, target, "victim")
	dump, err := DumpWorkspace(ctx, target, mineWS)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{Contents: Contents{Workspace: &WorkspaceSummary{ID: mineWS, Slug: "cov-mine"}}}

	if err := checkPayloadParentAnchor(ctx, target, m, dump, false); err != nil {
		t.Fatalf("unmodified dump refused: %v", err)
	}

	withAgent := cloneDumpTables(dump)
	withAgent.Tables["agent_skills"] = append(withAgent.Tables["agent_skills"], map[string]any{
		"agent_id": "a_cov_victim", "skill_id": "skill_x",
	})
	if err := checkPayloadParentAnchor(ctx, target, m, withAgent, false); !errors.Is(err, ErrPayloadWorkspaceMismatch) || !strings.Contains(err.Error(), "agents:") {
		t.Fatalf("foreign agent: err = %v, want ErrPayloadWorkspaceMismatch naming agents", err)
	}

	// A crew row the dump carries under the id of another workspace's crew:
	// an ordinary restore would attach the bundle's children to that crew,
	// so it is refused; a fork re-mints the id, so it is not.
	carried := cloneDumpTables(dump)
	carried.Tables["crews"] = append(carried.Tables["crews"], map[string]any{
		"id": victimCrew, "workspace_id": mineWS, "name": "Copy", "slug": "copy",
	})
	carried.Tables["crew_members"] = append(carried.Tables["crew_members"], map[string]any{
		"id": "cm_carried", "crew_id": victimCrew, "user_id": "u_cov_mine",
	})
	if err := checkPayloadParentAnchor(ctx, target, m, carried, false); !errors.Is(err, ErrPayloadWorkspaceMismatch) {
		t.Fatalf("carried colliding crew: err = %v, want ErrPayloadWorkspaceMismatch", err)
	}
	if err := checkPayloadParentAnchor(ctx, target, m, carried, true); err != nil {
		t.Fatalf("carried colliding crew on a fork: %v", err)
	}

	// An id that names no row on this instance is left to the FK check.
	dangling := cloneDumpTables(dump)
	dangling.Tables["crew_members"] = append(dangling.Tables["crew_members"], map[string]any{
		"id": "cm_dangling", "crew_id": "c_nowhere", "user_id": "u_cov_mine",
	})
	if err := checkPayloadParentAnchor(ctx, target, m, dangling, false); err != nil {
		t.Fatalf("unknown crew id refused: %v", err)
	}
}

// An ordinary bundle of a workspace with crews, agents and members passes
// the check on its own instance (beside another workspace) and restores onto
// a fresh one.
func TestPayloadParentAnchor_RoundTripPasses(t *testing.T) {
	ctx := context.Background()
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "rt")
	seedCovWorkspace(t, source, "neighbour")
	if _, err := source.ExecContext(ctx, `INSERT INTO crew_members (id, crew_id, user_id) VALUES (?, ?, ?)`, "cm_rt", crew, "u_cov_rt"); err != nil {
		t.Fatalf("seed member: %v", err)
	}
	dump, err := DumpWorkspace(ctx, source, ws)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{Contents: Contents{Workspace: &WorkspaceSummary{ID: ws, Slug: "cov-rt"}}}
	if err := checkPayloadParentAnchor(ctx, source, m, dump, false); err != nil {
		t.Fatalf("same instance: %v", err)
	}
	p := plaintextBundleFromDump(t, dump, nil)
	fresh := openMigratedDBCov(t)
	if _, err := RestoreConfirmed(ctx, fresh, RestoreOptions{Path: p, Actor: covAdminActor()}); err != nil {
		t.Fatalf("restore onto a fresh instance: %v", err)
	}
	if n := countRows(t, fresh, `SELECT COUNT(*) FROM crews WHERE id = ?`, crew); n != 1 {
		t.Fatalf("restored crews = %d, want 1", n)
	}
	if n := countRows(t, fresh, `SELECT COUNT(*) FROM crew_members WHERE crew_id = ?`, crew); n != 0 {
		t.Fatalf("restored member rows = %d, want 0", n)
	}
}

func TestRevocationTombstones_NotificationChannels(t *testing.T) {
	if !revocationTombstoneTables["notification_channels"] {
		t.Fatal("a deleted notification channel would come back live on restore")
	}
}
