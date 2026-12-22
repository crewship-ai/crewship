package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/policy"
)

// crewshipActions satisfies pipeline.CrewshipActions: it turns one `crewship`
// routine step into a call on the daemon's OWN internal API, over loopback,
// with the master X-Internal-Token.
//
// Why loopback rather than calling the handler in-process: every guard those
// routes carry — workspace binding, crew binding, capability checks, rate
// limits, the audit rows they write — is written INTO the handlers. Going
// through them inherits all of it for free. An in-process path would be a
// second door that has to re-implement each guard, which is the "two files
// each claiming the other enforces it" failure this repo already had once
// (#1791). The accepted costs are a localhost round-trip, and that a
// master-token caller gets no server-side workspace injection and must supply
// and self-police workspace_id — which is why identity fields are injected
// here from the RUN and always win over anything the routine author wrote.
type crewshipActions struct {
	baseURL       string
	internalToken string
	policy        *policy.Resolver
	// db serves the volume bounds this door owns — the ones the per-call
	// autonomy matrix cannot express. Today that is the escalation backlog cap
	// (crewship_escalation_cap.go), counted from server-side rows.
	db     *sql.DB
	logger *slog.Logger
	client *http.Client
}

// newCrewshipActions builds the dispatcher. baseURL is the daemon's own
// loopback address (WithInternalLoopbackURL); an empty one disables the
// capability, and crewship steps then fail closed with the executor's wiring
// hint rather than silently doing nothing.
func newCrewshipActions(baseURL, internalToken string, pol *policy.Resolver, db *sql.DB, logger *slog.Logger) pipeline.CrewshipActions {
	if strings.TrimSpace(baseURL) == "" || strings.TrimSpace(internalToken) == "" {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &crewshipActions{
		baseURL:       strings.TrimRight(baseURL, "/"),
		internalToken: internalToken,
		policy:        pol,
		db:            db,
		logger:        logger,
		// A routine step must not be able to wedge a run against our own
		// daemon. The internal routes are local writes; 30s is generous.
		client: &http.Client{
			Timeout: 30 * time.Second,
			// Never follow a redirect. This request carries the MASTER internal
			// token — the credential that buys unscoped access to every internal
			// route — and Go's default client follows up to ten hops, copying
			// every header it does not recognise as a credential to whatever host
			// it lands on. Its list is Authorization, Cookie, WWW-Authenticate;
			// X-Internal-Token is not on it, so one 3xx is the whole distance
			// between a loopback call and handing the master token to a stranger.
			//
			// A redirect from THIS call is never legitimate, which is what makes
			// refusing it free rather than a trade. baseURL is the daemon's own
			// loopback address and the path is built from a verb table in this
			// file: every route on the other side answers JSON, and a route
			// that wanted to send this caller somewhere else would be telling the
			// daemon to ask itself a different question — which it could simply
			// have answered. So a 3xx here means something has been inserted into
			// a call that was supposed to stay on this machine, and the only safe
			// reading of it is failure.
			//
			// ErrUseLastResponse rather than an error: the 3xx becomes the
			// response, so the status check below reports "returned 302" with the
			// body, and the step fails naming what happened instead of an opaque
			// transport error.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// crewshipInjected are the body fields the DISPATCHER owns. They are written
// after the author's args, so an authored value can never replace them: a
// routine naming a foreign workspace_id or a sibling crew_id would be the
// whole cross-tenant hole the master token's lack of injection opens.
//
// The last two are the ACTING AGENT under the two names the internal routes
// spell it, and both are here for the same reason the first four are — the
// routine author does not get to say who acted:
//
//   - agent_id is what the issue routes read (issues_internal.go's comment
//     handler requires it, update/relations attribute the audit row to it), so
//     without injection issue.comment 400s and issue.update files its change
//     under "system".
//   - actor_agent_id is what POST /internal/assignments reads, and it is the id
//     the DELEGATION CAP measures depth from (delegation_limits.go: "depth
//     comes from assignments.depth of the row the CALLER is executing, found by
//     the acting agent id"). An author-supplied value there is depth
//     laundering — name a shallow agent, get a shallow position — which is the
//     /query failure that file exists in order not to be. Stripping it is not
//     optional.
//
// Both are set from the run's author agent, which may be empty for a routine a
// human authored. Empty is the same as absent to every route that reads them:
// assignments falls back to the chat's agent, issue.update attributes to
// "system", issue.comment refuses with "agent_id is required" — the honest
// answer, since a comment needs an author it can name.
var crewshipInjected = []string{
	"workspace_id", "crew_id", "author_agent_id", "author_run_id",
	"agent_id", "actor_agent_id",
	"source_run_id", "source_agent_id", "chat_origin_id", "human_authority", "trigger_message_id", "operation_key",
}

// crewshipTenantScopedArgs are author-supplied args that NAME A ROW in the
// tenant, mapped to the table the row lives in. Both sides are constants in
// this file and never come from a request, so the lookup below is not
// assembled from caller data.
//
// chat_id is here rather than in crewshipInjected because it cannot be
// injected: a run has no chat, and both verbs that take one require the author
// to name it (crewship_step.go). That is exactly why the entry is needed —
// where a value can be OWNED by the dispatcher it is owned, and where it
// cannot it has to be CHECKED, because on the far side of the loopback it is a
// tenant-scoping input:
//
//   - escalation_handler.go broadcasts escalation_created into the session
//     channel named by chat_id and files the row's chat_id straight from the
//     body;
//   - assignments_run.go resolves assigned_by_id and the assigner's crew with
//     `SELECT agent_id FROM chats WHERE id = ?` — no workspace predicate — and
//     later writes a mission_comments row keyed on the same value.
//
// Both routes DO call assertBoundChatWorkspaceDB, and it is a documented
// no-op for master-token callers on the grounds that those are "host-side
// trusted services" (middleware.go). The `crewship` step is the first
// master-token caller whose body a USER writes, so that premise no longer
// covers this door and the fence has to be re-established on this side of it.
var crewshipTenantScopedArgs = map[string]string{
	"chat_id": "chats",
}

// crewshipApprovalWaitable lists the verbs whose internal route applies no
// autonomy gate of its own, so the dispatcher's held decision is the only
// one and an approved waitpoint fully answers it. page.create and page.write
// go through gateInternalAction on the route, which would stage the page
// inert behind a second approval; they keep the refusal.
var crewshipApprovalWaitable = map[string]bool{
	"issue.create":      true,
	"issue.update":      true,
	"issue.comment":     true,
	"issue.link":        true,
	"assignment.create": true,
	"escalation.create": true,
}

// verifyApproval reports whether the token names an APPROVED approval
// waitpoint of this workspace, this run and this exact call (step, foreach
// item and arguments). A token from another
// run, another step or workspace, or an unknown token is an error, so an
// approval cannot be replayed onto a different action; an undecided or
// negative decision is (false, nil).
func (c *crewshipActions) verifyApproval(ctx context.Context, req pipeline.CrewshipRequest) (bool, error) {
	if c.db == nil {
		return false, fmt.Errorf("approval cannot be verified: no database")
	}
	if req.RunID == "" || req.StepID == "" {
		return false, fmt.Errorf("approval token presented without a run and step")
	}
	// The approval is bound to this exact call. The binding is recomputed
	// from the request about to execute — operation key (run, foreach path,
	// step), verb and arguments — so an approval for another item or other
	// arguments cannot unlock this one.
	stepKey := pipeline.CrewshipApprovalStepKey(req.StepID, pipeline.CrewshipApprovalBinding(req.OperationKey, req.Verb, req.Args))
	var status, decidedBy string
	err := c.db.QueryRowContext(ctx, `SELECT status, COALESCE(decided_by_user_id, '') FROM pipeline_waitpoints
WHERE token = ? AND kind = 'approval' AND workspace_id = ? AND pipeline_run_id = ? AND step_id = ?`,
		req.ApprovalToken, req.WorkspaceID, req.RunID, stepKey).Scan(&status, &decidedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("approval does not belong to this run step")
	}
	if err != nil {
		return false, fmt.Errorf("approval lookup: %w", err)
	}
	if status != "approved" {
		return false, nil
	}
	// An erased decider (decided_by cleared) fails closed here.
	// The decision door already requires an OWNER or ADMIN; ask again here,
	// against the current role, so a decision recorded any other way (or by
	// someone demoted since) does not execute.
	allowed, err := pipeline.HeldActionDeciderAllowed(ctx, c.db, req.WorkspaceID, decidedBy)
	if err != nil {
		return false, err
	}
	if !allowed {
		return false, fmt.Errorf("approval was not decided by a workspace OWNER or ADMIN")
	}
	return true, nil
}

// Do gates the verb on the author crew's autonomy level, then performs the
// call.
func (c *crewshipActions) Do(ctx context.Context, req pipeline.CrewshipRequest) (string, error) {
	if req.ChatOriginID != "" && strings.HasPrefix(req.Verb, "issue.") && req.Verb != "issue.create" && req.Verb != "issue.update" && req.Verb != "issue.comment" {
		return "", fmt.Errorf("chat_issue_action_not_supported: %s", req.Verb)
	}
	method, pathTmpl, ok := pipeline.CrewshipVerbRoute(req.Verb)
	if !ok {
		return "", fmt.Errorf("crewship: unknown action %q", req.Verb)
	}
	actionName := pipeline.CrewshipVerbPolicyAction(req.Verb)
	if actionName == "" {
		// Save-time validation refuses these; this is the belt for a
		// definition saved by an older build.
		return "", fmt.Errorf("crewship: action %q has no policy action and cannot be dispatched", req.Verb)
	}

	// Tenancy fence FIRST, before the autonomy gate — because the gate is one
	// of the things it protects. decideInternalAction resolves the crew, and
	// policy.Resolver answers an unknown crew with its guided default rather
	// than an error; guided PERMITS mission_create, issue_write,
	// assignment_create and escalation_create, so a crew_id that does not
	// resolve is not held, it is waved through. Proving the crew before the
	// gate is what keeps "bounded by the crew's autonomy level" a statement
	// about a crew that exists.
	if err := c.fenceTenancy(ctx, req); err != nil {
		return "", fmt.Errorf("crewship %s: %w", req.Verb, err)
	}

	// Autonomy gate, through the same decision function every internal
	// creation route uses. A routine-fired call carries no caller user id, so
	// it lands on the autonomous arm: the crew's autonomy_level is what
	// bounds it, exactly as it bounds an agent doing this by hand.
	d, err := decideInternalAction(ctx, c.policy, c.logger, req.CrewID, policy.Action(actionName))
	if err != nil {
		return "", fmt.Errorf("crewship %s: policy unavailable: %w", req.Verb, err)
	}
	switch d.Decision {
	case policy.DecisionAutoJournal, policy.DecisionAutoLogJournal, policy.DecisionAutoLogInbox:
		// Proceed. The route itself writes the audit/inbox rows.
	case policy.DecisionInboxApprove:
		// Held for a human decision. The routine waits on an approval
		// waitpoint for exactly this call (the executor opens it); a request
		// carrying an APPROVED waitpoint of this run and step proceeds once.
		// Nothing else satisfies a held decision: no standing grant, no
		// raised autonomy level. Verbs whose route stages its own inert row
		// behind a second gate stay refused — a second approval for the same
		// thing would be the result.
		if !crewshipApprovalWaitable[req.Verb] {
			return "", fmt.Errorf("crewship %s: refused by policy (autonomy_level=%s, action=%s, crew=%s, decision=%s) — "+
				"this action cannot wait for an approval inside a routine; raise the crew's autonomy level with `crewship policy set` to allow it unattended",
				req.Verb, d.Level, actionName, d.CrewID, d.Decision)
		}
		held := &pipeline.CrewshipApprovalRequired{Verb: req.Verb, Action: actionName, Level: string(d.Level), CrewID: d.CrewID, Decision: string(d.Decision)}
		if req.ApprovalToken == "" {
			return "", held
		}
		approved, err := c.verifyApproval(ctx, req)
		if err != nil {
			return "", fmt.Errorf("crewship %s: %w", req.Verb, err)
		}
		if !approved {
			// Pending, denied, timed out or cancelled: the executor reads the
			// waitpoint and parks again or fails as that decision says.
			return "", held
		}
	default:
		// Rejected or blocked: a refusal, named so the operator can act on
		// it. Raising the crew's autonomy level is the fix, and the message
		// says so.
		return "", fmt.Errorf("crewship %s: refused by policy (autonomy_level=%s, action=%s, crew=%s, decision=%s) — "+
			"raise the crew's autonomy level with `crewship policy set` to allow it unattended",
			req.Verb, d.Level, actionName, d.CrewID, d.Decision)
	}

	// Volume bounds this door owns. The autonomy matrix decides per call and
	// cannot express a rate, so an action whose real risk is "how many" needs a
	// number counted from server state — the same split mission_limits.go makes
	// against the mission_create cell. Runs BEFORE the request is built: a
	// refused escalation must cost nothing but the count.
	if err := c.enforceVolumeBounds(ctx, req); err != nil {
		return "", fmt.Errorf("crewship %s: %w", req.Verb, err)
	}

	path, err := crewshipRoutePath(pathTmpl, req.Args)
	if err != nil {
		return "", fmt.Errorf("crewship %s: %w", req.Verb, err)
	}
	body := crewshipBody(req)

	raw, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("crewship %s: encode body: %w", req.Verb, err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return "", fmt.Errorf("crewship %s: build request: %w", req.Verb, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", c.internalToken)
	httpReq.Header.Set("X-Crewship-Pipeline-Run", req.RunID)
	if req.ChatOriginID != "" {
		httpReq.Header.Set("X-Crewship-Chat-Origin", req.ChatOriginID)
	}
	if req.ActingFor != "" {
		httpReq.Header.Set(actingForHeader, req.ActingFor)
	}
	if routineStepKeyApplies(req, body) {
		httpReq.Header.Set(routineStepKeyHeader, req.OperationKey)
	}

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("crewship %s: %s %s: %w", req.Verb, method, path, err)
	}
	defer resp.Body.Close()
	// Bounded read: the response becomes a step output that lands in the run
	// row and every downstream render context.
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("crewship %s: read response: %w", req.Verb, err)
	}
	if resp.StatusCode == http.StatusForbidden && req.Verb == "page.create" {
		// A step's error goes to the journal, which every member reads.
		return "", fmt.Errorf("crewship %s: %s %s returned 403: the page was not saved; this run may not save it, or an admin has to approve it first (see the inbox)", req.Verb, method, path)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("crewship %s: %s %s returned %d: %s",
			req.Verb, method, path, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return string(respBody), nil
}

// routineStepKeyApplies reports whether this call carries the step's
// operation key as a step-effect key (#5332): every routine write route that
// records one, for a run with a key. The issue writes that already dedupe on
// the body's operation_key (chat-origin runs, an explicitly keyed legacy step)
// keep that ledger alone, so a replay still binds its chat card the same way.
//
// This is also what makes one approval authorise at most one write: the
// approval's binding includes the same operation key, and the route answers a
// second presentation of it from the recorded effect.
func routineStepKeyApplies(req pipeline.CrewshipRequest, body map[string]any) bool {
	if req.RunID == "" || req.OperationKey == "" || !routineStepEffectVerbs[req.Verb] {
		return false
	}
	if _, keyed := body["operation_key"]; keyed && strings.HasPrefix(req.Verb, "issue.") && req.Verb != "issue.link" {
		return false
	}
	return true
}

// fenceTenancy proves every identity this call will act under belongs to the
// RUN's workspace, before anything is decided and before anything is sent.
//
// Before the send, because the damage a cross-tenant request does is done by
// the request itself: an escalation broadcast lands in the other tenant's live
// session channel whatever this side later makes of the response.
//
// Fails CLOSED on a read error or a missing DB, matching the escalation cap's
// rule: a fence that cannot read its own state has not established that this
// call is inside it.
func (c *crewshipActions) fenceTenancy(ctx context.Context, req pipeline.CrewshipRequest) error {
	if c.db == nil {
		return errors.New("no database wired — refusing to dispatch with an unverified crew_id/chat_id")
	}
	workspaceID := strings.TrimSpace(req.WorkspaceID)
	if workspaceID == "" {
		return errors.New("the run names no workspace, so nothing it acts on can be scoped to one")
	}

	crewID := strings.TrimSpace(req.CrewID)
	if crewID == "" {
		return errors.New("the routine has no author crew, so there is no principal whose " +
			"autonomy level bounds this action — set the routine's author crew")
	}
	switch ok, err := c.rowInWorkspace(ctx, "crews", crewID, workspaceID); {
	case err != nil:
		return err
	case !ok:
		// One message for "another tenant's crew" and for "no such crew", so
		// this is not an existence oracle for ids in a workspace the author
		// cannot read — the same rule chain.ErrAnchorNotFound follows.
		return fmt.Errorf("crew %q does not belong to this run's workspace", crewID)
	}

	for arg, table := range crewshipTenantScopedArgs {
		id, _ := req.Args[arg].(string)
		id = strings.TrimSpace(id)
		if id == "" {
			// Absent or empty: the route decides whether it is required. This
			// fence only judges values that are actually present.
			continue
		}
		switch ok, err := c.rowInWorkspace(ctx, table, id, workspaceID); {
		case err != nil:
			return err
		case !ok:
			return fmt.Errorf("%s %q does not belong to this run's workspace — a routine may "+
				"only act on rows in the workspace that owns it", arg, id)
		}
	}
	return nil
}

// rowInWorkspace reports whether table.id names a row in workspaceID. table is
// always a literal from this file, never caller data.
func (c *crewshipActions) rowInWorkspace(ctx context.Context, table, id, workspaceID string) (bool, error) {
	var got sql.NullString
	err := c.db.QueryRowContext(ctx, `SELECT workspace_id FROM `+table+` WHERE id = ?`, id).Scan(&got)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("resolve %s %q: %w", table, id, err)
	}
	return got.Valid && got.String == workspaceID, nil
}

// enforceVolumeBounds applies the per-verb quantity limits that the autonomy
// matrix structurally cannot. One verb has one today; the switch is here so the
// next one lands next to it rather than inline in Do.
func (c *crewshipActions) enforceVolumeBounds(ctx context.Context, req pipeline.CrewshipRequest) error {
	if req.Verb == "escalation.create" {
		return enforceRoutineEscalationCap(ctx, c.db, req.CrewID)
	}
	return nil
}

// crewshipBody assembles the request body: the author's args first, then the
// dispatcher-owned identity/provenance fields on top.
//
// author_run_id is what makes chain depth survive the journal hop. The row
// this creates records the run that created it, so an automation reacting to
// the resulting event can resolve that run, read its chain_depth, and inherit
// depth+1 — instead of treating itself as a fresh chain root, which is what
// would make the cap unenforceable across process boundaries.
func crewshipBody(req pipeline.CrewshipRequest) map[string]any {
	body := make(map[string]any, len(req.Args)+len(crewshipInjected))
	for k, v := range req.Args {
		body[k] = v
	}
	// Strip first, then set. Overwriting would be enough today, but the strip
	// states the rule where the next field is added: these keys are not the
	// author's to supply, and a conditional anywhere in this loop would turn
	// "the run's identity wins" into "the author's does".
	for key := range body {
		for _, reserved := range crewshipInjected {
			if strings.EqualFold(key, reserved) {
				delete(body, key)
				break
			}
		}
	}
	body["workspace_id"] = req.WorkspaceID
	body["crew_id"] = req.CrewID
	body["author_agent_id"] = req.AgentID
	body["author_run_id"] = req.RunID
	if req.ChatOriginID != "" {
		body["operation_key"] = req.OperationKey
	} else if key, present := req.Args["operation_key"]; present {
		// Legacy autonomous callers may explicitly choose a stable key. Only
		// its canonical spelling survives; folded aliases cannot replace it.
		body["operation_key"] = key
	}
	// The same acting agent under the two names the internal routes read it by.
	// Set unconditionally, including when empty: a conditional here would let an
	// authored value survive for a routine with no author agent, which is
	// exactly the case where forging one is worth something.
	body["agent_id"] = req.AgentID
	body["actor_agent_id"] = req.AgentID
	return body
}

// crewshipRoutePath fills the single {name} placeholder a verb's route may
// carry from the matching arg, path-escaped. A missing or empty value is an
// error, not an empty segment: `/issues//comments` would 404 in a way nobody
// could read.
func crewshipRoutePath(tmpl string, args map[string]any) (string, error) {
	open := strings.Index(tmpl, "{")
	if open < 0 {
		return tmpl, nil
	}
	closeIdx := strings.Index(tmpl[open:], "}")
	if closeIdx < 0 {
		return "", fmt.Errorf("malformed route template %q", tmpl)
	}
	closeIdx += open
	name := tmpl[open+1 : closeIdx]
	val, _ := args[name].(string)
	if strings.TrimSpace(val) == "" {
		return "", fmt.Errorf("arg %q is required and must render to a non-empty value", name)
	}
	return tmpl[:open] + url.PathEscape(val) + tmpl[closeIdx+1:], nil
}
