package server

import (
	"slices"
	"testing"
)

func TestLoadCrewRuntimeNetworkUsesEffectiveAllowlist(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces (id,name,slug) VALUES ('w','W','w')`)
	mustExec(t, s.db, `INSERT INTO crews
		(id,workspace_id,name,slug,network_mode,allowed_domains,network_runtime_domains,allow_private_endpoints)
		VALUES ('c','w','C','c','restricted','["new.example"]','["old.example"]',1)`)
	check := func(want string) {
		t.Helper()
		network, err := s.loadCrewRuntimeNetwork(t.Context(), "c")
		if err != nil || network.Mode != "restricted" || !network.AllowPrivateEndpoints ||
			!slices.Equal(network.AllowedDomains, []string{want}) {
			t.Fatalf("network = %+v, err=%v, want host %s", network, err, want)
		}
	}
	check("old.example")
	mustExec(t, s.db, `UPDATE crews SET network_runtime_domains=NULL WHERE id='c'`)
	check("new.example")

	mustExec(t, s.db, `UPDATE crews SET network_recycle_required=1 WHERE id='c'`)
	if _, err := s.loadCrewRuntimeNetwork(t.Context(), "c"); err == nil {
		t.Fatal("admitted work before the revocation stop was confirmed")
	}
}
