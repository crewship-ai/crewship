package api

// Routes for workspaces, crews, crew members, crew connections,
// integrations (MCP gateway), workflow templates, crew templates,
// AI crew wizard, agents (+ skills / credentials / chats / runs),
// credentials, skills, recipes, and crew provisioning.
//
// Returns the AgentHandler and ProvisioningHandler so the orchestrator
// can stash them on the Router for later setter wiring (scheduler,
// chatbridge auto-provision).

import (
	"net/http"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mailer"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/restrictedworkflow"
)

// registerCrewsRoutes wires the entire "crews + agents + connections"
// surface. Constructs its own handlers; the only cross-domain
// references are the journal emitter and the WS hub (carried on the
// Router struct).
func (r *Router) registerCrewsRoutes() *ProvisioningHandler {
	authed := r.authMw.RequireAuth
	wsCtx := func(h http.Handler) http.Handler { return r.authMw.RequireWorkspace(r.providerAccountPolicy(h)) }

	ws := NewWorkspaceHandler(r.db, r.logger)
	ws.restrictedWorkflow = func() *restrictedworkflow.Service { return r.restrictedWorkflow }
	if r.hub != nil {
		ws.SetHub(r.hub)
	}
	ws.SetJournal(r.Journal())
	ws.invitationJournal = r.journal
	ws.mail = mailer.NewFromEnv()
	ws.policyJournal = r.journal
	ws.SetStorageRoot(r.storagePath)
	ws.presence = r.documentPresenceHub
	ws.sessions = r.sessionsStore
	ws.streams = r.authMw.streams
	crews := NewCrewHandler(r.db, r.logger)
	crews.policyJournal = r.journal
	crewSocket := r.socketPath
	if crewSocket == "" {
		crewSocket = config.DefaultSocketPath()
	}
	crews.SetSocketPath(crewSocket)
	if r.hub != nil {
		crews.SetHub(r.hub)
	}
	// Live service inventory (GET .../services) reads the container
	// runtime directly; nil (tests / --no-docker) makes it answer an
	// empty list rather than erroring — see crew_service_inventory.go.
	crews.SetContainer(r.keeperContainer)
	crews.containerCleanup = r.containerCleanup
	agents := NewAgentHandler(r.db, r.logger)
	agents.agentInboxEnabled = r.agentInboxFlags.Enabled
	agents.runStopper = r.agentRunStopper
	r.agentHandler = agents
	if r.hub != nil {
		agents.SetHub(r.hub)
	}
	if r.scheduleUpdater != nil {
		agents.SetScheduler(r.scheduleUpdater)
	}
	agents.SetJournal(r.Journal())
	// PR-D F5: wire the shared per-crew autonomy resolver so the Hire
	// / Rehire handlers gate ephemeral spawn per crew policy. Same
	// instance the policies handler uses below — flipping policy via
	// PUT invalidates it for everyone, including the hire path.
	agents.SetPolicyResolver(r.PolicyResolver())
	// #1148: storage root so DeleteChat can unlink a chat's attachment
	// blobs. Same root every other storagePath consumer uses.
	agents.SetStoragePath(r.storagePath)

	if r.license != nil {
		ws.SetLicense(r.license)
		crews.SetLicense(r.license)
		agents.SetLicense(r.license)
	}
	creds := NewCredentialHandler(r.db, r.logger)
	creds.mcpGatewayV1 = r.credentialsConfig != nil && r.credentialsConfig.MCPGatewayV1
	if r.keeperSettings != nil {
		creds.keeperEnabled = func() bool { return r.keeperSettings.Effective().Enabled.Value }
	}
	// Revoke → remove file-based /secrets from running containers (#814).
	// Reuses the container provider already wired for the keeper's exec path;
	// nil (tests / --no-docker) makes reconciliation a no-op.
	creds.SetContainer(r.keeperContainer)
	// Provider logins (docs/prd/provider-logins.md §5.3): the refresher that
	// renews a ChatGPT login from its sealed refresh token. One instance
	// serves the Refresh route, the run-start hook in loadDeliveredCredentials
	// and — through the server — the monitor's tick. Same container provider
	// as revoke, for the re-render into running containers.
	loginRefresher := NewProviderLoginRefresher(r.db, r.logger, r.keeperContainer)
	loginRefresher.afterRefresh = func() {
		if poke := r.credentialWaitPoker.Load(); poke != nil {
			(*poke)()
		}
	}
	creds.SetLoginRefresher(loginRefresher)
	r.loginRefresher = loginRefresher
	// Stash on the router so registerInternalRoutes can wire the
	// /api/v1/internal/credentials Create + Rotate adapter against
	// the same instance the public surface uses.
	r.credentialHandler = creds
	skills := NewSkillHandler(r.db, r.logger)
	skills.SetJournal(r.Journal())

	// Workspaces (auth only, no workspace context needed)
	r.mux.Handle("GET /api/v1/workspaces", authed(http.HandlerFunc(ws.List)))
	r.authedSelfMut("POST", "/api/v1/workspaces", ws.Create)

	// Workspace detail (require workspace context via path param)
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}", authed(wsCtx(http.HandlerFunc(ws.Get))))
	r.authedMut("PATCH", "/api/v1/workspaces/{workspaceId}", roleManage, ws.Update)
	// Delete is OWNER-only + slug-confirm + last-workspace guard, all
	// enforced inside the handler; the route gate is roleManage (ADMIN+)
	// so a MANAGER never even reaches the finer OWNER check (#866.2).
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}", roleManage, ws.Delete)
	// Workspace logo (#3005): set/clear like a rename (ADMIN+); the serve
	// route is authed only — a workspace is drawn to instance admins and in
	// the switcher, not just to its members.
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/logo", roleManage, ws.UploadLogo)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/logo", roleManage, ws.DeleteLogo)
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/logo", authed(http.HandlerFunc(ws.ServeLogo)))

	// Explicit human custody uses metadata and current actor/successor access.
	// openapi: responses 200,400,401,403,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/page-ownership", authed(wsCtx(http.HandlerFunc(ws.ListPageOwnership))))
	// openapi: responses 200,400,401,403,404,409,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/page-ownership/{pageID}", roleManage, ws.TransferPageOwnership)

	// Workspace members
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/members", authed(wsCtx(http.HandlerFunc(ws.ListMembers))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/members", roleManage, ws.AddMember)
	// One action for "add a colleague": creates the account when the email
	// is new, adds the membership, and returns a setup link the admin
	// delivers out of band. Replaces the invite flow, which wrote a row and
	// told nobody because no mailer is wired.
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/members/provision", roleManage, ws.ProvisionMember)
	// openapi: responses 409
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/members/{memberId}", roleManage, ws.RemoveMember)
	// Member role change (#867.2). MANAGER+ at the route (roleCreate); the
	// ladder (grant-below-own, no-modify-superior, last-owner) is enforced
	// in the handler. Literal path — the "/capabilities" suffix routes
	// below win their more-specific match, so no ordering hazard.
	r.authedMut("PATCH", "/api/v1/workspaces/{workspaceId}/members/{memberId}", roleCreate, ws.UpdateMemberRole)
	// PRD-SLASH-CAPABILITIES-2026 §6.7 — per-member capability
	// grant/revoke surface. The PATCH is ADMIN+ enforced at registration
	// (authedMut/roleManage); the GET is read-only, JWT-authed +
	// workspace-scoped.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/members/{memberId}/capabilities",
		authed(wsCtx(http.HandlerFunc(ws.GetMemberCapabilities))))
	r.authedMut("PATCH", "/api/v1/workspaces/{workspaceId}/members/{memberId}/capabilities", roleManage, ws.PatchMemberCapabilities)
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/members/{memberId}/access", authed(wsCtx(http.HandlerFunc(ws.GetMemberAccess))))
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/access/presets", authed(wsCtx(http.HandlerFunc(ws.GetAccessPresets))))
	// openapi: responses 200,400,401,403,404,409,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/members/{memberId}/access/effective", authed(wsCtx(http.HandlerFunc(ws.GetMemberEffectiveAccess))))
	// openapi: responses 200,400,401,403,404,409,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/access/me", authed(wsCtx(http.HandlerFunc(ws.GetOwnEffectiveAccess))))
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}", authed(wsCtx(http.HandlerFunc(r.restrictedProjectDetails))))
	// openapi: responses 200,400,401,403,404,409,500
	r.authedMut("PUT", "/api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}", roleInline, r.restrictedProjectDetails)
	// openapi: responses 200,400,401,403,404,409,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}/milestones", authed(wsCtx(http.HandlerFunc(r.restrictedProjectMilestones))))
	// openapi: responses 200,400,401,403,404,409,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}/milestones/{milestoneId}", authed(wsCtx(http.HandlerFunc(r.restrictedProjectMilestones))))
	// openapi: responses 201,400,401,403,404,409,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}/milestones", roleInline, r.restrictedProjectMilestones)
	// openapi: responses 200,400,401,403,404,409,500
	r.authedMut("PUT", "/api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}/milestones/{milestoneId}", roleInline, r.restrictedProjectMilestones)
	// openapi: responses 204,400,401,403,404,409,500
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}/milestones/{milestoneId}", roleInline, r.restrictedProjectMilestones)
	// openapi: responses 200,400,401,403,404,429,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-issues", authed(wsCtx(http.HandlerFunc(r.restrictedIssues))))
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}", authed(wsCtx(http.HandlerFunc(r.restrictedIssues))))
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}/deletion", authed(wsCtx(http.HandlerFunc(r.restrictedIssueDeletion))))
	// openapi: responses 204,400,401,403,404,409,500
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}", roleInline, r.restrictedIssueDeletion)
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-issue-projects", authed(wsCtx(http.HandlerFunc(r.restrictedIssueProjects))))
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}/comments", authed(wsCtx(http.HandlerFunc(r.restrictedIssueComments))))
	// openapi: responses 201,400,401,403,404,409,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/restricted-issues", roleInline, r.createRestrictedIssue)
	// openapi: responses 201,400,401,403,404,409,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}/comments", roleInline, r.restrictedIssueComments)
	// openapi: responses 200,400,401,403,404,409,500
	r.authedMut("PATCH", "/api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}", roleInline, r.updateRestrictedIssue)
	// openapi: responses 200,400,401,403,404,500
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/projects/{projectId}/guest-intake", authed(wsCtx(http.HandlerFunc(r.guestIssueIntake))))
	// openapi: responses 200,400,401,403,404,409,500
	r.authedMut("PUT", "/api/v1/workspaces/{workspaceId}/projects/{projectId}/guest-intake", roleManage, r.guestIssueIntake)
	// openapi: responses 200,400,401,403,404,409,500
	r.authedMut("PUT", "/api/v1/workspaces/{workspaceId}/members/{memberId}/access", roleManage, ws.PutMemberAccess)
	// openapi: responses 200,400,401,403,404,409,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/members/{memberId}/access/presets/preview", roleManage, ws.PreviewAccessPreset)
	// openapi: responses 200,400,401,403,404,409,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/members/{memberId}/access/presets/apply", roleManage, ws.ApplyAccessPreset)
	// Bulk variant — drives the Members capability grid in one
	// round-trip instead of N+1 fan-out across per-member endpoints.
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/members/capabilities",
		authed(wsCtx(http.HandlerFunc(ws.ListMembersCapabilities))))

	// Workspace invitations
	r.mux.Handle("GET /api/v1/workspaces/{workspaceId}/invitations", authed(wsCtx(http.HandlerFunc(ws.ListInvitations))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/invitations", roleManage, ws.CreateInvitation)
	// openapi: responses 200,401,403,404,409,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/invitations/{invitationId}/reissue", roleManage, ws.ReissueInvitation)
	// openapi: responses 200,401,403,404,409,500
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/invitations/{invitationId}", roleManage, ws.RevokeInvitation)

	// Crews (require workspace context)
	// List pages through parsePagination and searches through
	// listSearchClause (#2318); the body scan sees neither helper.
	// openapi: query q:string limit:integer offset:integer
	r.mux.Handle("GET /api/v1/crews", authed(wsCtx(http.HandlerFunc(crews.List))))
	r.authedMut("POST", "/api/v1/crews", roleCreate, crews.Create)
	r.mux.Handle("GET /api/v1/crews/{crewId}", authed(wsCtx(http.HandlerFunc(crews.Get))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/access/me", authed(wsCtx(http.HandlerFunc(crews.MyCrewAccess))))
	// One-shot authoring dump: DSL schema + container caps + integration tools
	// + agents + runtimes (#862). Literal "capabilities" beats the {crewId}
	// catch-all in net/http matching, so no ordering hazard.
	r.mux.Handle("GET /api/v1/crews/{crewId}/capabilities", authed(wsCtx(http.HandlerFunc(crews.Capabilities))))
	// Live-Docker-read service inventory (status/ports/type of the crew's
	// running sidecar containers). Literal "services" beats the {crewId}
	// catch-all the same way "capabilities" does above, so no ordering
	// hazard.
	r.mux.Handle("GET /api/v1/crews/{crewId}/service-states", authed(wsCtx(http.HandlerFunc(crews.ServiceStates))))
	r.authedMut("PUT", "/api/v1/crews/{crewId}/services/{serviceName}/state", roleCreate, crews.SetServiceState)
	r.mux.Handle("GET /api/v1/crews/{crewId}/services", authed(wsCtx(http.HandlerFunc(crews.Services))))
	// The whole-crew container inventory: the agent runtime AND the sidecars,
	// with live state and usage. Wider than /services (which is sidecars
	// only, renamed to their manifest service names) and the surface the
	// crew bottom panel's Docker tab reads — that tab asked
	// /api/v1/system/runtime for a `containers` field the host-inventory
	// endpoint has never sent, so it reported "no containers running" on
	// every crew (#1697). Literal "containers" beats the {crewId} catch-all
	// the same way "services" does above.
	r.mux.Handle("GET /api/v1/crews/{crewId}/containers", authed(wsCtx(http.HandlerFunc(crews.Containers))))
	// Read-only credential↔tool gap report: which of this crew's
	// credentials are for a CLI its container doesn't have (a GitHub PAT
	// with no github-cli feature, etc). Advisory only — it never edits
	// the devcontainer config or triggers a rebuild, so it needs no more
	// than the read role every other GET here uses.
	r.mux.Handle("GET /api/v1/crews/{crewId}/credential-readiness", authed(wsCtx(http.HandlerFunc(crews.CredentialReadiness))))
	r.mux.Handle("GET /api/v1/network-requests", authed(wsCtx(http.HandlerFunc(crews.listNetworkRequests))))
	r.mux.Handle("GET /api/v1/chats/{chatId}/network-requests", authed(wsCtx(http.HandlerFunc(crews.listNetworkRequests))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/network-requests", authed(wsCtx(http.HandlerFunc(crews.listNetworkRequests))))
	r.authedMut("POST", "/api/v1/chats/{chatId}/network-requests/{request}/feedback", roleInline, crews.networkRequestFeedback)
	r.authedMut("POST", "/api/v1/crews/{crewId}/network-requests/{request}/approve", roleInline, crews.approveNetworkRequest)
	r.authedMut("PATCH", "/api/v1/crews/{crewId}", roleInline, crews.Update)
	r.authedMut("PUT", "/api/v1/crews/{crewId}", roleInline, crews.Update)
	// Crew existence is checked inside the transactional mutation helper.
	// openapi: responses 404
	r.authedMut("DELETE", "/api/v1/crews/{crewId}", roleManage, crews.Delete)

	// Per-crew autonomy policy (PR-B F2). Workspace-scoped list +
	// per-crew GET/PUT. PUT invalidates the shared resolver cache so
	// downstream subsystems (memory write gating, skill creation
	// HITL, behavior monitor, ephemeral spawn) see the new state
	// without waiting for the 10s TTL.
	policies := NewCrewPolicyHandler(r.db, r.PolicyResolver(), r.logger)
	policies.SetJournal(r.Journal())
	r.mux.Handle("GET /api/v1/policies", authed(wsCtx(http.HandlerFunc(policies.List))))
	// Monthly budget of the crew (Crew settings > Budget). ADMIN and above for
	// reads too: the handler checks the role.
	r.mux.Handle("GET /api/v1/crews/{crewId}/budget", authed(wsCtx(http.HandlerFunc(crews.BudgetGet))))
	r.authedMut("PUT", "/api/v1/crews/{crewId}/budget", roleManage, crews.BudgetPut)
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/budget", roleManage, crews.BudgetDelete)
	r.mux.Handle("GET /api/v1/crews/{crewId}/policy", authed(wsCtx(http.HandlerFunc(policies.Get))))
	r.authedMut("PUT", "/api/v1/crews/{crewId}/policy", roleCreate, policies.Put)

	// Crew members
	r.mux.Handle("GET /api/v1/crews/{crewId}/members", authed(wsCtx(http.HandlerFunc(crews.ListMembers))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/members", roleInline, crews.AddMember)
	r.authedMut("PATCH", "/api/v1/crews/{crewId}/members/{memberId}", roleManage, crews.UpdateMemberRole)
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/members/{memberId}", roleInline, crews.RemoveMember)
	r.authedMut("POST", "/api/v1/crews/{crewId}/apply-avatar-style", roleManage, crews.ApplyAvatarStyle)
	r.mux.Handle("GET /api/v1/crews/{crewId}/container-status", authed(wsCtx(http.HandlerFunc(crews.ContainerStatus))))
	// roleCreate, matching provision / rebuild / restart-agents: starting a
	// container spends host memory and CPU, so it sits with the other
	// operations that do, not with the reads.
	r.authedMut("POST", "/api/v1/crews/{crewId}/container-start", roleCreate, crews.ContainerStart)
	// Stop is roleCreate too, not a lower bar: stopping a crew a colleague
	// is working in interrupts them, so it is not a read-shaped operation
	// just because it frees memory rather than spending it.
	r.authedMut("POST", "/api/v1/crews/{crewId}/container-stop", roleCreate, crews.ContainerStop)

	// Crew Connections
	conns := NewCrewConnectionHandler(r.db, r.logger)
	conns.journal = r.journal
	r.mux.Handle("GET /api/v1/crew-connections", authed(wsCtx(http.HandlerFunc(conns.List))))
	r.authedMut("POST", "/api/v1/crew-connections", roleCreate, conns.Create)
	r.authedMut("PUT", "/api/v1/crew-connections/{connectionId}/file-access", roleCreate, conns.UpdateFileAccess)
	r.authedMut("DELETE", "/api/v1/crew-connections/{connectionId}", roleCreate, conns.Delete)

	// Integrations (MCP Gateway)
	integrations := NewIntegrationHandler(r.db, r.logger)
	integrations.mcpGatewayV1 = r.credentialsConfig != nil && r.credentialsConfig.MCPGatewayV1
	if r.hub != nil {
		integrations.SetHub(r.hub)
	}
	// Workspace-level integrations
	r.mux.Handle("GET /api/v1/integrations", authed(wsCtx(http.HandlerFunc(integrations.ListWorkspaceIntegrations))))
	r.authedMut("POST", "/api/v1/integrations", roleManage, integrations.CreateWorkspaceIntegration)
	r.mux.Handle("GET /api/v1/integrations/{integrationId}", authed(wsCtx(http.HandlerFunc(integrations.GetWorkspaceIntegration))))
	r.authedMut("PATCH", "/api/v1/integrations/{integrationId}", roleManage, integrations.UpdateWorkspaceIntegration)
	r.authedMut("DELETE", "/api/v1/integrations/{integrationId}", roleManage, integrations.DeleteWorkspaceIntegration)
	r.authedMut("POST", "/api/v1/integrations/{integrationId}/test", roleCreate, integrations.TestWorkspaceIntegrationConnection)
	// All crew integrations (cross-crew overview for Integrations page)
	r.mux.Handle("GET /api/v1/integrations/crews", authed(wsCtx(http.HandlerFunc(integrations.ListAllCrewIntegrations))))
	r.mux.Handle("GET /api/v1/integrations/binding-approvals", authed(wsCtx(http.HandlerFunc(integrations.ListMCPBindingApprovals))))
	// Crew-level integrations
	r.mux.Handle("GET /api/v1/crews/{crewId}/integrations", authed(wsCtx(http.HandlerFunc(integrations.ListCrewIntegrations))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/integrations", roleCreate, integrations.CreateCrewIntegration)
	r.authedMut("PATCH", "/api/v1/crews/{crewId}/integrations/{integrationId}", roleManage, integrations.UpdateCrewIntegration)
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/integrations/{integrationId}", roleManage, integrations.DeleteCrewIntegration)
	r.authedMut("POST", "/api/v1/crews/{crewId}/integrations/{integrationId}/test", roleCreate, integrations.TestCrewIntegrationConnection)
	// Composio managed integrations — read-only inventory (auth-config catalog
	// + connected accounts grouped by user_id). Two literal path segments after
	// /integrations so it never collides with the /{integrationId} wildcard.
	composioH := NewComposioHandler(r.db, r.logger, r.composioConfig)
	// openapi: responses 200,400,401,403,502
	r.mux.Handle("GET /api/v1/integrations/composio/inventory", authed(wsCtx(http.HandlerFunc(composioH.ListInventory))))
	// openapi: responses 200,400,401,403,502
	r.mux.Handle("GET /api/v1/integrations/composio/toolkits", authed(wsCtx(http.HandlerFunc(composioH.ListToolkits))))
	// openapi: responses 200,400,401,403,502
	r.mux.Handle("GET /api/v1/integrations/composio/tools", authed(wsCtx(http.HandlerFunc(composioH.ListTools))))
	// openapi: responses 200,400,401,403,502
	r.mux.Handle("GET /api/v1/integrations/composio/triggers", authed(wsCtx(http.HandlerFunc(composioH.ListTriggerTypes))))
	// openapi: responses 200,400,401,403,502
	r.mux.Handle("GET /api/v1/integrations/composio/triggers/active", authed(wsCtx(http.HandlerFunc(composioH.ListActiveTriggers))))
	// openapi: responses 200,400,401,403,502
	r.authedMut("POST", "/api/v1/integrations/composio/triggers", roleManage, composioH.CreateTrigger)
	r.mux.Handle("GET /api/v1/integrations/composio/settings", authed(wsCtx(http.HandlerFunc(composioH.GetSettings))))
	r.authedMut("PUT", "/api/v1/integrations/composio/settings", roleManage, composioH.UpsertSettings)
	r.authedMut("DELETE", "/api/v1/integrations/composio/settings", roleManage, composioH.DeleteSettings)
	// openapi: responses 200,400,401,403,502
	r.authedMut("POST", "/api/v1/integrations/composio/connect", roleManage, composioH.Connect)
	// Default connector — inspect (read) / provision (manage) the workspace-wide
	// default Composio MCP server every agent inherits when
	// COMPOSIO_DEFAULT_CONNECTOR is ON and the agent has no per-agent binding.
	r.mux.Handle("GET /api/v1/integrations/composio/default", authed(wsCtx(http.HandlerFunc(composioH.GetDefault))))
	// openapi: responses 200,400,401,403,500,502
	r.authedMut("PUT", "/api/v1/integrations/composio/default", roleManage, composioH.SetDefault)
	// Agent access binding — assign a Composio user (its connected accounts/
	// tools) to a specific agent, persisting the credential + workspace MCP
	// server + agent binding the runtime resolver already reads.
	r.mux.Handle("GET /api/v1/integrations/composio/agents/{agentId}/bind", authed(wsCtx(http.HandlerFunc(composioH.ListAgentBindings))))
	r.authedMut("POST", "/api/v1/integrations/composio/agents/{agentId}/bind", roleManage, composioH.BindAgent)
	r.authedMut("DELETE", "/api/v1/integrations/composio/agents/{agentId}/bind", roleManage, composioH.UnbindAgent)
	// Connected-account management — revoke/refresh/delete a Composio connected
	// account (manage-gated; proxies the matching Composio lifecycle call).
	// openapi: responses 204,400,401,403,502
	r.authedMut("POST", "/api/v1/integrations/composio/accounts/{accountId}/revoke", roleManage, composioH.RevokeAccount)
	// openapi: responses 204,400,401,403,502
	r.authedMut("POST", "/api/v1/integrations/composio/accounts/{accountId}/refresh", roleManage, composioH.RefreshAccount)
	// openapi: responses 204,400,401,403,502
	r.authedMut("DELETE", "/api/v1/integrations/composio/accounts/{accountId}", roleManage, composioH.DeleteAccount)
	// Connectors — curated manifest catalog + install flow. List/Get are
	// catalog browse (auth only, no workspace context); Verify/Install
	// mutate workspace state and gate on MANAGER+ via wsCtx-resolved role.
	connectorsH := NewConnectorHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/connectors", authed(http.HandlerFunc(connectorsH.List)))
	r.mux.Handle("GET /api/v1/connectors/{connectorId}", authed(http.HandlerFunc(connectorsH.Get)))
	r.authedMut("POST", "/api/v1/connectors/{connectorId}/verify", roleCreate, connectorsH.Verify)
	r.authedMut("POST", "/api/v1/connectors/{connectorId}/install", roleCreate, connectorsH.Install)
	// Recipes — 1-click curated bundles (CONNECTIONS.md §6)
	recipesH := NewRecipeHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/recipes", authed(http.HandlerFunc(recipesH.List)))
	r.mux.Handle("GET /api/v1/recipes/{slug}", authed(http.HandlerFunc(recipesH.Get)))
	r.mux.Handle("GET /api/v1/recipes/{slug}/preview", authed(wsCtx(http.HandlerFunc(recipesH.Preview))))
	r.authedMut("POST", "/api/v1/recipes/{slug}/install", roleManage, recipesH.Install)
	// Credential audit timeline (CONNECTIONS.md §4.3 inline drawer)
	r.mux.Handle("GET /api/v1/credentials/{credentialId}/audit", authed(wsCtx(http.HandlerFunc(creds.AuditTimeline))))
	// Credential rotation w/ grace overlap (CONNECTIONS.md §7.1, MUST-add #1).
	// roleInline: the handlers run the layered ADMIN+-or-credential.rotate
	// gate (requireRoleOrCapabilityOrForbid) — a roleManage middleware gate
	// here would 403 capability-granted MANAGERs/MEMBERs before the handler
	// could honour the grant.
	r.authedMut("POST", "/api/v1/credentials/{credentialId}/rotate", roleInline, creds.Rotate)
	// Human-approved hosts (#5045). PUT is OWNER/ADMIN and the handler also
	// refuses anything that is not a person; see credential_allowed_hosts.go.
	r.mux.Handle("GET /api/v1/credentials/{credentialId}/allowed-hosts", authed(wsCtx(http.HandlerFunc(creds.GetAllowedHosts))))
	r.authedMut("PUT", "/api/v1/credentials/{credentialId}/allowed-hosts", roleManage, creds.SetAllowedHosts)
	// Agent delivery exception (credentials PRD 1.0 §1, M-04): an admin
	// approves, with a reason, that the agent may receive this credential in
	// plaintext; clearing it returns the credential to protected/refused.
	r.authedMut("PUT", "/api/v1/credentials/{credentialId}/agent-delivery/exception", roleManage, creds.SetAgentDeliveryException)
	r.authedMut("DELETE", "/api/v1/credentials/{credentialId}/agent-delivery/exception", roleManage, creds.ClearAgentDeliveryException)
	// Per-crew delivery modes: what each credential of the crew would be
	// before a run (protected / exception / refused).
	r.mux.Handle("GET /api/v1/crews/{crewId}/credential-modes", authed(wsCtx(http.HandlerFunc(creds.CrewCredentialModes))))
	r.mux.Handle("GET /api/v1/credentials/{credentialId}/rotations", authed(wsCtx(http.HandlerFunc(creds.ListRotations))))
	r.authedMut("DELETE", "/api/v1/credential-rotations/{rotationId}", roleInline, creds.CancelRotation)
	// Per-tool granularity (Cursor parity, CONNECTIONS.md §3.1)
	r.mux.Handle("GET /api/v1/crews/{crewId}/integrations/{integrationId}/tools", authed(wsCtx(http.HandlerFunc(integrations.ListCrewIntegrationTools))))
	r.authedMut("PATCH", "/api/v1/crews/{crewId}/integrations/{integrationId}/tools/{toolName}", roleManage, integrations.UpdateCrewIntegrationTool)
	r.authedMut("POST", "/api/v1/crews/{crewId}/integrations/{integrationId}/tools/refresh", roleManage, integrations.RefreshCrewIntegrationTools)
	// Agent MCP bindings
	r.mux.Handle("GET /api/v1/agents/{agentId}/integrations", authed(wsCtx(http.HandlerFunc(integrations.ListAgentBindings))))
	r.authedMut("POST", "/api/v1/agents/{agentId}/integrations", roleAgentEditor, integrations.CreateAgentBinding)
	r.authedMut("PATCH", "/api/v1/agents/{agentId}/integrations/{integrationId}", roleAgentEditor, integrations.UpdateAgentBinding)
	r.authedMut("DELETE", "/api/v1/agents/{agentId}/integrations/{integrationId}", roleAgentEditor, integrations.DeleteAgentBinding)
	// Resolve effective integrations for an agent (cascade: workspace → crew → agent bindings)
	r.mux.Handle("GET /api/v1/agents/{agentId}/integrations/resolved", authed(wsCtx(http.HandlerFunc(integrations.ResolveAgentIntegrations))))

	// Workflow Templates
	templates := NewTemplateHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/templates", authed(wsCtx(http.HandlerFunc(templates.List))))
	r.authedMut("POST", "/api/v1/templates", roleCreate, templates.Create)
	r.mux.Handle("GET /api/v1/templates/{templateId}", authed(wsCtx(http.HandlerFunc(templates.Get))))
	r.authedMut("PATCH", "/api/v1/templates/{templateId}", roleCreate, templates.Update)
	r.authedMut("DELETE", "/api/v1/templates/{templateId}", roleCreate, templates.Delete)

	// Crew Templates (blueprints)
	crewTmpl := NewCrewTemplateHandler(r.db, r.logger)
	crewTmpl.SetJournal(r.Journal())
	r.mux.Handle("GET /api/v1/crew-templates", authed(wsCtx(http.HandlerFunc(crewTmpl.List))))
	r.mux.Handle("GET /api/v1/crew-templates/{slug}", authed(wsCtx(http.HandlerFunc(crewTmpl.Get))))
	r.authedMut("POST", "/api/v1/crew-templates/{slug}/deploy", roleCreate, crewTmpl.Deploy)

	// AI crew wizard
	crewAI := NewCrewAIHandler(r.db, r.logger)
	crewAI.SetJournal(r.Journal())
	r.authedMut("POST", "/api/v1/crew-ai-suggest", roleCreate, crewAI.Suggest)

	// Model discovery — live-or-curated per provider. These are suggestions
	// for the picker; agent create and update accept any well-formed model id.
	ollamaURL := ""
	if r.keeperConfig != nil {
		ollamaURL = r.keeperConfig.OllamaURL
	}
	models := NewModelsHandler(r.db, r.logger, ollamaURL)
	// OLLAMA discovery follows the judge's CURRENT endpoint rather than the URL
	// the process booted with: an operator who repoints the judge at a LAN box
	// would otherwise keep getting the old server's model list in every picker,
	// which offers models that do not exist where the request will go.
	if r.keeperSettings != nil {
		models = models.WithJudgeEndpoint(func() string {
			return r.keeperSettings.Effective().EndpointURL.Value
		})
	}
	r.mux.Handle("GET /api/v1/models", authed(wsCtx(http.HandlerFunc(models.List))))
	r.mux.Handle("GET /api/v1/models/catalog", authed(wsCtx(http.HandlerFunc(models.Catalog))))

	// Agents (require workspace context)
	r.mux.Handle("GET /api/v1/agents/crews-status", authed(wsCtx(http.HandlerFunc(agents.CrewsStatus))))
	r.mux.Handle("GET /api/v1/agent-load", authed(wsCtx(http.HandlerFunc(agents.Load))))
	// openapi: query q:string limit:integer offset:integer
	r.mux.Handle("GET /api/v1/agents", authed(wsCtx(http.HandlerFunc(agents.List))))
	r.authedMut("POST", "/api/v1/agents", roleInline, agents.Create)
	// PR-D F5 ephemeral lifecycle endpoints. Hire creates a new
	// short-lived agent gated by the per-crew autonomy policy.
	// Rehire resets the TTL on an existing ephemeral (typically a
	// ghost) so the operator can extend a hire without losing the
	// agent's memory continuity.
	r.authedMut("POST", "/api/v1/agents/hire", roleCreate, agents.Hire)
	r.authedMut("POST", "/api/v1/agents/{agentId}/rehire", roleCreate, agents.Rehire)
	// Approve-hire flips a guided-autonomy ephemeral from
	// PENDING_REVIEW to IDLE, releasing the chatbridge guard so the
	// agent can serve messages. Paired with the blocking inbox
	// waitpoint written by Hire when policy returns InboxApprove.
	// Release now: ends a temporary hire before its expiry (becomes an expired
	// hire, Rehire brings it back).
	r.authedMut("POST", "/api/v1/agents/{agentId}/release", roleCreate, agents.Release)
	r.authedMut("POST", "/api/v1/agents/{agentId}/approve-hire", roleCreate, agents.ApproveHire)
	r.mux.Handle("GET /api/v1/agents/{agentId}", authed(wsCtx(http.HandlerFunc(agents.Get))))
	r.authedMut("PATCH", "/api/v1/agents/{agentId}", roleAgentEditor, agents.Update)
	r.mux.Handle("GET /api/v1/agents/{agentId}/restricted-execution", authed(wsCtx(http.HandlerFunc(agents.GetRestrictedProfile))))
	r.authedMut("PUT", "/api/v1/agents/{agentId}/restricted-execution", roleAgentEditor, agents.UpdateRestrictedProfile)
	r.authedMut("DELETE", "/api/v1/agents/{agentId}", roleAgentEditor, agents.Delete)
	// Webhook signing secret is show-once (#999): no read endpoint exists,
	// rotate mints + returns the new value exactly once. Same gate
	// as Update.
	r.authedMut("POST", "/api/v1/agents/{agentId}/webhook-secret/rotate", roleAgentEditor, agents.RotateWebhookSecret)
	r.authedMut("POST", "/api/v1/agents/{agentId}/webhook-secret/confirm", roleAgentEditor, agents.ConfirmWebhookSecret)
	r.authedMut("DELETE", "/api/v1/agents/{agentId}/webhook-secret/previous", roleAgentEditor, agents.RevokePreviousWebhookSecret)

	// Persisted avatar (#1297). GET is readable by any workspace member —
	// rosters render each other — while PUT/DELETE take the same
	// per-agent edit gate as Update. PUT is write-once by design; see
	// agents_avatar.go.
	r.mux.Handle("GET /api/v1/agents/{agentId}/avatar", authed(wsCtx(http.HandlerFunc(agents.ServeAvatar))))
	r.authedMut("PUT", "/api/v1/agents/{agentId}/avatar", roleAgentEditor, agents.PutAvatar)
	r.authedMut("DELETE", "/api/v1/agents/{agentId}/avatar", roleAgentEditor, agents.DeleteAvatar)

	// Agent skills
	r.mux.Handle("GET /api/v1/agents/{agentId}/skills", authed(wsCtx(http.HandlerFunc(agents.ListSkills))))
	r.authedMut("POST", "/api/v1/agents/{agentId}/skills", roleAgentEditor, agents.AddSkill)
	r.authedMut("DELETE", "/api/v1/agents/{agentId}/skills/{skillId}", roleAgentEditor, agents.RemoveSkill)

	// Agent credentials
	r.mux.Handle("GET /api/v1/agents/{agentId}/credentials", authed(wsCtx(http.HandlerFunc(agents.ListCredentials))))
	r.authedMut("POST", "/api/v1/agents/{agentId}/credentials", roleManage, agents.AddCredential)
	r.authedMut("DELETE", "/api/v1/agents/{agentId}/credentials/{assignmentId}", roleManage, agents.RemoveCredential)
	// Read-only, same tier as the crew readiness route: does a delivered
	// credential authenticate this agent's model? (#2183)
	r.mux.Handle("GET /api/v1/agents/{agentId}/credential-readiness", authed(wsCtx(http.HandlerFunc(agents.CredentialReadiness))))

	// Agent chats & runs
	// openapi: query limit:integer offset:integer
	r.mux.Handle("GET /api/v1/agents/{agentId}/chats", authed(wsCtx(http.HandlerFunc(agents.ListChats))))
	r.authedMut("POST", "/api/v1/agents/{agentId}/chats", roleSelf, agents.CreateChat)
	// Mark-read: advances the caller's per-chat read cursor (unread badge
	// source) and clears the paired "agent replied" inbox item.
	r.authedMut("PUT", "/api/v1/agents/{agentId}/chats/{chatId}/read", roleSelf, agents.MarkChatRead)
	// Rename: writes chats.title, which nothing wrote before. Same roleSelf →
	// scopeSelf registration and the same creator-or-agent-editor handler gate
	// as the delete below, for the same reason — a narrowly-scoped CLI token
	// that may open a session must be able to name it.
	r.authedMut("PATCH", "/api/v1/agents/{agentId}/chats/{chatId}", roleSelf, agents.UpdateChat)
	// Delete: creator-or-agent-editor gate lives in the handler (#998 —
	// lets one-shot programmatic chats clean up after themselves). roleSelf
	// (not roleInline) so it is scope-exempt like create/read above (#1074):
	// both defer authorization to the handler, but roleInline would resolve to
	// agents:write and 403 a narrowly-scoped CLI token on its own cleanup
	// deletes — the exact asymmetry that reintroduced orphan chats for scoped
	// tokens. The handler's creator-or-editor gate is the real authorization.
	r.authedMut("DELETE", "/api/v1/agents/{agentId}/chats/{chatId}", roleSelf, agents.DeleteChat)
	r.mux.Handle("GET /api/v1/agents/{agentId}/runs", authed(wsCtx(http.HandlerFunc(agents.ListRuns))))

	// PR-E F6 — PERSONA endpoints (agent + crew flavors). Persona
	// handler shares the same policy resolver the routine + autonomy
	// surfaces use so the suggest endpoint stays consistent with
	// other agent-initiated actions.
	persona := NewPersonaHandler(r.db, r.logger, r.outputBasePath, r.PolicyResolver())
	persona.workspaceMemoryRoot = r.memoryInventoryRoot
	r.mux.Handle("GET /api/v1/agents/{agentId}/memory", authed(wsCtx(http.HandlerFunc(persona.AgentMemoryInventory))))
	// Chat v5 V3: the agent card in one read (runtime version, tools, memory
	// summary, skills); member-readable like each of its parts.
	agentCard := NewAgentCardHandler(r.db, r.logger, persona, integrations)
	r.mux.Handle("GET /api/v1/agents/{agentId}/card", authed(wsCtx(http.HandlerFunc(agentCard.Card))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/memory", authed(wsCtx(http.HandlerFunc(persona.CrewMemoryInventory))))
	r.mux.Handle("GET /api/v1/agents/{agentId}/persona", authed(wsCtx(http.HandlerFunc(persona.GetAgentPersona))))
	r.authedMut("PUT", "/api/v1/agents/{agentId}/persona", roleAgentEditor, persona.PutAgentPersona)
	r.authedMut("DELETE", "/api/v1/agents/{agentId}/persona", roleAgentEditor, persona.DeleteAgentPersona)
	// openapi: query limit:integer
	r.mux.Handle("GET /api/v1/agents/{agentId}/persona/history", authed(wsCtx(http.HandlerFunc(persona.GetAgentPersonaHistory))))
	r.authedMut("POST", "/api/v1/agents/{agentId}/persona/suggest", roleAgentEditor, persona.SuggestAgentPersona)
	r.mux.Handle("GET /api/v1/crews/{crewId}/persona", authed(wsCtx(http.HandlerFunc(persona.GetCrewPersona))))
	r.authedMut("PUT", "/api/v1/crews/{crewId}/persona", roleCreate, r.onlyCrewReach(persona.PutCrewPersona))
	r.authedMut("DELETE", "/api/v1/crews/{crewId}/persona", roleCreate, r.onlyCrewReach(persona.DeleteCrewPersona))

	// PR-G F4.1 UX — per-agent self-learning posture (v106). Flag
	// governs whether keeper evaluator ALLOW decisions auto-apply
	// (lessons land, skills activate) or queue an inbox item. PATCH
	// requires ADMIN+ because flipping this weakens the inbox
	// approval contract that protects production agents.
	learning := NewLearningHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/agents/{agentId}/learning", authed(wsCtx(http.HandlerFunc(learning.Get))))
	r.authedMut("PATCH", "/api/v1/agents/{agentId}/learning", roleManage, learning.Patch)

	// Who answers for the approvals of an agent without a recorded creator.
	approvalOwner := NewApprovalOwnerHandler(r.db, r.journal, r.logger)
	r.mux.Handle("GET /api/v1/agents/{agentId}/approval-owner", authed(wsCtx(http.HandlerFunc(approvalOwner.Get))))
	r.authedMut("PUT", "/api/v1/agents/{agentId}/approval-owner", roleManage, approvalOwner.Put)
	r.authedMut("DELETE", "/api/v1/agents/{agentId}/approval-owner", roleManage, approvalOwner.Delete)

	// PR-E F6 — Peer card endpoints (per-agent operator view).
	peers := NewPeerCardHandler(r.db, r.logger, r.outputBasePath)
	r.mux.Handle("GET /api/v1/agents/{agentId}/peers", authed(wsCtx(http.HandlerFunc(peers.ListAgentPeers))))
	r.mux.Handle("GET /api/v1/agents/{agentId}/peers/{userId}", authed(wsCtx(http.HandlerFunc(peers.GetAgentPeer))))
	r.authedMut("DELETE", "/api/v1/agents/{agentId}/peers/{userId}", roleSelf, peers.DeleteAgentPeer)
	r.authedMut("PATCH", "/api/v1/agents/{agentId}/peers/{userId}", roleSelf, peers.PatchAgentPeer)

	// PR-E F6 — GDPR primitives. User-facing /users/me/* — every
	// authenticated user can act on their own peer cards without
	// needing workspace-admin. Cross-user / admin-driven deletion
	// lives behind /admin/users/{id}/data in Phase 2.
	privacy := NewUserPeerPrivacyHandler(r.db, r.logger, r.outputBasePath)
	r.mux.Handle("GET /api/v1/users/me/peer-consent", authed(wsCtx(http.HandlerFunc(privacy.GetConsent))))
	r.authedMut("PUT", "/api/v1/users/me/peer-consent", roleSelf, privacy.PutConsent)
	r.mux.Handle("GET /api/v1/users/me/peer-cards", authed(wsCtx(http.HandlerFunc(privacy.GetMyCards))))
	r.authedMut("DELETE", "/api/v1/users/me/peer-cards", roleSelf, privacy.DeleteMyCards)
	// #1669 — the operator model, on the same self-service terms: read
	// what is stored about you, drop one wrong field, or drop all of it.
	r.mux.Handle("GET /api/v1/users/me/user-model", authed(wsCtx(http.HandlerFunc(privacy.GetMyUserModel))))
	r.authedMut("DELETE", "/api/v1/users/me/user-model", roleSelf, privacy.DeleteMyUserModel)
	r.authedMut("DELETE", "/api/v1/users/me/user-model/facts/{key}", roleSelf, privacy.ForgetUserModelFact)

	// Credentials (require workspace context + manage role for create)
	// openapi: query limit:integer offset:integer
	r.mux.Handle("GET /api/v1/credentials", authed(wsCtx(http.HandlerFunc(creds.List))))
	r.authedMut("POST", "/api/v1/credentials", roleInline, creds.Create)
	r.authedSelfMut("POST", "/api/v1/credentials/test", creds.Test)
	r.authedMut("POST", "/api/v1/credentials/{credentialId}/bedrock-assign", roleManage, creds.AssignBedrock)

	// Pool definitions remain admin-only even for read requests. Creating a
	// set does not bind it to any runtime or grant access to its members.
	providerPools := NewProviderPoolHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/provider-logins/pools", authed(wsCtx(http.HandlerFunc(providerPools.List))))
	r.mux.Handle("GET /api/v1/provider-logins/pools/{poolId}", authed(wsCtx(http.HandlerFunc(providerPools.Get))))
	// openapi: responses 400
	r.authedMut("POST", "/api/v1/provider-logins/pools", roleManage, providerPools.Create)
	// openapi: responses 400,404,409,412,428
	r.authedMut("PUT", "/api/v1/provider-logins/pools/{poolId}", roleManage, providerPools.Update)
	// openapi: responses 400,404,412,428
	r.authedMut("DELETE", "/api/v1/provider-logins/pools/{poolId}", roleManage, providerPools.Delete)

	// Device-code sign-in to a model provider (#2428, PRD provider-logins
	// §10.3). Start creates a credential at the end, so it is gated inline
	// to OWNER/ADMIN for provider accounts; Status
	// reads the caller's own row and needs no workspace context. The
	// pollers for sign-ins left pending by a previous process are resumed
	// here, off the request path.
	providerLogins := NewProviderLoginHandler(r.db, r.logger, creds, nil)
	r.providerLogins = providerLogins
	r.authedMut("POST", "/api/v1/provider-logins/device", roleInline, providerLogins.Start)
	r.mux.Handle("GET /api/v1/provider-logins/device/{deviceId}", authed(http.HandlerFunc(providerLogins.Status)))
	resumeDone := beginBackgroundWork()
	// Register before launch so shutdown also joins the initial recovery query.
	providerLogins.wg.Add(1)
	go func() {
		defer resumeDone()
		defer providerLogins.wg.Done()
		providerLogins.ResumePending(providerLogins.ctx)
	}()
	r.authedMut("POST", "/api/v1/credentials/{credentialId}/test", roleCreate, creds.TestStored)
	// Force a provider-login refresh now (docs/prd/provider-logins.md §10.3);
	// 409 while one is in flight. Same tier as test-stored: the handler
	// repeats the update-role check.
	r.authedMut("POST", "/api/v1/credentials/{credentialId}/refresh", roleCreate, creds.Refresh)

	// Credential reveal (PRD-CREDENTIALS-V2-2026 §2.6). Separate handler
	// because it needs a synchronous journal emitter the other credential
	// routes do not — the chained audit write is a precondition of the
	// disclosure, and a batched Emit cannot express that (see
	// internal/journal/emit_sync.go).
	//
	// The type assertion is the fail-closed wiring: an emitter that cannot
	// write synchronously (the noop used in early init and in tests that
	// skip WithJournal) is NOT wired, which leaves the handler refusing
	// every reveal with a 500. Silently accepting an async emitter here
	// would delete L4 at the one place nobody would look for it.
	reveal := NewCredentialRevealHandler(r.db, r.logger)
	if sync, ok := r.Journal().(journal.SyncEmitter); ok {
		reveal.SetJournal(sync)
	}
	// roleInline on all three: each runs a layered gate the route
	// middleware must not pre-empt (capability + crew scope +
	// classification for reveal; OWNER-only for the policy; the
	// raise/lower role split for sensitivity).
	r.authedMut("POST", "/api/v1/credentials/{credentialId}/reveal", roleInline, reveal.Reveal)
	// Literal path registered alongside /{credentialId}; Go 1.22's mux
	// prefers the more specific literal, the same way default-env-var
	// above coexists with the wildcard.
	r.mux.Handle("GET /api/v1/credentials/reveal-policy", authed(wsCtx(http.HandlerFunc(reveal.GetPolicy))))
	r.authedMut("PUT", "/api/v1/credentials/reveal-policy", roleInline, reveal.SetPolicy)
	r.authedMut("PUT", "/api/v1/credentials/{credentialId}/sensitivity", roleInline, reveal.SetSensitivity)

	// Credential bindings — (scope, slot) → credential (PRD §2.5b). Literal
	// paths, registered before the /{credentialId} wildcard for the same
	// reason reveal-policy is: Go 1.22's mux prefers the more specific
	// literal, so "bindings" is never read as a credential id.
	//
	// roleManage on the mutating pair, the same tier as deleting a credential:
	// a binding decides which account lands in a container, which is not the
	// create tier that lets a MANAGER add one. The handlers repeat the check
	// rather than trust the wiring — this file is exactly the place a route
	// gets re-registered and quietly loses its gate (#809).
	bindings := NewCredentialBindingHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/credentials/bindings", authed(wsCtx(http.HandlerFunc(bindings.List))))
	r.authedMut("POST", "/api/v1/credentials/bindings", roleManage, bindings.Create)
	r.authedMut("DELETE", "/api/v1/credentials/bindings/{bindingId}", roleManage, bindings.Delete)
	r.mux.Handle("GET /api/v1/agents/{agentId}/credential-bindings",
		authed(wsCtx(http.HandlerFunc(bindings.ResolveForAgent))))

	// Vault folders (#3479). Registered before the /{credentialId} wildcard
	// routes' neighbours; the path is its own prefix so there is no clash.
	// Read is open to every workspace member (names are not secret, counts
	// follow credential visibility); the handlers repeat the role gates.
	credFolders := NewCredentialFolderHandler(r.db, r.logger)
	credFolders.journal = r.journal
	r.mux.Handle("GET /api/v1/credential-folders", authed(wsCtx(http.HandlerFunc(credFolders.List))))
	r.authedMut("POST", "/api/v1/credential-folders", roleInline, credFolders.Create)
	r.authedMut("PATCH", "/api/v1/credential-folders/{folderId}", roleInline, credFolders.Update)
	r.authedMut("DELETE", "/api/v1/credential-folders/{folderId}", roleManage, credFolders.Delete)

	// Credential custom fields (PRD-CREDENTIALS-V2-2026 §2.2). The multi-part
	// half of a credential: AWS wants access key id + secret + region, a
	// service account wants a blob + a filename, and one `encrypted_value`
	// column cannot say that.
	//
	// The READ route registers exactly like GET /credentials/{id} — authed +
	// wsCtx, with credentialVisibilityFilter applied inside — so the parts can
	// never be visible to someone the whole credential is hidden from. The
	// WRITES declare roleCreate, matching PATCH /credentials/{credentialId}
	// above: writing a field is writing the credential, and a looser gate here
	// would be a way around the tighter one there.
	fields := NewCredentialFieldHandler(r.db, r.logger)
	r.mux.Handle("GET /api/v1/credentials/{credentialId}/fields", authed(wsCtx(http.HandlerFunc(fields.List))))
	r.authedMut("POST", "/api/v1/credentials/{credentialId}/fields", roleCreate, fields.Create)
	r.authedMut("PUT", "/api/v1/credentials/{credentialId}/fields/{fieldKey}", roleCreate, fields.Update)
	r.authedMut("DELETE", "/api/v1/credentials/{credentialId}/fields/{fieldKey}", roleCreate, fields.Delete)

	// #1083: wrap in wsCtx like every other credentials route. The response
	// carries no tenant data, but requiring workspace membership keeps this
	// route uniform with the rest of the credentials surface.
	r.mux.Handle("GET /api/v1/credentials/default-env-var", authed(wsCtx(http.HandlerFunc(creds.DefaultEnvVar))))
	r.mux.Handle("GET /api/v1/credentials/{credentialId}", authed(wsCtx(http.HandlerFunc(creds.Get))))
	r.mux.Handle("GET /api/v1/credentials/{credentialId}/access/me", authed(wsCtx(http.HandlerFunc(creds.MyCredentialAccess))))
	r.mux.Handle("GET /api/v1/credentials/{credentialId}/dependents", authed(wsCtx(http.HandlerFunc(creds.Dependents))))
	r.authedMut("PATCH", "/api/v1/credentials/{credentialId}", roleCreate, creds.Update)
	r.authedMut("PUT", "/api/v1/credentials/{credentialId}", roleCreate, creds.Update)
	r.authedMut("DELETE", "/api/v1/credentials/{credentialId}", roleManage, creds.Delete)

	// Skills (require auth)
	// openapi: query category:string source:string search:string vendor:string maturity:string runtime:string installed_for_agent_id:string installed:boolean; responses 200,400,401,403,500
	r.mux.Handle("GET /api/v1/skills", authed(wsCtx(http.HandlerFunc(skills.List))))
	r.mux.Handle("GET /api/v1/skills/{skillId}", authed(wsCtx(http.HandlerFunc(skills.Get))))
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/skills/import", roleInline, skills.Import)
	r.authedMut("DELETE", "/api/v1/workspaces/{workspaceId}/skills/{skillId}", roleManage, skills.Delete)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/skills/{skillId}/archive", roleManage, skills.Archive)
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/skills/{skillId}/restore", roleManage, skills.Restore)
	// openapi: responses 200,403,404,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/skills/{skillId}/lock", roleManage, skills.Lock)
	// openapi: responses 200,403,404,500
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/skills/{skillId}/unlock", roleManage, skills.Unlock)
	skillGen := NewSkillGenerateHandler(r.db, r.logger)
	// Same stash-for-reuse pattern as creds above — the internal
	// /api/v1/internal/skills/generate adapter shares the instance
	// (per-workspace LLM credential cache must not fork).
	r.skillGenHandler = skillGen
	skillGen.SetJournal(r.Journal())
	// Path param name MUST match what the wsCtx middleware reads — the
	// pattern is {workspaceId} everywhere else in the API, and changing
	// it broke the workspace lookup on this route in the prior commit.
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/skills/generate", roleInline, skillGen.Generate)
	skillBulk := NewSkillBulkImportHandler(r.db, r.logger, r.skillGitImportPolicy)
	skillBulk.SetJournal(r.Journal())
	r.authedMut("POST", "/api/v1/workspaces/{workspaceId}/skills/bulk-import", roleCreate, skillBulk.Import)

	// Devcontainer feature catalog (auth required, no workspace context needed).
	// Stash the handler on the router so cmd_start can wire it into chatbridge
	// for the auto-provision-on-first-message UX without a second instance.
	provisioning := NewProvisioningHandler(r.db, r.logger, r.catalogFetcher, r.runtimeFetcher, r.dockerClient, r.imageBuilder, r.featureCacheDir, r.hub)
	if provisioning.provisioner != nil {
		provisioning.provisioner.SetBuildLimits(r.provisionBuildLimits)
	}
	provisioning.SetPrepareAhead(r.prepareCrewsAhead)
	provisioning.SetLegacyImageEviction(r.legacyImageEviction)
	provisioning.SetInstallationID(r.installationID)
	if r.containerCleanup != nil {
		r.containerCleanup.CollectionPolicy = provisioning.ownedImageCollectionPolicy
	}
	if runtime, ok := r.keeperContainer.(provider.ImageReferenceAcquirerSetter); ok {
		runtime.SetImageReferenceAcquirer(provisioning)
	}
	provisioning.EnableBuildStoragePreflight()
	provisioning.runtimeRestarter, _ = r.activeContainer().(provider.CrewRuntimeRestarter)
	if sandbox, ok := r.activeContainer().(provider.SandboxRuntime); ok {
		provisioning.sandboxRuntime = sandbox
	}
	r.provisioning = provisioning
	// Proactive provisioning: building the devcontainer image starts the moment
	// a crew is created or its config changes (CrewHandler.maybeAutoProvision),
	// so it's ready before the first dispatch — no manual "Build now" step.
	crews.SetProvisioner(provisioning)
	// And the other direction: an agent created on, or moved to, an adapter
	// the crew's image was not verified for rebuilds the crew.
	agents.SetProvisioner(provisioning)
	crewTmpl.SetProvisioner(provisioning)
	// ContainerStart is the one EnsureCrewRuntime caller with no agent run
	// behind it to report the activity, so it reports its own. Guarded on
	// non-nil: assigning a nil *Orchestrator to the interface would make a
	// non-nil interface value holding a nil pointer, and the nil check at
	// the call site would not catch it.
	if r.orch != nil {
		crews.SetActivityNoter(r.orch)
	}
	// Mirror provisioning lifecycle (queued / building / complete /
	// failed) into the unified Crew Journal alongside the existing WS
	// broadcast. Skipped when no journal is wired (early bring-up).
	if r.journal != nil {
		provisioning.SetJournal(r.journal)
	}
	r.mux.Handle("GET /api/v1/features/catalog", authed(http.HandlerFunc(provisioning.CatalogList)))
	r.mux.Handle("GET /api/v1/runtimes/catalog", authed(http.HandlerFunc(provisioning.RuntimeCatalogList)))

	// Crew provisioning (require workspace context)
	r.mux.Handle("GET /api/v1/crews/provisioning-summary", authed(wsCtx(http.HandlerFunc(provisioning.ProvisionSummary))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/provision", authed(wsCtx(http.HandlerFunc(provisioning.ProvisionStatus))))
	r.mux.Handle("GET /api/v1/crews/{crewId}/provision/revisions", authed(wsCtx(http.HandlerFunc(provisioning.EnvironmentRevisions))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/provision", roleCreate, provisioning.ProvisionTrigger)
	miseResolver := NewCrewMiseLockHandler(r.db, r.logger, r.activeContainer())
	r.authedMut("POST", "/api/v1/crews/{crewId}/provision/lock-resolve", roleManage, miseResolver.Resolve)
	// ProvisionRebuild delegates admission and responses to ProvisionTrigger.
	// openapi: responses 202,400,401,403,404,409,429,500,503
	r.authedMut("POST", "/api/v1/crews/{crewId}/rebuild", roleCreate, provisioning.ProvisionRebuild)
	r.authedMut("POST", "/api/v1/crews/{crewId}/restart-agents", roleCreate, provisioning.RestartCrewAgents)

	// Crew image freshness (#1845). Separate handler from `provisioning`
	// because it asks the CONTAINER PROVIDER, not the Docker client: the
	// digest comparison has to reuse the same image-resolution chain
	// EnsureCrewRuntime uses, and re-deriving it here would be free to
	// disagree with what actually starts.
	//
	// image-status is a plain read (any workspace member, VIEWER included —
	// noticing that a crew is behind is exactly what a dashboard watcher is
	// for). refresh-image is roleCreate, matching provision / rebuild /
	// restart-agents: it pulls and then force-removes a running container.
	crewImages := NewCrewImageHandler(r.db, r.logger, r.activeContainer())
	r.mux.Handle("GET /api/v1/crews/{crewId}/image-status", authed(wsCtx(http.HandlerFunc(crewImages.Status))))
	r.authedMut("POST", "/api/v1/crews/{crewId}/refresh-image", roleCreate, crewImages.Refresh)

	// Devcontainer image cache management (GC)
	r.mux.Handle("GET /api/v1/cache/images", authed(wsCtx(http.HandlerFunc(provisioning.CacheList))))
	r.authedMut("DELETE", "/api/v1/cache/images/{tag}", roleManage, provisioning.CacheDelete)

	return provisioning
}
