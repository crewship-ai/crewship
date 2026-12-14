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
//     provider login that has no protected path yet (system exception). A
//     Claude subscription setup-token is not a system exception (owner decision
//     D6): it is a long-lived token, so it needs an admin exception.
//   - ModeRefused: no protected path exists and no exception applies; the run
//     must fail before decryption, naming the credential.
//
// Sensitivity SEALED means "no human ever sees the value". For agent delivery
// a SEALED credential may only go to the sidecar; the single exception is a
// Codex or Gemini subscription login (a short-lived access token in the CLI's
// login file, the refresh token replaced by a placeholder), which is delivered
// as a system exception until a protected path exists. A SEALED Claude
// setup-token is never delivered to the agent (D6).
package creddelivery

import "strings"

// OpenCodeAuthFileRel is the generated provider-key file under the agent HOME.
const OpenCodeAuthFileRel = ".local/share/opencode/auth.json"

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
	// ConsumerOutboundHTTP: crewshipd itself sends the value to a host a
	// routine names (an http step's credential_ref). It leaves crewshipd, to
	// a destination the routine's author chose, so it needs an OWNER/ADMIN
	// approval of that destination (third security review, #5).
	ConsumerOutboundHTTP Consumer = "outbound_http"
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
	// LoginMode is the PROVIDER_LOGIN mode part (credential_fields key
	// "mode", stored in cleartext): "subscription" or "api_key". Empty means
	// the stored default, subscription. Ignored for every other type.
	LoginMode string
	// ExceptionApproved is true when an admin approved plaintext delivery to
	// the agent for this credential (credentials.agent_delivery = 'exception').
	ExceptionApproved bool
	// RoutineStepApproved (ConsumerOutboundHTTP only): an OWNER/ADMIN
	// approved this routine step sending this credential type to its URL.
	RoutineStepApproved bool
	// HostApproved (ConsumerOutboundHTTP only): the credential is bound to
	// approved hosts (credentials.allowed_hosts, set by an OWNER/ADMIN) and
	// they include the request's host.
	HostApproved bool
	// ValueShape is what the stored value looks like, when that changes where
	// the orchestrator puts it (ValueShapeOf). The orchestrator computes it
	// from the value it holds; the API tier reads the cleartext marker stored
	// for the row (credentials.value_shape), so both decide the same way
	// without the API decrypting before Decide.
	ValueShape string
}

// ValueShapeClaudeSetupToken marks a value that is a Claude subscription
// setup-token (`claude setup-token`, sk-ant-oat…) whatever type the row was
// stored as. The orchestrator delivers such a value as CLAUDE_CODE_OAUTH_TOKEN
// (credentialOAuthKind's value-shape arm), so Decide treats it as the
// long-lived token it is (D6), not as the API key its type claims.
const ValueShapeClaudeSetupToken = "claude_setup_token"

// ValueShapeOf classifies a plaintext value. "" means nothing special.
func ValueShapeOf(value string) string {
	if strings.HasPrefix(strings.TrimSpace(value), "sk-ant-oat") {
		return ValueShapeClaudeSetupToken
	}
	return ""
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
	// Claude subscription setup-token (owner decision D6): a long-lived token
	// the agent process receives in CLAUDE_CODE_OAUTH_TOKEN.
	//   - ReasonSealedLongLivedToken: SEALED, never given to the agent, with
	//     delivery_v2 on and off.
	//   - ReasonLongLivedTokenNoException: not SEALED and no admin exception;
	//     refused with delivery_v2 on, a warning with it off.
	//   - ReasonLongLivedTokenException: not SEALED, delivered under an
	//     admin-approved exception.
	ReasonSealedLongLivedToken      = "sealed_long_lived_agent_token"
	ReasonLongLivedTokenNoException = "long_lived_agent_token_no_exception"
	ReasonLongLivedTokenException   = "long_lived_agent_token_exception"
	// Routine http steps (ConsumerOutboundHTTP):
	//   - ReasonApprovedDestination: an OWNER/ADMIN approved the routine step
	//     or bound the credential to the request's host.
	//   - ReasonUnapprovedDestination: neither; refused with delivery_v2 on,
	//     a warning with it off.
	//   - ReasonSealedUnapprovedDestination: a SEALED credential without an
	//     OWNER/ADMIN approval of the routine step (a host binding alone is
	//     not enough); refused whatever the flag.
	ReasonApprovedDestination         = "approved_destination"
	ReasonUnapprovedDestination       = "unapproved_destination"
	ReasonSealedUnapprovedDestination = "sealed_unapproved_destination"
	// ReasonLoginFileOnly: a Codex or Gemini subscription login is the system
	// exception only as the CLI's rendered login file (placeholder refresh
	// token). Anywhere else (an env var, auth.json of another CLI, an MCP
	// reference) its value is the whole login, refresh token included for a
	// legacy row, so it is refused whatever the sensitivity or the flag.
	ReasonLoginFileOnly = "login_file_only"
)

// LongLivedTokenLabel is how the mode view names a Claude setup-token that
// reaches the agent process (owner decision D6).
const LongLivedTokenLabel = "Long-lived token available to the agent process"

// ReasonMessage is a sentence for a person reading a refusal, for the reasons
// whose stable string alone does not say what to do. "" for the others.
func ReasonMessage(reason string) string {
	switch reason {
	case ReasonSealedLongLivedToken:
		return "a sealed long-lived Claude token cannot be given to the agent process"
	case ReasonLongLivedTokenNoException:
		return LongLivedTokenLabel + ": an OWNER or ADMIN must approve an agent delivery exception with a reason"
	}
	return ""
}

// Enforced reports whether a refusal must be enforced regardless of the
// delivery-v2 rollout flag. SEALED and handle_only refusals are always
// enforced; every other refusal is a warning (log + audit) while the flag is
// off. Allowed decisions are never "enforced".
func (d Decision) Enforced(deliveryV2 bool) bool {
	if d.Allow {
		return false
	}
	switch d.Reason {
	case ReasonSealedNoHuman, ReasonSealedAgent, ReasonSealedLongLivedToken, ReasonHandleOnly, ReasonSealedUnapprovedDestination, ReasonLoginFileOnly:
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
//   - Outbound HTTP (routine http steps): only to a destination an OWNER/ADMIN
//     approved, the routine step or (not for SEALED) the credential's hosts.
//   - Human reveal: never SEALED.
//   - Keeper: handle-only use, never a SEALED credential of any type; a
//     non-SEALED Claude setup-token needs an admin exception (D6).
//   - Agent-side consumers: handle_only is refused; a Claude setup-token to
//     agent env/file is refused when SEALED and otherwise needs an admin
//     exception (D6); a Codex or Gemini login (PROVIDER_LOGIN, AI_CLI_TOKEN)
//     to agent env/file is the system exception regardless of sensitivity;
//     other SEALED credentials (any other login part included) are refused;
//     otherwise only an admin-approved exception is delivered.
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
	case ConsumerOutboundHTTP:
		switch {
		case in.RoutineStepApproved, in.HostApproved && !sealed:
			return Decision{Allow: true, Mode: ModeProtected, Reason: ReasonApprovedDestination}
		case sealed:
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonSealedUnapprovedDestination}
		}
		return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonUnapprovedDestination}
	case ConsumerOAuthRefresh, ConsumerServer:
		return Decision{Allow: true, Mode: ModeProtected, Reason: ReasonServerSide}
	case ConsumerHumanReveal:
		if sealed {
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonSealedNoHuman}
		}
		return Decision{Allow: true, Mode: ModeException, Reason: ReasonHumanAllowed}
	case ConsumerKeeper:
		if sealed && isClaudeSetupToken(in) {
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonSealedLongLivedToken}
		}
		// Keeper runs the command in the agent's container: a SEALED value of
		// any type, a subscription login included, never goes there.
		if sealed {
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonSealedAgent}
		}
		// The command's env in the agent container is the agent process's
		// reach: a Claude setup-token there is the long-lived token of D6 and
		// needs an admin exception like on the agent's own env (third security
		// review, #7). Every other non-SEALED credential stays Keeper's
		// handle use, a system exception.
		if isClaudeSetupToken(in) {
			if in.ExceptionApproved {
				return Decision{Allow: true, Mode: ModeException, Reason: ReasonLongLivedTokenException}
			}
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonLongLivedTokenNoException}
		}
		return Decision{Allow: true, Mode: ModeException, Reason: ReasonKeeperHandleOnly}
	case ConsumerAgentEnv, ConsumerAgentFile, ConsumerStdioMCP, ConsumerCrewService, ConsumerPipeline, ConsumerChat:
		if in.HandleOnly {
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonHandleOnly}
		}
		// A Claude setup-token is a long-lived token, not short-lived access
		// material (D6): never when SEALED, otherwise only under an
		// admin-approved exception, like any other plaintext credential.
		agentSide := in.Consumer == ConsumerAgentEnv || in.Consumer == ConsumerAgentFile
		if agentSide && isClaudeSetupToken(in) {
			switch {
			case sealed:
				return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonSealedLongLivedToken}
			case in.ExceptionApproved:
				return Decision{Allow: true, Mode: ModeException, Reason: ReasonLongLivedTokenException}
			}
			return Decision{Allow: false, Mode: ModeRefused, Reason: ReasonLongLivedTokenNoException}
		}
		// A Codex or Gemini subscription login is the system exception for the
		// CLI login file in the agent's environment or files, sealed or not
		// (M-03): refusing the unsealed one while allowing the sealed one
		// would favour the less protected credential. Its refresh material is
		// decided above and never goes. Every other part of every other login
		// (an Anthropic login's fields, an api_key-mode login) follows the
		// ordinary rules below: SEALED refused, otherwise an admin exception.
		if agentSide && isLoginFileLogin(in) {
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

// isLoginFileLogin reports whether the credential is a Codex (OPENAI) or
// Gemini (GOOGLE) subscription login, the ones the orchestrator renders as the
// CLI's login file with a placeholder refresh token. A PROVIDER_LOGIN in
// api_key mode is a metered key, not a login file.
func isLoginFileLogin(in Input) bool {
	if !isSubscriptionLogin(in.Type) {
		return false
	}
	if in.Type == "PROVIDER_LOGIN" && in.LoginMode == "api_key" {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(in.Provider)) {
	case "OPENAI", "GOOGLE":
		return true
	}
	return false
}

// isClaudeSetupToken reports whether the delivered part is a Claude Code
// subscription setup-token (`claude setup-token`, sk-ant-oat…), the value the
// orchestrator puts into CLAUDE_CODE_OAUTH_TOKEN. It mirrors the
// orchestrator's credentialOAuthKind:
//
//   - PROVIDER_LOGIN with provider ANTHROPIC in subscription mode (an empty
//     mode is the stored default, subscription); in api_key mode the value is
//     a metered key, not a setup-token;
//
//   - AI_CLI_TOKEN of any provider except the Codex (OPENAI) and Gemini
//     (GOOGLE) logins, which are rendered as the CLI's login file.
//
//   - any other type whose value is shaped like a setup-token
//     (ValueShape, security review 3 finding 2): the orchestrator writes it
//     to CLAUDE_CODE_OAUTH_TOKEN exactly like an AI_CLI_TOKEN, so an
//     "API key" holding one is the same long-lived token.
//
// Only the credential's value is the token; its other parts are not.
func isClaudeSetupToken(in Input) bool {
	if in.Part != PartValue && in.Part != "" {
		return false
	}
	provider := strings.ToUpper(strings.TrimSpace(in.Provider))
	switch in.Type {
	case "PROVIDER_LOGIN":
		return provider == "ANTHROPIC" && in.LoginMode != "api_key"
	case "AI_CLI_TOKEN":
		return provider != "OPENAI" && provider != "GOOGLE"
	}
	return in.ValueShape == ValueShapeClaudeSetupToken
}
