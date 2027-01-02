package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// The journal names an exposed port by its exposure, never by its address.
func TestPortExposureJournalLeavesTheAddressOut(t *testing.T) {
	db := testutil.MigratedDB(t)
	for _, q := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES('px-ws','W','px-ws')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES('px-crew','px-ws','C','px-crew')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('px-agent','px-ws','px-crew','A','px-agent')`,
		`INSERT INTO port_exposures(id,workspace_id,crew_id,agent_id,token,container_id,container_ip,container_port,status,expires_at,created_at)
		 VALUES('px-1','px-ws','px-crew','px-agent','zebra-token','container-1','10.0.0.2',3000,'ACTIVE','2099-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	current, err := scanExposures(t.Context(), db.DB)
	if err != nil || len(current) != 1 {
		t.Fatalf("scan = %v %v", current, err)
	}
	rec := &addressRecorder{}
	diffAndEmit(t.Context(), rec, nil, current)
	diffAndEmit(t.Context(), rec, current, nil)
	raw, _ := json.Marshal(rec.entries)
	if len(rec.entries) != 2 || !strings.Contains(string(raw), "px-1") || strings.Contains(string(raw), "zebra-token") {
		t.Errorf("journal = %s", raw)
	}
}

type addressRecorder struct{ entries []journal.Entry }

func (r *addressRecorder) Emit(_ context.Context, e journal.Entry) (string, error) {
	r.entries = append(r.entries, e)
	return "", nil
}

func (r *addressRecorder) Flush(context.Context) error { return nil }
