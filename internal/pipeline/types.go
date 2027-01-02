// Package pipeline implements Crewship's declarative pipeline primitive:
// AI-authored, workspace-scoped, reusable workflow recipes that run on a
// cheaper execution tier than the model that authored them.
package pipeline

import (
	"context"
	"encoding/json"
	"time"
)

// DSL is the top-level pipeline document. The on-disk shape lives in
// pipelines.definition_json; this struct is the parsed in-memory form.
//
// Fields with zero-value defaults that we still want to persist round
// through json.Marshal cleanly — keep `omitempty` off for those.
type DSL struct {
	DSLVersion       string         `json:"dsl_version"`
	Name             string         `json:"name"`
	DisplayName      string         `json:"display_name,omitempty"`
	Description      string         `json:"description,omitempty"`
	ExecutionTier    *ExecutionTier `json:"execution_tier,omitempty"`
	Inputs           []InputSpec    `json:"inputs,omitempty"`
	Outputs          []OutputSpec   `json:"outputs,omitempty"`
	EstimatedCostUSD float64        `json:"estimated_cost_usd,omitempty"`
	EstimatedDurSec  int            `json:"estimated_duration_seconds,omitempty"`
	EgressTargets    []string       `json:"egress_targets,omitempty"`
	// IntegrationsRequired declares the third-party integrations (Composio
	// connector slugs like "github", "slack") a run needs. Unlike
	// CredsRequired (declared-only today), this list is ENFORCED at run
	// time: the API run gate blocks a run whose author crew hasn't
	// connected every declared integration (see
	// internal/api/pipeline_integrations_gate.go). Declaring an integration
	// is always allowed at save time — only the run path enforces. Slugs
	// are lowercased/trimmed; use NormalizedIntegrationsRequired to read
	// the canonical set.
	IntegrationsRequired []string  `json:"integrations_required,omitempty"`
	CredsRequired        []CredReq `json:"credentials_required,omitempty"`
	// Resources is the agent-declared part of the capability manifest —
	// the things a routine touches that can't be inferred from the step
	// graph. Agents/routines/integrations/egress are auto-derived from the
	// DSL by ExtractManifest; datastores and CLI tools/scripts (run via an
	// agent_run + shell, so invisible to static analysis) are not, so the
	// author declares them here. Declaring is always allowed at save time;
	// at run time the precondition gate blocks a run whose crew container
	// lacks a declared datastore/tool (see pipeline_resources_gate.go).
	Resources *RoutineResources `json:"resources,omitempty"`
	// ConcurrencyKey gates how many runs of this pipeline can be in
	// flight at once for the same workspace + key value. A typical
	// pattern is `concurrency_key: "{{ inputs.account_id }}"` so the
	// platform serialises per-tenant runs but lets unrelated tenants
	// run in parallel. Empty = no gate (unlimited parallelism).
	ConcurrencyKey string `json:"concurrency_key,omitempty"`
	// MaxConcurrent is the cap on simultaneous runs for the resolved
	// ConcurrencyKey. Defaults to 1 when ConcurrencyKey is set
	// (serialised execution per key), ignored when key is empty.
	MaxConcurrent int `json:"max_concurrent,omitempty"`
	// ConcurrencyPolicy says what a start does when the routine's
	// concurrency_key is already at max_concurrent (ODCH-RT-25):
	//   ""/"queue" — as before: a manual run or webhook is refused with 429, a
	//                deferred start waits for capacity;
	//   "skip"     — a scheduled fire or a webhook delivery is dropped on
	//                purpose: the schedule records SKIPPED (no failure, no
	//                alert, no breaker tick) and the webhook answers 200
	//                {"status":"SKIPPED"}. Needs a concurrency_key.
	ConcurrencyPolicy string `json:"concurrency_policy,omitempty"`
	// MaxCostUSD is a hard guardrail on the run's accumulated cost.
	// The executor checks this between steps; the first step whose
	// completion pushes the running total above the cap triggers a
	// FAILED status with FailedAtStep set to that step. 0 = no cap.
	//
	// This is a budget gate, not a forecast — by the time the cap
	// trips the work has already been done (and paid for). Use the
	// estimated_cost_usd planning metadata to AVOID runaway
	// pipelines; use MaxCostUSD to STOP one already in flight from
	// going further into the red.
	MaxCostUSD float64 `json:"max_cost_usd,omitempty"`
	// Guardrails configures input/output safety scanning per routine.
	// Empty leaves the platform defaults (input guard = hard block on
	// any high-severity match). A routine can opt into "sanitize" or
	// "log" modes when its upstream produces text that occasionally
	// trips the heuristic on benign content.
	Guardrails *GuardrailsConfig `json:"guardrails,omitempty"`
	// Hooks are routine-level lifecycle steps run around the main
	// execution: before_all (setup; failure aborts the run), after_all
	// (on success), on_failure (cleanup). Hook steps must be deterministic
	// side-channels — type code | http | transform only (no agent_run) —
	// so they can't recurse or spend tokens. Best-effort for after/on_failure
	// (logged, never override the run's outcome). Only the TOP-LEVEL run
	// fires hooks; nested call_pipeline expansions do not.
	Hooks *RoutineHooks `json:"hooks,omitempty"`
	// Eval configures continuous grading of production runs of this
	// routine. The online sampler reads sample_rate to decide whether
	// to enqueue a completed run for rubric grading via grader_agent.
	// Empty leaves online grading disabled (existing replay/regression
	// suites still work).
	Eval *EvalConfig `json:"eval,omitempty"`
	// Slash opts this routine into the slash-command palette — chat and
	// the CLI repl both offer `/<slug>`, which opens a form built from
	// Inputs and runs the routine with what the user fills in. Absent or
	// enabled:false keeps it out, which is why every routine written
	// before this block existed behaves exactly as it did.
	//
	// Opt-in rather than automatic: a workspace's routine list is the
	// wrong size for a palette, and which handful of them a human is
	// meant to trigger by hand is a judgement the author makes, not one
	// the platform can infer from the step graph.
	Slash *SlashSpec `json:"slash,omitempty"`
	// Agentless is the token-zero guarantee: a routine that declares
	// it can never invoke an LLM. Save-time validation rejects
	// agent_run (the obvious spend), call_pipeline (its target
	// resolves by slug at RUNTIME, so the referenced routine could
	// gain an agent step later and silently break the guarantee),
	// and eval.online with sample_rate > 0 (online grading runs a
	// grader agent against this routine's completed runs). The
	// executor re-checks at run time as belt-and-braces for rows
	// written before the validator existed.
	//
	// Agentless routines are what makes schedule wake gates free:
	// pipeline_schedules.wake_pipeline_id may only reference an
	// agentless routine.
	Agentless bool `json:"agentless,omitempty"`

	// Parallelism selects how independent steps are scheduled:
	//   "explicit" (default, and empty ⇒ explicit) — DAG parallelism only
	//     when a step declares `needs:`; otherwise the linear loop runs
	//     steps in source order (GitHub-Actions parity). Existing routines
	//     keep their exact behaviour.
	//   "auto" — independence is derived from data flow: a step that
	//     references no prior step's output ({{ steps.X }}) has no implicit
	//     dependency and runs in the first wave, so a fan-out of N sibling
	//     steps runs concurrently (bounded) without hand-wiring `needs:`.
	//     Author-declared `needs:` still win. Opt-in — it changes the
	//     implicit "depends on previous" semantics, so it is never applied
	//     without the author asking for it.
	//   "off" — force sequential source-order execution even if steps
	//     declare `needs:` (an escape hatch for debugging / strict order).
	Parallelism string `json:"parallelism,omitempty"`

	Steps []Step `json:"steps"`

	// inheritedUntrustedSteps is the parent's untrustedStepSources for a
	// foreach body. Runtime only, never serialized.
	inheritedUntrustedSteps map[string]string
	// untrustedItemInput is the foreach loop variable when its items come
	// from one of those steps. Runtime only, never serialized.
	untrustedItemInput string
}

// EvalConfig groups eval-time configuration. Currently scoped to
// online sampling; future iterations may add baseline_dataset_id for
// the regression suite + alert_thresholds for the drift detector.
type EvalConfig struct {
	Online *OnlineEvalConfig `json:"online,omitempty"`
}

// OnlineEvalConfig is the sampling policy for production traffic.
// SampleRate=0.05 means "grade 5% of completed runs"; SampleRate=0
// disables sampling for this routine; SampleRate=1.0 grades every
// run (expensive — typically only set for newly-launched routines
// while the grader's calibration is being verified). GraderAgentSlug
// references an agent in the routine's author crew that exposes a
// rubric grader prompt (same shape as Step.Outcomes.Grader).
type OnlineEvalConfig struct {
	SampleRate      float64 `json:"sample_rate"`
	GraderAgentSlug string  `json:"grader_agent_slug,omitempty"`
}

// SlashSpec is the routine's entry in the slash-command palette.
//
// The label is what a human reads in the palette; the command they TYPE
// is always the routine's slug, so `/msn-etn-podklady` is the same
// string in chat, in the repl, and in the routine's own manifest. Two
// names for one thing would be a lookup nobody can do from memory.
//
// LabelCS mirrors the `label_cs` field the static slash catalog carries
// (internal/api/slash_commands_handler.go) — the dashboard picks by user
// locale without a translation step. Empty falls back to Label.
type SlashSpec struct {
	// Enabled is the opt-in switch. False (and an absent block) keeps the
	// routine out of the palette entirely.
	Enabled bool `json:"enabled,omitempty"`
	// Label is the palette row's text. Empty falls back to the routine's
	// display name, then its slug — a routine that opts in without
	// naming itself still renders as something readable.
	Label string `json:"label,omitempty"`
	// LabelCS is the Czech label. Empty falls back to Label.
	LabelCS string `json:"label_cs,omitempty"`
	// Icon is a lucide icon name ("receipt", "calendar-clock", …). The
	// set is open: the dashboard resolves the string to a component and
	// falls back to a generic icon for a name it doesn't carry, so a new
	// icon name never needs a coordinated frontend release. Validation
	// only bounds the shape, it does not enumerate the names.
	Icon string `json:"icon,omitempty"`
}

// GuardrailsConfig is the per-routine safety policy. Currently scoped
// to input-side prompt-injection scanning; future iterations may add
// per-routine output PII rules + LLM-based classifiers as a second
// tier behind the regex heuristic.
type GuardrailsConfig struct {
	Input *InputGuardrailsConfig `json:"input,omitempty"`
}

// InputGuardrailsConfig carries the prompt-injection scan policy. The
// only knob today is the verdict action — block (default), sanitize
// (replace matched spans, let the text through), or log (pass through
// and emit a journal entry only).
type InputGuardrailsConfig struct {
	PromptInjection *PromptInjectionConfig `json:"prompt_injection,omitempty"`
}

// PromptInjectionConfig.Action mirrors lookout.GuardAction; kept as a
// plain string here so the pipeline types package doesn't depend on
// lookout (the dependency would create a cycle through the executor
// once we wire the guardrail call site). The executor maps the string
// to lookout.GuardAction at the call site.
type PromptInjectionConfig struct {
	Action string `json:"action,omitempty"` // block | sanitize | log
}

// ExecutionTier overrides the workspace-level tier mapping for a single
// pipeline. Each named tier ("trivial", "fast", "moderate", "smart")
// resolves through workspaces.execution_tiers_json into an adapter +
// model pair. The pipeline-level Preferred wins over individual step
// .Complexity if both are present.
type ExecutionTier struct {
	Preferred string   `json:"preferred,omitempty"`
	Fallback  []string `json:"fallback,omitempty"`
}

// InputSpec declares one named input the pipeline accepts. Type matches
// JSON Schema primitive types so the validation layer can reuse the
// same semantics for inputs and step outputs.
//
// Min/Max are float64 so they cover both `type: integer` and
// `type: number` inputs. JSON numbers don't distinguish ints from
// floats on the wire, so the validator coerces — typing the bounds
// as *int would silently truncate fractional caps for number inputs
// (e.g. Max=0.5 would round to 0). Validation rejects fractional
// bounds when the input Type is "integer".
type InputSpec struct {
	Format      string   `json:"format,omitempty" yaml:"format,omitempty"` // absolute_path: syntax only, not existence or access
	Widget      string   `json:"widget,omitempty" yaml:"widget,omitempty"`
	Options     []string `json:"options,omitempty" yaml:"options,omitempty"`
	AllowCustom bool     `json:"allow_custom,omitempty" yaml:"allow_custom,omitempty"`
	Placeholder string   `json:"placeholder,omitempty" yaml:"placeholder,omitempty"`
	Label       string   `json:"label,omitempty" yaml:"label,omitempty"`
	Name        string   `json:"name" yaml:"name"`
	Type        string   `json:"type" yaml:"type"` // string | integer | number | boolean | array | object
	Required    bool     `json:"required,omitempty" yaml:"required,omitempty"`
	Default     any      `json:"default,omitempty" yaml:"default,omitempty"`
	Description string   `json:"description,omitempty" yaml:"description,omitempty"`
	Min         *float64 `json:"min,omitempty" yaml:"min,omitempty"`
	Max         *float64 `json:"max,omitempty" yaml:"max,omitempty"`
}

// OutputSpec declares one named output the pipeline produces. Outputs
// are read from the final step's output by name; we do not enforce
// strict typing in MVP, the spec is documentary + UI-rendering.
type OutputSpec struct {
	Label       string            `json:"label,omitempty"`
	ValueLabels map[string]string `json:"value_labels,omitempty"`
	Name        string            `json:"name"`
	Type        string            `json:"type"`
	Description string            `json:"description,omitempty"`
}

// CredReq declares a credential the pipeline needs at runtime. Type-
// matched (not ID-matched) so the same pipeline runs against any
// workspace's credential of the right type. Critical for marketplace
// portability — a "stripe" template never references credential
// "cred_abc123", it references type=stripe and the runtime resolves.
type CredReq struct {
	Type  string `json:"type"`
	Scope string `json:"scope,omitempty"`
}

// RoutineResources is the agent-declared part of the manifest — the things a
// routine touches that can't be inferred from the step graph (datastores it
// reads/writes, CLI tools/scripts it runs). Agents/routines/integrations/egress
// are auto-derived from the DSL; these are not.
type RoutineResources struct {
	Datastores []DatastoreRef `json:"datastores,omitempty"`
	Tools      []ToolRef      `json:"tools,omitempty"`
}

// DatastoreRef declares a datastore a routine reads or writes. Type is the
// engine family (redis | postgres | mysql | mongodb | other); Name is the crew
// service name / friendly id; Note is free-form context ("writes table runs").
type DatastoreRef struct {
	Type string `json:"type"`           // redis | postgres | mysql | mongodb | other
	Name string `json:"name,omitempty"` // crew service name / friendly id
	Note string `json:"note,omitempty"` // e.g. "writes table runs"
}

// ToolRef declares a CLI tool / script a routine invokes (typically via an
// agent_run shell step, which static analysis can't see). Type is the tool
// family (ansible | terraform | kubectl | bash | python | other); Name is the
// concrete artifact ("deploy.yml").
type ToolRef struct {
	Type string `json:"type"`           // ansible | terraform | kubectl | bash | python | other
	Name string `json:"name,omitempty"` // e.g. "deploy.yml"
}

// Step is the discriminated union of step types. The Type field
// drives polymorphic decoding into one of the concrete step shapes.
// Step kinds in MVP: agent_run, call_pipeline. Others (http, code,
// wait, transform, branch) are deferred to Phase 2; the parser
// rejects them with a clear error at save time.
type Step struct {
	Name          string       `json:"name,omitempty"`
	ID            string       `json:"id"`
	Type          StepType     `json:"type"`
	Complexity    Complexity   `json:"complexity,omitempty"`
	ModelOverride string       `json:"model_override,omitempty"`
	TimeoutSec    int          `json:"timeout_seconds,omitempty"`
	Validation    *Validation  `json:"validation,omitempty"`
	Outcomes      *Outcomes    `json:"outcomes,omitempty"`
	OnFail        OnFailAction `json:"on_fail,omitempty"`
	Retry         *RetryPolicy `json:"retry,omitempty"`
	// If is a template-substituted condition. The step is skipped
	// when the rendered string is falsey (empty, "false", "0",
	// "null", "no" — case-insensitive). Closes the GitHub Actions
	// `if:` parity gap: callers can branch on input flags ("dry_run")
	// or on prior step outputs ("{{ steps.classify.output }}").
	//
	// Skipped steps record output "<skipped>" and emit
	// pipeline.step.skipped — they don't trip OnFail because
	// "didn't run" is a structurally different outcome from "ran
	// and failed."
	If string `json:"if,omitempty"`
	// Needs declares the step IDs this step depends on. The DAG
	// scheduler uses Needs to compute layers — steps with empty
	// Needs run first; steps whose Needs are all complete run next,
	// in parallel. Empty list (default) keeps GitHub Actions parity:
	// no needs = depends on the previous step in source order.
	//
	// A step with explicit Needs OPTS IN to the DAG scheduler. When
	// any step in the DSL has Needs, the executor switches from
	// linear mode (each step waits for the previous) to DAG mode
	// (steps run when their dependencies complete). This keeps
	// existing single-thread pipelines working unchanged.
	Needs []string        `json:"needs,omitempty"`
	Raw   json.RawMessage `json:"-"` // captured raw step body for type-specific re-decoding

	// agent_run fields (only populated when Type == StepAgentRun)
	AgentSlug string `json:"agent_slug,omitempty"`
	Prompt    string `json:"prompt,omitempty"`

	// call_pipeline fields (only populated when Type == StepCallPipeline)
	PipelineSlug string         `json:"pipeline_slug,omitempty"`
	NestedInputs map[string]any `json:"inputs,omitempty"`

	// crewship fields (Type == StepCrewship). Action is a namespaced verb
	// ("issue.comment") from the registry in crewship_step.go; Args are the
	// verb's arguments, template-rendered before dispatch. Both sit at the
	// step level rather than in a body object, like agent_run's prompt and
	// call_pipeline's pipeline_slug — the two other kinds whose whole payload
	// is one identifier plus its arguments.
	Action string         `json:"action,omitempty"`
	Args   map[string]any `json:"args,omitempty"`

	// http fields (only populated when Type == StepHTTP).
	// HTTP steps run a single outbound HTTP call without invoking
	// any agent — useful for non-LLM workflow steps (Slack post,
	// terraform plan webhook, status check). The runtime resolves
	// CredentialRef against the workspace's credentials and injects
	// the token into Headers (e.g. Authorization: Bearer <token>).
	HTTP *HTTPStep `json:"http,omitempty"`

	// code fields (Type == StepCode). Executes a script in a
	// short-lived sandbox container with the agent's existing
	// network/credential boundaries.
	Code *CodeStep `json:"code,omitempty"`

	// wait fields (Type == StepWait). Pauses the pipeline until
	// the configured condition resolves: human approval, datetime,
	// or event signal.
	Wait *WaitStep `json:"wait,omitempty"`

	// transform fields (Type == StepTransform). Pure-Go data
	// reshaping between steps — jq-style projection over a previous
	// step's output, no LLM, no network.
	Transform *TransformStep `json:"transform,omitempty"`

	// notify fields (Type == StepNotify). Non-blocking inbox message —
	// pushes a rendered progress/result update to a recipient mid-run,
	// then continues. The push, author-controlled complement to
	// wait:approval (which blocks).
	Notify *NotifyStep `json:"notify,omitempty"`

	// script fields (Type == StepScript). Execs a bundled script in the
	// crew's own container — deterministic, token-zero (no LLM). The
	// first-class replacement for "agent_run whose prompt tells the LLM
	// to shell out to a script": faster, cheaper, and reproducible.
	Script *ScriptStep `json:"script,omitempty"`

	// query fields (Type == StepQuery). A deterministic, read-only
	// aggregate query over the run's own workspace's operational data —
	// no LLM, no network egress. Powers the workspace-digest routine
	// template (#1422 item 4): query pipeline_runs → notify. See
	// QueryStep.
	Query *QueryStep `json:"query,omitempty"`

	// Hooks are per-step lifecycle steps (Wave 4.1): before runs ahead
	// of this step (its failure fails the step), after runs once this
	// step completes. Same deterministic-side-channel restriction as
	// routine hooks — code | http | transform only.
	Hooks *StepHooks `json:"hooks,omitempty"`

	// foreach fields (Type == StepForeach). Fan out a body of steps over
	// each element of a JSON array with bounded concurrency, collecting the
	// per-item outputs into a JSON array as this step's output.
	Foreach *ForeachStep `json:"foreach,omitempty"`

	// StateWrite persists cross-run routine state (#1420): a map of state
	// key → template, rendered AFTER this step completes (so a value can
	// reference the step's own output) and upserted into the routine's
	// per-schedule state bucket. The next run of the same routine on the
	// same schedule reads it back via {{ routine.state.<key> }} — the
	// watermark ("last processed id/timestamp") primitive. Any step type
	// may declare it; writes are best-effort and never fail the step.
	StateWrite map[string]string `json:"state_write,omitempty"`
}

// ForeachStep fans a body of steps out over a JSON array (#1419, part 1).
// Items is a template that must render to a JSON array (typically
// {{ inputs.urls }} or {{ steps.fetch.output }}); each element is bound into
// the body's render context under the `As` name (default "item") so a body
// step reads it as {{ inputs.item }} / {{ inputs.item.field }}. Body steps
// run per item — sequentially within an item, in parallel ACROSS items up to
// Parallelism (bounded by dagWaveConcurrency, reusing the same wave semaphore
// discipline so a wide fan-out can't stampede the provider). Each item's LAST
// body step output is the item result; the step output is the JSON array of
// those results in input order. Per-item retry rides on each body step's own
// retry policy; cost is summed across items and attributed to the foreach step
// (so max_cost_usd still bounds the whole fan-out).
//
// Body steps may reference upstream (pre-foreach) step outputs and their own
// prior body steps. wait / call_pipeline / nested foreach are rejected at save
// time — the fan-out is a bounded, self-contained unit, not a place to park or
// recurse.
type ForeachStep struct {
	// Items is a template rendering to a JSON array. Required.
	Items string `json:"items"`
	// As names the per-item variable bound into the body render context as
	// inputs.<as>. Default "item".
	As string `json:"as,omitempty"`
	// Parallelism caps concurrent item executions. 0 (default) uses the
	// shared wave concurrency (dagWaveConcurrency); 1 forces sequential;
	// values above the wave cap are clamped to it.
	Parallelism int `json:"parallelism,omitempty"`
	// Steps is the per-item body. At least one step required.
	Steps []Step `json:"steps"`
}

// StepHooks wraps a single step with before/after lifecycle steps.
type StepHooks struct {
	Before *Step `json:"before,omitempty"`
	After  *Step `json:"after,omitempty"`
}

// RoutineHooks are the routine-level lifecycle steps (Wave 4.1). Each is
// an ordinary Step restricted to deterministic side-channel types
// (code | http | transform). BeforeAll runs before the main steps and
// aborts the run on failure; AfterAll runs after a COMPLETED run;
// OnFailure runs after a FAILED run. After/OnFailure are best-effort.
type RoutineHooks struct {
	BeforeAll *Step `json:"before_all,omitempty"`
	AfterAll  *Step `json:"after_all,omitempty"`
	OnFailure *Step `json:"on_failure,omitempty"`
}

// HTTPStep is an outbound HTTP call. Method + URL are required;
// Body + Headers + CredentialRef are optional. The runtime applies
// template substitution to URL, Body, and header VALUES so callers
// can thread inputs and previous step outputs into the request.
//
// Security: the URL host is checked against the workspace's egress
// allowlist (already enforced by the sidecar proxy on agent_run
// steps; the pipeline runtime applies the same gate so a malicious
// pipeline can't exfiltrate via http step). CredentialRef is
// type-matched (e.g. "stripe", "slack") so a marketplace template
// references credentials by purpose, never by ID.
type HTTPStep struct {
	Method        string            `json:"method"` // GET | POST | PUT | PATCH | DELETE
	URL           string            `json:"url"`    // template-substituted before request
	Headers       map[string]string `json:"headers,omitempty"`
	Body          string            `json:"body,omitempty"` // template-substituted; raw string (caller controls JSON-encoding)
	CredentialRef *CredentialRef    `json:"credential_ref,omitempty"`
	// SuccessCodes is the set of HTTP status codes considered a
	// successful response. Default: [200,201,202,204]. Anything
	// outside the set triggers OnFail / escalate logic.
	SuccessCodes []int `json:"success_codes,omitempty"`
	// MaxResponseBytes caps how much of the body the executor
	// reads back into the step output (output flows downstream as
	// {{ steps.X.output }}). Default 1 MB; large responses are
	// truncated with a clear marker so a pipeline doesn't OOM on
	// a runaway endpoint.
	MaxResponseBytes int `json:"max_response_bytes,omitempty"`
}

// CredentialRef points at a workspace credential by TYPE (purpose),
// not by ID. The runtime resolves type → active credential at run
// time. InjectAs controls how the credential value reaches the
// request: "bearer" (Authorization: Bearer <value>), "header" with
// HeaderName, or "query" with QueryName.
type CredentialRef struct {
	Type       string `json:"type"`
	InjectAs   string `json:"inject_as,omitempty"`   // bearer | header | query (default bearer)
	HeaderName string `json:"header_name,omitempty"` // when InjectAs == header
	QueryName  string `json:"query_name,omitempty"`  // when InjectAs == query
}

// CodeStep evaluates author-written CEL or expr with typed runtime data.
// These wired runtimes perform no I/O. Python, Go and bash are reserved;
// author validation rejects them until a sandbox runner is wired.
type CodeStep struct {
	Runtime string `json:"runtime"` // expr | cel; shell runtimes are reserved and unwired
	Version string `json:"version,omitempty"`
	Code    string `json:"code"`
	// Env is additional environment variables passed to the
	// process (in addition to inputs.* which are auto-mapped to
	// CREWSHIP_INPUT_<NAME>).
	Env map[string]string `json:"env,omitempty"`
}

// ScriptStep execs a BUNDLED script that already lives in the crew's shared
// dir (delivered with the routine / via `crewship crew files save`) inside the
// crew's own container. Unlike CodeStep (inline source, sandbox runtime), a
// script step points at a real file — the right shape for a multi-file program
// with dependencies (e.g. a PDF parser). It is deterministic and token-zero.
//
// Path resolves under /crew/shared (traversal + absolute-escape rejected).
// Interpreter is inferred from the extension (.py→python3, .sh→bash, …) unless
// set explicitly. Args + Env values are template-substituted like an agent_run
// prompt; declared inputs also flow as CREWSHIP_INPUT_<NAME>. Interpreter, path
// and args are assembled into an argv (no shell), so args cannot inject.
//
// Security: the crew container is already hardened (non-root 1001, cap-drop
// ALL, no-new-privileges, read-only rootfs) — the same sandbox the crew's
// agents run in. Caveat: per-step egress is NOT enforced at exec (only http
// steps honor egress_targets); a script inherits the container's global
// network policy.
type ScriptStep struct {
	Path        string            `json:"path"`                  // under /crew/shared, e.g. "scripts/parse_vypis.py"
	Interpreter string            `json:"interpreter,omitempty"` // e.g. python3 | bash | node; default inferred from extension
	Args        []string          `json:"args,omitempty"`        // template-substituted; passed as argv
	Env         map[string]string `json:"env,omitempty"`         // template-substituted values
}

// WaitStep pauses the run until the configured condition resolves.
// Three kinds in MVP: human approval (token in DB, UI completes),
// datetime (sleep until ISO timestamp), event (waits for a journal
// event matching the filter).
//
// Wait steps don't burn tokens — they're a pure scheduler primitive
// in the runtime. Long waits (>1 h) survive process restart via the
// pipeline_runs DB row's saved cursor. The executor parks the
// goroutine on a condition channel and resumes when the waitpoint
// fires.
type WaitStep struct {
	DecisionForm *DecisionForm `json:"decision_form,omitempty"`
	Kind         string        `json:"kind"` // approval | datetime | event
	// approval fields
	ApprovalPrompt string `json:"approval_prompt,omitempty"`
	// ApprovalTitle is the one-line label the inbox row carries — what
	// this approval would DO, e.g. "Scale payments-api to 12 replicas".
	// Templated like ApprovalPrompt, so `Approve: {{ inputs.action }}`
	// yields a different row per run.
	//
	// Without it the inbox falls back to the first line of the prompt,
	// which is authored boilerplate and therefore identical on every
	// invocation: three pending approvals for a credential rotation, a
	// bucket deletion and a scale-out all read "Approve this production
	// action?" and cannot be told apart in the list.
	ApprovalTitle string `json:"approval_title,omitempty"`
	// RiskLevel is author-declared, never inferred. "destructive" marks
	// an approval whose action cannot be undone by re-running it.
	//
	// Deliberately not derived from the prompt text: a heuristic that
	// looks for "delete" is wrong in both directions, and the direction
	// that matters — calling a destructive action normal — fails silently.
	// Empty means "normal"; see RiskLevels for the accepted set.
	//
	// Unrelated to internal/pipeline/risk.go, which scores a routine at
	// SAVE time to decide whether it needs approval to exist at all. This
	// describes one step's blast radius at RUN time.
	RiskLevel string `json:"risk_level,omitempty"`
	// datetime fields
	Until string `json:"until,omitempty"` // RFC3339 or template
	// event fields
	EventType string `json:"event_type,omitempty"`
	// EventFilter is a conjunction of `path == value` terms over a JSON signal
	// payload (syntax: see event_filter.go). A signal that does not match is
	// not delivered to this wait. Empty accepts any signal.
	EventFilter string `json:"event_filter,omitempty"`
	// CorrelationKey (templated) lets a signed webhook configured for signal
	// delivery find this parked wait by value instead of by run id.
	CorrelationKey string `json:"correlation_key,omitempty"`
	// TimeoutSec is the documented wait-body alias for timeout_seconds.
	// A positive timeout_seconds on the step takes precedence. Zero uses
	// the kind's default (24h for approval, 1h for event).
	TimeoutSec int `json:"timeout_sec,omitempty"`
}

// RiskLevels is the accepted vocabulary for WaitStep.RiskLevel, in
// increasing blast radius. Deliberately two values, not a scale: the
// only question a reader of an inbox row needs answered is whether
// approving this can be taken back, and a five-point scale invites
// authors to split hairs the surface cannot render.
//
// "" (unset) means normal — a routine written before this field existed
// is not silently marked risky.
var RiskLevels = []string{"normal", "destructive"}

// ValidRiskLevel reports whether s is one of RiskLevels. Empty is
// handled by the caller, which treats it as "normal".
func ValidRiskLevel(s string) bool {
	for _, r := range RiskLevels {
		if s == r {
			return true
		}
	}
	return false
}

// TransformStep is pure-Go data reshaping. No LLM, no network,
// fully deterministic. Useful for wiring step outputs together
// without calling another agent_run just to format JSON.
//
// Expression supports identity, field/array paths and the standalone
// length, keys, tostring, @json and tojson operations. Arithmetic and
// pipelines are not supported; use a code step for computation.
// The shared parser and evaluator live in runner_transform.go.
type TransformStep struct {
	Input      string `json:"input"`      // template-substituted; usually {{ steps.X.output }}
	Expression string `json:"expression"` // field/array path or standalone supported operation
}

// NotifyStep is a non-blocking inbox notification (Type == StepNotify).
// It renders a title/body from the run context and posts a `message` to a
// recipient's inbox mid-run, then continues — the push, author-controlled
// complement to wait:approval (which blocks). Multiple notify steps may
// appear anywhere in the DAG (progress updates + a final result). Delivery
// is best-effort: a notification that can't be written never fails the run
// (the routine's actual work is already done). See docs/guides + #842.
type NotifyStep struct {
	// To selects the recipient, resolved server-side against the run's
	// workspace. One of:
	//   - "workspace" (or empty) — anyone in the workspace (the default)
	//   - "trigger" — the user who triggered the run; falls back to
	//     workspace when the run has no attributed user (e.g. scheduled)
	//   - "user:<id>" — a specific workspace member
	//   - "role:OWNER" / "role:MANAGER" — everyone with that role
	// Template-substituted, so authors can target dynamically
	// (e.g. "user:{{ inputs.assignee }}").
	To string `json:"to"`
	// Title is the inbox card title (rendered, secret-redacted, truncated).
	Title string `json:"title,omitempty"`
	// Body is the markdown body (rendered, secret-redacted). At least one
	// of Title/Body must be set.
	Body string `json:"body,omitempty"`
	// Priority is urgent|high|medium|low. Empty defaults to medium.
	Priority string `json:"priority,omitempty"`
	// Category names the notification category this notice routes under —
	// one of notify.AllCategories, e.g. "routines.failed".
	//
	// Without it every notify step emitted inbox kind "message", which the
	// router labels chat.replies, so "the nightly deploy failed" and "here
	// is your weekly digest" arrived under the same category and the
	// preference matrix people tune was invisible to the author who knows
	// what the event actually is.
	//
	// It is a ROUTING LABEL, not a privilege: it selects which row of a
	// recipient's matrix the notice is matched against, and every row stays
	// opt-in per user. Empty keeps the previous behaviour.
	Category string `json:"category,omitempty"`
}

// QueryStep is a deterministic, read-only aggregate query over the run's
// own workspace's operational data (Type == StepQuery, #1422 item 4). No
// LLM, no network egress — the runner queries the database directly and
// scopes strictly to RunInput.WorkspaceID, so a routine can never read
// another tenant's data regardless of what it's authored to ask for.
type QueryStep struct {
	// Source selects "pipeline_runs" (workspace history) or "assigned_issues"
	// (a boolean candidate-work signal for the persisted author agent).
	Source string `json:"source"`
	// WindowHours bounds the query to rows from the trailing N hours.
	// Default 24 when zero; capped at 720 (30 days) regardless of what's
	// authored, so a misconfigured digest can't force an unbounded scan.
	WindowHours int `json:"window_hours,omitempty"`
}

// StepType is the closed set of step kinds the executor recognises.
// Adding a new kind requires updating the parser, the executor switch,
// and the runtime tier resolver. Keep the list short and well-tested.
type StepType string

const (
	StepAgentRun     StepType = "agent_run"
	StepCallPipeline StepType = "call_pipeline"
	StepHTTP         StepType = "http"
	StepCode         StepType = "code"
	StepWait         StepType = "wait"
	StepTransform    StepType = "transform"
	StepNotify       StepType = "notify"
	StepScript       StepType = "script"
	StepQuery        StepType = "query"
	StepForeach      StepType = "foreach"
	StepCrewship     StepType = "crewship"
)

// Complexity tags a step's reasoning depth, mapping to a workspace-
// configured adapter+model pair. Workspace defaults: trivial→Haiku,
// fast→Haiku w/ Sonnet fallback, moderate→Sonnet, smart→Opus.
//
// Steps without a complexity tag fall back to "moderate" — the safe
// middle ground that handles most real work without overspending.
type Complexity string

const (
	ComplexityTrivial  Complexity = "trivial"
	ComplexityFast     Complexity = "fast"
	ComplexityModerate Complexity = "moderate"
	ComplexitySmart    Complexity = "smart"
)

// OnFailAction governs what happens when a step's output fails its
// validation gate. escalate_tier is the most useful default for the
// two-tier execution story: try cheaper model first, escalate to a
// smarter one only when the output proves the cheaper one couldn't
// hack it.
type OnFailAction string

const (
	OnFailEscalateTier OnFailAction = "escalate_tier"
	OnFailAbort        OnFailAction = "abort"
	// OnFailRetryStep is author-friendly sugar: a step that declares
	// `on_fail: retry_step` but no explicit `retry:` block is given the
	// DEFAULT retry policy (see defaultRetryPolicy) at the runStepWithRetry
	// chokepoint. It covers the common "just retry this on a transient blip"
	// case without spelling out max_attempts/backoff. For the validation /
	// outcomes gate (a non-transient failure), retry_step is normalised to
	// escalate_tier — the retry budget is for EXECUTION errors, not for
	// re-running an output that failed its schema/rubric gate unchanged.
	OnFailRetryStep OnFailAction = "retry_step"
)

// RetryPolicy controls how the executor retries a failed step. This
// is distinct from OnFail: OnFail kicks in after VALIDATION failure
// (output didn't match the gate), Retry kicks in after the step
// EXECUTION returned an error (HTTP 5xx, code timeout, network blip,
// transient agent crash). Retry exhausts before OnFail engages, so
// a step with both Retry=3 and OnFail=escalate_tier tries the same
// tier 3 times then bumps tier on validation fail.
//
// The retry loop is also cost-aware: if the run's accumulated cost
// would breach DSL.MaxCostUSD, the loop stops mid-retry rather than
// burning the rest of the budget on attempts that can't be afforded.
//
// RetryOn is an optional CEL predicate deciding whether a given error
// is retryable. The expression sees two variables:
//   - error     (string) — the error message
//   - transient (bool)   — whether the platform classifies it as a
//     transient upstream failure (429 / 5xx / timeout / net blip)
//
// It must evaluate to bool. Empty = retry on ANY error. Examples:
//
//	retry_on: 'transient'                         // shorthand for the built-in classifier
//	retry_on: 'error.contains("429")'             // only rate limits
//	retry_on: 'error.matches("(?i)timeout|5\\d\\d")'  // case-insensitive
type RetryPolicy struct {
	MaxAttempts int            `json:"max_attempts"`
	Backoff     *BackoffPolicy `json:"backoff,omitempty"`
	RetryOn     string         `json:"retry_on,omitempty"` // CEL predicate; empty = retry any error
}

// BackoffPolicy tunes the delay between retry attempts. The first
// retry waits MinMs; each subsequent delay is multiplied by Factor and
// clamped at MaxMs. With Jitter (the default), the ACTUAL sleep is
// uniform in [0, delay) — full jitter, so N agents that all trip the
// same upstream 429 don't retry in lockstep and stampede the recovery
// moment (AWS "Exponential Backoff And Jitter"). Factor 1.0 = constant.
//
// Zero-value fields fall back to the package defaults
// (defaultBackoffMinMs / defaultBackoffMaxMs / defaultBackoffFactor).
type BackoffPolicy struct {
	MinMs  int     `json:"min_ms,omitempty"` // first retry delay; default 1000
	MaxMs  int     `json:"max_ms,omitempty"` // delay ceiling; default 60000
	Factor float64 `json:"factor,omitempty"` // growth per attempt; default 2.0 (1.0 = constant)
	Jitter *bool   `json:"jitter,omitempty"` // full jitter in [0, delay); default true
}

// Validation gates a step's output before its result is exposed to
// downstream steps. Schema is a JSON Schema (draft 2020-12 subset);
// the must_not_contain / must_contain extensions catch common LLM
// failure modes (refusals, leaked credentials) that schemas alone
// don't easily express.
type Validation struct {
	Schema         json.RawMessage `json:"schema,omitempty"`
	MustNotContain []string        `json:"must_not_contain,omitempty"`
	MustContain    []string        `json:"must_contain,omitempty"`
	MinLength      *int            `json:"min_length,omitempty"`
	MaxLength      *int            `json:"max_length,omitempty"`
}

// Outcomes is rubric-based output evaluation by a separate grader
// agent. It runs AFTER the step's structural Validation passes (so
// cheap byte-level checks short-circuit before we burn LLM tokens
// on grading), and can iterate the worker if the rubric isn't met.
//
// Crewship's answer to Anthropic's Managed Agents "outcomes" feature
// (announced May 6, 2026 at Code with Claude). Same shape, but
// because our runtime is multi-CLI, the grader can be a different
// CLI adapter than the worker — Opus authors, Haiku grades.
//
// Crucially, the grader is an AGENT in the author crew (referenced
// by slug, just like StepAgentRun.AgentSlug), not a raw LLM call.
// That preserves Pavel's "no API keys" model: the grader auths via
// its own CLI tool, the same way every other Crewship agent does.
//
// On rubric failure, abort stops the step; escalate_tier and retry_step
// try the next configured worker tier with the checker's feedback. A positive
// MaxIterations caps tier attempts; omitted/zero preserves legacy traversal.
type Outcomes struct {
	// Required fails closed when the grader cannot establish a verdict.
	// Omitted preserves legacy advisory behavior on infrastructure errors.
	Required bool `json:"required,omitempty"`
	// Criteria are the named pass/fail rules the grader evaluates
	// against. Each Rule is a natural-language statement; the grader
	// agent reads them all in one prompt and returns structured
	// pass/fail per criterion. Keep them few (5–10) and well-scoped
	// — long lists turn the grader into a hallucination machine.
	Criteria []OutcomeCriterion `json:"criteria"`
	// GraderAgentSlug names the agent that runs the rubric eval.
	// MUST be a slug in the pipeline's AUTHOR crew. Resolves the
	// same way as StepAgentRun.AgentSlug — security boundary is
	// identical.
	GraderAgentSlug string `json:"grader_agent_slug"`
	// MaxIterations caps worker/checker model tiers per execution attempt.
	// Zero means all configured tiers. It never creates an extra same-tier
	// revision, and transport/step retries have their own budgets.
	MaxIterations int `json:"max_iterations,omitempty"`
	// OnFail is what the executor does when the rubric ultimately
	// can't be satisfied (after configured tiers exhausted). Defaults
	// to OnFailAbort — never propagate unrubric'd output downstream.
	OnFail OnFailAction `json:"on_fail,omitempty"`
}

// OutcomeCriterion is one named rubric entry. Name is a stable
// identifier the grader returns in its verdict; Rule is the
// human-readable statement the grader evaluates.
//
// Examples:
//
//	{"name":"length",         "rule":"between 100 and 500 characters"}
//	{"name":"tone",           "rule":"professional, no slang"}
//	{"name":"no_hallucinate", "rule":"every fact appears in the inputs"}
type OutcomeCriterion struct {
	Name        string `json:"name"`
	Rule        string `json:"rule"`
	Description string `json:"description,omitempty"` // optional longer-form context for the grader
}

// Pipeline is the persisted record. Mirrors the pipelines table 1:1
// with the JSON columns parsed into typed fields where it helps.
type Pipeline struct {
	ID                   string
	WorkspaceID          string
	Slug                 string
	Name                 string
	Description          string
	DSLVersion           string
	DefinitionJSON       string // raw, source of truth
	DefinitionHash       string // sha256(DefinitionJSON)
	Ephemeral            bool
	WorkspaceVisible     bool
	InvocationCount      int
	LastInvokedAt        *time.Time
	LastInvocationStatus string

	AuthorCrewID  string
	AuthorAgentID string
	AuthorUserID  string
	AuthorChatID  string
	AuthorRunID   string
	AuthoredVia   AuthoredVia
	ImportedFrom  string

	LastTestRunAt     *time.Time
	LastTestRunPassed bool

	ExecutionTierJSON string // empty = use workspace default

	// Status is the governance lifecycle state (migration v128):
	//   active   — live + runnable (default)
	//   proposed — risky agent/user-authored save awaiting MANAGER+ approval
	//   disabled — admin airbag; run gate refuses, in-flight runs cancelled
	Status string

	// MonthlyBudgetUSD is an opt-in workspace-operator-set spend cap for
	// this routine, aggregated across every run in the current calendar
	// month (migration v156, #1422 item 3). 0 = no budget set. Distinct
	// from DSL.MaxCostUSD, which is a per-run hard gate authored into the
	// definition itself — this is an external monthly cap set out-of-band
	// via UpdateBudget, never touched by Save.
	MonthlyBudgetUSD float64

	// Icon and Color are pure presentation — the crew-icon name and
	// gradient-palette id a routine renders with. They live in columns
	// rather than in the definition because definition_json is hashed
	// into DefinitionHash, which pipeline_versions is keyed on and the
	// HMAC save_token binds to: putting an icon in there would mint a
	// new routine VERSION every time someone recoloured a row. Empty =
	// unset; the UI derives a stable icon from the slug in that case.
	Icon  string
	Color string

	CreatedAt time.Time
	UpdatedAt time.Time
	DeletedAt *time.Time
}

// AuthoredVia tracks the provenance of a pipeline. The CHECK constraint
// on the column matches this enum — keep them in sync.
type AuthoredVia string

const (
	AuthoredViaAgent    AuthoredVia = "agent_tool_call"
	AuthoredViaUser     AuthoredVia = "user_api"
	AuthoredViaImported AuthoredVia = "imported"
	AuthoredViaSeed     AuthoredVia = "seed"
)

// AuthorMeta captures everything we know about who/where/how a
// pipeline was created. Passed to Save so all the provenance fields
// land in one row write.
type AuthorMeta struct {
	CrewID      string
	AgentID     string
	UserID      string
	ChatID      string
	RunID       string
	Via         AuthoredVia
	ImportedURL string
}

// SaveInput is the payload a caller (sidecar or user-facing API) hands
// to Store.Save. The store enforces author metadata, hash, and the
// test-run gate; the caller owns the raw DSL JSON + parsed slug.
type SaveInput struct {
	// ApprovedBy is the person whose save approves the version when it goes
	// live; Author.UserID when empty.
	ApprovedBy string `json:"-"`
	// OwnerCrewID, when set, is the only crew whose live routine this save may
	// replace, "" being a routine without one; anything else is
	// ErrOwnerCrewMismatch. A person's save leaves it nil, because a person may
	// move a routine between crews.
	OwnerCrewID *string `json:"-"`
	// Agent, when set, marks the save as an agent's.
	Agent *ScheduleAgent `json:"-"`
	// Reviewed, when set, is what the caller's right to this save was checked
	// against; a routine that is no longer that is ErrRoutineChanged.
	Reviewed      *ReviewedRoutine `json:"-"`
	SourceAgentID string
	SourceRunID   string // Token-bound active authoring run, never model-authored.
	ChatOriginID  string `json:"-"` // Server-owned inherited chat authority; never authored metadata.
	// leavesQuestion is bindSaveOrigin's answer: a person, or an agent from an
	// ordinary message, saves the content outside a question about a page.
	leavesQuestion bool
	Publication    *DraftPublication
	WorkspaceID    string
	Slug           string
	Name           string
	Description    string
	// PreserveDescription makes an update PATCH-like: keep the existing
	// description rather than treating an omitted request field as a clear.
	// Inserts still use Description, because there is no prior value to keep.
	PreserveDescription bool
	// Expected is what the editor started from. When it no longer matches the
	// stored routine the save writes nothing and returns ChangedElsewhereError.
	// Nil saves unconditionally.
	Expected       *ExpectedState
	DSLVersion     string
	DefinitionJSON string
	Author         AuthorMeta
	// LastTestRunAt + LastTestRunPassed are written when the save
	// handler has confirmed a test_run within the gate window. The
	// store does NOT enforce the freshness rule itself — the handler
	// does, because the gate is policy, not persistence.
	// LastTestRunAt + LastTestRunPassed encode "the caller already
	// ran the test_run gate and these are its results". The store's
	// Save method does NOT trust these naively: it validates the
	// timestamp is recent (within testRunFreshness) AND not in the
	// future, both against time.Now() server-side. Callers cannot
	// mint a passing gate by claiming a fake distant-future
	// timestamp — the server's clock is the source of truth for
	// freshness.
	//
	// THREAT MODEL: a malicious in-process caller can still set
	// LastTestRunPassed=true + LastTestRunAt=now() and bypass the
	// real test_run. RBAC mitigates this for the user-facing save
	// path (MANAGER+ role required, skip_test_gate OWNER/ADMIN
	// only); the sidecar internal path is bound by X-Internal-Token
	// shared with the server process so a non-Crewship process can't
	// reach it. A future enhancement (tracked in the routines
	// follow-up) replaces this with a signed save_token returned by
	// /test_run that Save validates via HMAC, removing the trust
	// requirement on the body entirely.
	LastTestRunAt     *time.Time
	LastTestRunPassed bool
	// ExecutionTierJSON optional override of workspace tier mapping.
	// Empty string ("") means "use workspace default".
	ExecutionTierJSON string
	// Status is the governance lifecycle state to persist. Empty defaults
	// to 'active' (live). The save handlers set 'proposed' for risky
	// agent/user-authored routines so they enter the maker-checker queue.
	Status string
	// ChangeSummary is an optional one-line provenance note stored on the
	// pipeline_versions row (rendered by the versions UI and `routine
	// versions`). `routine iterate` writes its round/score here
	// ("iterate round 2: score 74→88"); empty persists as NULL.
	ChangeSummary string
}

// TriggerKind is the trigger kind an atomic routine save can create
// alongside the routine + version (PRD-ISSUES-AND-ROUTINES-2026 §13.1,
// work package B8, #2359). Only "schedule" persists anything today;
// webhook and automation-binding triggers are left for a follow-up (noted
// in the routine-author skill and docs) — see TriggerInput.
type TriggerKind string

const (
	// TriggerKindSchedule creates a cron-driven pipeline_schedules row.
	TriggerKindSchedule TriggerKind = "schedule"
	TriggerKindOnce     TriggerKind = "once"
	// TriggerKindManual is an explicit no-op: the caller is stating the
	// routine intentionally has no trigger, distinct from simply omitting
	// the field (F17's "warning on the routine page" reads that
	// distinction; it is a frontend concern outside B8).
	TriggerKindManual TriggerKind = "manual"
)

// TriggerInput is the trigger optionally accompanying a routine save. When
// non-nil and Kind == TriggerKindSchedule, Store.SaveWithTrigger creates
// the routine, its version, AND this trigger in one transaction: all three
// exist afterward, or none do (B8's atomicity accept line).
type TriggerInput struct {
	Kind   TriggerKind
	FireAt time.Time

	// Schedule fields, used when Kind == TriggerKindSchedule. Mirrors the
	// subset of SaveScheduleInput an authoring call can set; wake gates and
	// version pinning are edited later through the schedule endpoints
	// (B9's reliability editor), not at atomic-authoring time.
	Name                   string
	CronExpr               string
	Timezone               string
	CatchupPolicy          string
	MaxConsecutiveFailures int
	Inputs                 map[string]any

	// Activation is TriggerActivationActive (the default) to fire on its
	// normal cadence immediately, or TriggerActivationDraft to create the
	// trigger disabled and let the caller raise a single approval item —
	// the store has no notion of inbox items, so raising it is the API
	// handler's job (see internal/api's propose-trigger-activation code).
	Activation string

	// CreatorKind / CreatorUserID are who is saving the trigger's schedule
	// (see Schedule.CreatorKind), set by the API from the verified request
	// only. Zero means unknown: the schedule then reaches no artifact.
	CreatorKind   string `json:"-"`
	CreatorUserID string `json:"-"`

	// Agent is set when an agent saves the routine.
	Agent *ScheduleAgent `json:"-"`
	// Kept is set by the save when it left the routine's schedule as it was.
	Kept *ScheduleKept `json:"-"`
}

// ListFilters narrows a Store.List query. Zero value = "all
// non-deleted, workspace-visible, non-ephemeral pipelines for the
// workspace, sorted by invocation_count DESC then name ASC".
type ListFilters struct {
	WorkspaceID      string
	IncludeEphemeral bool
	IncludeHidden    bool // include workspace_visible=false
	AuthorCrewID     string
	// Status optionally filters by governance lifecycle state
	// (active | proposed | disabled). Empty = all states.
	Status  string
	Limit   int
	Offset  int
	OrderBy ListOrder
}

// ListOrder controls the ordering in Store.List. Default
// (zero-value) is OrderByPopularity which sorts by invocation_count
// DESC — the natural "show me the pipelines my crews actually use"
// view.
type ListOrder int

const (
	OrderByPopularity ListOrder = iota
	OrderByRecent
	OrderByName
)

// RunMode controls whether the executor performs side effects or just
// reports what it would have done.
//
//   - ModeRun: live invocation. Agents are called, side effects
//     happen, journal entries land, invocation_count increments.
//     This is the ONLY real-execution mode — you cannot run an agent
//     "dry" (it executes arbitrary scripts whose side effects can't
//     be intercepted), so a real run is always ModeRun.
//   - ModeDryRun: no agent invocation. Templates are rendered against
//     inputs, the executor walks the step list and reports what it
//     WOULD have done (Ansible --check). Returns a structured
//     "would_execute" report (plus the declared manifest on the API
//     surface). No journal entries beyond a single pipeline.dry_run
//     audit row. A dry_run is an honest STATIC plan, NOT a proof the
//     run will succeed. It also backs the internal save-gate's
//     fast structural+template validation of a draft.
type RunMode string

const (
	ModeRun    RunMode = "run"
	ModeDryRun RunMode = "dry_run"
)

// AgentRunner is the narrow contract the executor needs from the
// orchestrator. The pipeline package depends on this interface
// rather than on internal/orchestrator directly so:
//  1. Tests can inject a deterministic mock without spinning up a
//     real Docker container.
//  2. The orchestrator package owns the wire-up adapter (in a
//     separate file) and pipeline stays a leaf package.
//  3. Future runtimes (e.g. local-only agent execution via Ollama)
//     can satisfy the same interface.
//
// RunStep is synchronous from the executor's POV: it blocks until
// the step finishes, returning the agent's final output as a string.
// The orchestrator implementation buffers streaming events
// internally and only returns once the run reaches a terminal state.
type AgentRunner interface {
	RunStep(ctx context.Context, req AgentStepRequest) (AgentStepResult, error)
}

// AgentStepRequest is the input to AgentRunner.RunStep. WorkspaceID
// + AuthorCrewID + AgentSlug uniquely identify which agent to
// invoke; the runner is responsible for translating slug → agent
// row in the author crew (this is where author-crew-context
// execution actually takes effect).
type AgentStepRequest struct {
	ChatOriginID  string `json:"-"` // Server-owned inherited chat authority; never authored metadata.
	WorkspaceID   string
	AuthorCrewID  string
	AgentSlug     string
	Adapter       string
	Model         string
	ModelOverride string `json:"-"` // Authored pin, retaining bare versus adapter:model intent.
	Prompt        string
	TimeoutSec    int
	// Provenance for the orchestrator's own journal/audit:
	PipelineID   string
	PipelineSlug string
	// PipelineName is the routine's display name, carried only so the
	// synthetic per-step chat can be TITLED with it. Without it the title
	// reads "Pipeline pln_cmtem1pwz000d3e744992 · step summarize" — an id
	// nobody can match to a routine by eye, in a list a person reads.
	// Empty falls back to the id, which is what every run before this
	// field produced.
	PipelineName    string
	PipelineRunID   string
	StepID          string
	InvokingCrewID  string
	InvokingAgentID string

	// Who started the run, copied from RunInput by the executor only. They
	// decide whether a step may get an artifact run capability (#5339): only
	// a run a person started directly, never an agent, a call_pipeline
	// expansion, a schedule, a webhook or an automation. Host-only.
	InvokingUserID      string       `json:"-"`
	InvocationAuthority string       `json:"-"`
	TriggeredVia        TriggeredVia `json:"-"`
	// AuthorAgentID is the agent that authored the routine, if any; a
	// routine an agent wrote never gets a capability, whoever runs it.
	AuthorAgentID string `json:"-"`
	// TriggeredByID and ArtifactScheduleID (see RunInput) let a step of a
	// schedule's own fire be judged by that schedule's creator.
	TriggeredByID      string `json:"-"`
	ArtifactScheduleID string `json:"-"`
	// StartedByUserID is the person who started this work (see
	// RunInput.startedByUser). Host-only.
	StartedByUserID string `json:"-"`
	// ReplayOf is the run this run repeats, "" when it is no replay.
	ReplayOf string `json:"-"`
	// StillAgreed returns the AgentAccess.Hash a person agreed to, or an error
	// when that no longer holds. A runner asks after every wait and before it
	// hands the prompt over, and refuses (ErrAgentAccessChanged) an agent that
	// has another one. nil when nobody had to agree.
	StillAgreed func(context.Context) (string, error) `json:"-"`

	// InputGuardAction is the lookout.GuardAction value derived from the
	// routine's DSL.Guardrails.Input.PromptInjection.Action. Plain string
	// here so this package doesn't import lookout (would create a cycle
	// through the executor's runner). Empty leaves the lookout default
	// (block on high-severity match).
	InputGuardAction string

	// Attempt is the 1-based same-tier transient-retry attempt this call
	// represents (set by runRunnerWithTransientRetry). It flows into the
	// container-ready journal payload so the two records a retried step
	// produces for the same step_id are distinguishable. 0 = not tracked
	// (a direct RunStep call outside the executor's retry loop).
	Attempt int
}

// AgentStepResult is the executor's view of a completed step. The
// orchestrator collects token counts + cost via its existing
// paymaster middleware; the pipeline package does not double-count.
type AgentStepResult struct {
	EffectiveModel   string `json:"effective_model,omitempty"` // Native init model, falling back to the actual adapter request.
	EffectiveAdapter string `json:"effective_adapter,omitempty"`
	AgentWaitMs      int64  // time waiting for the shared agent lock, including aborted waits
	Output           string // final assistant message text
	DurationMs       int64
	CostUSD          float64
	TokensIn         int
	TokensOut        int
}

// PipelineResolver is how the executor looks up a pipeline by slug
// when it encounters a call_pipeline step. Implemented by *Store
// for production; tests can pass a fake to exercise composition
// paths without DB writes.
type PipelineResolver interface {
	GetBySlug(ctx context.Context, workspaceID, slug string) (*Pipeline, error)
}

// RunResult is what Executor.Run returns to the caller. Output
// holds the final step's output; StepOutputs holds every step's
// output by ID for richer caller logic. WouldExecute is populated
// only when Mode == ModeDryRun.
type RunResult struct {
	outcomeEvidence map[string]outcomeEvidence // server-only accepted provenance, never authored/output text
	// refusedCall is the called routine, at any depth, whose version nobody
	// approved, when that is what failed the run.
	refusedCall    *VersionRefused
	unreportedStop bool // a step was stopped and nobody was told, see not_sent.go

	RunID        string `json:"run_id"`
	PipelineID   string `json:"pipeline_id"`
	PipelineSlug string `json:"pipeline_slug"`
	// Status is one of:
	//   COMPLETED  — all steps passed
	//   FAILED     — a step errored or its validation/outcome gate
	//                couldn't be satisfied
	//   CANCELLED  — Cancel(runID) called via /runs/{id}/cancel
	//                (or parent context tripped); the run stopped
	//                between steps
	//   DEDUPED    — idempotency key matched a prior run; this
	//                response is a recovery handle, not a fresh
	//                execution. RunID points at the original run.
	//   WAITING    — parked on a human approval (wait step). NON-terminal:
	//                the run released its slot and returned promptly.
	//                Resolving the waitpoint resumes the run to a terminal
	//                state — COMPLETED on approval, or a failure terminal on
	//                rejection / a later step failure / approval timeout.
	//   DRY_RUN_OK — preview mode, nothing actually executed
	Status       string            `json:"status"`
	Output       string            `json:"output"`
	StepOutputs  map[string]string `json:"step_outputs"`
	WouldExecute []DryRunStep      `json:"would_execute,omitempty"`
	DurationMs   int64             `json:"duration_ms"`
	CostUSD      float64           `json:"cost_usd"`
	FailedAtStep string            `json:"failed_at_step,omitempty"` // empty unless Status == FAILED
	ErrorMessage string            `json:"error_message,omitempty"`
	// Deduped is true when the run resolved via an idempotency key
	// hit. Distinct from Status="DEDUPED" so callers can detect
	// dedupe even when they don't pattern-match Status. The Status
	// field is the wire-friendly form; Deduped is the structured
	// flag.
	Deduped bool `json:"deduped,omitempty"`
	// WaitpointToken + CurrentStep are set only when Status == WAITING:
	// the approval token to poll/approve and the wait step the run is
	// parked on. Let callers (CLI, API) surface the handle without a
	// second round-trip.
	WaitpointToken string `json:"waitpoint_token,omitempty"`
	CurrentStep    string `json:"current_step,omitempty"`
}

// DryRunStep is one entry in WouldExecute: what the executor WOULD
// have done at this step in ModeDryRun. Mirrors AgentStepRequest
// but with rendered prompts and resolved tier so a UI / caller
// can inspect exactly what would be sent on a live run.
type DryRunStep struct {
	StepID         string  `json:"step_id"`
	StepType       string  `json:"step_type"`
	WouldCallAgent string  `json:"would_call_agent,omitempty"`
	WouldCallSlug  string  `json:"would_call_pipeline,omitempty"`
	WouldPass      string  `json:"would_pass,omitempty"`
	TierAdapter    string  `json:"tier_adapter,omitempty"`
	TierModel      string  `json:"tier_model,omitempty"`
	EstimatedCost  float64 `json:"estimated_cost_usd,omitempty"`
}
