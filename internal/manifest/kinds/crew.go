// Package kinds — per-kind manifest implementations.
//
// This file implements kind: Crew — the AUTHORING surface for crews.
// Where kind: CrewTemplate is a one-shot DEPLOY of a server-side
// template (no in-place updates, no field-by-field schema), kind: Crew
// is the full-CRUD reference: Create on first apply, Update on drift,
// Unchanged when the declared spec already matches the server.
//
// Relationship to kind: CrewTemplate
// ----------------------------------
//
// Both kinds end up writing rows to the same `crews` table. The
// distinction is provenance + lifecycle:
//
//   - kind: CrewTemplate is "deploy X under name Y" — semantics owned
//     by POST /api/v1/crew-templates/{slug}/deploy. The manifest
//     entry can't author the template body itself.
//   - kind: Crew owns every field of the crew row directly. Operators
//     reach for this when they need to express a crew's runtime
//     image, devcontainer features, mise toolchain, or sidecar
//     services in the same declarative bundle as their projects /
//     labels / routines.
//
// An exported workspace round-trips through `kind: Crew` for crews
// whose slug doesn't match a known template (the common case — most
// operators rename on deploy). `kind: CrewTemplate` only catches the
// heuristic match.
//
// Server endpoints
// ----------------
//
//   - POST   /api/v1/crews              — Create (h.Create in crews_create.go)
//   - PATCH  /api/v1/crews/{crewId}     — Update (h.Update in crews_update.go)
//   - DELETE /api/v1/crews/{crewId}     — Delete (h.Delete in crews_query.go)
//   - GET    /api/v1/crews              — List   (h.List   in crews_query.go)
//
// devcontainer_config column shape
// --------------------------------
//
// The server stores devcontainer config as an OPAQUE JSON string in
// the `devcontainer_config` column. The Create/Update handlers run it
// through devcontainer.ParseBytes (so it must be valid devcontainer.json)
// and auto-inject the common-utils feature on Create when missing —
// but they do NOT enforce any specific top-level schema. The manifest
// layer therefore models the SUBSET of fields operators commonly tweak
// (image, features, env, memory_mb, cpus, post_create_command) as
// first-class YAML fields, and offers a `raw:` escape hatch that
// passes through verbatim.
//
// We assemble the JSON string at Plan time. Round-tripping through
// Export decodes the string back into the typed sub-fields where
// possible and stashes anything else into `raw:` so a future re-apply
// is byte-stable.
//
// mise_config column shape
// ------------------------
//
// Similar story: the server stores `mise_config` as an opaque string
// validated by devcontainer.ParseMiseConfig. The manifest models the
// common `tools: { node: "22" }` map; anything else passes through via
// a passthrough map.
//
// services_json column shape
// --------------------------
//
// Sidecar services serialise to a JSON array of {name, image, env,
// env_refs, ports, volumes, healthcheck} objects. The shape mirrors
// internal/api/crew_services.go's serviceWire — kept in sync because
// the server re-validates it at every write.
package kinds

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/manifest/crewfile"
	"github.com/crewship-ai/crewship/internal/manifest/internalapi"
	"github.com/crewship-ai/crewship/internal/serviceconfig"
)

// CrewFile is one local file to deliver into the crew's shared volume.
// Aliased to the shared leaf type so the standalone kind:Crew path and the
// legacy combined-manifest path carry an identical shape and fence (#921).
type CrewFile = crewfile.File

// ── Constants & shared regex ──────────────────────────────────────────────

const (
	crewAPIVersion = "crewship/v1"
	crewKind       = "Crew"
)

// crewHexColorRe enforces the 6-digit `#RRGGBB` form. The server
// itself accepts any string (the `color` column is `TEXT` with no
// CHECK), but the UI rendering pipeline assumes hex — so we reject
// anything else here rather than silently shipping a broken render
// to the workspace. Note: the existing seeded crews use bare hex
// (e.g. "#3B82F6"), but the example yamls accept palette names
// like "blue" / "green". We tolerate BOTH: any string that ISN'T a
// hex code is treated as a palette token and passed through verbatim
// (the server-side renderer maps it). The hex regex is only used for
// the "looks like hex but isn't valid hex" rejection.
var crewHexColorRe = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

// Bounds for spec.devcontainer.memory_mb / .cpus, mirroring the API tier's
// min/maxCrewContainer* in internal/api/crews_create.go (#1627). Kept as
// local constants because internal/manifest/kinds must not depend on the
// server package; the two sets are small, documented, and change together.
//
// Floors are Docker's own — the daemon refuses a create below 0.01 CPU
// ("Range of CPUs is from 0.01") or 6 MiB, and the resulting error names
// neither the crew nor the field, so a crew configured below either one
// wedges every agent run. Ceilings are typo guards, deliberately far above
// any host we expect to run on. 0 (or an omitted key) means "use the server
// default" and is not range-checked — the emit path already gates on `> 0`.
//
// #1638: there is a SECOND, higher floor — the memory one agent actually
// needs (~2048 MiB), below which the daemon creates the container and the
// agent CLI is then OOM-killed on start. That one is deliberately NOT
// mirrored here. It is an instance setting (`runtime.agent_min_memory_mb`)
// the operator can move, and `crewship apply --dry-run` validates offline
// with no server to read it from. A compiled-in copy would reject manifests
// the server would accept, and would ignore an operator who moved the floor.
// So the manifest enforces only what is universally true, and the server
// returns the sizing advisory as a warning on apply.
const (
	crewMinContainerMemoryMB = 6
	crewMaxContainerMemoryMB = 262144 // 256 GiB

	crewMinContainerCPUs float64 = 0.01
	crewMaxContainerCPUs float64 = 512
)

// crewServiceNameRe mirrors api.serviceNameRe (RFC 1035 DNS label).
// Duplicated here rather than imported to keep the kinds package
// free of a dependency on package api (cycle risk via license /
// orchestrator). The server re-validates on every write so any drift
// between the two regexes is caught at apply time — we just want the
// manifest layer to fail fast on the common typos.
var crewServiceNameRe = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// crewServicePortRe accepts "5432" or "5432/tcp" or "5432/udp".
// Anything else (host:container mappings like "8080:80") is rejected:
// the docker provider runs services on a crew-private bridge network
// and does NOT publish to the host, so a host port number in the
// manifest is almost always a misunderstanding.
var crewServicePortRe = regexp.MustCompile(`^\d{1,5}(?:/(?:tcp|udp))?$`)

// ── Types ────────────────────────────────────────────────────────────────

// CrewSpec is the shape under `spec:` for kind: Crew. Most fields are
// optional; Validate() enforces format + cross-references and Plan()
// emits patches only for fields the user actually declared (so an
// unset Color won't overwrite a color the user picked via the UI).
type CrewSpec struct {
	// Description is mirrored to crews.description. Empty = leave
	// server value alone on update.
	Description string `yaml:"description,omitempty" json:"description,omitempty"`

	// Icon is a lucide-react slug (e.g. "terminal", "shield-check").
	// The UI renders by name; the server stores verbatim.
	Icon string `yaml:"icon,omitempty" json:"icon,omitempty"`

	// Color accepts a hex code (`#RRGGBB`) or a palette token
	// ("blue" / "green") for parity with the existing example yamls.
	Color string `yaml:"color,omitempty" json:"color,omitempty"`

	// RuntimeImage maps to crews.runtime_image — the base image the
	// devcontainer build extends. The server validates existence via
	// devcontainer.ValidateImageExists; we don't replicate that check
	// here because it requires network access (Validate is offline).
	RuntimeImage string `yaml:"runtime_image,omitempty" json:"runtime_image,omitempty"`

	// Devcontainer is the manifest's view of the devcontainer.json
	// document. Nil means "no devcontainer overlay" (column stays
	// NULL on Create). Non-nil means "render this to a JSON string
	// and store it in devcontainer_config".
	Devcontainer *Devcontainer `yaml:"devcontainer,omitempty" json:"devcontainer,omitempty"`

	// Mise is the manifest's view of the .mise.toml document
	// (serialised as JSON in the mise_config column). Nil means "no
	// mise overlay".
	Mise                   *MiseConfig        `yaml:"mise,omitempty" json:"mise,omitempty"`
	AllowCodexOuterSandbox *CodexOuterConsent `yaml:"allow_codex_outer_sandbox,omitempty" json:"allow_codex_outer_sandbox,omitempty"`

	// Services is the optional sidecar list. Each entry becomes one
	// element of the services_json array on the crew row. Empty
	// slice = no sidecars (column nulled on update, omitted on create).
	Services []Service `yaml:"services,omitempty" json:"services,omitempty"`

	// Files declares local files to deliver into the crew's shared tree
	// (/crew/shared). Each is materialized at apply via the same
	// validated /files/save path the legacy combined manifest uses —
	// so a standalone `kind: Crew` document delivers `files:` identically
	// (before #921 this block was silently dropped on the SPEC-2 path).
	// Delivery happens AFTER the crew create/update in the same Plan.
	Files []CrewFile `yaml:"files,omitempty" json:"files,omitempty"`
}

// Devcontainer models the subset of devcontainer.json fields the
// manifest layer surfaces as first-class YAML. The `Raw` field is
// the passthrough escape hatch: any key not modeled here is merged
// verbatim into the output JSON, with the typed fields winning on
// collision. That lets operators set, say, "remoteUser" or
// "containerUser" without us adding a Go field for every devcontainer
// spec option.
type Devcontainer struct {
	// Legacy scalar spelling. It is never a devcontainer.json field.
	Mise string `yaml:"mise,omitempty" json:"mise,omitempty"`
	// Image is the base devcontainer image. NOTE: the spec-level
	// `runtime_image` is the SAME thing — when both are present we
	// prefer spec.runtime_image (the more visible field) and warn
	// at Validate time. The duplication exists because the example
	// yamls historically nested `image:` under `devcontainer:`,
	// whereas the task spec promotes it to `runtime_image:` at the
	// spec level for parity with the API column name.
	Image string `yaml:"image,omitempty" json:"image,omitempty"`

	// Features maps feature-id → feature-config. The id is the
	// canonical OCI ref (e.g. "ghcr.io/devcontainers/features/common-utils:2").
	// Values are arbitrary JSON; the devcontainer build CLI parses them.
	Features map[string]any `yaml:"features,omitempty" json:"features,omitempty"`

	// Env maps env-var → value, injected into the container's
	// process environment. Distinct from credentials (which are
	// resolved by the Keeper at runtime); this is for static config
	// like PATH overrides or service URLs.
	Env map[string]string `yaml:"env,omitempty" json:"env,omitempty"`

	// MemoryMB / CPUs are emitted into the devcontainer JSON as the
	// `hostRequirements` block (`memory: "4096mb"`, `cpus: 2`). The
	// docker provider reads those when sizing the container.
	// Distinct from the spec's `runtime_image` because the column on
	// the crew row stores container_memory_mb / container_cpus
	// SEPARATELY — but the docker provider can also pull from the
	// devcontainer JSON. We model under devcontainer here to match
	// the existing example yamls; future work can promote these to
	// spec-level fields if operators commonly tune them per-crew.
	MemoryMB int     `yaml:"memory_mb,omitempty" json:"memory_mb,omitempty"`
	CPUs     float64 `yaml:"cpus,omitempty"      json:"cpus,omitempty"`

	// PostCreateCommand is the shell snippet executed once after the
	// container is first built. Same semantics as the devcontainer
	// spec's `postCreateCommand`.
	PostCreateCommand string `yaml:"post_create_command,omitempty" json:"post_create_command,omitempty"`

	// Raw is the passthrough escape hatch: any key not modeled
	// above (e.g. "remoteUser", "customizations", "forwardPorts")
	// goes here verbatim. Merged into the output JSON with typed
	// fields WINNING on key collision — so a Raw key named "image"
	// is silently overridden by the typed Image field. We do not
	// document Raw collisions as an error because operators
	// occasionally export-edit-reapply and the round-trip should
	// not produce spurious failures.
	Raw map[string]any `yaml:"raw,omitempty" json:"raw,omitempty"`

	// Network access of the crew (crews.network_mode, allowed_domains,
	// allow_private_endpoints) — the same keys the combined crew bundle
	// takes. They are crew columns, not devcontainer.json keys, so they
	// never reach devcontainer_config. allowed_domains: [] clears the
	// list; leaving the key out keeps the crew's list.
	NetworkMode           string   `yaml:"network_mode,omitempty" json:"network_mode,omitempty"`
	AllowedDomains        []string `yaml:"allowed_domains,omitempty" json:"allowed_domains,omitempty"`
	AllowPrivateEndpoints *bool    `yaml:"allow_private_endpoints,omitempty" json:"allow_private_endpoints,omitempty"`
}

// hasBuildFields reports whether the block carries anything for
// devcontainer.json. A block with only network keys must not create or
// rewrite devcontainer_config.
func (dc *Devcontainer) hasBuildFields() bool {
	return dc.Image != "" || len(dc.Features) > 0 || len(dc.Env) > 0 || dc.PostCreateCommand != "" ||
		dc.MemoryMB > 0 || dc.CPUs > 0 || len(dc.Raw) > 0
}

// networkFields adds the declared network keys to a crew create or
// update body, skipping those that already match remote (nil on create).
func (dc *Devcontainer) networkFields(body map[string]any, remote *CrewRemote) {
	if dc == nil {
		return
	}
	if dc.NetworkMode != "" && (remote == nil || deref(remote.NetworkMode) != dc.NetworkMode) {
		body["network_mode"] = dc.NetworkMode
	}
	if dc.AllowedDomains != nil && (remote == nil || !slices.Equal(remote.AllowedDomains, dc.AllowedDomains)) {
		if remote == nil && len(dc.AllowedDomains) == 0 {
			return
		}
		body["allowed_domains"] = dc.AllowedDomains
	}
	if dc.AllowPrivateEndpoints != nil && (remote == nil || remote.AllowPrivateEndpoints != *dc.AllowPrivateEndpoints) {
		body["allow_private_endpoints"] = *dc.AllowPrivateEndpoints
	}
}

// MiseConfig models the .mise.toml document. The server stores it as
// a JSON string; mise itself reads TOML, but devcontainer.ParseMiseConfig
// accepts both forms. We emit JSON for round-trip stability.
type MiseConfig struct {
	AICLICheck string                       `yaml:"ai_cli_check,omitempty" json:"ai_cli_check,omitempty"`
	Lock       *devcontainer.MiseLockBundle `yaml:"lock,omitempty" json:"lock,omitempty"`
	// Tools maps tool name → version pin (e.g. "node" → "22", "python" → "3.12").
	Tools map[string]string `yaml:"tools,omitempty" json:"tools,omitempty"`

	// Raw is the passthrough for any mise config block we don't
	// model (e.g. `env`, `tasks`). Same merge semantics as
	// Devcontainer.Raw.
	Raw map[string]any `yaml:"raw,omitempty" json:"raw,omitempty"`
}

// Service models one sidecar container on the crew's bridge network.
// The wire shape MUST match api.serviceWire — see internal/api/crew_services.go.
type Service struct {
	QuotaEnforced bool              `yaml:"quota_enforced,omitempty" json:"quota_enforced,omitempty"`
	Name          string            `yaml:"name"                     json:"name"`
	Image         string            `yaml:"image"                    json:"image"`
	Command       []string          `yaml:"command,omitempty"        json:"command,omitempty"`
	Env           map[string]string `yaml:"env,omitempty"            json:"env,omitempty"`
	// EnvRefs is the list of credential env-var names the Keeper
	// should resolve and inject at container start. The credentials
	// themselves live on the workspace (kind: Credential or
	// embedded under kind: Crew's credentials block); this list is
	// purely a reference.
	EnvRefs     []string     `yaml:"env_refs,omitempty"   json:"env_refs,omitempty"`
	Ports       []string     `yaml:"ports,omitempty"      json:"ports,omitempty"`
	Volumes     []Volume     `yaml:"volumes,omitempty"    json:"volumes,omitempty"`
	Healthcheck *Healthcheck `yaml:"healthcheck,omitempty" json:"healthcheck,omitempty"`
}

// Volume is a named docker volume mounted into the sidecar. Bind
// mounts (host paths) are intentionally not supported — the docker
// provider rejects them at runtime, so the manifest fails fast.
type Volume struct {
	QuotaBytes int64  `yaml:"quota_bytes,omitempty" json:"quota_bytes,omitempty"`
	Generation int64  `yaml:"generation,omitempty" json:"generation,omitempty"`
	Name       string `yaml:"name"  json:"name"`
	Mount      string `yaml:"mount" json:"mount"`
}

// Healthcheck mirrors docker's healthcheck shape. Duration fields
// accept Go duration strings ("5s", "1m"); validation runs them
// through time.ParseDuration so typos like "5sec" fail at write time.
type Healthcheck struct {
	Test        []string `yaml:"test"                    json:"test"`
	Interval    string   `yaml:"interval,omitempty"      json:"interval,omitempty"`
	Timeout     string   `yaml:"timeout,omitempty"       json:"timeout,omitempty"`
	Retries     int      `yaml:"retries,omitempty"       json:"retries,omitempty"`
	StartPeriod string   `yaml:"start_period,omitempty"  json:"start_period,omitempty"`
}

// CrewDocument is the YAML envelope produced/consumed by the manifest
// pipeline for kind: Crew.
type CrewDocument struct {
	APIVersion string               `yaml:"apiVersion" json:"apiVersion"`
	Kind       string               `yaml:"kind"       json:"kind"`
	Metadata   internalapi.Metadata `yaml:"metadata"   json:"metadata"`
	Spec       CrewSpec             `yaml:"spec"       json:"spec"`
}

// CrewRemote captures the slice of GET /api/v1/crews each row produces.
// Only fields the manifest layer is the source of truth for are kept;
// derived columns (cached_image, config_hash, _count) and per-crew
// runtime state (created_at, updated_at, max_ephemeral_agents) stay
// off the diff to avoid update churn.
//
// All "config string" columns are stored as pointers so we can tell
// "server has no value" from "server has empty value" — the difference
// matters for the diff (a manifest that omits `mise` should not
// overwrite a populated mise_config column).
type CrewRemote struct {
	// Missing acknowledgements must be distinguishable from explicit false.
	AllowCodexOuterSandbox *bool `json:"allow_codex_outer_sandbox"`

	ID                 string           `json:"id"`
	WorkspaceID        string           `json:"workspace_id"`
	Name               string           `json:"name"`
	Slug               string           `json:"slug"`
	Description        *string          `json:"description"`
	Icon               *string          `json:"icon"`
	Color              *string          `json:"color"`
	RuntimeImage       *string          `json:"runtime_image"`
	DevcontainerConfig *string          `json:"devcontainer_config"`
	MiseConfig         *string          `json:"mise_config"`
	ServicesJSON       *string          `json:"services_json"`
	Environment        *CrewEnvironment `json:"environment"`
	// ContainerMemoryMB / ContainerCPUs mirror the row columns the
	// docker provider reads at run time. Required for diff in
	// updatePatch — without them, every crew with declared
	// devcontainer sizing stayed in ActionUpdate forever and
	// emitted no-op PATCHes after convergence.
	ContainerMemoryMB int     `json:"container_memory_mb"`
	ContainerCPUs     float64 `json:"container_cpus"`
	// Network access, diffed against devcontainer.network_* keys.
	NetworkMode           *string  `json:"network_mode"`
	AllowedDomains        []string `json:"allowed_domains"`
	AllowPrivateEndpoints bool     `json:"allow_private_endpoints"`
}

// CrewEnvironment is what a crew answer says about the two fields above.
type CrewEnvironment struct {
	ConfigurationVisible bool `json:"configuration_visible"`
}

// Hidden reports that the server left devcontainer_config and mise_config out
// for this reader. A nil environment is an older server, which always sends them.
func (e *CrewEnvironment) Hidden() bool { return e != nil && !e.ConfigurationVisible }

// Comparable refuses a manifest that sets field of an existing crew when the
// stored value was left out. Nobody can say then whether the two differ or what a
// replacement would drop. A manifest without the field can go on.
func (e *CrewEnvironment) Comparable(field string) error {
	if !e.Hidden() {
		return nil
	}
	return fmt.Errorf("the manifest sets %s, but the crew's current value is shown only to an owner, an admin or a manager of this crew, so they cannot be compared; ask one of them to apply it, or leave the field out", field)
}

// ── Validate ─────────────────────────────────────────────────────────────

// Validate enforces structural rules without any HTTP round-trip:
//
//   - apiVersion must equal "crewship/v1"
//   - kind must equal "Crew"
//   - metadata.name + metadata.slug REQUIRED
//   - slug must be kebab-case (matches server's validSlugFormat)
//   - color, if present and starts with "#", must be valid hex
//   - runtime_image must be present (no sane default exists; the
//     server allows NULL but the docker provider falls back to a
//     hardcoded image that's almost certainly wrong for the operator's
//     intent — better to fail fast than ship a wrong-image crew)
//   - service names must be DNS labels, unique within the crew
//   - service ports must be numeric (no host:container mappings)
//   - service healthcheck durations must parse via time.ParseDuration
//   - service volume names must NOT look like paths (named vols only)
//
// We deliberately do NOT round-trip the assembled devcontainer JSON
// through devcontainer.ParseBytes here because Validate runs offline
// and the parser pulls in heavyweight dependencies. The server
// re-validates on every write so any drift surfaces at Apply time.
func (d *CrewDocument) Validate(_ internalapi.WorkspaceContext) error {
	if d.APIVersion != "" && d.APIVersion != crewAPIVersion {
		return fmt.Errorf("crew %q: apiVersion %q must be %q",
			d.Metadata.Slug, d.APIVersion, crewAPIVersion)
	}
	if d.Kind != "" && d.Kind != crewKind {
		return fmt.Errorf("crew %q: kind %q must be %q",
			d.Metadata.Slug, d.Kind, crewKind)
	}
	if strings.TrimSpace(d.Metadata.Name) == "" {
		return fmt.Errorf("crew %q: metadata.name is required", d.Metadata.Slug)
	}
	if strings.TrimSpace(d.Metadata.Slug) == "" {
		return fmt.Errorf("crew: metadata.slug is required")
	}
	if !crewSlugPattern.MatchString(d.Metadata.Slug) {
		return fmt.Errorf("crew %q: metadata.slug must be kebab-case (lowercase letters, digits, hyphens; no leading/trailing hyphen)",
			d.Metadata.Slug)
	}

	// Hex color: only validate strings that LOOK like hex (start
	// with '#'). Palette tokens ("blue", "green") pass through
	// unchecked — the UI maps them.
	if strings.HasPrefix(d.Spec.Color, "#") && !crewHexColorRe.MatchString(d.Spec.Color) {
		return fmt.Errorf("crew %q: color %q starts with '#' but is not a valid 6-digit hex code (#RRGGBB)",
			d.Metadata.Slug, d.Spec.Color)
	}

	// Runtime image is required. The server tolerates NULL (falls
	// back to a built-in default), but a manifest-authored crew
	// almost certainly wants an explicit image — otherwise the
	// operator can't reason about what's in the container. Fail
	// loudly rather than ship a surprise default.
	if strings.TrimSpace(d.Spec.RuntimeImage) == "" {
		return fmt.Errorf("crew %q: spec.runtime_image is required (no sane default; pick e.g. mcr.microsoft.com/devcontainers/javascript-node:26-trixie)",
			d.Metadata.Slug)
	}

	// Cross-check the legacy `devcontainer.image` against spec.runtime_image.
	// We don't reject mismatch outright — the spec-level field wins —
	// but a divergent value is almost always a paste mistake.
	if d.Spec.Devcontainer != nil && d.Spec.Devcontainer.Image != "" &&
		d.Spec.Devcontainer.Image != d.Spec.RuntimeImage {
		return fmt.Errorf("crew %q: spec.runtime_image %q does not match spec.devcontainer.image %q (set one only)",
			d.Metadata.Slug, d.Spec.RuntimeImage, d.Spec.Devcontainer.Image)
	}

	if d.Spec.Devcontainer != nil {
		// Range, not just sign (#1627). A negative was the only thing
		// rejected here, so `cpus: 0.005` passed apply and only failed at
		// wake time — the Docker daemon refuses the create with "Range of
		// CPUs is from 0.01", which names neither the crew nor the field,
		// and every agent run for that crew wedges on it. Fail here with
		// the range the API would have returned instead of deferring.
		if mb := d.Spec.Devcontainer.MemoryMB; mb != 0 &&
			(mb < crewMinContainerMemoryMB || mb > crewMaxContainerMemoryMB) {
			return fmt.Errorf("crew %q: spec.devcontainer.memory_mb must be between %d and %d (omit or 0 = use the server default); "+
				"%d MiB is Docker's own minimum and the daemon refuses to create a container below it",
				d.Metadata.Slug, crewMinContainerMemoryMB, crewMaxContainerMemoryMB, crewMinContainerMemoryMB)
		}
		if c := d.Spec.Devcontainer.CPUs; c != 0 &&
			(c < crewMinContainerCPUs || c > crewMaxContainerCPUs) {
			return fmt.Errorf("crew %q: spec.devcontainer.cpus must be between %g and %g (omit or 0 = use the server default); "+
				"%g is Docker's own minimum and the daemon refuses to create a container below it",
				d.Metadata.Slug, crewMinContainerCPUs, crewMaxContainerCPUs, crewMinContainerCPUs)
		}
	}

	if _, err := d.miseJSON(); err != nil {
		return fmt.Errorf("crew %q: %w", d.Metadata.Slug, err)
	}

	// Services: shape check + duplicate detection. Loop is shared
	// with the per-service validator helper so the failure messages
	// stay keyed to the service slug, not a numeric index.
	if err := validateCrewServices(d.Metadata.Slug, d.Spec.Services); err != nil {
		return err
	}

	// Files: src present, dest normalizable under shared/, no dup dests.
	// Same offline fence as the legacy path's checkFiles — filesystem
	// existence/size is deferred to Plan (which has the manifest BaseDir).
	if err := validateCrewFiles(d.Metadata.Slug, d.Spec.Files); err != nil {
		return err
	}
	return nil
}

// validateCrewFiles enforces the offline shape of a crew's `files:` block:
// src present, dest normalizable under shared/, unique dests. Mirrors the
// legacy checkFiles so both apply paths reject the same manifests.
func validateCrewFiles(crewSlug string, files []CrewFile) error {
	seen := map[string]bool{}
	for i := range files {
		f := &files[i]
		if strings.TrimSpace(f.Src) == "" {
			return fmt.Errorf("crew %q: spec.files[%d] missing src", crewSlug, i)
		}
		dest, err := crewfile.NormalizeDest(f.Src, f.Dest)
		if err != nil {
			return fmt.Errorf("crew %q: spec.files[%d]: %w", crewSlug, i, err)
		}
		if seen[dest] {
			return fmt.Errorf("crew %q: spec.files[%d]: duplicate dest %q", crewSlug, i, dest)
		}
		seen[dest] = true
	}
	return nil
}

// validateCrewServices runs the per-service shape checks: DNS label
// name, unique names within the crew, image present, numeric ports,
// parseable healthcheck durations, named (not bind) volumes.
//
// Extracted from Validate so the test surface can target it
// independently — the test file builds a CrewDocument and asserts
// on validateCrewServices behaviour without going through the full
// Validate path each time.
func validateCrewServices(crewSlug string, services []Service) error {
	if len(services) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	for i, s := range services {
		if strings.TrimSpace(s.Name) == "" {
			return fmt.Errorf("crew %q: spec.services[%d].name is required", crewSlug, i)
		}
		if !crewServiceNameRe.MatchString(s.Name) {
			return fmt.Errorf("crew %q: spec.services[%q].name must be a DNS label (lowercase letters, digits, hyphens; start with letter, end with letter or digit; ≤63 chars)",
				crewSlug, s.Name)
		}
		if _, dup := seen[s.Name]; dup {
			return fmt.Errorf("crew %q: spec.services[%q] is declared more than once",
				crewSlug, s.Name)
		}
		seen[s.Name] = struct{}{}
		if strings.TrimSpace(s.Image) == "" {
			return fmt.Errorf("crew %q: spec.services[%q].image is required",
				crewSlug, s.Name)
		}
		for j, p := range s.Ports {
			if !crewServicePortRe.MatchString(p) {
				return fmt.Errorf("crew %q: spec.services[%q].ports[%d] %q must be a numeric port (e.g. \"5432\" or \"5432/tcp\"); host:container mappings are not supported on the crew network",
					crewSlug, s.Name, j, p)
			}
		}
		seenMount := map[string]struct{}{}
		for j, v := range s.Volumes {
			if strings.TrimSpace(v.Name) == "" || strings.TrimSpace(v.Mount) == "" {
				return fmt.Errorf("crew %q: spec.services[%q].volumes[%d] requires both name and mount",
					crewSlug, s.Name, j)
			}
			if strings.HasPrefix(v.Name, "/") || strings.HasPrefix(v.Name, ".") {
				return fmt.Errorf("crew %q: spec.services[%q].volumes[%q] looks like a path; bind mounts are not supported, use a named volume",
					crewSlug, s.Name, v.Name)
			}
			if _, dup := seenMount[v.Mount]; dup {
				return fmt.Errorf("crew %q: spec.services[%q] mounts %q more than once",
					crewSlug, s.Name, v.Mount)
			}
			seenMount[v.Mount] = struct{}{}
		}
		if s.Healthcheck != nil {
			if len(s.Healthcheck.Test) == 0 {
				return fmt.Errorf("crew %q: spec.services[%q].healthcheck declared without test command",
					crewSlug, s.Name)
			}
			// Parse-validate duration strings up front so a typo
			// ("5sec" instead of "5s") fails at write time. The
			// server runs the same check; duplicating here keeps
			// the failure local + clearly attributable.
			for field, value := range map[string]string{
				"interval":     s.Healthcheck.Interval,
				"timeout":      s.Healthcheck.Timeout,
				"start_period": s.Healthcheck.StartPeriod,
			} {
				if value == "" {
					continue
				}
				if _, err := time.ParseDuration(value); err != nil {
					return fmt.Errorf("crew %q: spec.services[%q].healthcheck.%s %q is not a valid Go duration: %w",
						crewSlug, s.Name, field, value, err)
				}
			}
			if s.Healthcheck.Retries < 0 {
				return fmt.Errorf("crew %q: spec.services[%q].healthcheck.retries must be non-negative",
					crewSlug, s.Name)
			}
		}
	}
	return nil
}

// ── Plan ─────────────────────────────────────────────────────────────────

// Plan compares the declared crew against `remote` (nil = not yet on
// server) and returns a single PlanItem: Create, Update, or Unchanged.
//
// Drift detection compares each field the manifest authoritatively
// owns; fields the manifest doesn't declare (empty Devcontainer/Mise/
// Services + empty scalars) are excluded from the diff so the
// manifest never overwrites a value the operator set via the UI.
//
// For Update, we emit the FULL desired body (not a sparse patch).
// The crew PATCH endpoint treats nil fields as "leave alone" and
// non-nil as "overwrite" — matching how we want the manifest to
// behave for fields it declares.
func (d *CrewDocument) Plan(ctx context.Context, c internalapi.Client, remote *CrewRemote, opts ...PlanCrewOptions) ([]internalapi.PlanItem, error) {
	var opt PlanCrewOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	var crewItem internalapi.PlanItem
	// crewID is the existing id for an update ("" for a create — the
	// file-delivery closures resolve it by slug after the create runs).
	crewID := ""

	switch {
	case remote == nil:
		body, err := d.createBody()
		if err != nil {
			return nil, fmt.Errorf("crew %q: assemble create body: %w", d.Metadata.Slug, err)
		}
		crewItem = internalapi.PlanItem{
			Kind:        "crew",
			Slug:        d.Metadata.Slug,
			Action:      internalapi.ActionCreate,
			Description: fmt.Sprintf("create crew %q (image=%s, %d services)", d.Metadata.Slug, d.Spec.RuntimeImage, len(d.Spec.Services)),
			Exec: func(ctx context.Context, c internalapi.Client) error {
				resp, err := c.Post(ctx, "/api/v1/crews", body)
				if err != nil {
					return fmt.Errorf("POST /api/v1/crews: %w", err)
				}
				if err := checkStatus(resp, "create crew "+d.Metadata.Slug); err != nil {
					return err
				}
				if d.Spec.AllowCodexOuterSandbox == nil {
					return nil
				}
				var created CrewRemote
				if resp.Body == nil || json.NewDecoder(resp.Body).Decode(&created) != nil {
					return fmt.Errorf("cannot read created crew ID for Codex consent")
				}
				return d.Spec.AllowCodexOuterSandbox.ApplyCreated(ctx, c, created.ID)
			},
		}
	default:
		crewID = remote.ID
		patch, err := d.updatePatch(remote)
		if err != nil {
			return nil, fmt.Errorf("crew %q: build update patch: %w", d.Metadata.Slug, err)
		}
		if len(patch) == 0 {
			crewItem = internalapi.PlanItem{
				Kind:        "crew",
				Slug:        d.Metadata.Slug,
				Action:      internalapi.ActionUnchanged,
				Description: fmt.Sprintf("crew %q already matches manifest", d.Metadata.Slug),
			}
		} else {
			crewItem = internalapi.PlanItem{
				Kind:        "crew",
				Slug:        d.Metadata.Slug,
				Action:      internalapi.ActionUpdate,
				Description: fmt.Sprintf("update crew %q (%d field(s))", d.Metadata.Slug, len(patch)),
				Exec: func(ctx context.Context, c internalapi.Client) error {
					return patchCrew(ctx, c, crewID, patch)
				},
			}
		}
	}

	items := []internalapi.PlanItem{crewItem}
	fileItems, err := d.planCrewFiles(ctx, c, crewID, opt.BaseDir)
	if err != nil {
		return nil, err
	}
	return append(items, fileItems...), nil
}

// PlanCrewOptions carries plan-time inputs the CrewDocument can't derive from
// the manifest document alone. BaseDir is the directory of the manifest file,
// used to resolve relative `files:` src paths (mirrors the legacy planner's
// opts.BaseDir).
type PlanCrewOptions struct {
	BaseDir string
}

// planCrewFiles emits one crew-file plan item per declared file, mirroring the
// legacy manifest planCrewFiles. crewID is "" for a create (the closure
// resolves it by slug after the crew-create item runs). Existence + size are
// checked at plan time so a missing/oversized src fails --dry-run, not
// mid-apply. Delivery re-reads the source and PUTs the bytes through the same
// /files/save endpoint the legacy path and `crewship crew files save` use.
func (d *CrewDocument) planCrewFiles(ctx context.Context, c internalapi.Client, crewID, baseDir string) ([]internalapi.PlanItem, error) {
	if len(d.Spec.Files) == 0 {
		return nil, nil
	}
	items := make([]internalapi.PlanItem, 0, len(d.Spec.Files))
	for i := range d.Spec.Files {
		f := d.Spec.Files[i]
		dest, err := crewfile.NormalizeDest(f.Src, f.Dest)
		if err != nil {
			return nil, fmt.Errorf("crew %q: files[%d]: %w", d.Metadata.Slug, i, err)
		}
		local, err := crewfile.Load(baseDir, f.Src)
		if err != nil {
			return nil, fmt.Errorf("crew %q: files[%d]: %w", d.Metadata.Slug, i, err)
		}
		action := internalapi.ActionUpdate
		if crewID == "" {
			action = internalapi.ActionCreate
		} else if crewFileUnchanged(ctx, c, crewID, dest, local) {
			// The crew already holds these exact bytes, so a
			// steady-state apply converges to "no changes".
			items = append(items, internalapi.PlanItem{
				Kind:        "crew-file",
				Slug:        d.Metadata.Slug + "/" + dest,
				Action:      internalapi.ActionUnchanged,
				Description: fmt.Sprintf("%s in crew %q is up to date", dest, d.Metadata.Slug),
			})
			continue
		}
		src := f.Src
		id := crewID
		slug := d.Metadata.Slug
		items = append(items, internalapi.PlanItem{
			Kind:        "crew-file",
			Slug:        slug + "/" + dest,
			Action:      action,
			Description: fmt.Sprintf("deliver %s to crew %q", dest, slug),
			Exec: func(ctx context.Context, c internalapi.Client) error {
				cid := id
				if cid == "" {
					remote, err := LookupCrewRemoteBySlug(ctx, c, slug)
					if err != nil || remote == nil {
						return fmt.Errorf("crew %q not found for file upload: %v", slug, err)
					}
					cid = remote.ID
				}
				data, err := crewfile.Load(baseDir, src)
				if err != nil {
					return err
				}
				return putCrewFile(ctx, c, cid, dest, data)
			},
		})
	}
	return items, nil
}

// crewFileUnchanged reports whether the crew's copy of dest is byte-identical
// to local, read through GET /crews/{id}/files/download. Anything short of a
// confirmed match (no client, a missing file, a stopped crew, an older server,
// a transport error) answers false, so the plan keeps the write.
func crewFileUnchanged(ctx context.Context, c internalapi.Client, crewID, dest string, local []byte) bool {
	if c == nil {
		return false
	}
	resp, err := c.Get(ctx, "/api/v1/crews/"+url.PathEscape(crewID)+"/files/download?path="+url.QueryEscape(dest))
	if err != nil || resp == nil || resp.StatusCode != http.StatusOK || resp.Body == nil {
		return false
	}
	remote, err := io.ReadAll(io.LimitReader(resp.Body, crewfile.MaxBytes+1))
	return err == nil && len(remote) <= crewfile.MaxBytes && bytes.Equal(remote, local)
}

// putCrewFile PUTs raw file bytes to the crew's /files/save endpoint via the
// client's optional raw-bytes capability. It fails loudly when the client
// can't do an octet-stream PUT rather than corrupting the file through a
// JSON-encoded body.
func putCrewFile(ctx context.Context, c internalapi.Client, crewID, dest string, data []byte) error {
	rp, ok := c.(internalapi.RawBytesPutter)
	if !ok {
		return fmt.Errorf("crew file upload not supported by this client (no raw-bytes PUT)")
	}
	// A crew PATCH earlier in the same apply recycles the container
	// asynchronously; a save in that window answers 409 (see
	// crewfile.SaveWithRecycleWait).
	return crewfile.SaveWithRecycleWait(ctx, func() (int, error) {
		resp, err := rp.PutBytes(ctx,
			"/api/v1/crews/"+url.PathEscape(crewID)+"/files/save?path="+url.QueryEscape(dest), data)
		if err != nil {
			return 0, fmt.Errorf("save crew file %s: %w", dest, err)
		}
		if resp == nil {
			return 0, checkStatus(nil, "save crew file "+dest)
		}
		return resp.StatusCode, checkStatus(resp, "save crew file "+dest)
	})
}

// ── Body builders ────────────────────────────────────────────────────────

// createBody assembles the JSON body for POST /api/v1/crews. Mirrors
// createCrewRequest in internal/api/crews_create.go field-for-field
// for the columns the manifest authoritatively owns.
//
// The devcontainer / mise / services configs are JSON-serialised
// here (not when the wire body is later marshaled) so a serialisation
// failure surfaces in Plan rather than deep inside the HTTP client.
func (d *CrewDocument) createBody() (map[string]any, error) {
	body := map[string]any{
		"name":          d.Metadata.Name,
		"slug":          d.Metadata.Slug,
		"runtime_image": d.Spec.RuntimeImage,
	}
	if d.Metadata.Description != "" {
		body["description"] = d.Metadata.Description
	} else if d.Spec.Description != "" {
		// Either place is accepted and ends up in the same column;
		// metadata.description wins when both are set.
		body["description"] = d.Spec.Description
	}
	if d.Spec.Color != "" {
		body["color"] = d.Spec.Color
	}
	if d.Spec.Icon != "" {
		body["icon"] = d.Spec.Icon
	}
	if d.Spec.Devcontainer != nil && d.Spec.Devcontainer.hasBuildFields() {
		cfg, err := d.devcontainerJSON()
		if err != nil {
			return nil, err
		}
		if cfg != "" {
			body["devcontainer_config"] = cfg
		}
	}
	d.Spec.Devcontainer.networkFields(body, nil)
	cfg, err := d.miseJSON()
	if err != nil {
		return nil, err
	}
	if cfg != "" {
		body["mise_config"] = cfg
	}
	// Services: distinguish nil (omit on create → column NULL) from
	// empty-but-declared (services: [] → store "[]" so the next
	// updatePatch sees a clear empty and doesn't re-emit "[]" as
	// a phantom change). Pre-fix only the non-empty list landed.
	if d.Spec.Services != nil {
		if len(d.Spec.Services) == 0 {
			body["services_json"] = "[]"
		} else {
			cfg, err := d.servicesJSON()
			if err != nil {
				return nil, err
			}
			body["services_json"] = cfg
		}
	}
	// memory_mb / cpus on the devcontainer block ALSO feed the crew
	// row columns (container_memory_mb / container_cpus). The server
	// stores both — the devcontainer JSON for the build, the columns
	// for docker run --memory / --cpus. Forwarding them as siblings
	// keeps both sources in sync.
	if d.Spec.Devcontainer != nil && d.Spec.Devcontainer.MemoryMB > 0 {
		body["container_memory_mb"] = d.Spec.Devcontainer.MemoryMB
	}
	if d.Spec.Devcontainer != nil && d.Spec.Devcontainer.CPUs > 0 {
		body["container_cpus"] = d.Spec.Devcontainer.CPUs
	}
	return body, nil
}

// updatePatch returns ONLY the fields whose declared value differs
// from `remote`. Empty declared fields are skipped — leaving the
// server value alone is the desired behaviour for "manifest doesn't
// mention this field".
//
// Returns an empty map when nothing changed; Plan turns that into an
// Unchanged item.
func (d *CrewDocument) updatePatch(remote *CrewRemote) (map[string]any, error) {
	patch := map[string]any{}
	if d.Spec.AllowCodexOuterSandbox.Differs(remote.AllowCodexOuterSandbox) {
		patch["allow_codex_outer_sandbox"] = bool(*d.Spec.AllowCodexOuterSandbox)
	}

	if d.Metadata.Name != "" && d.Metadata.Name != remote.Name {
		patch["name"] = d.Metadata.Name
	}
	// description: prefer metadata.description, fall back to spec.description.
	desiredDesc := d.Metadata.Description
	if desiredDesc == "" {
		desiredDesc = d.Spec.Description
	}
	if desiredDesc != "" && desiredDesc != deref(remote.Description) {
		patch["description"] = desiredDesc
	}
	if d.Spec.Color != "" && d.Spec.Color != deref(remote.Color) {
		patch["color"] = d.Spec.Color
	}
	if d.Spec.Icon != "" && d.Spec.Icon != deref(remote.Icon) {
		patch["icon"] = d.Spec.Icon
	}
	if d.Spec.RuntimeImage != "" && d.Spec.RuntimeImage != deref(remote.RuntimeImage) {
		patch["runtime_image"] = d.Spec.RuntimeImage
	}

	d.Spec.Devcontainer.networkFields(patch, remote)
	if d.Spec.Devcontainer != nil {
		want, err := d.devcontainerJSON()
		if err != nil {
			return nil, err
		}
		if want != "" && d.Spec.Devcontainer.hasBuildFields() {
			if err := remote.Environment.Comparable("devcontainer_config"); err != nil {
				return nil, err
			}
			// Compare and send the form the server stores: create and
			// update inject the agent account (#5337). Comparing the bare
			// manifest config planned an update on every re-apply, and an
			// older server stored that bare PATCH as is. A config the
			// normalizer refuses goes out unchanged for the server to
			// refuse with its own message.
			if normalised, nerr := devcontainer.NormalizeAgentUserJSON(want); nerr == nil {
				want = normalised
			}
			if !jsonStringEqual(want, deref(remote.DevcontainerConfig)) {
				patch["devcontainer_config"] = want
			}
		}
		// Diff container sizing against the remote columns so a
		// converged manifest stops emitting no-op patches. A value
		// of 0 in the manifest means "operator didn't declare a
		// limit" — leave the server value alone. Otherwise patch
		// only when it actually changed.
		if d.Spec.Devcontainer.MemoryMB > 0 && d.Spec.Devcontainer.MemoryMB != remote.ContainerMemoryMB {
			patch["container_memory_mb"] = d.Spec.Devcontainer.MemoryMB
		}
		if d.Spec.Devcontainer.CPUs > 0 && d.Spec.Devcontainer.CPUs != remote.ContainerCPUs {
			patch["container_cpus"] = d.Spec.Devcontainer.CPUs
		}
	}
	want, err := d.miseJSON()
	if err != nil {
		return nil, err
	}
	if want != "" {
		if err := remote.Environment.Comparable("mise_config"); err != nil {
			return nil, err
		}
	}
	if want != "" && !jsonStringEqual(want, deref(remote.MiseConfig)) {
		patch["mise_config"] = want
	}
	// Services: distinguish nil (field absent → leave alone) from
	// empty-but-declared (services: [] → clear remote sidecars).
	// Pre-fix the `len > 0` guard skipped both cases, so a manifest
	// that deleted every service left the old ones running.
	if d.Spec.Services != nil {
		if deref(remote.ServicesJSON) == serviceconfig.Redacted {
			return nil, fmt.Errorf("private service configuration cannot be diffed or replaced from a redacted snapshot")
		}
		if len(d.Spec.Services) == 0 {
			// Empty array clears the column. server's update handler
			// stores the literal "[]" string back; matching that
			// here avoids re-emitting the patch on the next apply.
			if !jsonStringEqual("[]", deref(remote.ServicesJSON)) {
				patch["services_json"] = "[]"
			}
		} else {
			want, err := d.servicesJSON()
			if err != nil {
				return nil, err
			}
			if !jsonStringEqual(want, deref(remote.ServicesJSON)) {
				patch["services_json"] = want
			}
		}
	}
	return patch, nil
}

// devcontainerJSON renders the typed Devcontainer struct (plus the
// passthrough Raw map) into a single JSON string suitable for the
// devcontainer_config column.
//
// Merge order: start with Raw, then overlay typed fields. Typed
// fields WIN on key collision so a Raw entry can't shadow `image`.
// Returns "" when the resulting object is empty (no meaningful
// content to store).
func (d *CrewDocument) devcontainerJSON() (string, error) {
	if d.Spec.Devcontainer == nil {
		return "", nil
	}
	out := map[string]any{}
	for k, v := range d.Spec.Devcontainer.Raw {
		out[k] = v
	}
	// spec.runtime_image is the canonical image source; if the
	// devcontainer block separately specifies `image`, the spec
	// version still wins (Validate already enforced equality when
	// both are set).
	if d.Spec.RuntimeImage != "" {
		out["image"] = d.Spec.RuntimeImage
	} else if d.Spec.Devcontainer.Image != "" {
		out["image"] = d.Spec.Devcontainer.Image
	}
	if len(d.Spec.Devcontainer.Features) > 0 {
		out["features"] = d.Spec.Devcontainer.Features
	}
	if len(d.Spec.Devcontainer.Env) > 0 {
		// devcontainer.json uses `containerEnv` for the static-env
		// block; mirror that key so the server's devcontainer.ParseBytes
		// accepts the document.
		out["containerEnv"] = d.Spec.Devcontainer.Env
	}
	if d.Spec.Devcontainer.PostCreateCommand != "" {
		out["postCreateCommand"] = d.Spec.Devcontainer.PostCreateCommand
	}
	if d.Spec.Devcontainer.MemoryMB > 0 || d.Spec.Devcontainer.CPUs > 0 {
		hr := map[string]any{}
		if d.Spec.Devcontainer.MemoryMB > 0 {
			// devcontainer spec wants strings like "4096mb".
			hr["memory"] = fmt.Sprintf("%dmb", d.Spec.Devcontainer.MemoryMB)
		}
		if d.Spec.Devcontainer.CPUs > 0 {
			hr["cpus"] = d.Spec.Devcontainer.CPUs
		}
		out["hostRequirements"] = hr
	}
	if len(out) == 0 {
		return "", nil
	}
	buf, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("marshal devcontainer config: %w", err)
	}
	return string(buf), nil
}

// miseJSON renders the typed MiseConfig (plus Raw passthrough) into
// a JSON string. devcontainer.ParseMiseConfig on the server accepts
// either TOML or JSON; we always emit JSON for round-trip stability.
func (d *CrewDocument) miseJSON() (string, error) {
	var legacy string
	if d.Spec.Devcontainer != nil {
		legacy = d.Spec.Devcontainer.Mise
	}
	return d.Spec.Mise.ConfigJSON(legacy)
}

// ConfigJSON resolves the two manifest spellings before any writes. The
// legacy text may also be TOML, so pass it through unchanged.
func (m *MiseConfig) ConfigJSON(legacy string) (string, error) {
	if m == nil {
		return legacy, nil
	}
	if legacy != "" {
		return "", fmt.Errorf("declare only one of mise and devcontainer.mise")
	}
	out := map[string]any{}
	for k, v := range m.Raw {
		out[k] = v
	}
	if m.AICLICheck != "" {
		if err := (&devcontainer.MiseConfig{AICLICheck: m.AICLICheck}).Validate(); err != nil {
			return "", err
		}
		out["ai_cli_check"] = m.AICLICheck
	}
	if m.Lock != nil {
		if err := m.Lock.Validate(); err != nil {
			return "", err
		}
		out["lock"] = m.Lock
	}
	if len(m.Tools) > 0 {
		out["tools"] = m.Tools
	}
	if len(out) == 0 {
		return "", nil
	}
	buf, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("marshal mise config: %w", err)
	}
	return string(buf), nil
}

// servicesJSON renders the typed Service slice into the array-of-
// objects shape the services_json column stores. Sorted by service
// name so round-trips are byte-stable (the YAML order is operator-
// chosen but the server's re-emission order is not guaranteed).
func (d *CrewDocument) servicesJSON() (string, error) {
	if len(d.Spec.Services) == 0 {
		return "", nil
	}
	// Copy + sort so we don't mutate the document's services slice.
	cp := make([]Service, len(d.Spec.Services))
	copy(cp, d.Spec.Services)
	sort.Slice(cp, func(i, j int) bool { return cp[i].Name < cp[j].Name })
	buf, err := json.Marshal(cp)
	if err != nil {
		return "", fmt.Errorf("marshal services: %w", err)
	}
	return string(buf), nil
}

// ── Remote lookup ────────────────────────────────────────────────────────

// LookupCrewRemoteBySlug fetches the workspace's crew list and
// returns the matching row (or nil when no crew has that slug — Plan
// treats nil as "create").
//
// Cost: one GET /api/v1/crews per call. The list is workspace-scoped
// and small (most workspaces have under a few dozen crews) so we
// don't paginate. Apply callers that look up many crews in a row
// should cache the list themselves — this helper is intentionally
// independent so a kind can call it without coordination.
func LookupCrewRemoteBySlug(ctx context.Context, c internalapi.Client, slug string) (*CrewRemote, error) {
	if strings.TrimSpace(slug) == "" {
		return nil, fmt.Errorf("crew slug is required")
	}
	rows, err := listCrewRemotes(ctx, c)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].Slug == slug {
			return &rows[i], nil
		}
	}
	return nil, nil
}

// listCrewRemotes pulls /api/v1/crews and decodes the FULL crew
// shape the manifest cares about. Distinct from crew_template.go's
// listCrews (which only needs id/name/slug) because Plan needs to
// diff every config column.
func listCrewRemotes(ctx context.Context, c internalapi.Client) ([]CrewRemote, error) {
	resp, err := c.Get(ctx, "/api/v1/crews")
	if err != nil {
		return nil, fmt.Errorf("GET /api/v1/crews: %w", err)
	}
	if err := checkStatus(resp, "list crews"); err != nil {
		return nil, err
	}
	body, err := readAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read /api/v1/crews body: %w", err)
	}
	if len(body) == 0 {
		return nil, nil
	}
	// Try flat array first; tolerate {crews: [...]} wrapper for
	// forward compatibility with a future paginated list response.
	var flat []CrewRemote
	if err := json.Unmarshal(body, &flat); err == nil {
		return flat, nil
	}
	var wrapped struct {
		Crews []CrewRemote `json:"crews"`
	}
	if err := json.Unmarshal(body, &wrapped); err != nil {
		return nil, fmt.Errorf("decode /api/v1/crews: %w", err)
	}
	return wrapped.Crews, nil
}

// ── Export ───────────────────────────────────────────────────────────────

// ExportCrews fetches every crew in the workspace and re-assembles
// each as a CrewDocument suitable for re-applying. The inverse of
// Plan/Create — fields the manifest doesn't model (cached_image,
// config_hash, container_ttl_hours, …) are dropped. Network access
// comes back under devcontainer.network_mode / allowed_domains.
//
// Lossy round-trip
// ----------------
//
// The devcontainer JSON is decoded back into the typed Devcontainer
// struct WHERE POSSIBLE and into Raw for unknown keys. Operators who
// stored exotic devcontainer.json shapes will see them round-trip
// via Raw, not via typed YAML fields. That's by design: typed fields
// stay small and obvious; Raw absorbs the long tail.
//
// Sorted by slug so snapshot diffs are stable across runs.
func ExportCrews(ctx context.Context, c internalapi.Client) ([]*CrewDocument, error) {
	rows, err := listCrewRemotes(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("export crews: %w", err)
	}
	out := make([]*CrewDocument, 0, len(rows))
	for _, r := range rows {
		if deref(r.ServicesJSON) == serviceconfig.Redacted {
			return nil, fmt.Errorf("crew %q: private service configuration cannot be exported; use the original manifest", r.Slug)
		}
		if r.Environment.Hidden() {
			return nil, fmt.Errorf("crew %q: only an owner, an admin or a manager of this crew can export it, because the manifest holds its full configuration", r.Slug)
		}
		doc := &CrewDocument{
			APIVersion: crewAPIVersion,
			Kind:       crewKind,
			Metadata: internalapi.Metadata{
				Name: r.Name,
				Slug: r.Slug,
			},
			Spec: CrewSpec{
				Icon:         deref(r.Icon),
				Color:        deref(r.Color),
				RuntimeImage: deref(r.RuntimeImage),
			},
		}
		if r.Description != nil && *r.Description != "" {
			doc.Metadata.Description = *r.Description
		}
		if r.DevcontainerConfig != nil && *r.DevcontainerConfig != "" {
			if dc, err := parseDevcontainerJSON(*r.DevcontainerConfig); err == nil && dc != nil {
				doc.Spec.Devcontainer = dc
			}
			// Decode error: silently skip — exporting half a config
			// is worse than dropping it. The server's source row is
			// untouched; operators re-export after fixing.
		}
		if deref(r.NetworkMode) == "restricted" || r.AllowPrivateEndpoints {
			if doc.Spec.Devcontainer == nil {
				doc.Spec.Devcontainer = &Devcontainer{}
			}
			doc.Spec.Devcontainer.NetworkMode = deref(r.NetworkMode)
			doc.Spec.Devcontainer.AllowedDomains = append([]string{}, r.AllowedDomains...)
			if r.AllowPrivateEndpoints {
				v := true
				doc.Spec.Devcontainer.AllowPrivateEndpoints = &v
			}
		}
		if r.MiseConfig != nil && *r.MiseConfig != "" {
			if mc, err := parseMiseConfigJSON(*r.MiseConfig); err == nil && mc != nil {
				doc.Spec.Mise = mc
			} else if !strings.HasPrefix(strings.TrimSpace(*r.MiseConfig), "{") {
				if _, err := devcontainer.ParseMiseConfig(*r.MiseConfig); err == nil {
					if doc.Spec.Devcontainer == nil {
						doc.Spec.Devcontainer = &Devcontainer{}
					}
					doc.Spec.Devcontainer.Mise = *r.MiseConfig
				}
			}
		}
		if r.ServicesJSON != nil && *r.ServicesJSON != "" {
			var svcs []Service
			if err := json.Unmarshal([]byte(*r.ServicesJSON), &svcs); err == nil {
				doc.Spec.Services = svcs
			}
		}
		out = append(out, doc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Metadata.Slug < out[j].Metadata.Slug })
	return out, nil
}

// parseDevcontainerJSON decodes the column's JSON string back into
// a Devcontainer. Unknown keys land in Raw so a round-trip is
// byte-stable. Returns (nil, nil) for an empty input.
func parseDevcontainerJSON(s string) (*Devcontainer, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fmt.Errorf("decode devcontainer_config: %w", err)
	}
	out := &Devcontainer{Raw: map[string]any{}}
	// Pull each known key into the typed field, deleting from raw.
	if v, ok := raw["image"].(string); ok {
		out.Image = v
		delete(raw, "image")
	}
	if v, ok := raw["features"].(map[string]any); ok {
		out.Features = v
		delete(raw, "features")
	}
	if v, ok := raw["containerEnv"].(map[string]any); ok {
		out.Env = map[string]string{}
		for k, val := range v {
			if s, ok := val.(string); ok {
				out.Env[k] = s
			}
		}
		delete(raw, "containerEnv")
	}
	if v, ok := raw["postCreateCommand"].(string); ok {
		out.PostCreateCommand = v
		delete(raw, "postCreateCommand")
	}
	if hr, ok := raw["hostRequirements"].(map[string]any); ok {
		if m, ok := hr["memory"].(string); ok {
			// "4096mb" → 4096. Tolerate trailing "mb" / "MB"; fall
			// back to 0 (omitted) on anything else.
			trimmed := strings.TrimSuffix(strings.TrimSuffix(m, "mb"), "MB")
			var n int
			_, _ = fmt.Sscanf(trimmed, "%d", &n)
			out.MemoryMB = n
		}
		if c, ok := hr["cpus"].(float64); ok {
			out.CPUs = c
		}
		delete(raw, "hostRequirements")
	}
	if len(raw) > 0 {
		out.Raw = raw
	} else {
		out.Raw = nil
	}
	// If nothing meaningful landed in the typed fields and Raw is
	// also empty, return nil rather than an empty struct — keeps
	// the exported YAML uncluttered.
	if out.Image == "" && len(out.Features) == 0 && len(out.Env) == 0 &&
		out.PostCreateCommand == "" && out.MemoryMB == 0 && out.CPUs == 0 &&
		len(out.Raw) == 0 {
		return nil, nil
	}
	return out, nil
}

// parseMiseConfigJSON decodes the mise_config column back into a
// MiseConfig. Same Raw-stash strategy as parseDevcontainerJSON.
func parseMiseConfigJSON(s string) (*MiseConfig, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fmt.Errorf("decode mise_config: %w", err)
	}
	out := &MiseConfig{Raw: map[string]any{}}
	if v, exists := raw["ai_cli_check"]; exists {
		value, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("decode mise ai_cli_check: expected string")
		}
		if err := (&devcontainer.MiseConfig{AICLICheck: value}).Validate(); err != nil {
			return nil, err
		}
		out.AICLICheck = value
		delete(raw, "ai_cli_check")
	}
	if v, exists := raw["lock"]; exists {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &out.Lock); err != nil {
			return nil, fmt.Errorf("decode mise lock: %w", err)
		}
		if err := out.Lock.Validate(); err != nil {
			return nil, err
		}
		delete(raw, "lock")
	}
	if v, ok := raw["tools"].(map[string]any); ok {
		out.Tools = map[string]string{}
		for k, val := range v {
			if s, ok := val.(string); ok {
				out.Tools[k] = s
			}
		}
		delete(raw, "tools")
	}
	if len(raw) > 0 {
		out.Raw = raw
	} else {
		out.Raw = nil
	}
	if len(out.Tools) == 0 && len(out.Raw) == 0 && out.Lock == nil && out.AICLICheck == "" {
		return nil, nil
	}
	return out, nil
}

// ── Small helpers ────────────────────────────────────────────────────────

// jsonStringEqual normalises two JSON strings (parsing + re-marshaling)
// before comparing. Catches whitespace differences and key-order
// drift that would otherwise produce false "drifted" verdicts on
// every Plan against a stable backend.
func jsonStringEqual(a, b string) bool {
	if a == b {
		return true
	}
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	var av, bv any
	if err := json.Unmarshal([]byte(a), &av); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(b), &bv); err != nil {
		return false
	}
	ab, err := json.Marshal(av)
	if err != nil {
		return false
	}
	bb, err := json.Marshal(bv)
	if err != nil {
		return false
	}
	return string(ab) == string(bb)
}
