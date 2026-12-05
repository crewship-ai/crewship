// Package creddelivery is the single decision point for handing a credential
// secret (or any secret part of it) to a consumer.
//
// Every path that decrypts or forwards a credential value must call Decide
// BEFORE decrypting. The decision depends only on metadata that is readable
// without the key: type, provider, sensitivity, handle_only, the part being
// delivered, the consumer, the purpose, and whether an admin approved a
// plaintext exception.
//
// Modes (what an admin sees per credential and per crew):
//   - ModeProtected: the value stays in the sidecar (LLM proxy or MCP gateway);
//     the agent gets a placeholder or a sidecar URL.
//   - ModeException: the value reaches the agent's process in plaintext, either
//     because an admin explicitly approved it (with a reason) or because it is a
//     provider login that has no protected path yet (system exception).
//   - ModeRefused: no protected path exists and no exception applies; the run
//     must fail before decryption, naming the credential.
//
// Sensitivity SEALED means "no human ever sees the value". For agent delivery
// a SEALED credential may only go to the sidecar; the single exception is a
// provider login (subscription refresh material), which is delivered as a
// system exception until a protected path exists.
package creddelivery

// Consumer identifies who receives the decrypted value.
type Consumer string

const (
	ConsumerSidecarProxy Consumer = "sidecar_proxy" // LLM reverse/forward proxy in the sidecar
	ConsumerMCPGateway   Consumer = "mcp_gateway"   // sidecar MCP gateway (upstream auth)
	ConsumerAgentEnv     Consumer = "agent_env"     // env var of the agent container/process
	ConsumerAgentFile    Consumer = "agent_file"    // file readable by the agent (.mcp.json, /secrets, config)
	ConsumerStdioMCP     Consumer = "stdio_mcp"     // env of a stdio MCP server started in the agent container
	ConsumerKeeper       Consumer = "keeper"        // /keeper/execute single-command injection
	ConsumerHumanReveal  Consumer = "human_reveal"  // a person viewing the value in UI/API
	ConsumerCrewService  Consumer = "crew_service"  // crew service container env
	ConsumerPipeline     Consumer = "pipeline"      // pipeline / routine step
	ConsumerChat         Consumer = "chat"          // chat bridge / channel integration
	ConsumerOAuthRefresh Consumer = "oauth_refresh" // server-side OAuth refresh, value never leaves crewshipd
	ConsumerServer       Consumer = "server"        // other server-side use that never leaves crewshipd
)

// Part identifies which secret part of a credential is delivered.
type Part string

const (
	PartValue        Part = "value"         // credentials.encrypted_value
	PartRefreshToken Part = "refresh_token" // OAuth / provider-login refresh material
	PartField        Part = "field"         // one credential_fields.encrypted_value
	PartHeaders      Part = "headers"       // credential-supplied auth headers
)

// Mode is the admin-visible delivery mode.
type Mode string

const (
	ModeProtected Mode = "PROTECTED"
	ModeException Mode = "EXCEPTION"
	ModeRefused   Mode = "REFUSED"
)

// Sensitivity values mirror credentials.sensitivity (see internal/api).
const (
	SensitivitySealed = "SEALED"
)

// Input is everything Decide may look at. All fields are readable without the
// encryption key.
type Input struct {
	CredentialID string
	Type         string // credentials.type (API_KEY, SECRET, OAUTH2, PROVIDER_LOGIN, ...)
	Provider     string // canonical provider (credprovider.Canonical)
	Sensitivity  string // credentials.sensitivity
	HandleOnly   bool   // credentials.handle_only
	Part         Part
	Consumer     Consumer
	Purpose      string // free-form: "agent_run", "delegation", "routine", "reveal", ...
	// ExceptionApproved is true when an admin approved plaintext delivery to
	// the agent for this credential (credentials.agent_delivery = 'exception').
	ExceptionApproved bool
}

// Decision is the result of Decide.
type Decision struct {
	Allow  bool   // the value may be decrypted and handed to the consumer
	Mode   Mode   // admin-visible mode for this delivery
	Reason string // stable machine-readable reason, also used in audit
}

// Reasons (stable strings, used in audit and API).
const (
	ReasonSidecar          = "sidecar"
	ReasonServerSide       = "server_side"
	ReasonSealedNoHuman    = "sealed_no_human"
	ReasonSealedAgent      = "sealed_agent_plaintext"
	ReasonProviderLogin    = "provider_login_system_exception"
	ReasonHandleOnly       = "handle_only"
	ReasonAdminException   = "admin_exception"
	ReasonNoProtectedPath  = "no_protected_path"
	ReasonUnknownConsumer  = "unknown_consumer"
	ReasonHumanAllowed     = "human_allowed"
	ReasonKeeperHandleOnly = "keeper_handle"
	// ReasonRefreshMaterial: refresh material (a provider login's or an OAuth
	// credential's refresh token, an OAuth client secret) may only be used by
	// the server-side refresh, the server or the MCP gateway that holds the
	// refresh; it never reaches the agent, the sidecar LLM proxy or a person.
	ReasonRefreshMaterial = "refresh_material"
)

// Enforced reports whether a refusal must be enforced regardless of the
// delivery-v2 rollout flag. SEALED and handle_only refusals are always
// enforced; every other refusal is a warning (log + audit) while the flag is
// off. Allowed decisions are never "enforced".
func (d Decision) Enforced(deliveryV2 bool) bool {
	if d.Allow {
		return false
	}
	switch d.Reason {
	case ReasonSealedNoHuman, ReasonSealedAgent, ReasonHandleOnly:
		return true
	}
	return deliveryV2
}

// Decide returns whether the given secret part may be delivered to the
// consumer, and in which mode. It must be called before decryption.
//
// Compatibility: while the delivery-v2 flag is off, callers may treat a
// ModeRefused decision for non-SEALED, non-handle_only credentials as a
// warning (log + audit) instead of failing the run. SEALED and handle_only
// refusals are always enforced.
//
// Rules, in order:
//   - Refresh material (PartRefreshToken) goes only to server-side refresh
//     and the MCP gateway; everywhere else it is refused.
//   - Sidecar proxy / MCP gateway are Protected; server-side use is Protected.
//   - Human reveal: never SEALED.
//   - Keeper: handle-only use, never a SEALED credential of any type.
//   - Agent-side consumers: handle_only is refused; a subscription login
//     (PROVIDER_LOGIN, AI_CLI_TOKEN) to agent env/file is the system
//     exception regardless of sensitivity; other SEALED credentials are
//     refused; otherwise only an admin-approved exception is delivered.
func Decide(in Input) Decision {
	sealed := in.Sensitivity == SensitivitySealed
	if in.Part == PartRefreshToken {
		switch in.Consumer {
		case ConsumerOAuthRefresh, ConsumerServer:
			return Decision{Allow: true, Mode: ModeProtected, Reason: ReasonServerSide}
		case ConsumerMCPGateway:
			return Decision{Allow: true, Mode: ModeProtected, Reason: ReasonSidecar}
		}
		if sealed {
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonSealedAgent}
		}
		return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonRefreshMaterial}
	}
	switch in.Consumer {
	case ConsumerSidecarProxy, ConsumerMCPGateway:
		return Decision{Allow: true, Mode: ModeProtected, Reason: ReasonSidecar}
	case ConsumerOAuthRefresh, ConsumerServer:
		return Decision{Allow: true, Mode: ModeProtected, Reason: ReasonServerSide}
	case ConsumerHumanReveal:
		if sealed {
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonSealedNoHuman}
		}
		return Decision{Allow: true, Mode: ModeException, Reason: ReasonHumanAllowed}
	case ConsumerKeeper:
		// Keeper runs the command in the agent's container: a SEALED value of
		// any type, a subscription login included, never goes there.
		if sealed {
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonSealedAgent}
		}
		return Decision{Allow: true, Mode: ModeException, Reason: ReasonKeeperHandleOnly}
	case ConsumerAgentEnv, ConsumerAgentFile, ConsumerStdioMCP, ConsumerCrewService, ConsumerPipeline, ConsumerChat:
		if in.HandleOnly {
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonHandleOnly}
		}
		// A subscription login (Claude/Codex/... CLI token or provider login)
		// is the system exception for the CLI that runs in the agent's
		// environment or files, sealed or not: refusing the unsealed one
		// while allowing the sealed one would favour the less protected
		// credential. Its refresh material is decided above and never goes.
		if isSubscriptionLogin(in.Type) && (in.Consumer == ConsumerAgentEnv || in.Consumer == ConsumerAgentFile) {
			return Decision{Allow: true, Mode: ModeException, Reason: ReasonProviderLogin}
		}
		if sealed {
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonSealedAgent}
		}
		if in.ExceptionApproved {
			return Decision{Allow: true, Mode: ModeException, Reason: ReasonAdminException}
		}
		return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonNoProtectedPath}
	}
	return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonUnknownConsumer}
}

// isSubscriptionLogin reports whether the credential type is a subscription
// login the agent CLI itself consumes (credentials.type PROVIDER_LOGIN or
// AI_CLI_TOKEN).
func isSubscriptionLogin(credType string) bool {
	return credType == "PROVIDER_LOGIN" || credType == "AI_CLI_TOKEN"
}
