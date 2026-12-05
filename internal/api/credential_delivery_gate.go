package api

// The credential delivery gate: every agent-facing (and other) delivery path
// asks creddelivery.Decide BEFORE it decrypts a credential part, and this file
// is the one place that turns Decide's answer into behaviour.
//
// Rollout (Config.Credentials.DeliveryV2, CREWSHIP_CRED_DELIVERY_V2):
//
//   - SEALED and handle_only refusals are ALWAYS enforced: the part is never
//     decrypted. A SEALED refusal fails the run with an error naming the
//     credential; a handle_only refusal withholds the value and keeps the
//     handle, which is the long-standing handle-only contract (#2376) — the
//     agent uses it through /keeper/execute or the proxy.
//   - Every other refusal (no protected path and no admin exception, refresh
//     material, an unknown consumer) is enforced only with the flag on — the
//     run fails naming the credential. With the flag off the value is still
//     delivered exactly as before, and the would-be refusal is logged and
//     written to the credential's audit timeline as a warning, so an operator
//     can see what will stop working before turning the flag on.
//   - An allowed delivery in EXCEPTION mode (admin-approved plaintext, or the
//     provider-login system exception) is audited too (M-04).
//
// Audit rows are DELIVERY_DECISION events on credential_audit (the existing
// per-credential timeline), deduplicated per (agent, credential, part,
// consumer, outcome) for an hour when the gate's owner supplies a deduper, so
// a warning does not add a row on every run start.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/bedrock"
	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/llmroute"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// credAgentDeliveryException is credentials.agent_delivery for an
// admin-approved plaintext exception.
const credAgentDeliveryException = "exception"

// credDeliveryMeta is everything Decide needs about a credential, all readable
// without the key. Loaders select it from the same row as the ciphertext.
type credDeliveryMeta struct {
	ID            string
	Name          string
	Type          string
	Provider      string
	Sensitivity   string
	HandleOnly    bool
	AgentDelivery string
	// LoginMode is a PROVIDER_LOGIN's cleartext mode part (subscription |
	// api_key): Decide tells a Claude setup-token from a metered key by it.
	LoginMode string
	// ValueShape is the cleartext value-shape marker (credential_value_shape.go).
	ValueShape string
}

// credDeliveryMetaColumns is the SELECT list scanned by scanCredDeliveryMeta,
// for a credentials table aliased as c.
const credDeliveryMetaColumns = `c.id, COALESCE(c.name,''), COALESCE(c.type,''), COALESCE(c.provider,''),
	COALESCE(c.sensitivity,''), COALESCE(c.handle_only,0), COALESCE(c.agent_delivery,''),
	` + credLoginModeColumn + `, ` + valueShapeColumn

// credLoginModeColumn selects a PROVIDER_LOGIN's mode part (cleartext, never a
// secret) for credentials aliased as c; "" for every other credential.
const credLoginModeColumn = `COALESCE((SELECT lm.value FROM credential_fields lm
		WHERE lm.credential_id = c.id AND lm.key = '` + providerlogin.PartMode + `' AND lm.is_secret = 0 LIMIT 1), '')`

type rowScanner interface{ Scan(dest ...any) error }

func scanCredDeliveryMeta(r rowScanner, extra ...any) (credDeliveryMeta, error) {
	var m credDeliveryMeta
	dest := append([]any{&m.ID, &m.Name, &m.Type, &m.Provider, &m.Sensitivity, &m.HandleOnly, &m.AgentDelivery, &m.LoginMode, &m.ValueShape}, extra...)
	err := r.Scan(dest...)
	return m, err
}

// loadCredDeliveryMeta reads one credential's delivery metadata.
func loadCredDeliveryMeta(ctx context.Context, q sqlQuerier, credID string) (credDeliveryMeta, error) {
	all, err := loadCredDeliveryMetaMany(ctx, q, []string{credID})
	if err != nil {
		return credDeliveryMeta{}, err
	}
	m, ok := all[credID]
	if !ok {
		return credDeliveryMeta{}, sql.ErrNoRows
	}
	return m, nil
}

// loadCredDeliveryMetaMany reads the delivery metadata of several credentials.
// Missing ids are absent from the map.
func loadCredDeliveryMetaMany(ctx context.Context, q sqlQuerier, ids []string) (map[string]credDeliveryMeta, error) {
	out := make(map[string]credDeliveryMeta, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := q.QueryContext(ctx, `SELECT `+credDeliveryMetaColumns+` FROM credentials c WHERE c.id IN (`+
		strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("query credential delivery metadata: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanCredDeliveryMeta(rows)
		if err != nil {
			return nil, fmt.Errorf("scan credential delivery metadata: %w", err)
		}
		out[m.ID] = m
	}
	return out, rows.Err()
}

func (m credDeliveryMeta) decideInput(part creddelivery.Part, consumer creddelivery.Consumer, purpose string) creddelivery.Input {
	return creddelivery.Input{
		CredentialID:      m.ID,
		Type:              m.Type,
		Provider:          providerlogin.Canonical(m.Provider),
		Sensitivity:       m.Sensitivity,
		HandleOnly:        m.HandleOnly,
		Part:              part,
		Consumer:          consumer,
		Purpose:           purpose,
		LoginMode:         m.LoginMode,
		ExceptionApproved: m.AgentDelivery == credAgentDeliveryException,
		ValueShape:        m.ValueShape,
	}
}

// credDeliveryRefusal is one enforced refusal that fails the run.
type credDeliveryRefusal struct {
	CredentialID string
	Name         string
	Part         creddelivery.Part
	Consumer     creddelivery.Consumer
	Reason       string
}

// credentialDeliveryRefusedError fails a run before decryption. It names each
// refused credential (id, name, consumer, reason) and never carries a value.
type credentialDeliveryRefusedError struct {
	Refusals []credDeliveryRefusal
}

func (e *credentialDeliveryRefusedError) Error() string {
	parts := make([]string, 0, len(e.Refusals))
	for _, r := range e.Refusals {
		p := fmt.Sprintf("%q (%s) to %s: %s", r.Name, r.CredentialID, r.Consumer, r.Reason)
		if msg := creddelivery.ReasonMessage(r.Reason); msg != "" {
			p += " (" + msg + ")"
		}
		parts = append(parts, p)
	}
	return "credential delivery refused: " + strings.Join(parts, "; ")
}

// credDeliveryAuditDedup suppresses repeated identical audit rows for an hour.
type credDeliveryAuditDedup struct {
	mu   sync.Mutex
	seen map[string]time.Time
	ttl  time.Duration
}

func newCredDeliveryAuditDedup() *credDeliveryAuditDedup {
	return &credDeliveryAuditDedup{seen: map[string]time.Time{}, ttl: time.Hour}
}

// first reports whether key has not been recorded within the window, and
// records it.
func (d *credDeliveryAuditDedup) first(key string) bool {
	if d == nil {
		return true
	}
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if at, ok := d.seen[key]; ok && now.Sub(at) < d.ttl {
		return false
	}
	if len(d.seen) > 10000 {
		for k, at := range d.seen {
			if now.Sub(at) >= d.ttl {
				delete(d.seen, k)
			}
		}
	}
	d.seen[key] = now
	return true
}

// credDeliveryGate collects the decisions of one resolution (one run start,
// one Keeper execute, one crew-service env).
type credDeliveryGate struct {
	db        *sql.DB // audit target; nil → no audit row
	logger    *slog.Logger
	deliverV2 bool
	agentID   string
	purpose   string
	dedup     *credDeliveryAuditDedup
	// withholdOnly turns run-failing refusals into withholds, for a consumer
	// with no run to fail (crew-service env: the slot stays empty).
	withholdOnly bool
	// consumerOverride, when set, is the consumer of every delivered row
	// (server-side uses such as proxy admission) instead of agentRunConsumer.
	consumerOverride creddelivery.Consumer
	// run is the adapter and model of the agent whose run this gate resolves,
	// when known: an LLM key the run's CLI reads from its env is decided for
	// the agent env, not the sidecar (agentRunConsumer).
	run agentRunShape
	// peerQuery marks an agent-to-agent query: the queried agent runs without
	// a sidecar path, so a key its own runs keep in the sidecar goes to its
	// env (peerQueryConsumer).
	peerQuery bool
	refused   []credDeliveryRefusal
}

// agentRunShape is what decides whether a run's CLI reads an LLM key from its
// env: the agent's adapter and model. Zero when the gate is not for a run.
type agentRunShape struct {
	CLIAdapter  string
	LLMProvider string
	LLMModel    string
}

// loadAgentRunShape reads the agent's adapter and model. A missing agent is
// the zero shape; the delivery query then finds no credentials either.
func loadAgentRunShape(ctx context.Context, q *sql.DB, agentID string) (agentRunShape, error) {
	var s agentRunShape
	if q == nil {
		return s, nil
	}
	err := q.QueryRowContext(ctx, `SELECT COALESCE(cli_adapter,''), COALESCE(llm_provider,''), COALESCE(llm_model,'')
		FROM agents WHERE id = ?`, agentID).Scan(&s.CLIAdapter, &s.LLMProvider, &s.LLMModel)
	if errors.Is(err, sql.ErrNoRows) {
		return agentRunShape{}, nil
	}
	return s, err
}

// consumerFor is where a delivered row's value goes under this gate.
func (g *credDeliveryGate) consumerFor(d deliveredCredential) creddelivery.Consumer {
	if g.consumerOverride != "" {
		return g.consumerOverride
	}
	c := agentRunConsumer(d, g.run)
	if g.peerQuery {
		c = peerQueryConsumer(c, d.Type, d.Provider, g.run)
	}
	return c
}

// peerQueryConsumer is where a value an agent's normal run hands to consumer
// ends up in an agent-to-agent query. The query runs with SkipSidecar and
// takes the orchestrator's no-sidecar path (BuildEnvVars), so a key the
// sidecar would hold is written to the queried agent's env instead; only a
// Bedrock run keeps the running sidecar (orchestrator.ensureSidecar), and a
// Bedrock account is never exported. Decided as agent_env, a SEALED key is
// refused before decryption and any other key needs an exception (enforced
// with delivery_v2, warned and audited without it) (security review 4,
// finding 2).
func peerQueryConsumer(c creddelivery.Consumer, credType, provider string, run agentRunShape) creddelivery.Consumer {
	if c != creddelivery.ConsumerSidecarProxy {
		return c
	}
	if providerlogin.Canonical(provider) == bedrock.Provider || orchestrator.IsBedrockRun(run.LLMProvider, run.LLMModel) {
		return c
	}
	return creddelivery.ConsumerAgentEnv
}

// replyDeliveryRefused writes a 422 naming the refused credentials when err is
// a delivery refusal, and reports whether it did.
func replyDeliveryRefused(w http.ResponseWriter, err error) bool {
	var refused *credentialDeliveryRefusedError
	if !errors.As(err, &refused) {
		return false
	}
	replyError(w, http.StatusUnprocessableEntity, refused.Error())
	return true
}

func newCredDeliveryGate(db *sql.DB, logger *slog.Logger, deliveryV2 bool, agentID, purpose string) *credDeliveryGate {
	return &credDeliveryGate{db: db, logger: logger, deliverV2: deliveryV2, agentID: agentID, purpose: purpose}
}

// allowDelivery asks creddelivery.Decide whether part of the credential may be
// decrypted and handed to consumer. It must be called BEFORE decryption; false
// means do not decrypt. Enforced refusals that fail the run are collected and
// returned by err().
//
// A nil gate decides with the flag off and records nothing: it fails closed
// (refused parts are not delivered) but cannot fail a run.
func (g *credDeliveryGate) allowDelivery(ctx context.Context, m credDeliveryMeta, part creddelivery.Part, consumer creddelivery.Consumer) bool {
	if g == nil {
		g = &credDeliveryGate{}
	}
	d := creddelivery.Decide(m.decideInput(part, consumer, g.purpose))
	switch {
	case d.Allow:
		if d.Mode == creddelivery.ModeException {
			g.audit(ctx, m, part, consumer, d, "exception")
		}
		return true
	case !d.Enforced(g.deliverV2):
		if g.logger != nil {
			g.logger.Warn("credential delivery would be refused under credentials.delivery_v2; delivered for compatibility",
				"agent_id", g.agentID, "credential_id", m.ID, "credential", m.Name,
				"part", string(part), "consumer", string(consumer), "reason", d.Reason)
		}
		g.audit(ctx, m, part, consumer, d, "warned")
		return true
	case d.Reason == creddelivery.ReasonHandleOnly || g.withholdOnly || part != creddelivery.PartValue:
		// Withheld, not run-failing: a handle-only credential keeps its handle;
		// a refused part (a field, refresh material) leaves the rest intact.
		g.audit(ctx, m, part, consumer, d, "withheld")
		return false
	default:
		if g.logger != nil {
			g.logger.Warn("credential delivery refused before decryption",
				"agent_id", g.agentID, "credential_id", m.ID, "credential", m.Name,
				"part", string(part), "consumer", string(consumer), "reason", d.Reason)
		}
		g.refused = append(g.refused, credDeliveryRefusal{
			CredentialID: m.ID, Name: m.Name, Part: part, Consumer: consumer, Reason: d.Reason,
		})
		g.audit(ctx, m, part, consumer, d, "refused")
		return false
	}
}

// err returns the run-failing refusals collected so far, or nil.
func (g *credDeliveryGate) err() error {
	if g == nil || len(g.refused) == 0 {
		return nil
	}
	refused := append([]credDeliveryRefusal(nil), g.refused...)
	sort.SliceStable(refused, func(i, j int) bool { return refused[i].CredentialID < refused[j].CredentialID })
	return &credentialDeliveryRefusedError{Refusals: refused}
}

func (g *credDeliveryGate) audit(ctx context.Context, m credDeliveryMeta, part creddelivery.Part, consumer creddelivery.Consumer, d creddelivery.Decision, outcome string) {
	if g.db == nil || m.ID == "" {
		return
	}
	key := strings.Join([]string{g.agentID, m.ID, string(part), string(consumer), outcome, d.Reason}, "\x00")
	if !g.dedup.first(key) {
		return
	}
	agentID := g.agentID
	if agentID != "" {
		var one int
		if err := g.db.QueryRowContext(ctx, `SELECT 1 FROM agents WHERE id = ?`, agentID).Scan(&one); err != nil {
			agentID = "" // the FK would reject an unknown agent; keep it in metadata
		}
	}
	recordCredentialEventBestEffort(ctx, g.db, g.logger, m.ID, AuditEventDeliveryDecision, agentID, "", map[string]any{
		"outcome":    outcome,
		"mode":       string(d.Mode),
		"reason":     d.Reason,
		"part":       string(part),
		"consumer":   string(consumer),
		"purpose":    g.purpose,
		"agent":      g.agentID,
		"enforced":   d.Enforced(g.deliverV2),
		"deliveryV2": g.deliverV2,
	})
}

// agentRunConsumer classifies where a delivered row's value ends up in an
// agent run. It mirrors the orchestrator's routing (credTypeToProvider in
// internal/orchestrator/exec_sidecar.go): an LLM key the sidecar CredStore
// serves is held by the sidecar proxy; a subscription login is rendered into a
// login file or the CLI's env (Bedrock goes to the sidecar's Bedrock proxy); a
// provider login in api_key mode is a metered key and is routed exactly like
// an API_KEY of its provider (orchestrator.SidecarHeldCredential); everything
// else is exported into the agent's environment or /secrets files.
//
// An LLM key is held by the sidecar only when the run's CLI does not read it
// from its env: OpenCode gets the real key in its env for every provider its
// model is not proxy-routed to (orchestrator.LLMKeyInAgentEnv), and such a key
// is the agent env's, so SEALED is refused and anything else needs an
// exception.
func agentRunConsumer(d deliveredCredential, run agentRunShape) creddelivery.Consumer {
	c := agentRunConsumerByCredential(d)
	if c == creddelivery.ConsumerSidecarProxy && !d.HandleOnly &&
		orchestrator.LLMKeyInAgentEnv(run.CLIAdapter, run.LLMProvider, run.LLMModel,
			classificationCredential(d.ID, d.Type, d.Provider, d.EnvVar, d.LoginMode)) {
		return creddelivery.ConsumerAgentEnv
	}
	return c
}

// agentRunConsumerByCredential is agentRunConsumer without the run: what the
// credential alone says.
func agentRunConsumerByCredential(d deliveredCredential) creddelivery.Consumer {
	// A sidecar-held row whose value is a Claude setup-token goes to
	// CLAUDE_CODE_OAUTH_TOKEN in the agent env, not to the sidecar (security
	// review 3, finding 2): Decide then applies D6 through Input.ValueShape.
	if claudeSetupTokenShaped(d.Type, d.ValueShape) {
		return creddelivery.ConsumerAgentEnv
	}
	switch d.Type {
	case providerlogin.Type:
		if providerlogin.Canonical(d.Provider) == bedrock.Provider {
			return creddelivery.ConsumerSidecarProxy
		}
		if d.LoginMode != providerlogin.ModeAPIKey {
			return creddelivery.ConsumerAgentFile
		}
	case "AI_CLI_TOKEN", CredTypeOAuth2:
		return creddelivery.ConsumerAgentEnv
	}
	// Only a type the sidecar alone holds can be sidecar_proxy. A SECRET,
	// GENERIC_SECRET, CLI_TOKEN, ... named OPENAI_API_KEY is still written to
	// /secrets (and CLI_TOKEN / Keeper-off SECRET to env): it is the agent's
	// (security review 2, finding 3).
	if !orchestrator.SidecarHeldCredential(classificationCredential(d.ID, d.Type, d.Provider, d.EnvVar, d.LoginMode)) {
		return creddelivery.ConsumerAgentEnv
	}
	if s, ok := llmroute.LookupProvider(d.Provider); ok && s.UpstreamFromCredential {
		return creddelivery.ConsumerSidecarProxy
	}
	if _, ok := llmroute.LookupByEnvVar(d.EnvVar); ok {
		return creddelivery.ConsumerSidecarProxy
	}
	if _, ok := llmroute.LookupProvider(d.Provider); ok {
		return creddelivery.ConsumerSidecarProxy
	}
	return creddelivery.ConsumerAgentEnv
}

// classificationCredential is the value-less orchestrator.Credential the API
// tier hands the orchestrator's classifiers. A provider login carries its
// cleartext mode part, which decides whether it is a metered key.
func classificationCredential(id, credType, provider, envVar, loginMode string) orchestrator.Credential {
	c := orchestrator.Credential{ID: id, EnvVarName: envVar, Type: credType, Provider: provider}
	if credType == providerlogin.Type && loginMode != "" {
		c.Fields = []orchestrator.CredentialField{{Key: providerlogin.PartMode, Value: loginMode}}
	}
	return c
}

// orchestratorCredential is the value-less orchestrator.Credential of a
// delivered row, carrying every piece of delivery metadata the orchestrator's
// credential write gate decides on (sensitivity, handle_only, the admin
// exception, the login mode part). Every loader that hands a delivered row to
// the orchestrator builds it here, so none can drop the metadata again
// (security review 3, finding 3: the peer-query and delegation loaders lost
// Sensitivity and the exception, and the orchestrator decided blind).
func (d deliveredCredential) orchestratorCredential() orchestrator.Credential {
	c := orchestrator.Credential{
		ID:                     d.ID,
		EnvVarName:             d.EnvVar,
		Priority:               d.Priority,
		Type:                   d.Type,
		OAuthPrimary:           d.Type == CredTypeOAuth2,
		Provider:               d.Provider,
		Username:               d.Username,
		LeaseExpiresAt:         d.LeaseExpiresAt,
		AgentIDs:               d.GrantedAgentIDs,
		AgentGrants:            d.AgentGrants,
		HandleOnly:             d.HandleOnly,
		Sensitivity:            d.Sensitivity,
		AgentDeliveryException: d.AgentDelivery == credAgentDeliveryException,
	}
	// A provider login's cleartext mode part decides whether it is a seat or a
	// metered key; loaders that do not deliver the parts still carry it.
	if d.Type == providerlogin.Type && d.LoginMode != "" {
		hasMode := false
		for _, f := range d.Fields {
			hasMode = hasMode || f.Key == providerlogin.PartMode
		}
		if !hasMode {
			c.Fields = []orchestrator.CredentialField{{Key: providerlogin.PartMode, Value: d.LoginMode}}
		}
	}
	return c
}

// deliveredMeta is the delivery metadata carried by a delivered row.
func (d deliveredCredential) deliveryMeta() credDeliveryMeta {
	return credDeliveryMeta{
		ID: d.ID, Name: d.Name, Type: d.Type, Provider: d.Provider,
		Sensitivity: d.Sensitivity, HandleOnly: d.HandleOnly, AgentDelivery: d.AgentDelivery,
		LoginMode: d.LoginMode, ValueShape: d.ValueShape,
	}
}

// fieldPart is the Decide part for one secret credential_fields row: a
// provider login's or OAuth credential's refresh token is refresh material,
// every other secret part is a field.
func fieldPart(credType, key string) creddelivery.Part {
	if key == providerlogin.PartRefreshToken && (credType == providerlogin.Type || credType == CredTypeOAuth2) {
		return creddelivery.PartRefreshToken
	}
	return creddelivery.PartField
}

// gateDeliveredFields drops every secret part of d that the gate refuses,
// before decryptDeliveredFields opens them. Non-secret parts are cleartext
// identifiers and pass through.
//
// A provider login's secret parts (other than Bedrock's) go to the agent's
// files when its value goes to the sidecar: the only thing in a run that ever
// uses one is the CLI login file the orchestrator renders (the id token of a
// Codex login). The sidecar holding an api_key login's value does not make
// its parts protected; the sidecar never receives them (M-03).
func (g *credDeliveryGate) gateDeliveredFields(ctx context.Context, d deliveredCredential, consumer creddelivery.Consumer) deliveredCredential {
	if len(d.Fields) == 0 {
		return d
	}
	if consumer == creddelivery.ConsumerSidecarProxy && d.Type == providerlogin.Type &&
		providerlogin.Canonical(d.Provider) != bedrock.Provider {
		consumer = creddelivery.ConsumerAgentFile
	}
	meta := d.deliveryMeta()
	kept := make([]deliveredCredentialField, 0, len(d.Fields))
	for _, f := range d.Fields {
		if f.IsSecret && !g.allowDelivery(ctx, meta, fieldPart(d.Type, f.Key), consumer) {
			continue
		}
		kept = append(kept, f)
	}
	d.Fields = kept
	return d
}

// annotate copies the delivery metadata the orchestrator's Decide needs onto
// a resolved credential entry.
func (m credDeliveryMeta) annotate(e mcpCredEntry) mcpCredEntry {
	e.Sensitivity = m.Sensitivity
	e.AgentDeliveryException = m.AgentDelivery == credAgentDeliveryException
	return e
}

// processCredentialDeliveryV2 is credentials.delivery_v2 for delivery paths
// that run outside any handler (crew-service env resolved by the crew
// starter). Set once from config by the router, alongside the internal
// handler's own flag.
var processCredentialDeliveryV2 atomic.Bool

func setProcessCredentialDeliveryV2(on bool) { processCredentialDeliveryV2.Store(on) }

// gateDeliveredForHandover runs the delivery gate over a delegation / peer-run
// hand-over before anything is decrypted. It returns the rows that may be
// opened (handle_only rows included: they travel as handles and are never
// decrypted by their callers), with refused secret parts already dropped and
// each row's decided consumer set, or the refusal naming the credentials when
// the hand-over must not happen. The returned gate re-decides each value once
// it is open (allowOpenedValue). The flag is the process-wide delivery_v2 (no
// handler config reaches these loaders). A peer query (purposePeerQuery) has
// no sidecar path: see peerQueryConsumer.
func gateDeliveredForHandover(ctx context.Context, db *sql.DB, logger *slog.Logger, agentID, purpose string, delivered []deliveredCredential) ([]deliveredCredential, *credDeliveryGate, error) {
	gate := newCredDeliveryGate(db, logger, processCredentialDeliveryV2.Load(), agentID, purpose)
	gate.peerQuery = purpose == purposePeerQuery
	run, err := loadAgentRunShape(ctx, db, agentID)
	if err != nil {
		return nil, nil, fmt.Errorf("load agent run shape: %w", err)
	}
	gate.run = run
	keep := make([]bool, len(delivered))
	consumers := make([]creddelivery.Consumer, len(delivered))
	for i, d := range delivered {
		consumers[i] = gate.consumerFor(d)
		ok := gate.allowDelivery(ctx, d.deliveryMeta(), creddelivery.PartValue, consumers[i])
		keep[i] = ok || d.HandleOnly
	}
	if err := gate.err(); err != nil {
		return nil, nil, err
	}
	out := make([]deliveredCredential, 0, len(delivered))
	for i, d := range delivered {
		if keep[i] {
			d = gate.gateDeliveredFields(ctx, d, consumers[i])
			d.handoverConsumer = consumers[i]
			out = append(out, d)
		}
	}
	return out, gate, nil
}

// purposePeerQuery is the gate purpose of an agent-to-agent query.
const purposePeerQuery = "peer_query"

// allowOpenedHandover re-decides a hand-over row once its value is open
// (security review 4, finding 6). It returns the refusal that must fail the
// hand-over, or ok=false with a nil error when the value is only withheld.
func (g *credDeliveryGate) allowOpenedHandover(ctx context.Context, d deliveredCredential, plain string) (bool, error) {
	if g.allowOpenedValue(ctx, d, d.handoverConsumer, plain) {
		return true, nil
	}
	return false, g.err()
}
