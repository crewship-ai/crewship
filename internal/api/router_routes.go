package api

// registerRoutes is the top-level orchestrator for HTTP route
// registration. It calls per-domain registrars in a fixed order;
// each registrar owns construction of its handlers and the
// `r.mux.Handle(...)` lines for its surface.
//
// Cross-domain handlers (pipelines / assignments / queries /
// port-expose) are constructed in the public-side registrar and
// passed to registerInternalRoutes so the public + internal
// surfaces share state.

func (r *Router) registerRoutes() {
	// Health, system runtime, license, keeper status.
	r.registerSystemRoutes()

	// Workspaces, crews, members, integrations, templates, agents,
	// credentials, skills, provisioning, recipes.
	r.registerCrewsRoutes()

	// Public pipeline routes; returns the handler so the internal
	// /pipelines/save endpoint can re-use it.
	pipes := r.registerPipelineRoutes()

	// Missions, issues, projects, journal, paymaster, approvals,
	// inbox, eval, queries (public), assignments (public),
	// proxy/files, port-expose (public + capability URL), OAuth,
	// MCP audit/registry, webhook trigger. Returns shared handlers
	// (assign, queries, portExposeH) for the internal registrar.
	oh := r.registerOrchestrationRoutes()

	// Wire the dispatch-time provisioning gate: the AssignmentHandler (created
	// in registerOrchestrationRoutes) uses the ProvisioningHandler (created in
	// registerCrewsRoutes, above) to ensure a crew's devcontainer image is
	// built before an issue/mission run is dispatched — otherwise a cold crew
	// launches from the bare runtime image and the agent exits 127.
	if r.assignmentHandler != nil && r.provisioning != nil {
		r.assignmentHandler.SetProvisioner(r.provisioning)
	}

	if r.demoWorkspace != "" {
		r.authedMut("POST", "/api/v1/demo/scenarios", roleManage, r.demoScenario)
	}

	// Browser-test fixtures (#2403) — only on an instance built with
	// WithE2EFixtures. After the orchestration registrar because the card
	// is written through its AssignmentHandler.
	if r.e2eFixtures {
		r.registerE2EFixtureRoutes(oh)
	}

	// Pages — the panel surface (docs/specs/pages.md §11). Workspace-unscoped
	// routes plus the single panel write path.
	r.registerPageRoutes()
	r.registerCraftNativeRoutes()
	r.registerMooringRoutes()
	r.registerDocumentRoutes()

	// Public pages — the /p/{token} surface (§7.3). Its own registrar because
	// §7.3.1 makes it a separate product rather than a permission level.
	r.registerPagePublicRoutes()

	// Inbound panel webhooks (§10b.5c) — a panel written by something that
	// cannot run the `crewship` binary. Its own registrar because the inbound
	// door is a token surface with no session, no cookie and no workspace
	// context, exactly like the public page above.
	r.registerPageWebhookRoutes()

	// The durable work ledger — work items, attempts, events, cancel/replay,
	// and the webhook delivery ledger behind them.
	r.registerWorkRoutes()

	// Auth, signup, Google OAuth2, sessions, CLI tokens, NextAuth,
	// onboarding.
	r.registerAuthRoutes()

	// Onboarding proposal store (§5.6, §8.2) — workspace-scoped, so it lives
	// in its own registrar rather than registerAuthRoutes above.
	r.registerOnboardingProposalRoutes()

	// Admin stats, audit, keeper admin log, backups.
	r.registerAdminRoutes()

	// Slash-command catalog (GET /api/v1/slash-commands) — feeds
	// the chat composer palette and the CLI repl autocomplete with
	// capability-filtered actions. Admin capability-management
	// routes land alongside in PRD-SLASH-CAPABILITIES-2026 commit 8.
	r.registerSlashRoutes()

	// Sidecar IPC — every /api/v1/internal/* endpoint plus the
	// keeper internal surface and cross-crew messaging.
	r.registerInternalRoutes(pipes, oh)
}
