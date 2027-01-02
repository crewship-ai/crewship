package orchestrator

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/credpolicy"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// The credential write gate (credentials v2, security review 3).
//
// The API tier decides a credential's consumer from the credential row before
// it decrypts anything. This package then puts the value somewhere: the agent's
// env, a file under /secrets, a CLI login file, OpenCode's auth.json or
// OPENCODE_CONFIG_CONTENT, an MCP config, an MCP ${VAR} reference. Several of
// those writers selected credentials by env-var name or value shape on paths
// that never asked Decide, so a credential the API answered for as
// "sidecar_proxy" could land in the agent env (findings 1-4, 6).
//
// Every write of credential material to the agent side asks
// allowCredentialWrite first, with the consumer that actually receives it.
// The decision is creddelivery.Decide on the credential's full metadata, plus
// two rules only this tier can apply because only it holds the value and knows
// the sink:
//
//   - a Codex or Gemini subscription login goes nowhere but the CLI's rendered
//     login file (placeholder refresh token); every other sink is refused,
//     always (ReasonLoginFileOnly);
//   - a SEALED value goes nowhere on the agent side except that login file,
//     whatever Decide answered (ReasonSealedAgent).
//
// An enforced refusal (Decision.Enforced with the run's delivery_v2 flag)
// withholds the value. ensureSidecar runs every writer once as a dry run with a
// credWriteLog attached (credentialWriteRefusals) and fails the run before
// anything starts when a run-failing sink was refused, naming the credentials;
// unenforced refusals are logged as warnings. The refusals therefore come from
// the writers themselves, not from a second copy of their selection rules that
// can drift from them (the backstop this replaces did exactly that).

// credWriteSink is where on the agent side a credential value is written.
type credWriteSink string

const (
	sinkAgentEnv          credWriteSink = "agent_env"
	sinkMCPEnvReference   credWriteSink = "mcp_env_reference"
	sinkSecretsFile       credWriteSink = "secrets_file"
	sinkLoginFile         credWriteSink = "login_file"
	sinkOpenCodeAuth      credWriteSink = "opencode_auth_json"
	sinkOpenCodeConfig    credWriteSink = "opencode_config_content"
	sinkMCPConfig         credWriteSink = "mcp_config"
	sinkMCPOAuthTokenFile credWriteSink = "mcp_oauth_tokens"
)

// failsRun reports whether an enforced refusal at this sink fails the run.
// The MCP sinks withhold and leave the server without the credential (or skip
// it), as they did before the gate; every other sink is the run's own
// credential, and a run without it would only fail later, blaming the key.
func (s credWriteSink) failsRun() bool {
	switch s {
	case sinkMCPEnvReference, sinkMCPConfig, sinkMCPOAuthTokenFile:
		return false
	}
	return true
}

// credWriteEvent is one decision of the write gate. It never carries a value.
type credWriteEvent struct {
	CredentialID string
	EnvVar       string
	Type         string
	Sink         credWriteSink
	Consumer     creddelivery.Consumer
	Decision     creddelivery.Decision
	// Enforced: refused and withheld. A refusal that is not enforced was
	// written (delivery_v2 off) and is a warning.
	Enforced bool
}

// written reports whether the value was written.
func (e credWriteEvent) written() bool { return !e.Enforced }

// credWriteLog collects the gate's decisions for one dry run (or a test).
type credWriteLog struct {
	mu     sync.Mutex
	events []credWriteEvent
}

func (l *credWriteLog) add(e credWriteEvent) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.events = append(l.events, e)
	l.mu.Unlock()
}

func (l *credWriteLog) all() []credWriteEvent {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]credWriteEvent(nil), l.events...)
}

// decideCredentialWrite is the gate's decision for writing cred's value to
// sink, received by consumer. Pure: no logging, no recording.
func decideCredentialWrite(cred Credential, consumer creddelivery.Consumer, sink credWriteSink) creddelivery.Decision {
	loginFile := credentialOAuthKind(cred).fileDelivered()
	if loginFile && sink != sinkLoginFile {
		return creddelivery.Decision{Allow: false, Mode: creddelivery.ModeRefused, Reason: creddelivery.ReasonLoginFileOnly}
	}
	d := creddelivery.Decide(creddelivery.Input{
		CredentialID:      cred.ID,
		Type:              cred.Type,
		Provider:          providerlogin.Canonical(cred.Provider),
		Sensitivity:       cred.Sensitivity,
		HandleOnly:        cred.HandleOnly,
		Part:              creddelivery.PartValue,
		Consumer:          consumer,
		Purpose:           "agent_run",
		LoginMode:         cred.decideLoginMode(),
		ExceptionApproved: cred.AgentDeliveryException,
		ValueShape:        creddelivery.ValueShapeOf(cred.PlainValue),
	})
	if d.Allow && cred.Sensitivity == creddelivery.SensitivitySealed && !loginFile {
		return creddelivery.Decision{Allow: false, Mode: creddelivery.ModeRefused, Reason: creddelivery.ReasonSealedAgent}
	}
	return d
}

// gateCredentialWrite is the write gate: it decides writing cred's value to
// sink (received by consumer), records the decision on the run's dry-run log,
// and reports whether the value may be written. Every writer of credential
// material to the agent side calls it (or allowCredentialWrite) immediately
// before the write.
func (r AgentRunRequest) gateCredentialWrite(cred Credential, consumer creddelivery.Consumer, sink credWriteSink) (creddelivery.Decision, bool) {
	d := decideCredentialWrite(cred, consumer, sink)
	enforced := d.Enforced(r.credDeliveryV2)
	r.credWrites.add(credWriteEvent{
		CredentialID: cred.ID, EnvVar: cred.EnvVarName, Type: cred.Type,
		Sink: sink, Consumer: consumer, Decision: d, Enforced: enforced,
	})
	return d, !enforced
}

// allowCredentialWrite is gateCredentialWrite without the decision.
func (r AgentRunRequest) allowCredentialWrite(cred Credential, consumer creddelivery.Consumer, sink credWriteSink) bool {
	_, ok := r.gateCredentialWrite(cred, consumer, sink)
	return ok
}

// secretFileMounted reports whether buildCredFilePlan writes cred under
// /secrets: a file-mounted type (credpolicy Delivery=file) not held back by
// Keeper.
func secretFileMounted(cred Credential, keeperEnabled bool) bool {
	if keeperEnabled && credpolicy.IsKeeperGated(cred.Type) {
		return false
	}
	return credpolicy.For(cred.Type).FileMounted()
}

// credentialFileConsumer is the consumer of a value written into a file the
// agent can read.
const credentialFileConsumer = creddelivery.ConsumerAgentFile

// gatedSecretFileCredentials is the credential list writeCredentialFiles and
// appendCredentialFileEnv receive: every file-mounted credential (credpolicy
// Delivery=file) the gate refuses for the agent's files is dropped, so its
// value is neither written under /secrets nor named in the env.
func gatedSecretFileCredentials(req AgentRunRequest, keeperEnabled bool) []Credential {
	out := make([]Credential, 0, len(req.Credentials))
	for _, c := range req.Credentials {
		if c.EnvVarName != "" && c.PlainValue != "" && secretFileMounted(c, keeperEnabled) &&
			!req.allowCredentialWrite(c, credentialFileConsumer, sinkSecretsFile) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// gatedMCPOAuthTokenCredentials drops the synthetic OAuth access-token entries
// (_OAUTH_ACCESS_TOKEN:<id>) the gate refuses for the tokens.json files
// injectMCPOAuthTokens writes into the agent's HOME.
func gatedMCPOAuthTokenCredentials(req AgentRunRequest) []Credential {
	out := make([]Credential, 0, len(req.Credentials))
	for _, c := range req.Credentials {
		if strings.HasPrefix(c.EnvVarName, "_OAUTH_ACCESS_TOKEN:") && c.PlainValue != "" &&
			!req.allowCredentialWrite(c, credentialFileConsumer, sinkMCPOAuthTokenFile) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// gatedMCPServers returns req.MCPServers with the credential of every server
// whose credential the gate refuses removed. An HTTP server's credential lands
// in the agent's MCP config (agent file); a stdio server's in its env. A
// gateway-routed server carries no value (the API does not decrypt it) and is
// left alone. The input slice is not modified.
func gatedMCPServers(req AgentRunRequest) []MCPServerConfig {
	if len(req.MCPServers) == 0 {
		return req.MCPServers
	}
	out := make([]MCPServerConfig, len(req.MCPServers))
	copy(out, req.MCPServers)
	for i, s := range out {
		mc := s.Credential
		if mc == nil || mc.PlainValue == "" {
			continue
		}
		consumer := creddelivery.ConsumerAgentFile
		if strings.EqualFold(strings.TrimSpace(s.Transport), "stdio") {
			consumer = creddelivery.ConsumerStdioMCP
		}
		cred := Credential{
			ID: mc.CredentialID, EnvVarName: mc.Header, PlainValue: mc.PlainValue, Type: mc.CredentialType,
			Sensitivity: mc.Sensitivity, HandleOnly: mc.HandleOnly, AgentDeliveryException: mc.AgentDeliveryException,
		}
		if !req.allowCredentialWrite(cred, consumer, sinkMCPConfig) {
			out[i].Credential = nil
		}
	}
	return out
}

// credWriteDryRun is what one dry run of every writer produced: the agent env,
// the agent-side files by sink, and the gate's decisions.
type credWriteDryRun struct {
	env    []string
	files  map[credWriteSink][]string
	events []credWriteEvent
}

// dryRunCredentialWrites runs every writer of credential material to the agent
// side once, with a credWriteLog attached, and keeps what each produced. It
// writes nothing anywhere. viaSidecar and activeCred are what ensureSidecar
// builds the env with.
func dryRunCredentialWrites(req AgentRunRequest, viaSidecar, keeperEnabled bool, activeCred *Credential) credWriteDryRun {
	log := &credWriteLog{}
	req.credWrites = log
	req.sidecarActive = viaSidecar
	out := credWriteDryRun{files: map[credWriteSink][]string{}}
	if viaSidecar {
		out.env = BuildEnvVarsSidecar(req, keeperEnabled)
	} else {
		out.env = BuildEnvVars(req, activeCred, keeperEnabled)
	}
	out.env = injectMCPCredentialEnvVars(req, out.env, keeperEnabled, nil)
	if f, err := renderRunLoginFile(req); err == nil && f.body != nil {
		sink := sinkLoginFile
		if f.delivery.RenderSet != nil {
			sink = sinkOpenCodeAuth
		}
		out.files[sink] = append(out.files[sink], string(f.body))
	}
	if specs, _, _, err := buildCredFilePlan(gatedSecretFileCredentials(req, keeperEnabled), "/secrets/"+req.AgentSlug, keeperEnabled); err == nil {
		for _, spec := range specs {
			out.files[sinkSecretsFile] = append(out.files[sinkSecretsFile], spec.Value)
		}
	}
	for _, c := range gatedMCPOAuthTokenCredentials(req) {
		if strings.HasPrefix(c.EnvVarName, "_OAUTH_ACCESS_TOKEN:") {
			out.files[sinkMCPOAuthTokenFile] = append(out.files[sinkMCPOAuthTokenFile], c.PlainValue)
		}
	}
	if cfg, err := buildMCPConfig(gatedMCPServers(req)); err == nil && cfg != "" {
		out.files[sinkMCPConfig] = append(out.files[sinkMCPConfig], cfg)
	}
	out.events = log.all()
	return out
}

// credentialWriteRefusals is the dry run's refusals (enforced or not), one per
// credential, sink and consumer.
func credentialWriteRefusals(req AgentRunRequest, viaSidecar, keeperEnabled bool, activeCred *Credential) []credWriteEvent {
	var out []credWriteEvent
	seen := map[string]bool{}
	for _, e := range dryRunCredentialWrites(req, viaSidecar, keeperEnabled, activeCred).events {
		if e.Decision.Allow {
			continue
		}
		key := e.CredentialID + "\x00" + string(e.Sink) + "\x00" + string(e.Consumer)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, e)
	}
	return out
}

// AgentCredentialWrites is what the agent side of one run would receive, for
// the API tier's consistency checks (its consumer classification and mode view
// against what this package actually writes). It carries values: callers use
// it in tests and never log or return it.
type AgentCredentialWrites struct {
	// Env is the agent's environment; Files the agent-side files by sink
	// (login_file, opencode_auth_json, secrets_file, mcp_config,
	// mcp_oauth_tokens).
	Env   []string
	Files map[string][]string
	// Writes is every decision of the credential write gate.
	Writes []AgentCredentialWrite
}

// AgentCredentialWrite is one decision of the credential write gate.
type AgentCredentialWrite struct {
	CredentialID string
	Sink         string
	Consumer     creddelivery.Consumer
	Decision     creddelivery.Decision
	Written      bool
}

// SimulateAgentCredentialWrites runs every writer of credential material to
// the agent side of req as a dry run (nothing is written) with the given
// sidecar path, Keeper state and delivery_v2 flag.
func SimulateAgentCredentialWrites(req AgentRunRequest, viaSidecar, keeperEnabled, deliveryV2 bool) AgentCredentialWrites {
	req.credDeliveryV2 = deliveryV2
	run := dryRunCredentialWrites(req, viaSidecar, keeperEnabled, nil)
	out := AgentCredentialWrites{Env: run.env, Files: map[string][]string{}}
	for sink, bodies := range run.files {
		out.Files[string(sink)] = bodies
	}
	for _, e := range run.events {
		out.Writes = append(out.Writes, AgentCredentialWrite{
			CredentialID: e.CredentialID, Sink: string(e.Sink), Consumer: e.Consumer, Decision: e.Decision, Written: e.written(),
		})
	}
	return out
}

// credentialWriteRefusedError fails a run whose credential would have to be
// written to the agent side against an enforced refusal at a run-failing sink.
// It names credentials (id, variable, sink, reason), never values. peerQuery
// marks an agent-to-agent query (AgentRunRequest.SkipSidecar without a sidecar
// path): it has no protected route for an LLM key at all, so the error says
// that this way of querying cannot use a protected key yet, instead of
// leaving the caller to guess why a key the crew's own runs use is refused.
func credentialWriteRefusedError(refusals []credWriteEvent, peerQuery bool) error {
	var parts []string
	for _, r := range refusals {
		if !r.Enforced || !r.Sink.failsRun() {
			continue
		}
		p := fmt.Sprintf("%s (%s) to %s via %s: %s", r.CredentialID, r.EnvVar, r.Consumer, r.Sink, r.Decision.Reason)
		if msg := creddelivery.ReasonMessage(r.Decision.Reason); msg != "" {
			p += " (" + msg + ")"
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return nil
	}
	sort.Strings(parts)
	if peerQuery {
		return fmt.Errorf("credential delivery refused: an agent-to-agent query cannot use a protected key yet, because it would have to put the key into the queried agent's environment; run the task through the crew instead, or have an owner or admin approve an agent delivery exception for a key that is not SEALED: %s", strings.Join(parts, "; "))
	}
	return fmt.Errorf("credential delivery refused: %s", strings.Join(parts, "; "))
}

// localModelAuthAllowed is the write gate for the local-model endpoint's auth
// material (LocalModelAPIKey, LocalModelHeaders) inlined into
// OPENCODE_CONFIG_CONTENT, an agent env var. It is decided as the ENDPOINT_URL
// credential it came from (LocalModelCredential); without that metadata, as an
// unclassified ENDPOINT_URL credential.
func localModelAuthAllowed(req AgentRunRequest) bool {
	if req.LocalModelAPIKey == "" && len(req.LocalModelHeaders) == 0 {
		return true
	}
	cred := Credential{Type: "ENDPOINT_URL", EnvVarName: "OPENCODE_CONFIG_CONTENT"}
	if req.LocalModelCredential != nil {
		cred = *req.LocalModelCredential
		cred.EnvVarName = "OPENCODE_CONFIG_CONTENT"
	}
	cred.PlainValue = req.LocalModelAPIKey
	if cred.PlainValue == "" {
		for _, v := range req.LocalModelHeaders {
			cred.PlainValue = v
			break
		}
	}
	return req.allowCredentialWrite(cred, creddelivery.ConsumerAgentEnv, sinkOpenCodeConfig)
}
