package api

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/access"
)

func TestCrewNetworkWriteAuthority(t *testing.T) {
	const domainPatch = `{"allowed_domains":["docs.example.org"]}`
	for _, tc := range []struct {
		name, role, body string
		want             int
	}{
		{"member with manage", "MEMBER", domainPatch, 403},
		{"revoked before write", "MANAGER", domainPatch, 403},
		{"grant for another crew", "MANAGER", domainPatch, 403},
		{"manager requests open", "MANAGER", `{"network_mode":"free"}`, 403},
		{"manager adds host", "MANAGER", domainPatch, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCrewManageHTTPFixture(t)
			execOrFatal(t, f.db, `UPDATE crews SET network_mode='restricted', allowed_domains=NULL WHERE id=?`, f.crew)
			execOrFatal(t, f.db, `UPDATE workspace_members SET role=? WHERE id=?`, tc.role, f.member)
			target := f.crew
			if tc.name == "grant for another crew" {
				execOrFatal(t, f.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('other',?,'Other','other')`, f.workspace)
				target = "other"
			}
			if rr := f.grant(t, []access.Right{{Kind: "crew", ID: target, Operation: "manage"}}, "trusted"); rr.Code != 200 {
				t.Fatal(rr.Code, rr.Body.String())
			}
			if tc.name == "revoked before write" {
				f.beforeBody = func() { execOrFatal(t, f.db, `DELETE FROM access_grants WHERE member_id=?`, f.member) }
			}
			rr := f.do(f.user, "PATCH", "/api/v1/crews/"+f.crew, tc.body)
			if rr.Code != tc.want {
				t.Fatal(rr.Code, rr.Body.String())
			}
			var mode, domains string
			if err := f.db.QueryRow(`SELECT network_mode,COALESCE(allowed_domains,'') FROM crews WHERE id=?`, f.crew).Scan(&mode, &domains); err != nil {
				t.Fatal(err)
			}
			wantDomains := ""
			if tc.want == 200 {
				wantDomains = `["docs.example.org"]`
			}
			if mode != "restricted" || domains != wantDomains {
				t.Fatalf("stored policy: %s %s", mode, domains)
			}
		})
	}
}
