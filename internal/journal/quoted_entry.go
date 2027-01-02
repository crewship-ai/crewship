package journal

import (
	"maps"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/setupfail"
)

// ownHookKinds are the hooks that run a script or call an address the workspace
// set up. Their message is the workspace's own. The message of any other kind, and
// of an entry that names none, can be what a model wrote.
var ownHookKinds = []string{"shell", "http"}

const (
	monitorSource   = "behaviorhook_sampled"
	approvalExpired = "approval timed out"
	// An approval was called off by the agent or by a person.
	ApprovalCancelled           = "approval cancelled"
	ApprovalCancelledByOperator = "approval cancelled by operator"
)

// ReadableEntry is a stored entry as every reader gets it. Entries of the Keeper
// give the facts, see KeeperFacts. Entries of an earlier version also repeat the
// words of a memory search, the reason of the behavior monitor and the reason of an
// approval that ran out. They do not say whose words those are, so no role is shown
// to have a right to them. The note of the person who decided about an approval or
// called it off is in the approvals list, for the people who may decide. The stored
// entry stays as it is.
func ReadableEntry(e Entry) Entry {
	quoted := ""
	switch e.Type {
	case EntryProvisioningFailed, EntryProvisioningBuildFailed, EntryProvisioningStep:
		e = setupEntry(e)
	case EntryApprovalTimeout:
		e.Summary = approvalExpired
		if kind, _ := e.Payload["kind"].(string); kind != "" {
			e.Summary += ": " + kind
		}
	case EntryApprovalGranted, EntryApprovalDenied:
		quoted = "comment"
	case EntryApprovalCancelled:
		quoted = "reason"
		if strings.HasPrefix(e.Summary, ApprovalCancelledByOperator) {
			e.Summary = ApprovalCancelledByOperator
		} else {
			e.Summary = ApprovalCancelled
		}
	case EntryMemorySearched:
		quoted = "query"
	case EntryHookBlocked:
		kind, _ := e.Payload["handler_kind"].(string)
		if source, _ := e.Payload["source"].(string); source == monitorSource || !slices.Contains(ownHookKinds, kind) {
			quoted = "message"
		}
	}
	e = setupErrors(e)
	if _, found := e.Payload[quoted]; found {
		e.Payload = maps.Clone(e.Payload)
		delete(e.Payload, quoted)
	}
	return KeeperFacts(e)
}

// setupEntry is a stored entry about a crew's setup without what a command or a
// build printed. Earlier versions kept the command, its output and the end of the
// build log; no role is shown them, see setupfail.
func setupEntry(e Entry) Entry {
	stored, _ := e.Payload["error"].(string)
	_, detail := e.Payload["detail"]
	detail = detail && e.Type != EntryProvisioningStep
	if stored != "" || detail {
		e.Payload = maps.Clone(e.Payload)
		if stored != "" {
			e.Payload["error"] = setupfail.Text(stored)
		}
		if detail {
			delete(e.Payload, "detail")
		}
	}
	if e.Type == EntryProvisioningFailed {
		e.Summary = SetupFailedSummary + e.CrewID
	}
	return e
}

// setupErrorFields hold the error of a run or a step, which can be that its crew
// did not start.
var setupErrorFields = []string{"error", "error_message", "error_message_preview"}

// setupErrors takes the text of a setup command out of an entry about a run.
func setupErrors(e Entry) Entry {
	// The answer to a question between agents repeats the error in its summary.
	e.Summary = setupfail.RunText(e.Summary)
	cloned := false
	for _, field := range setupErrorFields {
		stored, _ := e.Payload[field].(string)
		shown := setupfail.RunText(stored)
		if shown == stored {
			continue
		}
		if !cloned {
			e.Payload, cloned = maps.Clone(e.Payload), true
		}
		e.Payload[field] = shown
	}
	return e
}

// SetupErrorSQL is true for a stored entry whose error or summary can quote a setup command,
// see setupErrors. alias is its table in the query. It is never NULL.
func SetupErrorSQL(alias string) string {
	payload := alias + ".payload"
	var fields []string
	for _, field := range setupErrorFields {
		fields = append(fields, setupfail.QuotedSQL(`json_extract(`+payload+`,'$.`+field+`')`))
	}
	return `(` + setupfail.QuotedSQL(alias+".summary") + ` OR ` + setupfail.QuotedSQL(payload) + ` AND CASE WHEN json_valid(` + payload + `) THEN ` + strings.Join(fields, " OR ") + ` ELSE 1 END)`
}

// SetupFailedSummary comes before the crew's id in the summary of a failed setup.
const SetupFailedSummary = "provisioning failed for crew "

// quotingEntrySQL is a stored entry j whose payload has words ReadableEntry leaves
// out. Search looks at its summary only.
var quotingEntrySQL = `(` + SetupErrorSQL("j") + ` OR j.entry_type IN ('memory.searched','hook.blocked','approval.granted','approval.denied','approval.cancelled','provisioning.failed','provisioning.build_failed','provisioning.step') AND CASE WHEN NOT json_valid(j.payload) THEN 1
 WHEN j.entry_type='memory.searched' THEN json_extract(j.payload,'$.query') IS NOT NULL
 WHEN j.entry_type='approval.cancelled' THEN json_extract(j.payload,'$.reason') IS NOT NULL
 WHEN j.entry_type LIKE 'provisioning.%' THEN COALESCE(json_extract(j.payload,'$.error'),json_extract(j.payload,'$.detail')) IS NOT NULL
 WHEN j.entry_type<>'hook.blocked' THEN json_extract(j.payload,'$.comment') IS NOT NULL
 ELSE json_extract(j.payload,'$.message') IS NOT NULL AND (COALESCE(json_extract(j.payload,'$.source'),'')='` + monitorSource + `'
  OR COALESCE(json_extract(j.payload,'$.handler_kind'),'') NOT IN (` + keeperQuoted(ownHookKinds) + `)) END)`

// approvalSummaryShownSQL is false for a stored entry j of an approval that ran out
// or was called off, or about a failed setup, whose summary ReadableEntry changes,
// so a search does not match it. It is never NULL.
var approvalSummaryShownSQL = `NOT ` + setupfail.QuotedSQL("j.summary") + ` AND (j.entry_type<>'provisioning.failed' OR j.summary='` + SetupFailedSummary + `'||COALESCE(j.crew_id,'')) AND (j.entry_type NOT IN ('approval.timeout','approval.cancelled')
 OR (j.entry_type='approval.cancelled' AND j.summary IN ('` + ApprovalCancelled + `','` + ApprovalCancelledByOperator + `'))
 OR (j.entry_type='approval.timeout' AND (j.summary='` + approvalExpired + `'
  OR j.summary='` + approvalExpired + `: '||COALESCE(json_extract(CASE WHEN json_valid(j.payload) THEN j.payload ELSE '{}' END,'$.kind'),''))))`
