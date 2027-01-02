package api

// Route-table authorization chokepoint (#809 / #811).
//
// Before this, every mutation route registered as `authed(wsCtx(handler))` —
// authentication + workspace *membership* only, no role — and the actual
// authorization was a hand-placed `requireRole`/`canRole` call INSIDE each
// handler. There were ~135 such inline calls against ~200 mutation routes, so
// a single forgotten call left a state-changing endpoint silently open to any
// workspace member (it fails OPEN — the mutation just succeeds). No test
// walked the route table, so the next omission shipped ungated — which is
// exactly what happened to `checkpoint Create` in #792.
//
// The fix is Saltzer & Schroeder *complete mediation*: declare the required
// role AT REGISTRATION and enforce it from that declaration in one place.
// http.ServeMux is not walkable, so authedMut records {method, pattern, role}
// into Router.mutationRoutes AND mounts the route behind a single role-
// enforcing middleware. The enumeration test then asserts every recorded
// route declares a role, and a source guard asserts no mutation route is
// registered the old `authed(...)` way — making a forgotten gate a build
// failure, not a review catch.
//
// The pre-existing inline requireRole/canRole checks are intentionally kept as
// belt-and-suspenders; the middleware is the declarative chokepoint layered in
// front of them. This is a registration refactor only — it does not change the
// 5-tier role model or the v109 capability layer.

import (
	"context"
	"net/http"
	"strings"
)

// mutRoute is one entry in the walkable mutation route table.
type mutRoute struct {
	Method  string
	Pattern string
	Role    string
	// Scope is the CLI-token scope required to call the route (#864). It is
	// the scope analogue of Role: declared at registration, enforced from the
	// declaration in requireRoleScopeMW, and asserted present by the
	// enumeration invariant. scopeSelf marks an ownership-gated route where a
	// resource scope does not apply.
	Scope string
}

// Mutation role declarations. The value is the *capability class* a route
// requires; requireRoleMW resolves the concrete-role gates through canRole,
// which already maps these onto the 5-tier model:
//
//   - roleCreate  → OWNER / ADMIN / MANAGER  (canRole "create"/"update" tier)
//   - roleManage  → OWNER / ADMIN            (canRole "manage"/"delete" tier)
//
// Two sentinels mark routes whose finer gate cannot be reduced to a single
// workspace-role check and so is enforced INSIDE the handler. The middleware
// only guarantees workspace membership for them (that is unchanged from the
// old `authed(wsCtx(...))` behaviour); recording them keeps the route
// *declared* rather than silently skipped:
//
//   - roleSelf   → self-scoped: ownership / user_id / visibility is enforced
//     in the handler (e.g. own preferences, reactions, notifications, a
//     saved-view the caller owns, inbox items the caller can see).
//   - roleInline → the handler runs a layered gate the middleware must not
//     pre-empt: the v109 role-OR-capability gate
//     (requireRoleOrCapabilityOrForbid — a MEMBER holding an explicit
//     capability passes) or the per-agent owner / per-crew-elevation gate
//     (effectiveRole). Gating these on the plain workspace
//     role in middleware would wrongly refuse a legitimately-elevated MEMBER,
//     so the middleware passes through and the handler decides.
const (
	roleCreate = "create"
	roleManage = "manage"
	roleSelf   = "self"
	roleInline = "inline"

	// roleAgentEditor lets through whoever may edit the agent in the path
	// (canEditAgent). What an agent is told, taught, connected to and called
	// by is part of the agent, so every route that changes one of those
	// declares this. agent_editors_test.go lists the routes that do not and
	// says why.
	roleAgentEditor = "agent-editor"
)

// scopeSelf marks a mutation route as scope-exempt: the route acts on the
// caller's OWN resources (own preferences, own notifications, own inbox, own
// saved views, a chat the caller participates in), so it is gated by
// ownership in the handler, not by a resource capability. A CLI token acting
// on its own principal cannot exceed any resource scope, so canScope is not
// consulted for these. Recorded (not skipped) so the scope enumeration
// invariant still sees the route as declared. Every roleSelf / authedSelfMut
// route resolves to scopeSelf, except pages and page folders (selfPageScope).
const scopeSelf = "self"

// scopeForRoute maps a workspace-scoped mutation route to the CLI-token scope
// required to call it, drawn from the mintable vocabulary (knownScopes). The
// policy lives in this one readable table so the enumeration invariant can
// prove every mutation route resolves to a real scope, exactly as the Role
// declaration does for #824.
//
// Granularity (MVP, #864): the five resource families that have a first-class
// scope — agents, crews, credentials, skills, webhooks — map to their
// <resource>:write scope. The broad workspace-management surface (projects,
// issues, pipelines, integrations, admin, feature-flags, …) has no dedicated
// scope in the current vocabulary and maps to workspace:admin — the honest
// "this is workspace administration" gate. Finer scopes for that surface are
// a deliberate follow-up (would expand knownScopes + the New Token dialog).
// Reads are not scope-gated in this pass: GET routes register through a
// separate wrapper outside the mutation route table, so read-scoping is the
// other tracked follow-up. An unmapped resource returns "" — fail-closed: the
// enumeration test fails the build, and requireRoleScopeMW denies scoped
// tokens at runtime.
func scopeForRoute(pattern string) string {
	if pattern == demoScenarioPath {
		return "workspace:admin"
	}
	if pattern == "/api/v1/pages/{slug}/draft-key" || pattern == "/api/v1/pages/{slug}/document/presence" {
		return "pages:read"
	}
	if pattern == "/api/v1/pages/design" || strings.HasPrefix(pattern, "/api/v1/pages/{slug}/design/") {
		return "pages:write"
	}
	if pattern == "/api/v1/pages/artifacts" || strings.HasPrefix(pattern, "/api/v1/pages/{slug}/artifact/") {
		return "pages:write"
	}
	if strings.HasPrefix(pattern, "/api/v1/pages/{slug}/document/") ||
		strings.HasPrefix(pattern, "/api/v1/pages/{slug}/slides/") {
		return "pages:write"
	}
	segs := strings.Split(strings.TrimPrefix(pattern, "/api/v1/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		return ""
	}
	has := func(want string) bool {
		for _, seg := range segs {
			if seg == want {
				return true
			}
		}
		return false
	}
	switch segs[0] {
	case "agents":
		// Agent sub-resources borrow the target resource's scope so a token
		// scoped to credentials/skills can manage them on an agent.
		if has("credentials") {
			return "credentials:write"
		}
		if has("skills") {
			return "skills:write"
		}
		return "agents:write"
	case "crews", "crew-connections", "crew-templates", "crew-ai-suggest":
		return "crews:write"
	case "onboarding":
		// Only the proposal-mutating routes reach this table at all —
		// /onboarding/status|complete|setup|setup-agent/start register via
		// authedSelfMut (roleSelf, scope-exempt) and never call
		// scopeForRoute. Applying an onboarding proposal's one write is a
		// crew creation (deployCrewTemplate, same as crew-templates' own
		// deploy), so it shares that resource's scope rather than inventing
		// a new one.
		return "crews:write"
	case "credentials", "credential-rotations", "credential-folders", "provider-logins":
		// A device-code sign-in ends in a credential create (#2428), so a
		// token scoped to credentials may start one.
		return "credentials:write"
	case "skills":
		return "skills:write"
	case "notification-channels":
		return "webhooks:write"
	case "notification-templates":
		// What every recipient in the workspace reads, not where it goes —
		// one person's rewording reaches everyone, so this is administration
		// rather than a delivery-target write.
		return "workspace:admin"
	case "automations":
		// A rule that fires routines autonomously across the workspace, on
		// events its author may never produce. That is administration, not a
		// delivery target or a resource write.
		return "workspace:admin"
	case "notification-providers":
		// Instance-wide provider enable/disable toggle (#1412) — an
		// administration action, not a webhook-delivery-target write.
		return "workspace:admin"
	case "workspaces":
		// Nested resources under /workspaces/{id}/… carry their own scope;
		// everything else at the workspace level is administration.
		if has("skills") {
			return "skills:write"
		}
		if has("pipeline-webhooks") {
			return "webhooks:write"
		}
		return "workspace:admin"
	case "pages", "page-folders", "workbooks", "mooring":
		// A page is a workspace-wide surface with its own per-object ACL
		// (docs/specs/pages.md §7.2), and the mintable scope vocabulary has no
		// entry for it. workspace:admin is the honest "this is workspace
		// administration" gate the doc comment above describes — the finer
		// pages:write scope arrives with the grant surface, which is what
		// would make it mean something.
		return "workspace:admin"
	case "chats":
		if has("document-results") {
			return "pages:read"
		}
		// Source proposals and decisions keep their canonical mutation scope.
		// Their handlers enforce live source authority and replay eligibility.
		if has("proposals") || has("network-requests") {
			return "crews:write"
		}
		if has("decisions") {
			return "workspace:admin"
		}
		return ""
	case "e2e":
		// The browser-test fixture surface (e2e_fixtures.go): registered
		// only behind WithE2EFixtures, and it writes runs, sessions and
		// inbox rows across the workspace — administration, not a resource
		// write a narrowly scoped token should reach.
		return "workspace:admin"
	case "admin", "integrations", "connectors", "recipes", "templates",
		"projects", "milestones", "labels", "relations", "feature-flags",
		"instance", "issues", "assignments", "journal", "checkpoints", "missions",
		"approvals", "inbox", "hooks", "consolidate", "eval", "mcp-registry",
		"oauth", "escalations", "cache", "recurring-issues", "triage",
		"triage-rules", "workflow-templates", "saved-views", "memory",
		"notifications", "users", "conversations":
		return "workspace:admin"
	default:
		return ""
	}
}

func isPagePattern(pattern string) bool {
	return strings.HasPrefix(pattern, "/api/v1/pages/") || strings.HasPrefix(pattern, "/api/v1/page-folders/")
}

// selfPageScope is the scope of a roleSelf route. An ownership-gated change to
// a page or a page folder needs pages:write. The Craft and Mooring routes keep
// scopeSelf: the same route opens a document to read or to edit, so the handler
// asks for pages:read or pages:write from the request, and requireAnyPageScope
// refuses a token that has neither before the request is read.
func selfPageScope(pattern string) string {
	switch pattern {
	case "/api/v1/crews/{crewId}/shared-files/{attachmentId}/document",
		"/api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document",
		"/api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document/share",
		"/api/v1/agents/{agentId}/chats/{chatId}/craft-confirmations/{confirmationId}",
		"/api/v1/agents/{agentId}/chats/{chatId}/content-requests/{requestId}":
		// A document made from a chat's file, a change to one, or an agent
		// allowed to add content to an App.
		return "pages:write"
	}
	if !isPagePattern(pattern) ||
		strings.HasPrefix(pattern, "/api/v1/pages/{slug}/craft/") ||
		strings.HasPrefix(pattern, "/api/v1/pages/{slug}/mooring/") {
		return scopeSelf
	}
	return "pages:write"
}

// requireAnyPageScope refuses a scoped token that was not issued for pages.
func requireAnyPageScope(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if !canScope(req.Context(), "pages:read") && !canScope(req.Context(), "pages:write") {
			writeProblem(w, req, http.StatusForbidden, "Forbidden")
			return
		}
		next(w, req)
	}
}

// isDeclaredRole reports whether role is one of the recognised declarations.
// The enumeration test uses it so a typo'd or empty role fails the build.
func isDeclaredRole(role string) bool {
	switch role {
	case roleCreate, roleManage, roleSelf, roleInline, roleAgentEditor, roleInstance:
		return true
	default:
		return false
	}
}

// recordMut appends a route's declared policy to the walkable table.
func (r *Router) recordMut(method, pattern, role, scope string) {
	r.mutationRoutes = append(r.mutationRoutes, mutRoute{Method: method, Pattern: pattern, Role: role, Scope: scope})
}

// requireRoleScopeMW enforces a declared role AND scope from the route
// registration. For the concrete-role classes it runs the same canRole gate
// the handlers used to run inline; for the roleSelf / roleInline sentinels it
// passes the role decision through to the handler. The scope gate (#864) is
// orthogonal to the role: a CLI token issued with a restricted scope set must
// additionally carry the route's scope, regardless of the caller's role.
// scopeSelf routes are ownership-gated and scope-exempt, and canScope returns
// true for unrestricted / JWT callers — so the scope gate only ever bites a
// scoped CLI token, closing the fail-open hole where scopes did nothing.
func (r *Router) requireRoleScopeMW(role, scope string, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch role {
		case roleSelf, roleInline:
			// Handler-authoritative — see the role-const doc comment.
		case roleAgentEditor:
			if !r.requireAgentEditor(w, req) {
				return
			}
		default:
			if !canRole(RoleFromContext(req.Context()), role) {
				noteUploadRefusal(req, uploadRefusedRole)
				writeProblem(w, req, http.StatusForbidden, "Forbidden")
				return
			}
		}
		if scope != scopeSelf && !canScope(req.Context(), scope) {
			writeProblem(w, req, http.StatusForbidden, "Forbidden")
			return
		}
		h(w, req)
	})
}

// authedMut registers a workspace-scoped mutation route: authentication +
// workspace membership + the declared role + the route's scope, all enforced
// from the declaration. The scope is resolved from the route pattern
// (scopeForRoute); roleSelf routes are ownership-gated and recorded scopeSelf.
// It records the policy so the enumeration invariants can see it. This is the
// single mediation point every state-changing, workspace-scoped endpoint flows
// through.
// beforeAuth is reserved for trusted ingress middleware that must observe the
// original request before authentication (for example a restore fence). It does
// not replace any authentication, workspace, role or scope check.
func (r *Router) authedMut(method, pattern, role string, h http.HandlerFunc, beforeAuth ...func(http.Handler) http.Handler) {
	scope := scopeForRoute(pattern)
	if role == roleSelf {
		// Self-scoped: gated by ownership in the handler, not a resource
		// capability. Mark scope-exempt regardless of the path's family.
		// Pages are the exception: whose page it is says nothing about
		// whether this token was issued for pages at all.
		scope = selfPageScope(pattern)
		if scope == scopeSelf && isPagePattern(pattern) {
			h = requireAnyPageScope(h)
		}
	}
	r.recordMut(method, pattern, role, scope)
	if credentialMutationRoute(pattern) {
		// Chat v5 B9: a new credential may let a waiting chat message run.
		h = r.pokeCredentialWaitsAfter(h)
	}
	handler := r.authMw.RequireAuth(r.authMw.RequireWorkspace(r.providerAccountPolicy(r.requireRoleScopeMW(role, scope, h))))
	for i := len(beforeAuth) - 1; i >= 0; i-- {
		handler = beforeAuth[i](handler)
	}
	r.mux.Handle(method+" "+pattern, handler)
}

// authedSelfMut registers a session-scoped mutation route that has no
// workspace in scope (creating a workspace, testing a credential value in the
// body, own preferences, chat reactions/participants, feedback, session/token
// self-management). Authentication is required; the resource is scoped by the
// caller's user id inside the handler, so it is recorded with the roleSelf
// sentinel — declared, not skipped. Preserves the prior `authed(...)` chain
// exactly (RequireAuth only, no RequireWorkspace).
func (r *Router) authedSelfMut(method, pattern string, h http.HandlerFunc) {
	r.recordMut(method, pattern, roleSelf, scopeSelf)
	r.mux.Handle(method+" "+pattern, r.authMw.RequireAuth(h))
}

// adminRoute is one entry in the walkable admin-console read route table.
type adminRoute struct {
	Method  string
	Pattern string
}

// authedAdmin registers an admin-console READ route behind the ADMIN+ floor
// (#865): OWNER/ADMIN of the workspace, or an instance administrator — who may
// leave the workspace out or name one they are not a member of
// (RequireWorkspaceOrInstanceAdmin). Recorded so the floor invariant can
// enumerate it and a forgotten gate is a build failure, not a review catch.
func (r *Router) authedAdmin(method, pattern string, h http.HandlerFunc) {
	r.adminRoutes = append(r.adminRoutes, adminRoute{Method: method, Pattern: pattern})
	r.mux.Handle(method+" "+pattern,
		r.authMw.RequireAuth(r.adminWorkspace(false, r.requireAdminFloorMW(scopeSelf, h))))
}

// authedAdminAny is authedAdmin for an instance-wide read (health, log level,
// rate limits, posture, the Keeper judge, stats): an instance admin may also
// name no workspace at all and gets the instance's answer.
func (r *Router) authedAdminAny(method, pattern string, h http.HandlerFunc) {
	r.adminRoutes = append(r.adminRoutes, adminRoute{Method: method, Pattern: pattern})
	var next http.Handler = r.adminWorkspace(true, r.requireAdminFloorMW(scopeSelf, h))
	// The OWNER's audit tail read is the one instance read that takes
	// ?scope=instance; the others answer as before.
	if pattern == auditHeadPattern {
		next = r.instanceScopeRequired(next)
	}
	r.mux.Handle(method+" "+pattern, r.authMw.RequireAuth(next))
}

// instanceScopeRequired answers a request that asks for the instance scope
// (?scope=instance, as the OWNER's audit tail read does) from an instance
// administrator whose token is not scoped for instance:admin. The general
// rule (#5930) answers such a token like any account outside the instance,
// with "workspace_id is required", which sends the instance OWNER looking for
// a workspace that the instance scope must not have (#5984). Such a caller
// gets the handler's own answer instead: a restricted member is not found, an
// administrator without the instance authority is told the authority is
// missing, and the authority is told the token lacks the instance:admin
// scope. It reads no workspace reference: the instance scope has none. A
// request that does not name the instance scope goes on unchanged.
func (r *Router) instanceScopeRequired(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Get("scope") == "instance" && !canScope(req.Context(), scopeInstanceAdmin) {
			if u := UserFromContext(req.Context()); u != nil {
				if ok, _, err := instanceAdminStatus(req.Context(), r.db, u.ID); err == nil && ok {
					if err := auditResealAuthority(req, r.db, "instance", ""); err != nil {
						r.replyResealFailure(w, err)
						return
					}
				}
			}
		}
		next.ServeHTTP(w, req)
	})
}

// authedAdminWrite is authedAdmin for a change to one workspace's settings
// (Keeper governance, memory retention, a review run, a runtime prune): the
// same floor, recorded as roleManage like the authedMut it replaces, so an
// instance admin reaches a workspace they are not a member of.
func (r *Router) authedAdminWrite(method, pattern string, h http.HandlerFunc) {
	scope := scopeForRoute(pattern)
	r.recordMut(method, pattern, roleManage, scope)
	r.mux.Handle(method+" "+pattern,
		r.authMw.RequireAuth(r.adminWorkspace(false, r.requireAdminFloorMW(scope, h))))
}

// adminWorkspace is RequireWorkspaceOrInstanceAdmin with this router's
// instance-admin rule.
func (r *Router) adminWorkspace(optional bool, next http.Handler) http.Handler {
	return r.authMw.RequireWorkspaceOrInstanceAdmin(func(req *http.Request) bool { return isInstanceAdmin(req, r.db) }, optional, next)
}

// authedAdminPeople registers the People & workspaces reads and actions: the
// same floor as authedAdmin (OWNER/ADMIN of the workspace, or an instance admin), except that an instance admin may
// leave the workspace out. An instance admin need not belong to any workspace
// (review R7), and these routes answer for the whole instance to them anyway;
// anyone else without a workspace still gets the 400 RequireWorkspace gives.
func (r *Router) authedAdminPeople(method, pattern string, h http.HandlerFunc) {
	scope := scopeSelf
	if method == http.MethodGet {
		r.adminRoutes = append(r.adminRoutes, adminRoute{Method: method, Pattern: pattern})
	} else {
		scope = scopeForRoute(pattern)
		r.recordMut(method, pattern, roleManage, scope)
	}
	r.mux.Handle(method+" "+pattern,
		r.authMw.RequireAuth(r.adminWorkspace(true, r.requireAdminFloorMW(scope, h))))
}

// requireAdminFloorMW is the admin console's floor: OWNER/ADMIN of the
// current workspace, or an instance administrator — who runs the console
// whatever their role where they happen to stand. It marks the request when
// the instance rule is what let it through, for canAdministerInstance.
func (r *Router) requireAdminFloorMW(scope string, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx := req.Context()
		if !canRole(RoleFromContext(ctx), roleManage) {
			if !isInstanceAdmin(req, r.db) {
				writeProblem(w, req, http.StatusForbidden, "Forbidden")
				return
			}
			req = req.WithContext(context.WithValue(ctx, ctxInstanceAdmin, true))
		}
		if scope != scopeSelf && !canScope(req.Context(), scope) {
			writeProblem(w, req, http.StatusForbidden, "Forbidden")
			return
		}
		h(w, req)
	})
}
