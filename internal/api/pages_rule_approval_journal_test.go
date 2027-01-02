package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

// An approval is in the chained journal as well as in the audit log. When the
// journal cannot take it, nothing of the save stays.
func TestPageRuleApproval_IsInTheChainOrNotAtAll(t *testing.T) {
	rig, panels := ruleHeldRig(t)
	key := []byte("page-rule-approval-test-key")
	writer := journal.NewWriter(rig.h.db, newTestLogger(), journal.WriterOptions{ChainKey: key, FlushInterval: time.Hour})
	t.Cleanup(func() { writer.Close() })
	published := 0
	writer.AddCommitObserver(func(entries []journal.Entry) {
		for _, e := range entries {
			if e.Type == journalPageRuleApproved {
				published++
			}
		}
	})
	rig.h.SetJournal(writer)
	held := rulesOnHoldFor(t, rig, "mia", "MANAGER")
	if len(held) != 2 {
		t.Fatalf("on hold: %+v", held)
	}
	approval := ruleApproval(held...)
	body := `{"panels":` + strings.Replace(panels, `"id":"sluzby"`, `"id":"sluzby","title":"Services"`, 1) + `,` + strings.TrimPrefix(approval, "{")
	count := func(query string) int { return pagesCountIn(t, rig.h, query) }
	versions, audits := count(`SELECT COUNT(*) FROM page_versions`), count(`SELECT COUNT(*) FROM audit_logs`)

	pagesExec(t, rig.h, `CREATE TRIGGER refuse_approval BEFORE INSERT ON journal_entries WHEN NEW.entry_type='page.rule_approved' BEGIN SELECT RAISE(ABORT,'refused'); END`)
	ruleWantCode(t, "journal refuses", rulePatchAs(t, rig, "mia", "MANAGER", body), http.StatusInternalServerError)
	if got := ruleAuthors(t, rig.h); got != "refresh=nobody,wake=nobody" {
		t.Errorf("authors = %s", got)
	}
	if v, a := count(`SELECT COUNT(*) FROM page_versions`), count(`SELECT COUNT(*) FROM audit_logs`); v != versions || a != audits {
		t.Errorf("%d versions and %d audit rows, were %d and %d", v, a, versions, audits)
	}
	if n := count(`SELECT COUNT(*) FROM page_panels WHERE title='Services'`); n != 0 || published != 0 {
		t.Errorf("the edit stayed (%d) or was announced (%d)", n, published)
	}

	pagesExec(t, rig.h, `DROP TRIGGER refuse_approval`)
	ruleWantCode(t, "approve", rulePatchAs(t, rig, "mia", "MANAGER", body), http.StatusOK)
	if got := ruleAuthors(t, rig.h); got != "refresh=mia,wake=mia" {
		t.Errorf("authors = %s", got)
	}
	if n := count(`SELECT COUNT(*) FROM journal_entries j JOIN audit_logs a ON a.id=json_extract(j.payload,'$.audit_log_id')
		WHERE j.entry_type='page.rule_approved' AND j.actor_id='mia' AND a.user_id='mia' AND a.action='page.rule_approved'
		AND json_extract(a.metadata,'$.hash')=json_extract(j.payload,'$.hash')`); n != 2 || published != 2 {
		t.Errorf("%d chained approvals, %d announced, want 2", n, published)
	}
	if n := count(`SELECT COUNT(*) FROM journal_entries WHERE entry_type='page.rule_approved' AND (payload LIKE '%sluzby%' OR payload LIKE '%devops%' OR summary LIKE '%flotila%')`); n != 0 {
		t.Error("the journal names the panel, its target or the page")
	}
	if result, err := journal.VerifyChainWithKey(t.Context(), rig.h.db, rig.wsID, key); err != nil || !result.OK {
		t.Errorf("chain: %+v, %v", result, err)
	}
}
