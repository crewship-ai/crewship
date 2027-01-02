package api

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// What clients and the public read rests on the owner's right. It ends with the
// owner's account, and with it what a signed-in client may still do.
func TestLinksOfAnArtifactFollowTheStandingOfItsOwner(t *testing.T) {
	for name, change := range map[string][2]string{
		"suspended": {`UPDATE users SET suspended_at='2026-12-24T00:00:00Z' WHERE id='author'`, `UPDATE users SET suspended_at=NULL WHERE id='author'`},
		"guest":     {`UPDATE workspace_members SET access_mode='restricted' WHERE user_id='author'`, `UPDATE workspace_members SET access_mode='trusted' WHERE user_id='author'`},
		"removed":   {`DELETE FROM workspace_members WHERE user_id='author'`, ``},
	} {
		t.Run(name, func(t *testing.T) {
			m := newPublicMatrix(t)
			m.f.t = t
			signedIn, unopened := m.invite("jana@example.com", "").signIn(), m.invite("petr@example.com", "")
			public := m.anyone()
			app, _ := public.app()
			sha := app.Attachments[0].SHA256
			if rr := signedIn.do("GET", "/app", ""); rr.Code != http.StatusOK {
				t.Fatalf("control: %d %s", rr.Code, rr.Body)
			}
			entries := m.count(`SELECT count(*) FROM artifact_data_documents`)
			mustExec(t, m.f.db, change[0])
			public.dead(name, sha)
			signedIn.dead(name, sha)
			if rr := unopened.open(""); rr.Code == http.StatusOK || unopened.cookie != "" {
				t.Errorf("a link was opened: %d %s", rr.Code, rr.Body)
			}
			if rr := signedIn.do("POST", "/forms/wishes", answers(1, 0, "late", "LATE-ANSWER")); rr.Code < 400 {
				t.Errorf("answers were taken: %d %s", rr.Code, rr.Body)
			}
			if n := m.count(`SELECT count(*) FROM artifact_data_documents`); n != entries {
				t.Errorf("%d entries, had %d", n, entries)
			}
			if change[1] != "" {
				mustExec(t, m.f.db, change[1])
				if rr := signedIn.do("GET", "/app", ""); rr.Code != http.StatusOK {
					t.Errorf("not back: %d %s", rr.Code, rr.Body)
				}
			}
		})
	}
}

// Two people who save over the same version at the same moment: one of them
// wins, the other is told, and nothing is overwritten.
func TestTwoEditorsAtOnceKeepOneVersion(t *testing.T) {
	m := newRBACMatrix(t, true)
	const url = "/api/v1/pages/matrix/artifact/versions"
	latest := func() (n int) {
		t.Helper()
		if err := m.f.db.QueryRow(`SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, m.page).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for round := range 10 {
		base := latest()
		codes := make([]int, 6)
		replies := make([]string, len(codes))
		var wait sync.WaitGroup
		for i := range codes {
			wait.Go(func() {
				user := []string{"author", "editor"}[i%2]
				body := strings.Replace(dashboardBody(base, "sales"), "Dashboard", fmt.Sprintf("ROUND-%d-%d", round, i), 1)
				rr := m.do(user, "POST", url, body)
				codes[i], replies[i] = rr.Code, rr.Body.String()
			})
		}
		wait.Wait()
		saved := 0
		for i, code := range codes {
			switch code {
			case http.StatusOK, http.StatusCreated:
				saved++
			case http.StatusConflict:
			default:
				// Too many saves at once are refused, and say that nothing was saved.
				if code == http.StatusServiceUnavailable && strings.Contains(replies[i], "artifact_storage_busy") {
					continue
				}
				t.Errorf("round %d: %d %s", round, code, replies[i])
			}
		}
		if saved != 1 || latest() != base+1 {
			t.Fatalf("round %d: %d saved, version %d after %d: %v", round, saved, latest(), base, codes)
		}
	}
}

// Edit is taken away while the editor keeps saving. No save is accepted after
// the owner was told that it is gone.
func TestEditTakenAwayWhileSavingEndsAtOnce(t *testing.T) {
	m := newRBACMatrix(t, true)
	const page = "/api/v1/pages/matrix"
	var revoked, accepted int
	head := func() (n int) {
		if err := m.f.db.QueryRow(`SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, m.page).Scan(&n); err != nil {
			t.Error(err)
		}
		return n
	}
	stop, started := make(chan struct{}), make(chan struct{})
	var wait sync.WaitGroup
	wait.Go(func() {
		for i := 0; ; i++ {
			rr := m.do("editor", "POST", page+"/artifact/versions", dashboardBody(head(), "sales"))
			if rr.Code < 300 {
				accepted++
			}
			if i == 2 {
				close(started)
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	})
	<-started
	if rr := m.do("author", "DELETE", page+"/grants?subject_type=user&subject=editor&level=write", ""); rr.Code != http.StatusOK {
		t.Errorf("revoke: %d %s", rr.Code, rr.Body)
	}
	revoked = head()
	for range 20 {
		if rr := m.do("editor", "POST", page+"/artifact/versions", dashboardBody(head(), "sales")); rr.Code < 400 {
			t.Errorf("saved after the revocation: %d", rr.Code)
		}
	}
	close(stop)
	wait.Wait()
	if accepted == 0 {
		t.Error("control: the editor never saved")
	}
	if n := head(); n != revoked {
		t.Errorf("version %d after the revocation at %d", n, revoked)
	}
}
