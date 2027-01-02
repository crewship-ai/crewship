package api

// Credential write paths — Create + Update. Each carries provider-
// specific validation and encrypted-storage setup, so they're large
// enough to deserve their own file. Extracted from credentials.go.

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/credprovider"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/keeper"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// securityLevelHint is the one rejection message both write paths use. It names
// every tier and what it means, because "must be 1..4" tells an operator the
// shape of the field and nothing about which one their credential is.
var securityLevelHint = func() string {
	parts := make([]string, 0, len(keeper.SecurityLevels()))
	for _, l := range keeper.SecurityLevels() {
		parts = append(parts, fmt.Sprintf("%d = %s (%s)", int(l), l.Label(), l.Tier().Blast))
	}
	return "security_level must be one of: " + strings.Join(parts, "; ")
}()

// encryptOrError encrypts a credential value for storage, handling the
// failure tail that Create / Update / Rotate all shared: log the error
// under logMsg and write the canonical "Failed to encrypt credential"
// 500. The bool reports success — when false the response has already
// been written and the caller should return immediately.
func encryptOrError(w http.ResponseWriter, logger *slog.Logger, logMsg, value string) (string, bool) {
	encrypted, err := encryption.Encrypt(value)
	if err != nil {
		if logger != nil {
			logger.Error(logMsg, "error", err)
		}
		replyError(w, http.StatusInternalServerError, "Failed to encrypt credential")
		return "", false
	}
	return encrypted, true
}

// provisionedForServiceRe enforces the canonical `<crew>/<service>`
// shape: two non-empty DNS-label-safe segments separated by exactly
// one slash. Mirrors the crew + service name regex
// internal/manifest/validate.go uses on the manifest side. Without
// this gate, callers could write whitespace, malformed strings, or
// multi-slash tags that break the cross-crew collision detection
// (which keys on the literal value).
var provisionedForServiceRe = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?/[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type createCredentialRequest struct {
	Name        string  `json:"name"`
	Description *string `json:"description"`
	Value       string  `json:"value"`
	Type        string  `json:"type"`
	Provider    string  `json:"provider"`
	// Mode is PROVIDER_LOGIN's subscription | api_key (PRD provider-logins
	// §10.2). Optional: inferred from the value's shape when omitted.
	Mode          string   `json:"mode,omitempty"`
	Scope         string   `json:"scope"`
	CrewID        *string  `json:"crew_id"`
	CrewIDs       []string `json:"crew_ids"`
	Tags          []string `json:"tags"`
	AccountLabel  *string  `json:"account_label"`
	AccountEmail  *string  `json:"account_email"`
	RefreshToken  *string  `json:"refresh_token"`
	TokenExpires  *string  `json:"token_expires_at"`
	SecurityLevel *int     `json:"security_level"`
	// FolderID files the credential in a Vault folder (credential_folders).
	FolderID *string `json:"folder_id"`
	// Attribution (v98). Together these answer "who created this
	// credential row?" — the existing `created_by` column captures
	// the calling user, but Crewship now also writes credentials on
	// behalf of agents (sidecar auto-managed passwords) and system
	// processes (seed / backup restore). When CreatedByActorType is
	// 'agent' the caller MUST be OWNER or ADMIN — anyone with lower
	// role lacks the authority to attribute a workspace mutation to
	// a non-self actor. Default 'user' with the authenticated user.
	CreatedByActorType *string `json:"created_by_actor_type,omitempty"`
	CreatedByActorID   *string `json:"created_by_actor_id,omitempty"`
	// ProvisionedForService marks the row as owned by a specific
	// sidecar service declaration in `<crew-slug>/<service-name>`
	// form. Non-empty rows are treated as Crewship-managed in the UI:
	// reveal / edit actions are hidden, rotate is the only mutation.
	// Manifest apply sets this for AUTO_MANAGED rows.
	ProvisionedForService *string `json:"provisioned_for_service,omitempty"`
	// USERPASS: cleartext identifier half (e.g. "user@gmail.com").
	// Stored unencrypted in credentials.username because usernames are
	// identifiers, not secrets — mirrors Bitwarden's login.username
	// shape. The password lives in the existing encrypted Value field.
	Username *string `json:"username"`
	// OAuth 2.0 fields (used when type = OAUTH2)
	OAuthClientID     *string `json:"oauth_client_id"`
	OAuthClientSecret *string `json:"oauth_client_secret"`
	OAuthAuthURL      *string `json:"oauth_auth_url"`
	OAuthTokenURL     *string `json:"oauth_token_url"`
	OAuthScopes       *string `json:"oauth_scopes"`
	// Pending, when true, creates a placeholder credential without a real
	// value — the row's status is set to PENDING and the encrypted_value
	// holds a sentinel. Used by `crewship apply -f` so a manifest can
	// declare credential slots that the user fills in later through the
	// UI or `crewship credential update`. Mirrors the OAuth-pending path
	// (value="pending_oauth") which is already wired into the resolver,
	// so no orchestrator changes are needed: pending creds simply fail
	// agent runs with a "credential not configured" error until the user
	// supplies a real value.
	Pending bool `json:"pending"`
}

// attributionError is the shape resolveCreateAttribution returns
// on rejection — wraps the HTTP status + message so the caller
// (Create) just maps to replyError. Kept private to this file
// because no other handler needs this exact pair.
type attributionError struct {
	status  int
	message string
}

// resolveCreateAttribution implements the (actor_type, actor_id)
// resolution rules described above the Create handler's call site.
// Returns the resolved (type, id, nil) on success, or
// (zero, nil, *attributionError) when the request shape is
// malformed or the caller's role doesn't authorise the requested
// attribution.
//
// The function is intentionally outside the Create method body so
// it can be unit-tested without spinning up an HTTP request +
// authed context — see credentials_mutate_attribution_test.go.
func resolveCreateAttribution(req createCredentialRequest, user *AuthUser, role string) (string, *string, *attributionError) {
	actorType := "user"
	if req.CreatedByActorType != nil && *req.CreatedByActorType != "" {
		actorType = *req.CreatedByActorType
	}
	switch actorType {
	case "user", "agent", "system":
		// valid
	default:
		return "", nil, &attributionError{http.StatusBadRequest, "created_by_actor_type must be user|agent|system"}
	}

	// OWNER/ADMIN gate for any non-default actor type. Lower roles
	// can only attribute to themselves.
	isPrivileged := role == "OWNER" || role == "ADMIN"
	if actorType != "user" && !isPrivileged {
		return "", nil, &attributionError{http.StatusForbidden, "non-self actor attribution requires OWNER or ADMIN role"}
	}

	var actorID *string
	switch actorType {
	case "user":
		// Default to self. Allow overriding to another user.id ONLY
		// for OWNER/ADMIN (e.g. admin migrating ownership); a
		// regular user that supplies a foreign id is a spoof attempt.
		id := user.ID
		if req.CreatedByActorID != nil && *req.CreatedByActorID != "" && *req.CreatedByActorID != user.ID {
			if !isPrivileged {
				return "", nil, &attributionError{http.StatusForbidden, "created_by_actor_id must match authenticated user"}
			}
			id = *req.CreatedByActorID
		}
		actorID = &id
	case "agent":
		// Agent attribution MUST carry an explicit agent id — we
		// don't silently fall back to the caller (that's exactly the
		// spoof shape we're protecting against).
		if req.CreatedByActorID == nil || *req.CreatedByActorID == "" {
			return "", nil, &attributionError{http.StatusBadRequest, "created_by_actor_id is required when created_by_actor_type=agent"}
		}
		id := *req.CreatedByActorID
		actorID = &id
	case "system":
		// System actors have no natural id. A caller-supplied id is
		// rejected to keep the row's actor_id NULL — querying for
		// "system rows" stays a simple actor_type filter.
		if req.CreatedByActorID != nil && *req.CreatedByActorID != "" {
			return "", nil, &attributionError{http.StatusBadRequest, "created_by_actor_id must be empty when created_by_actor_type=system"}
		}
	}
	return actorType, actorID, nil
}

// Create stores a new encrypted credential in the workspace.
// POST /api/v1/credentials

func (h *CredentialHandler) Create(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())
	user := UserFromContext(r.Context())
	callerUserID := ""
	if user != nil {
		callerUserID = user.ID
	}

	// Layered gate: MANAGER+ passes (legacy); MEMBER with
	// credential.create capability also passes (slash command UX).
	// PRD-SLASH-CAPABILITIES-2026 §6.
	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db,
		workspaceID, callerUserID, role,
		CapabilityCredentialCreate, "credential.create", "workspace:"+workspaceID,
		"create") {
		return
	}
	// Defence in depth: authed middleware should always populate user,
	// but a future middleware reorder bug should not crash the write
	// path. Other call sites in this file already guard for nil; mirror
	// the pattern here.
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req createCredentialRequest
	if err := readJSON(r, &req); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}

	// Length only, any charset — and deliberately still so after #1657, which
	// listed this as one of five disagreeing statements of "what is a legal
	// name". The other four were about ENVIRONMENT VARIABLES and now share one
	// rule (internal/credname). This one is not: a credential's name is the
	// human identity of an ACCOUNT (`github-acme`), and PRD-CREDENTIALS-V2
	// §2.5b exists precisely to stop it from also being a variable — that
	// fusion is why a workspace could hold exactly one GitHub account.
	//
	// The name only acts as a variable when a credential has neither a binding
	// nor an explicit grant, and that case is handled where it arises: the
	// delivery path normalises it onto a legal variable and reports what it
	// did (credential_slot_delivery.go). Refusing `github-token` here would
	// reject a perfectly good account name, break every existing row, and
	// still not be the rule the reader applies.
	if req.Name == "" || len(req.Name) < 1 || len(req.Name) > 255 {
		replyError(w, http.StatusBadRequest, "name is required")
		return
	}
	if msg := credentialTagsProblem(req.Tags); msg != "" {
		replyError(w, http.StatusBadRequest, msg)
		return
	}
	// Pending credentials (manifest slot path) bypass the value check —
	// the whole point is "create the row now, fill the value later". The
	// sentinel mirrors the OAuth-pending pattern so the resolver path
	// already handles it: agent runs fail with "credential not configured"
	// instead of leaking the placeholder to the LLM.
	manifestPending := false
	if req.Pending && req.Value == "" {
		req.Value = pendingSentinelManifest
		manifestPending = true
	}
	if req.Value == "" && req.Type != "OAUTH2" {
		replyError(w, http.StatusBadRequest, "value is required")
		return
	}
	oauthPending := false
	if req.Value == "" && req.Type == "OAUTH2" {
		req.Value = pendingSentinelOAuth // placeholder until OAuth flow completes
		oauthPending = true
	}

	if req.Type == "" {
		req.Type = "SECRET"
	}
	// Fold the provider onto its canonical spelling BEFORE validation, not
	// after: validateCredentialPayload's endpoint gate asks the route table
	// whether this provider stores a {baseURL,…} object, and the table is keyed
	// by the canonical name. A lower-case "openai_compat" from the web UI or any
	// REST client skipped that gate, skipped the delivery-time value split, and
	// was then dropped from the sidecar's CredStore with no error on any of the
	// three — a credential that stored successfully and did nothing. The CLI was
	// the only caller that normalized.
	req.Provider = credprovider.Canonical(req.Provider)
	if isLoginRow(req.Type, req.Provider) && !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Provider accounts require OWNER or ADMIN")
		return
	}
	if req.Provider == "" {
		req.Provider = "NONE"
	}
	if req.Scope == "" {
		req.Scope = "WORKSPACE"
	}

	// Per-type validation. Pending manifest slots skip the value-shape
	// checks (PEM markers, USERPASS-username pairing) since the value
	// is intentionally a placeholder until the user fills it in — but
	// the closed type enum is still enforced so an unknown type cannot
	// slip through as a "pending" of something we don't support.
	if manifestPending {
		if msg := validateCredentialType(req.Type); msg != "" {
			replyError(w, http.StatusBadRequest, msg)
			return
		}
	} else if msg := validateCredentialPayload(&req); msg != "" {
		replyError(w, http.StatusBadRequest, msg)
		return
	}

	// Merge crew_ids and legacy crew_id into a single list
	crewIDs := req.CrewIDs
	if req.CrewID != nil && *req.CrewID != "" {
		found := false
		for _, id := range crewIDs {
			if id == *req.CrewID {
				found = true
				break
			}
		}
		if !found {
			crewIDs = append(crewIDs, *req.CrewID)
		}
	}

	// Auto-set scope when crews are provided
	if len(crewIDs) > 0 {
		req.Scope = "CREW"
	}

	// Validate all crew IDs
	for _, cid := range crewIDs {
		crewFound, err := crewExists(r.Context(), h.db, cid, workspaceID)
		if err != nil {
			replyInternalError(w, h.logger, "crew exists check", err)
			return
		}
		if !crewFound {
			replyError(w, http.StatusBadRequest, fmt.Sprintf("Invalid crew_id: %s", cid))
			return
		}
	}

	// Keep legacy crew_id field pointing to first crew for backwards compat
	var legacyCrewID *string
	if len(crewIDs) > 0 {
		legacyCrewID = &crewIDs[0]
	}

	// Resolve attribution (v98). Done BEFORE BeginTx so a malformed
	// request doesn't open and abandon a transaction — see the
	// "transaction leak" trail at credentials_mutate_test.go.
	//
	// Three valid (actor_type, actor_id) shapes:
	//
	//   ('user',   <user-id>)   — default. The caller can override
	//                              actor_id only as OWNER/ADMIN (e.g.
	//                              an admin auditing-in another user's
	//                              ownership); a regular user that
	//                              specifies a non-self actor_id is
	//                              treated as a spoof attempt and
	//                              rejected.
	//   ('agent',  <agent-id>)  — requires OWNER/ADMIN (manifest apply
	//                              dispatch runs as the workspace
	//                              owner). actor_id is REQUIRED — a
	//                              nil/empty payload is rejected so
	//                              we never silently fall back to
	//                              "self as agent."
	//   ('system', <empty>)     — server-side machinery (manifest
	//                              dispatch for v98 AUTO_MANAGED).
	//                              actor_id is intentionally nil; no
	//                              one specific natural identity
	//                              maps to "system." Requires
	//                              OWNER/ADMIN — same reasoning.
	actorType, actorID, attrErr := resolveCreateAttribution(req, user, role)
	if attrErr != nil {
		replyError(w, attrErr.status, attrErr.message)
		return
	}
	// provisioned_for_service marks the row as Crewship-owned (the UI
	// hides reveal / edit / delete on these). Two layers of gating:
	//
	//   1. Provenance gate — the legitimate stamping path is exactly
	//      one shape: manifest apply's auto-managed dispatch posts
	//      (provider=AUTO_MANAGED, actor_type=system,
	//      provisioned_for_service=<crew>/<svc>). Any other combo is
	//      a spoof attempt; the UI badge must not be opportunistic.
	//
	//   2. Shape gate — even with the right provenance, the value
	//      itself has to be canonical `<crew>/<service>` with two
	//      non-empty DNS-label segments. The cross-crew collision
	//      detection in the manifest dispatch keys on this exact
	//      string; whitespace, missing slash, or multi-slash junk
	//      would silently break that check downstream.
	//
	// Empty / whitespace-only is treated as "not stamped" and falls
	// through to the nil branch — same as omitting the field.
	var provisionedForService *string
	if req.ProvisionedForService != nil {
		canonical := strings.TrimSpace(*req.ProvisionedForService)
		if canonical != "" {
			if req.Provider != "AUTO_MANAGED" || actorType != "system" {
				replyError(w, http.StatusBadRequest,
					"provisioned_for_service is reserved for AUTO_MANAGED system credentials (set provider=AUTO_MANAGED and created_by_actor_type=system, or omit this field)")
				return
			}
			if !provisionedForServiceRe.MatchString(canonical) {
				replyError(w, http.StatusBadRequest,
					"provisioned_for_service must be canonical <crew>/<service> with two non-empty DNS-label segments")
				return
			}
			provisionedForService = &canonical
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	credID := generateCUID()

	// A provider login (docs/prd/provider-logins.md §10.2) is split HERE,
	// after validation ran the same split for its verdict: the value column
	// gets the access token / setup-token / key, the rest become parts below,
	// and the pasted whole is never stored anywhere.
	var login *providerlogin.Login
	if req.Type == CredTypeProviderLogin && !manifestPending {
		l, err := providerlogin.Split(req.Provider, req.Mode, req.Value)
		if err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
		login = &l
		req.Value = l.AccessToken
		req.Provider = l.Provider
		if !l.ExpiresAt.IsZero() {
			exp := l.ExpiresAt.UTC().Format(time.RFC3339)
			req.TokenExpires = &exp
		}
	}

	encryptedValue, ok := encryptOrError(w, h.logger, "encrypt credential", req.Value)
	if !ok {
		return
	}

	// The tier an operator asks for is the tier they get, or the request is
	// refused. This used to silently clamp: `security_level: 4` fell through the
	// range check and landed as 1, so marking a production-admin credential
	// CRITICAL gave it the LOWEST tier — and the API said 201. L4 also has real
	// consequences now (internal/keeper/tier.go), which makes the silent
	// downgrade a security bug rather than a cosmetic one.
	secLevel := int(keeper.SecurityLevelL1)
	if req.SecurityLevel != nil {
		if !keeper.SecurityLevel(*req.SecurityLevel).Valid() {
			replyError(w, http.StatusBadRequest, securityLevelHint)
			return
		}
		secLevel = *req.SecurityLevel
	}

	// Vault folder: must be this workspace's. A folder's tier floor binds the
	// member, its default tier fills in when the caller named none, and a folder
	// that carries a reveal policy or tier floor is an access decision, so
	// filing into it needs the manage tier.
	var folderArg any
	if req.FolderID != nil && *req.FolderID != "" {
		fp, err := loadFolderPolicy(r.Context(), h.db, workspaceID, *req.FolderID)
		if err != nil {
			replyInternalError(w, h.logger, "load credential folder", err)
			return
		}
		if fp == nil {
			replyError(w, http.StatusBadRequest, "Invalid folder_id")
			return
		}
		if fp.restricted() && !canRole(role, "manage") {
			replyError(w, http.StatusForbidden, msgFolderPolicyNeedsManage)
			return
		}
		if req.SecurityLevel == nil && fp.defLevel != nil {
			secLevel = *fp.defLevel
		}
		if secLevel < fp.minLevel {
			if req.SecurityLevel == nil {
				secLevel = fp.minLevel
			} else {
				replyError(w, http.StatusBadRequest, fmt.Sprintf("This folder requires Keeper tier L%d or higher", fp.minLevel))
				return
			}
		}
		folderArg = fp.id
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin tx", err)
		return
	}

	defer tx.Rollback()
	if err := releaseCredentialNameIn(r.Context(), tx, workspaceID, req.Name); err != nil {
		replyInternalError(w, h.logger, "release retired credential name", err)
		return
	}

	credStatus := "ACTIVE"
	if oauthPending || manifestPending {
		credStatus = "PENDING"
	}

	var tagsArg any
	if encoded, ok := encodeTagsJSON(req.Tags); ok {
		tagsArg = encoded
	}

	_, err = tx.ExecContext(r.Context(), `
		INSERT INTO credentials (id, workspace_id, name, description, encrypted_value,
			type, provider, scope, crew_id, account_label, account_email, username,
			token_expires_at, security_level, status, tags, created_by, created_at, updated_at,
			created_by_actor_type, created_by_actor_id, provisioned_for_service, folder_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		credID, workspaceID, req.Name, req.Description, encryptedValue,
		req.Type, req.Provider, req.Scope, legacyCrewID, req.AccountLabel, req.AccountEmail, req.Username,
		req.TokenExpires, secLevel, credStatus, tagsArg, user.ID, now, now,
		actorType, actorID, provisionedForService, folderArg)
	if err != nil {
		tx.Rollback()
		if strings.Contains(err.Error(), "UNIQUE") {
			replyError(w, http.StatusConflict, "Credential with this name already exists")
			return
		}
		replyInternalError(w, h.logger, "insert credential", err)
		return
	}

	// Store OAuth fields if type is OAUTH2
	if req.Type == "OAUTH2" && req.OAuthClientID != nil {
		var encClientSecret string
		if req.OAuthClientSecret != nil && *req.OAuthClientSecret != "" {
			encClientSecret, err = encryption.Encrypt(*req.OAuthClientSecret)
			if err != nil {
				tx.Rollback()
				replyInternalError(w, h.logger, "encrypt OAuth client secret", err)
				return
			}
		}
		if _, err := tx.ExecContext(r.Context(), `
			UPDATE credentials SET oauth_client_id = ?, oauth_client_secret_enc = ?,
				oauth_auth_url = ?, oauth_token_url = ?, oauth_scopes = ?
			WHERE id = ?`,
			req.OAuthClientID, encClientSecret,
			req.OAuthAuthURL, req.OAuthTokenURL, req.OAuthScopes,
			credID); err != nil {
			tx.Rollback()
			replyInternalError(w, h.logger, "store OAuth fields", err)
			return
		}
	}

	if err := h.setCrewIDs(r.Context(), tx, credID, crewIDs); err != nil {
		tx.Rollback()
		replyInternalError(w, h.logger, "set credential crews", err)
		return
	}

	// The login's parts, in the same transaction as the row: a login with
	// its refresh token missing is a login that expires in ten days with no
	// way back, so it is all or nothing.
	if login != nil {
		if err := storeProviderLoginParts(r.Context(), tx, credID, *login, now); err != nil {
			tx.Rollback()
			replyInternalError(w, h.logger, "store provider login parts", err)
			return
		}
	}

	// Stamp the timeline so the detail-sheet Audit tab shows when the
	// credential first appeared. INSIDE the create tx (audit
	// reliability): a credential must not materialize without its
	// CREATED event — if the audit insert fails, the whole create
	// rolls back instead of silently dropping the compliance row.
	if recErr := RecordCredentialEventTx(r.Context(), tx, credID, AuditEventCreated, "", clientIP(r),
		map[string]any{"created_by": user.ID, "provider": req.Provider, "type": req.Type}); recErr != nil {
		tx.Rollback()
		h.logger.Error("record CREATED audit event", "error", recErr, "credential_id", credID)
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit credential", err)
		return
	}

	respCrewIDs := crewIDs
	if respCrewIDs == nil {
		respCrewIDs = []string{}
	}
	respTags := normaliseTags(req.Tags)
	if respTags == nil {
		respTags = []string{}
	}

	// v98 attribution echoes back to the caller so the UI can render
	// the "Crewship-managed" badge immediately after create. Pre-fix
	// the response builder dropped these three fields, so the UI saw
	// a normal credential with null provenance until the next list
	// refresh — at which point the SELECT picked them up from the
	// row that had been carrying them all along.
	// Name, kind and reach — never the value, and never anything derived from
	// it. This row is read by every MANAGER in the workspace; the secret is
	// read by a much shorter list.
	auditFromRequest(r, h.db, "credential.create", "CREDENTIAL", credID, map[string]interface{}{
		"name": req.Name, "type": req.Type, "scope": req.Scope,
	})

	// The login object rides on the create response too, so the wizard can
	// show plan / owner / delivery without a second round-trip.
	var loginResp *loginView
	if isLoginRow(req.Type, req.Provider) {
		if lv, _, err := loadLoginView(r.Context(), h.db, h.logger, credID); err == nil {
			loginResp = lv
		} else {
			h.logger.Warn("credential create: load login view", "credential_id", credID, "error", err)
		}
	}

	actorTypeResp := &actorType
	created := []credentialResponse{{
		Login:                 loginResp,
		ID:                    credID,
		Name:                  req.Name,
		Description:           req.Description,
		Type:                  req.Type,
		Provider:              req.Provider,
		Status:                credStatus,
		Scope:                 req.Scope,
		CrewID:                legacyCrewID,
		CrewIDs:               respCrewIDs,
		Tags:                  respTags,
		AccountLabel:          req.AccountLabel,
		AccountEmail:          req.AccountEmail,
		Username:              req.Username,
		LastUsedIPs:           []string{},
		CreatedAt:             now,
		UpdatedAt:             now,
		AgentNames:            []string{},
		AgentIDs:              []string{},
		CreatedByActorType:    actorTypeResp,
		CreatedByActorID:      actorID,
		ProvisionedForService: provisionedForService,
		SecurityLevel:         secLevel,
		SecurityLevelLabel:    keeper.SecurityLevel(secLevel).Label(),
		FolderID:              respFolder(folderArg),
	}}
	// The create response carries the delivery mode like GET does, so the
	// form can show "protected / exception / refused" without a refetch.
	h.attachDeliveryModes(r.Context(), created)
	writeJSON(w, http.StatusCreated, created[0])
}

func respFolder(v any) *string {
	if s, ok := v.(string); ok {
		return &s
	}
	return nil
}

// Get returns a single credential by ID (without the secret value).
// GET /api/v1/credentials/{credentialId}

// validateCredentialUpdate is the Update handler's merged-payload
// validation: overlay patch fields onto current row state, then enforce
// the closed enum + per-type invariants the Create path checks (shared
// via validateCredentialType / credentialValueShapeError). Without
// this, a PATCH can drop a credential into an inconsistent state — set
// type=USERPASS without a username, change type to SSH_KEY while the
// stored value is a raw API key, paste a public key over an existing
// SSH_KEY's value, etc. — that the resolver then trips over at
// agent-run time. Create blocks all of these; Update used to silently
// accept them.
//
// JSON-shape gating: type/username/value must be either absent or
// a string (or null, where the column is nullable). A naked
// `v.(string)` assertion with `ok` silently treats a non-string
// like the field is missing, but the downstream `for jsonKey, col`
// loop still calls `ub.Set(col, val)` with the raw `any`, writing
// e.g. a numeric `{"type": 123}` straight into the TEXT column
// as "123" — past the closed-enum check, past any sane downstream
// resolver behaviour. Fail closed up-front instead.
//
// Returns "" when the merged payload is valid, otherwise the
// end-user-readable message for the 400 response body.
func validateCredentialUpdate(body map[string]interface{}, currentType string, currentUsername sql.NullString, currentProvider string) string {
	mergedType := currentType
	if v, ok := body["type"]; ok {
		s, isStr := v.(string)
		if !isStr {
			return "type must be a string"
		}
		mergedType = s
	}
	if msg := validateCredentialType(mergedType); msg != "" {
		return msg
	}

	// `provider` is itself patchable (it is in the `allowed` map at the call
	// site), so the endpoint rules below must be judged against the MERGED
	// provider. Validating against the stored one would let a single PATCH
	// switch a credential to an endpoint-backed provider and replace its value
	// in the same request, with neither half ever seeing the endpoint gate.
	mergedProvider := currentProvider
	if v, ok := body["provider"]; ok {
		switch s := v.(type) {
		case string:
			mergedProvider = s
		case nil:
			mergedProvider = ""
		default:
			return "provider must be a string"
		}
	}

	if mergedProvider == "AWS_BEDROCK" && mergedType != CredTypeProviderLogin {
		return "Bedrock model accounts must remain PROVIDER_LOGIN credentials"
	}
	// Per-type field rules. Skip value-shape checks for SSH_KEY and
	// CERTIFICATE when the patch doesn't touch `value` — we trust the
	// stored encrypted blob was PEM-shaped when it was written by
	// Create. Only the cases where the patch could newly violate the
	// invariant need to fail closed here.
	valueSent := false
	valueStr := ""
	if v, ok := body["value"]; ok {
		s, isStr := v.(string)
		if !isStr {
			return "value must be a string"
		}
		if s != "" {
			valueSent = true
			valueStr = s
		}
	}
	// Per-value size cap (mirrors validateCredentialPayload on Create).
	if valueSent && len(valueStr) > maxCredentialValueLen {
		return credentialValueTooLongMsg
	}
	typeChanged := mergedType != currentType

	switch mergedType {
	case CredTypeUserPass:
		// USERPASS must always end up with a non-empty username.
		// Effective username = patch username if sent, else current.
		// null clears it (rejected below); non-string is a malformed
		// request (rejected up-front, like type/value above).
		effectiveUsername := currentUsername.String
		if v, ok := body["username"]; ok {
			switch s := v.(type) {
			case string:
				effectiveUsername = s
			case nil:
				effectiveUsername = ""
			default:
				return "username must be a string"
			}
		}
		if strings.TrimSpace(effectiveUsername) == "" {
			return "username is required for USERPASS credentials"
		}

	case CredTypeSSHKey, CredTypeCertificate:
		// Changing TO SSH_KEY/CERTIFICATE requires a new value — we
		// can't validate the existing encrypted blob's shape without
		// decrypting it in the hot path, and the existing value almost
		// certainly isn't PEM-shaped if the row was previously
		// API_KEY/SECRET/etc.
		if typeChanged && !valueSent {
			return "changing type to " + mergedType + " requires a new value"
		}
		if valueSent {
			if msg := credentialValueShapeError(mergedType, valueStr); msg != "" {
				return msg
			}
		}
	}

	// Endpoint-backed credentials: the value is a base URL (or a
	// {baseURL,apiKey,headers} object), and it is dialled by the sidecar at run
	// time. Create runs it through validateEndpointURL; Update did not, for
	// EITHER shape. That let a PATCH replace a validated endpoint with
	// http://169.254.169.254/v1 — the cloud metadata service — without the value
	// ever meeting the gate its own Create path enforces.
	//
	// Checked last so a type/provider change that is itself invalid is reported
	// first, and only when a value is actually being written: a PATCH that
	// touches only the name must not be failed by a stored value it is not
	// changing.
	if valueSent && mergedProvider == "AWS_BEDROCK" {
		if _, _, _, err := providerEndpointFromValue(mergedProvider, valueStr); err != nil {
			return err.Error()
		}
	} else if valueSent && (mergedType == CredTypeEndpointURL || providerNeedsEndpointValue(mergedProvider)) {
		if msg := validateEndpointURLForWrite(valueStr); msg != "" {
			return msg
		}
	}

	// Crossing the endpoint boundary WITHOUT sending a value is the case the
	// gate above cannot reach, and it is not a no-op — it re-interprets bytes
	// that are already stored, in both directions:
	//
	//   bare key → OPENAI_COMPAT: the stored value is a token, not a
	//   {baseURL,…} object, so providerEndpointFromValue fails at delivery and
	//   all three loaders `continue` past it. The operator sees a saved
	//   credential that never reaches an agent and a server-side log they
	//   cannot read.
	//
	//   OPENAI_COMPAT → bare key: worse. The stored value IS the object, and
	//   nothing splits it any more, so the whole blob — base URL, custom
	//   headers and key — travels upstream in an Authorization header. That is
	//   the exact leak the delivery-time split exists to prevent, re-opened
	//   through a field the operator thinks of as a label.
	//
	// Refuse, and say which field to send. Guessing a conversion here would be
	// inventing a value the operator did not write.
	// Judged on the pair (type, provider), not the provider alone. TYPE crosses
	// the same boundary: ENDPOINT_URL and an endpoint-backed API_KEY both store
	// the object, every other type stores an opaque value. A PATCH of
	// ENDPOINT_URL → API_KEY with the provider left alone therefore turns the
	// stored {baseURL,apiKey,headers} into "an opaque API key" without touching
	// the provider at all — and the earlier version of this guard, which asked
	// only about the provider, let it through.
	if storesEndpointObject(currentType, currentProvider) != storesEndpointObject(mergedType, mergedProvider) && !valueSent {
		return "this change re-interprets the stored value (an endpoint-backed credential holds a {baseURL, apiKey, headers} object; every other kind holds an opaque value), so `value` must be sent in the same request"
	}
	return ""
}

// storesEndpointObject reports whether a credential of this (type, provider)
// pair holds the endpoint object rather than an opaque value. Both coordinates
// matter and either one alone is a hole: ENDPOINT_URL stores the object whatever
// its provider, and an API_KEY stores it when the provider's upstream comes from
// the credential.
func storesEndpointObject(credType, provider string) bool {
	return credType == CredTypeEndpointURL || providerNeedsEndpointValue(provider)
}

func (h *CredentialHandler) Update(w http.ResponseWriter, r *http.Request) {
	credID := r.PathValue("credentialId")
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())

	if !canRole(role, "update") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	// Load current type+username up front so the merged-payload
	// validation below sees the persisted state, not just the patch.
	// Doubles as the existence + workspace-scoping check that
	// credentialExists used to do — single round-trip, same gate.
	var currentType, currentProvider string
	var currentUsername, currentFolder sql.NullString
	var currentLevel int
	err := h.db.QueryRowContext(r.Context(),
		`SELECT type, username, COALESCE(provider, ''), folder_id, COALESCE(security_level, 1) FROM credentials
		 WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		credID, workspaceID).Scan(&currentType, &currentUsername, &currentProvider, &currentFolder, &currentLevel)
	if err != nil {
		if err == sql.ErrNoRows {
			replyError(w, http.StatusNotFound, "Credential not found")
			return
		}
		replyInternalError(w, h.logger, "load credential for update", err)
		return
	}

	var body map[string]interface{}
	if err := readJSON(r, &body); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	expected, err := takeCredentialExpected(body)
	if err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Canonicalise before validating, for the same reason Create does: the
	// endpoint gate below is keyed by the route table's canonical name, and it
	// has to judge the value the row will actually end up holding.
	if v, ok := body["provider"]; ok {
		if s, isStr := v.(string); isStr {
			body["provider"] = credprovider.Canonical(s)
		}
	}

	// Merged-payload validation — see validateCredentialUpdate.
	nextType, nextProvider := currentType, currentProvider
	if v, ok := body["type"].(string); ok {
		nextType = v
	}
	if v, ok := body["provider"].(string); ok {
		nextProvider = v
	}
	if !canRole(role, "manage") && (isLoginRow(currentType, currentProvider) || isLoginRow(nextType, nextProvider)) {
		replyError(w, http.StatusForbidden, "Provider accounts require OWNER or ADMIN")
		return
	}
	if msg := validateCredentialUpdate(body, currentType, currentUsername, currentProvider); msg != "" {
		replyError(w, http.StatusBadRequest, msg)
		return
	}
	if msg := credentialTagsProblem(credentialTagsIn(body["tags"])); msg != "" {
		replyError(w, http.StatusBadRequest, msg)
		return
	}

	// Note: "status" is intentionally excluded to prevent users from
	// re-activating revoked/expired credentials. Status changes are
	// managed by the credential monitor and OAuth refresh worker.
	allowed := map[string]string{
		"name": "name", "description": "description", "type": "type",
		"provider": "provider", "scope": "scope",
		"crew_id": "crew_id", "account_label": "account_label",
		"account_email": "account_email", "token_expires_at": "token_expires_at",
		"security_level": "security_level", "username": "username",
	}

	// Parse crew_ids if provided — will be written to junction table
	var updateCrewIDs bool
	var crewIDs []string
	if raw, ok := body["crew_ids"]; ok {
		updateCrewIDs = true
		if arr, ok := raw.([]interface{}); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok && s != "" {
					crewIDs = append(crewIDs, s)
				}
			}
		}
		// Validate all crew IDs
		for _, cid := range crewIDs {
			ok, err := crewExists(r.Context(), h.db, cid, workspaceID)
			if err != nil {
				replyInternalError(w, h.logger, "crew exists check", err)
				return
			}
			if !ok {
				replyError(w, http.StatusBadRequest, fmt.Sprintf("Invalid crew_id: %s", cid))
				return
			}
		}
		// Auto-update scope and legacy crew_id
		if len(crewIDs) > 0 {
			body["scope"] = "CREW"
			body["crew_id"] = crewIDs[0]
		} else {
			body["scope"] = "WORKSPACE"
			body["crew_id"] = nil
		}
		delete(body, "crew_ids")
	} else if crewIDVal, ok := body["crew_id"]; ok {
		// Legacy single-crew patch path. Mirror the new shape-loop's
		// strictness so a non-string crew_id fails closed here rather
		// than silently being caught by the downstream loop — keeps
		// behaviour stable if a future refactor moves the loop and
		// makes the failure mode discoverable from the right call site.
		crewIDStr, isString := crewIDVal.(string)
		if crewIDVal != nil && !isString {
			replyError(w, http.StatusBadRequest, "crew_id must be a string")
			return
		}
		if crewIDStr != "" {
			crewFound, err := crewExists(r.Context(), h.db, crewIDStr, workspaceID)
			if err != nil {
				replyInternalError(w, h.logger, "crew exists check", err)
				return
			}
			if !crewFound {
				replyError(w, http.StatusBadRequest, "Invalid crew_id")
				return
			}
		}
		// The junction table is the grant source used by both agents and
		// routines. A legacy PATCH must update it atomically too, including
		// clearing all grants when crew_id is null or empty.
		updateCrewIDs = true
		if crewIDStr != "" {
			crewIDs = []string{crewIDStr}
			body["scope"] = "CREW"
		} else {
			body["crew_id"] = nil
			body["scope"] = "WORKSPACE"
		}
	}

	ub := newUpdate()
	// valueRotated flips when this PATCH actually replaces the encrypted
	// secret — drives the post-commit audit ROTATE event so silent
	// in-place rewrites (the Vercel-style inline Save value flow) still
	// land on the timeline.
	valueRotated := false

	// A provider re-login replaces its parsed parts atomically, keeping the
	// credential identity and every existing assignment. Never store a whole
	// auth.json as an access token or leave its old refresh token behind.
	var replacementLogin *providerlogin.Login
	if currentType == CredTypeProviderLogin {
		if value, ok := body["value"].(string); ok && value != "" {
			if nextType != currentType || nextProvider != currentProvider {
				replyError(w, http.StatusBadRequest, "re-login must keep the existing provider and type")
				return
			}
			mode, _ := body["mode"].(string)
			l, splitErr := providerlogin.Split(currentProvider, mode, value)
			if splitErr != nil {
				replyError(w, http.StatusBadRequest, splitErr.Error())
				return
			}
			replacementLogin = &l
			body["value"] = l.AccessToken
			if l.ExpiresAt.IsZero() {
				body["token_expires_at"] = nil
			} else {
				body["token_expires_at"] = l.ExpiresAt.UTC().Format(time.RFC3339)
			}
		}
	}

	// Handle value separately (needs encryption)
	if val, ok := body["value"]; ok {
		if s, ok := val.(string); ok && s != "" {
			encrypted, encOK := encryptOrError(w, h.logger, "encrypt credential value", s)
			if !encOK {
				return
			}
			ub.Set("encrypted_value", encrypted)
			// Reset status when value changes so monitor re-validates
			ub.Set("status", "ACTIVE")
			ub.SetNull("last_error")
			valueRotated = true
		}
	}

	// Tags: accept either a JSON array or null. Empty/missing arrays
	// clear the column so the row goes back to NULL rather than "[]".
	if raw, ok := body["tags"]; ok {
		if encoded, ok := encodeTagsJSON(credentialTagsIn(raw)); ok {
			ub.Set("tags", encoded)
		} else {
			ub.SetNull("tags")
		}
	}

	// security_level is the only typed scalar in `allowed`; mirror the
	// Create path's 1..3 validation so a PATCH can't smuggle a string
	// into the INTEGER column (SQLite stores by storage class but won't
	// reject the type mismatch).
	if raw, ok := body["security_level"]; ok {
		var n int
		switch v := raw.(type) {
		case float64:
			n = int(v)
		case int:
			n = v
		default:
			replyError(w, http.StatusBadRequest, securityLevelHint)
			return
		}
		if !keeper.SecurityLevel(n).Valid() {
			replyError(w, http.StatusBadRequest, securityLevelHint)
			return
		}
		body["security_level"] = n
	}

	// Vault folder move. Moving into or out of a folder that carries a reveal
	// policy or tier floor changes who may reveal the value, so it needs the
	// manage tier; the target folder's tier floor must hold for the level the
	// row ends up with, so a move cannot park a low-tier secret in a strict
	// folder: a move without a tier lifts it to the floor, a tier named below
	// the floor is refused.
	movedFrom, movedTo := "", ""
	folderChanged := false
	if raw, ok := body["folder_id"]; ok {
		target := ""
		switch v := raw.(type) {
		case nil:
		case string:
			target = v
		default:
			replyError(w, http.StatusBadRequest, "folder_id must be a string or null")
			return
		}
		movedFrom = currentFolder.String
		movedTo = target
		folderChanged = movedFrom != movedTo
		delete(body, "folder_id")
	}
	if folderChanged || (currentFolder.Valid && body["security_level"] != nil) {
		effective := currentFolder.String
		if folderChanged {
			effective = movedTo
			for _, id := range []string{movedFrom, movedTo} {
				if id == "" {
					continue
				}
				fp, err := loadFolderPolicy(r.Context(), h.db, workspaceID, id)
				if err != nil {
					replyInternalError(w, h.logger, "load credential folder", err)
					return
				}
				if id == movedTo && fp == nil {
					replyError(w, http.StatusBadRequest, "Invalid folder_id")
					return
				}
				if fp.restricted() && !canRole(role, "manage") {
					replyError(w, http.StatusForbidden, msgFolderPolicyNeedsManage)
					return
				}
			}
		}
		if effective != "" {
			fp, err := loadFolderPolicy(r.Context(), h.db, workspaceID, effective)
			if err != nil {
				replyInternalError(w, h.logger, "load credential folder", err)
				return
			}
			level := currentLevel
			named := false
			if n, ok := body["security_level"].(int); ok {
				level, named = n, true
			}
			if fp != nil && level < fp.minLevel {
				// Filing a secret into a stricter folder applies the folder's
				// floor (#3706), the same as creating it there without a tier.
				// A tier the caller names below the floor is still refused.
				if named || !folderChanged {
					replyError(w, http.StatusBadRequest, fmt.Sprintf("This folder requires Keeper tier L%d or higher", fp.minLevel))
					return
				}
				body["security_level"] = fp.minLevel
			}
		}
		if folderChanged {
			if movedTo == "" {
				ub.SetNull("folder_id")
			} else {
				ub.Set("folder_id", movedTo)
			}
		}
	}

	// JSON-shape gate for the generic allowed map. type/value/username
	// already got their explicit assertions above; this loop catches
	// the rest (provider/scope/crew_id/account_label/account_email/
	// token_expires_at) — without it, `{"provider": 123}` would
	// silently land "123" in the TEXT column. security_level is
	// numeric by design and has its own validator earlier; null is
	// accepted because it nulls the column (legitimate operation for
	// the *nullable string fields).
	for jsonKey, col := range allowed {
		val, ok := body[jsonKey]
		if !ok {
			continue
		}
		switch jsonKey {
		case "security_level":
			// Already normalised to an int above.
		case "type", "username":
			// Already typed above; the merged-validation block ran on
			// the same body and rejected non-strings before we got here.
		default:
			// Remaining keys are all string-or-null TEXT columns.
			switch val.(type) {
			case string, nil:
				// OK.
			default:
				replyError(w, http.StatusBadRequest, jsonKey+" must be a string")
				return
			}
		}
		ub.Set(col, val)
	}

	if ub.Empty() && !updateCrewIDs && !folderChanged {
		replyError(w, http.StatusBadRequest, "No fields to update")
		return
	}
	var writtenCrews *[]string
	if updateCrewIDs {
		writtenCrews = &crewIDs
	}
	expectedWrites, err := expected.writes(body, writtenCrews)
	if err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin tx (update credential)", err)
		return
	}
	if !canRole(role, "manage") && !h.allowGovernanceCredentialWrite(w, r, tx, credID) {
		tx.Rollback()
		return
	}
	if len(expected) > 0 {
		current, err := expected.changedElsewhere(r.Context(), tx, credID, workspaceID, role, UserFromContext(r.Context()), expectedWrites)
		if err != nil || len(current) > 0 {
			tx.Rollback()
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			replyError(w, http.StatusNotFound, "Credential not found")
			return
		case err != nil:
			replyInternalError(w, h.logger, "compare credential with expected", err)
			return
		case len(current) > 0:
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":   "This secret was changed elsewhere. Nothing was saved.",
				"code":    "changed_elsewhere",
				"current": current,
			})
			return
		}
	}

	access, permitted, err := h.planCredentialAccessChange(r, tx, credID, body, updateCrewIDs, crewIDs)
	if err != nil {
		tx.Rollback()
		replyInternalError(w, h.logger, "load credential access", err)
		return
	}
	if !permitted {
		tx.Rollback()
		replyError(w, http.StatusForbidden, msgAccessChangeNeedsManage)
		return
	}

	if !ub.Empty() {
		query, args := ub.Build("credentials", "id = ? AND workspace_id = ?", credID, workspaceID)
		if _, err := tx.ExecContext(r.Context(), query, args...); err != nil {
			tx.Rollback()
			replyInternalError(w, h.logger, "update credential", err)
			return
		}
	}

	if replacementLogin != nil {
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM credential_fields WHERE credential_id = ? AND key IN ('refresh_token','id_token','account_id','plan','expires_at','mode','scope')`, credID); err != nil {
			tx.Rollback()
			replyInternalError(w, h.logger, "replace provider login parts", err)
			return
		}
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM provider_login_refresh WHERE credential_id = ?`, credID); err != nil {
			tx.Rollback()
			replyInternalError(w, h.logger, "reset provider login refresh", err)
			return
		}
		if err := storeProviderLoginParts(r.Context(), tx, credID, *replacementLogin, time.Now().UTC().Format(time.RFC3339)); err != nil {
			tx.Rollback()
			replyInternalError(w, h.logger, "store replacement provider login", err)
			return
		}
	}

	if updateCrewIDs {
		if err := h.setCrewIDs(r.Context(), tx, credID, crewIDs); err != nil {
			tx.Rollback()
			replyInternalError(w, h.logger, "update credential crews", err)
			return
		}
	}
	// A crew account rule exists only while the account may serve that crew.
	if err := pruneBedrockCrewRules(r.Context(), tx, credID); err != nil {
		tx.Rollback()
		replyInternalError(w, h.logger, "prune Bedrock crew account rules", err)
		return
	}

	if len(access) > 0 {
		access["action"] = "updated"
		if u := UserFromContext(r.Context()); u != nil {
			access["changed_by"] = u.ID
		}
		if recErr := RecordCredentialEventTx(r.Context(), tx, credID, AuditEventAccessChanged, "", clientIP(r), access); recErr != nil {
			tx.Rollback()
			replyInternalError(w, h.logger, "record credential access change", recErr)
			return
		}
	}

	// Inline value rewrite (Vercel-parity quick rotation) is logically
	// a rotation — no grace overlap, but the timeline must still see
	// it. INSIDE the tx (audit reliability): the value swap and its
	// ROTATE event commit or roll back together, so the timeline can
	// never miss a rotation that actually happened.
	if folderChanged {
		if recErr := RecordCredentialEventTx(r.Context(), tx, credID, AuditEventMoved, "", clientIP(r),
			map[string]any{"from_folder_id": movedFrom, "to_folder_id": movedTo}); recErr != nil {
			tx.Rollback()
			h.logger.Error("record MOVED audit event", "error", recErr, "credential_id", credID)
			replyError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
	}

	if valueRotated {
		var rotatedBy string
		if u := UserFromContext(r.Context()); u != nil {
			rotatedBy = u.ID
		}
		if recErr := RecordCredentialEventTx(r.Context(), tx, credID, AuditEventRotate, "", clientIP(r),
			map[string]any{"mode": "inline", "rotated_by": rotatedBy}); recErr != nil {
			tx.Rollback()
			h.logger.Error("record inline-rotate audit event", "error", recErr, "credential_id", credID)
			replyError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
	}

	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit credential update", err)
		return
	}

	h.Get(w, r)
}

// Delete removes a credential and all its agent assignments.
// DELETE /api/v1/credentials/{credentialId}
