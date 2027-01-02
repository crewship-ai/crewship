package api

import "testing"

// newRunReaders is the artifact matrix's workspace with a person of every role
// and an agent, whose private chat "sweep-chat" belongs to "author".
func newRunReaders(t *testing.T) *rbacMatrix {
	t.Helper()
	m := newRBACMatrix(t, false)
	for id, role := range map[string]string{"viewer": "VIEWER", "manager": "MANAGER"} {
		seedInstanceUser(t, m.f.db, id, id+"@ex.com", rbacWS, role)
		m.tokens[id] = mintTokenFor(t, m.f.db, id, "runreaders"+id+"0000000000000")
	}
	mustExec(t, m.f.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('fcrew',?,'Files','files')`, rbacWS)
	mustExec(t, m.f.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('sweep-agent',?,'fcrew','Sweep','sweep-agent')`, rbacWS)
	mustExec(t, m.f.db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,title,visibility,origin) VALUES('sweep-chat','sweep-agent',?,'author','Private','private','UI')`, rbacWS)
	return m
}
