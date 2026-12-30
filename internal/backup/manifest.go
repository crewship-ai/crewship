package backup

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// Scope identifies the granularity of a backup bundle.
type Scope string

const (
	ScopeCrew      Scope = "crew"
	ScopeWorkspace Scope = "workspace"
	ScopeInstance  Scope = "instance"
)

// Valid reports whether s is a known scope value.
func (s Scope) Valid() bool {
	switch s {
	case ScopeCrew, ScopeWorkspace, ScopeInstance:
		return true
	default:
		return false
	}
}

// ScopeLevel selects which of the per-crew filesystem sections the
// collector pulls into the bundle. Three presets — Quick / Standard
// / Full — keep the admin UX manageable while still giving operators
// real choice between snapshot speed (~1 MiB) and full preservation
// of installed services (~50+ MiB depending on /var/lib content).
//
// Restore is preset-agnostic: missing sections are silent skips, so
// a Quick bundle can be restored into the same target as a Full one
// without flag wrangling.
type ScopeLevel string

const (
	// ScopeLevelQuick captures only /workspace + /output (agent
	// memory). Use when you need a fast snapshot of "what the agent
	// is currently working on" without the home dir / tools / system
	// data tail.
	ScopeLevelQuick ScopeLevel = "quick"
	// ScopeLevelStandard adds /home/agent + /opt/crew-tools to the
	// Quick set. This is the default and matches what every release
	// up to and including the /var/lib expansion was producing.
	ScopeLevelStandard ScopeLevel = "standard"
	// ScopeLevelFull adds /var/lib on top of Standard so any service
	// the agent installed and started inside the container (redis,
	// postgresql, mysql, ...) round-trips through the bundle.
	ScopeLevelFull ScopeLevel = "full"
)

// Valid reports whether l is a known scope level.
func (l ScopeLevel) Valid() bool {
	switch l {
	case ScopeLevelQuick, ScopeLevelStandard, ScopeLevelFull:
		return true
	default:
		return false
	}
}

// DefaultScopeLevel is what an empty / unspecified preset resolves
// to. Standard matches the historical (pre-preset) collector
// behaviour exactly, so existing call sites don't change shape.
const DefaultScopeLevel = ScopeLevelStandard

// Target describes where a bundle can be restored.
//   - "same-instance": crew-scope bundles; cannot be restored to a
//     different Crewship instance in MVP due to FK / ID remapping gaps.
//   - "any-instance": workspace-scope and instance-scope bundles are
//     self-contained and portable across instances.
type Target string

const (
	TargetSameInstance Target = "same-instance"
	TargetAnyInstance  Target = "any-instance"
)

// Manifest is the strongly-typed representation of MANIFEST.json inside
// a bundle. It is always stored in plaintext (never inside the AGE
// payload) so that `crewship backup inspect` works without a passphrase.
//
// Field additions are backward-compatible: readers ignore unknown fields
// and writers always include the current set. Removals require a bump
// of FormatVersion.
type Manifest struct {
	FormatVersion           int    `json:"format_version" yaml:"format_version"`
	CrewshipVersionAtBackup string `json:"crewship_version_at_backup" yaml:"crewship_version_at_backup"`
	SchemaMigrationVersions []int  `json:"schema_migration_versions" yaml:"schema_migration_versions"`
	Scope                   Scope  `json:"scope" yaml:"scope"`
	// ScopeLevel records which preset (quick/standard/full) the
	// admin chose at create time so the UI can render a coherent
	// badge without re-deriving from CrewSummary.*Included flags.
	// Older bundles that pre-date the preset feature omit this
	// field entirely; the catalog migration backfills 'standard'.
	ScopeLevel        ScopeLevel `json:"scope_level,omitempty" yaml:"scope_level,omitempty"`
	CompatibleTargets []Target   `json:"compatible_targets" yaml:"compatible_targets"`
	CreatedAt         time.Time  `json:"created_at" yaml:"created_at"`
	CreatedBy         Actor      `json:"created_by" yaml:"created_by"`
	SourceInstance    Instance   `json:"source_instance" yaml:"source_instance"`
	Contents          Contents   `json:"contents" yaml:"contents"`
	Encryption        Encryption `json:"encryption" yaml:"encryption"`
	Checksums         Checksums  `json:"checksums" yaml:"checksums"`
	// Conversion is set on a bundle written by `crewship backup convert`
	// and records where it came from. Nil on every bundle written by
	// backup create. Additive field; readers that predate it ignore it.
	Conversion *Conversion `json:"conversion,omitempty" yaml:"conversion,omitempty"`
	// Kind is "custom" on a bundle that carries only some contents
	// categories (Categories lists them) — such a bundle never counts as
	// protecting a workspace. Empty on every full bundle. Additive field.
	Kind       string   `json:"kind,omitempty" yaml:"kind,omitempty"`
	Categories []string `json:"categories,omitempty" yaml:"categories,omitempty"`
}

// Conversion is the provenance of a converted bundle: which format it
// was converted from, when, by which Crewship version, and the payload
// digest of the original, so the two can be matched later. The full
// per-step report is printed by the convert command, not stored here.
type Conversion struct {
	FromFormatVersion   int       `json:"from_format_version" yaml:"from_format_version"`
	ConvertedAt         time.Time `json:"converted_at" yaml:"converted_at"`
	ConverterVersion    string    `json:"converter_version,omitempty" yaml:"converter_version,omitempty"`
	SourcePayloadSHA256 string    `json:"source_payload_sha256" yaml:"source_payload_sha256"`
	// Unrecoverable repeats the report's unrecoverable lines so an
	// operator inspecting the converted bundle later still sees what it
	// can never contain.
	Unrecoverable []string `json:"unrecoverable,omitempty" yaml:"unrecoverable,omitempty"`
}

// Actor describes the user who created or restored the bundle.
type Actor struct {
	UserID string `json:"user_id" yaml:"user_id"`
	Email  string `json:"email" yaml:"email"`
	Role   string `json:"role" yaml:"role"`
}

// Instance describes the Crewship installation that produced the bundle.
type Instance struct {
	Hostname      string `json:"hostname" yaml:"hostname"`
	Platform      string `json:"platform" yaml:"platform"`
	DockerVersion string `json:"docker_version,omitempty" yaml:"docker_version,omitempty"`
}

// Contents enumerates what sections of the bundle are populated. This
// is primarily informational; the authoritative listing lives inside
// the payload tar.
type Contents struct {
	ServiceSnapshots int               `json:"service_snapshots,omitempty" yaml:"service_snapshots,omitempty"`
	Workspace        *WorkspaceSummary `json:"workspace,omitempty" yaml:"workspace,omitempty"`
	Crews            []CrewSummary     `json:"crews,omitempty" yaml:"crews,omitempty"`

	// ChatRunAuditsOmitted signals that a portable export excludes the
	// private run archives stored in the full instance database snapshot.
	ChatRunAuditsOmitted bool `json:"chat_run_audits_omitted,omitempty" yaml:"chat_run_audits_omitted,omitempty"`

	// Instance-scope only (V1.5, CRE-129). Nil for MVP bundles.
	CredstoreIncluded      bool `json:"credstore_included,omitempty" yaml:"credstore_included,omitempty"`
	AuthKeysIncluded       bool `json:"auth_keys_included,omitempty" yaml:"auth_keys_included,omitempty"`
	InstanceConfigIncluded bool `json:"instance_config_included,omitempty" yaml:"instance_config_included,omitempty"`

	// MemoryBlobsIncluded is the count of content-addressed memory-
	// version blobs collected into the bundle from this scope's
	// memory_versions rows. Zero when BlobRoot wasn't configured on
	// the source instance, or the scope's DB dump doesn't carry
	// memory_versions rows at all (crew-scope bundles never do — see
	// DumpCrew).
	MemoryBlobsIncluded int `json:"memory_blobs_included,omitempty" yaml:"memory_blobs_included,omitempty"`
	// MemoryBlobsMissing is the count of memory_versions rows whose
	// sha256 did not resolve to a blob on disk at backup time — e.g.
	// a row surviving a retention sweep that pruned the blob but not
	// the audit row, or (the bug this field exists to catch) a prior
	// restore that landed memory_versions rows without their blobs.
	// Bundle creation does not fail on this; it's surfaced so an
	// operator can investigate via `crewship memory versions`.
	MemoryBlobsMissing int `json:"memory_blobs_missing,omitempty" yaml:"memory_blobs_missing,omitempty"`

	// MissingContainerCrews names crews that had a provisioned
	// container (cached_image set) whose container was absent from the
	// daemon at create time, so this bundle carries their DB rows and
	// NONE of their files (#2612). Deliberately excludes crews that
	// were never provisioned — a DB-only crew is complete for what it
	// is; a provisioned crew without its container is a gap. Empty or
	// nil on a complete bundle. Restores read this: those crews' files
	// cannot be landed from this bundle no matter what comes after.
	MissingContainerCrews []string `json:"missing_container_crews,omitempty" yaml:"missing_container_crews,omitempty"`

	// AttachmentsIncluded is the number of distinct attachment blobs
	// (content-addressed files under <root>/attachments/<workspace>/…)
	// this bundle carries in its attachment-blobs/ section, one per sha256
	// referenced by the dump's `attachments` rows. Zero on every bundle
	// written before the section existed — those carried the rows and none
	// of the files.
	AttachmentsIncluded int `json:"attachments_included,omitempty" yaml:"attachments_included,omitempty"`
	// AttachmentsMissing is the number of distinct attachment sha256 values
	// the dump references whose file was NOT on disk (or attachment storage
	// was not configured) at create time. Not a create failure — the rows
	// still ride — but always also recorded as an Incomplete item, so a
	// bundle that lacks files never reads as complete.
	AttachmentsMissing int `json:"attachments_missing,omitempty" yaml:"attachments_missing,omitempty"`

	// Incomplete lists everything this bundle should have carried and does
	// not, one item per kind (and per crew for container_missing). It is the
	// single place a reader asks "is this backup complete?" — the counters
	// above and MissingContainerCrews stay for older readers, and this list
	// is derived from the same observations, so they cannot disagree. Empty
	// or absent on a complete bundle.
	Incomplete []IncompleteItem `json:"incomplete,omitempty" yaml:"incomplete,omitempty"`

	// Environments lists the complete container environments this bundle
	// carries (Track E), one per crew: platform, the blob digests its image
	// needs and whether those ride inline. The configuration itself is in
	// the encrypted payload (environments/<crew>.json). Empty on a bundle
	// taken with env_mode=files.
	Environments []EnvironmentSummary `json:"environments,omitempty" yaml:"environments,omitempty"`

	// TableRowCounts records, per table, how many rows the DB dump
	// (DumpWorkspace / DumpCrew) wrote into this bundle's payload at
	// create time — len(dump.Tables[table]) for every table the dump
	// touched, including tables with zero rows (#2009). Additive field:
	// nil/empty on any bundle written before this existed, or on a bundle
	// with no DB section at all (files-only resume, instance-scope
	// backups that carry no workspace dump). Verify and restore both
	// treat an empty map as "completeness unverifiable" — never as "zero
	// rows recorded, so anything goes" and never as a failure.
	//
	// What this catches, and what it deliberately does not: it is
	// len(dump.Tables[table]), read from the SAME in-memory dump that is
	// then written into the payload — not an independently re-derived
	// count. A create-time scoping bug that produces too few rows (#1973's
	// shape) affects this number and the payload identically, so a bundle
	// with that bug still has TableRowCounts that agree with itself. What
	// this DOES catch is the payload diverging from what its own manifest
	// claims — a corrupted or hand-edited bundle, or a future refactor
	// that lets the two numbers drift apart. "The bundle is intact" is
	// the guarantee; "the bundle is everything" (independent
	// re-derivation against the source) is ScopeReconciliation's job.
	TableRowCounts map[string]int `json:"table_row_counts,omitempty" yaml:"table_row_counts,omitempty"`

	// ScopeReconciliation is the independent half of #2009: workspace rows
	// the source schema reaches that the dump's scope filters did not
	// export, measured in the dump's own snapshot at create time. Verify
	// fails a bundle that records a shortfall, encrypted or not, since the
	// manifest is readable without the key. Additive: nil on older bundles
	// and on scopes that do not run it.
	ScopeReconciliation *ScopeReconciliation `json:"scope_reconciliation,omitempty" yaml:"scope_reconciliation,omitempty"`

	// Instance is set on instance-scope bundles only: the workspaces in the
	// snapshot, every file store with its file count and index digest, the
	// database snapshot's size and digest, the vault key versions the
	// database references and whether the recovery kit rides along, and how
	// long writes were held. For those bundles TableRowCounts counts every
	// table in the snapshot. Additive field; nil everywhere else.
	Instance *InstanceContents `json:"instance,omitempty" yaml:"instance,omitempty"`
}

// Incomplete item kinds. Readers must tolerate kinds they do not know —
// new ones are added without a format bump.
const (
	// IncompleteAttachmentMissing: attachment rows whose blob was not
	// collected (file absent, or attachment storage not configured).
	IncompleteAttachmentMissing = "attachment_missing"
	// IncompleteMemoryBlobMissing: memory_versions rows whose content blob
	// was absent from the memory version store.
	IncompleteMemoryBlobMissing = "memory_blob_missing"
	// IncompleteContainerMissing: a provisioned crew whose container was not
	// found or could not be read (no container runtime), so none of its
	// container files are in the bundle.
	IncompleteContainerMissing = "container_missing"
	// IncompleteAttachmentConflict is restore-side only: the target already
	// held a DIFFERENT file at the blob's path, which restore never
	// overwrites.
	IncompleteAttachmentConflict = "attachment_conflict"
	// IncompleteCrewSectionFailed: Docker refused to start copying one of a
	// crew's sections (e.g. a bind mount whose host directory is gone); the
	// crew's other sections are in the bundle, that one is not.
	IncompleteCrewSectionFailed = "crew_section_failed"
	// IncompleteFileUnreadable: files in an instance file store the server
	// could not read (owned by a container user with mode 0600, say); every
	// other file of the store is in the bundle.
	IncompleteFileUnreadable = "file_unreadable"
)

// IncompleteItem is one kind of gap in a bundle (or, on a RestoreResult, in
// what a restore landed). Count is how many things of that kind; Detail is a
// sentence an operator can act on; Workspace, when set, is the workspace id
// the gap belongs to.
type IncompleteItem struct {
	Kind      string `json:"kind" yaml:"kind"`
	Detail    string `json:"detail" yaml:"detail"`
	Count     int    `json:"count" yaml:"count"`
	Workspace string `json:"workspace,omitempty" yaml:"workspace,omitempty"`
	// AttachmentIDs names attachment rows the gap affects (attachment_missing
	// only), up to the same limit the Detail text lists. Bundles written
	// before this field carry the ids in Detail only.
	AttachmentIDs []string `json:"attachment_ids,omitempty" yaml:"attachment_ids,omitempty"`
}

// IncompleteCount totals affected items, including summaries. Older records
// without a count still represent one gap.
func IncompleteCount(items []IncompleteItem) int {
	total := 0
	for _, item := range items {
		total += max(1, item.Count)
	}
	return total
}

// WorkspaceSummary carries workspace-level identity fields.
type WorkspaceSummary struct {
	ID   string `json:"id" yaml:"id"`
	Slug string `json:"slug" yaml:"slug"`
	Name string `json:"name" yaml:"name"`
}

// CrewSummary carries per-crew provenance. Image digests are pinned so
// that V2 restore can rebuild the exact devcontainer image even if
// `crewship/agent-runtime:latest` has moved.
type CrewSummary struct {
	ID                         string       `json:"id" yaml:"id"`
	Slug                       string       `json:"slug" yaml:"slug"`
	Name                       string       `json:"name" yaml:"name"`
	RuntimeImage               string       `json:"runtime_image,omitempty" yaml:"runtime_image,omitempty"`
	BaseImageDigest            string       `json:"base_image_digest,omitempty" yaml:"base_image_digest,omitempty"`
	CachedImageDigest          string       `json:"cached_image_digest,omitempty" yaml:"cached_image_digest,omitempty"`
	ConfigHash                 string       `json:"config_hash,omitempty" yaml:"config_hash,omitempty"`
	DevcontainerConfigIncluded bool         `json:"devcontainer_config_included" yaml:"devcontainer_config_included"`
	MiseConfigIncluded         bool         `json:"mise_config_included" yaml:"mise_config_included"`
	Features                   []FeaturePin `json:"features,omitempty" yaml:"features,omitempty"`
	WorkspaceIncluded          bool         `json:"workspace_included" yaml:"workspace_included"`
	VolumesIncluded            []string     `json:"volumes_included,omitempty" yaml:"volumes_included,omitempty"`
	// MemoryIncluded reports whether the bundle carries the crew's
	// memory tree — /crew/shared/.memory and /crew/agents/<slug>/.memory.
	//
	// It did not mean that before FormatVersion 3. Up to and including
	// FormatVersion 2 the collector took /output and filed it under the
	// "memory" section, and this flag was set from "the crew had a
	// container", so it read true on every bundle including the ones
	// that held no memory at all (#1713). Never read it without
	// consulting the format version — CrewSummary.HasCrewMemory does
	// that for you.
	// It is set from the count of regular files inside a `.memory`
	// directory — not from "the /crew section produced tar entries".
	// The docker provider creates crews/<id>/shared and
	// crews/<id>/agents at container-creation time, so an entry count
	// reads >= 2 for a crew that has never written a memory note, and
	// the flag would be back to asserting something nobody checked.
	MemoryIncluded bool `json:"memory_included" yaml:"memory_included"`
	// CrewFilesIncluded reports whether the /crew section carries ANY
	// regular file — memory or otherwise (init.sh, crew-level content).
	// Separate from MemoryIncluded because the two answer different
	// questions: this one gates whether the restore has a /crew section
	// worth landing, that one answers the operator asking whether their
	// agents' memory is in the bundle. Absent on bundles older than
	// FormatVersion 3.
	CrewFilesIncluded bool `json:"crew_files_included,omitempty" yaml:"crew_files_included,omitempty"`
	// OutputIncluded reports the /output section, which the "memory"
	// section name historically referred to. Absent on bundles older
	// than FormatVersion 3.
	OutputIncluded bool `json:"output_included,omitempty" yaml:"output_included,omitempty"`
	// SystemIncluded is set when the bundle carries the /var/lib
	// section (any service data the agent populated at runtime —
	// redis dump.rdb, postgresql data dir, etc.). Bundles produced
	// before this section was added omit the field entirely; the
	// restore preflight treats absent as "no system data to land".
	SystemIncluded   bool  `json:"system_included,omitempty" yaml:"system_included,omitempty"`
	AgentCount       int   `json:"agent_count" yaml:"agent_count"`
	PayloadSizeBytes int64 `json:"payload_size_bytes,omitempty" yaml:"payload_size_bytes,omitempty"`
	// ContainerMissing marks a crew that HAD a provisioned container
	// (cached_image set) but no container on the daemon at create time,
	// so the bundle carries none of its files. Distinct from a
	// never-provisioned crew, where no files ever existed to omit
	// (#2612). Mirrors Contents.MissingContainerCrews per crew.
	ContainerMissing bool `json:"container_missing,omitempty" yaml:"container_missing,omitempty"`
	// FailedSections names the sections Docker refused to start copying
	// ("/workspace: <daemon error>"); their *_included flags stay false, so
	// a restore does not look for them.
	FailedSections []string `json:"failed_sections,omitempty" yaml:"failed_sections,omitempty"`
}

// HasCrewMemory answers the only question an operator actually asks of
// memory_included: will restoring this bundle bring the crew's memory
// back? For bundles at FormatVersion 3 and above the flag is set from
// what the collector observed itself writing, so it answers directly.
// Below that the flag was an assertion about a section that never held
// memory, so the honest answer is no, regardless of what it says.
func (c CrewSummary) HasCrewMemory(formatVersion int) bool {
	if formatVersion < FormatVersionCrewMemory {
		return false
	}
	return c.MemoryIncluded
}

// HasFilesystemSections reports whether the bundle carries ANY per-crew
// container state for this crew — the condition the restore docker phase
// gates on.
func (c CrewSummary) HasFilesystemSections(formatVersion int) bool {
	return c.WorkspaceIncluded || c.SystemIncluded ||
		len(c.VolumesIncluded) > 0 ||
		c.OutputIncluded ||
		// CrewFilesIncluded, not HasCrewMemory: /crew can carry content
		// that is not memory (init.sh), and that content still needs a
		// container to land in. Gating on the memory flag alone would
		// skip the section for a crew whose /crew holds real files.
		c.CrewFilesIncluded || c.HasCrewMemory(formatVersion) ||
		// Pre-v3 bundles set MemoryIncluded for the /output section.
		(formatVersion < FormatVersionCrewMemory && c.MemoryIncluded)
}

// FeaturePin pins a devcontainer feature OCI reference to a digest so
// that rebuild on restore is reproducible.
type FeaturePin struct {
	Name   string `json:"name" yaml:"name"`
	Digest string `json:"digest" yaml:"digest"`
}

// Encryption records how the payload is sealed. When Enabled is false,
// the payload sits in the outer tar as plaintext and must carry a
// warning to the user.
type Encryption struct {
	Enabled       bool     `json:"enabled" yaml:"enabled"`
	Algorithm     string   `json:"algorithm,omitempty" yaml:"algorithm,omitempty"`
	KeyDerivation string   `json:"key_derivation,omitempty" yaml:"key_derivation,omitempty"`
	Recipients    []string `json:"recipients,omitempty" yaml:"recipients,omitempty"`
}

// Checksums records integrity hashes. PayloadSHA256 covers the bytes of
// the (possibly encrypted) payload blob inside the bundle; it does not
// cover MANIFEST.json itself.
type Checksums struct {
	PayloadSHA256 string `json:"payload_sha256" yaml:"payload_sha256"`
}

// Validate performs structural validation on the manifest. It does not
// verify checksums or touch disk.
func (m *Manifest) Validate() error {
	if m.FormatVersion <= 0 {
		return fmt.Errorf("%w: format_version must be positive", ErrInvalidManifest)
	}
	if !m.Scope.Valid() {
		return fmt.Errorf("%w: scope %q not in {crew, workspace, instance}", ErrInvalidScope, m.Scope)
	}
	// scope_level was added after FormatVersion=1 shipped, so an
	// empty value means "legacy bundle from before presets". Only
	// reject NON-empty values that aren't a known preset — that
	// catches a tampered or future-version manifest leaking an
	// unknown preset into restore / UI badge logic.
	if m.ScopeLevel != "" && !m.ScopeLevel.Valid() {
		return fmt.Errorf("%w: scope_level %q not in {quick, standard, full}", ErrInvalidManifest, m.ScopeLevel)
	}
	if len(m.CompatibleTargets) == 0 {
		return fmt.Errorf("%w: compatible_targets must not be empty", ErrInvalidManifest)
	}
	if m.CreatedAt.IsZero() {
		return fmt.Errorf("%w: created_at must be set", ErrInvalidManifest)
	}
	if m.CreatedBy.UserID == "" {
		return fmt.Errorf("%w: created_by.user_id must be set", ErrInvalidManifest)
	}
	if m.Checksums.PayloadSHA256 == "" {
		return fmt.Errorf("%w: checksums.payload_sha256 must be set", ErrInvalidManifest)
	}
	return nil
}

// WriteTo serializes m as pretty-printed JSON to w. A trailing newline
// is emitted so the file is POSIX text-file compliant.
func (m *Manifest) WriteTo(w io.Writer) (int64, error) {
	// Count bytes via a wrapper; json.Encoder does not expose counts.
	cw := &countingWriter{w: w}
	enc := json.NewEncoder(cw)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return cw.n, err
	}
	return cw.n, nil
}

// ReadManifest parses MANIFEST.json bytes into a Manifest and validates
// it structurally. Unknown fields are tolerated (forward-compat rule).
//
// format_version is read first. A newer format may legitimately drop or
// retype a field, or add a scope this reader does not know, so a manifest
// from a newer format that this reader cannot decode or validate is
// reported as a *FormatTooNewError ("upgrade Crewship"), never as an
// invalid or corrupt bundle. A newer manifest that still decodes and
// validates is returned without an error, as before: the bundle readers
// then return it together with the FormatTooNewError from
// CompatibilityReason, so callers can still show what the bundle holds.
func ReadManifest(data []byte) (*Manifest, error) {
	if written, by, ok := peekFormatVersion(data); ok && written > FormatVersion {
		var m Manifest
		if json.Unmarshal(data, &m) == nil && m.Validate() == nil {
			return &m, nil
		}
		return nil, &FormatTooNewError{Written: written, CrewshipVersion: by}
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidManifest, err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// peekFormatVersion reads only format_version (and, when it is a string,
// crewship_version_at_backup) from a manifest, ignoring every other field,
// so the version gate does not depend on the rest of the layout.
func peekFormatVersion(data []byte) (written int, crewshipVersion string, ok bool) {
	var head map[string]json.RawMessage
	if json.Unmarshal(data, &head) != nil {
		return 0, "", false
	}
	raw, present := head["format_version"]
	if !present || json.Unmarshal(raw, &written) != nil {
		return 0, "", false
	}
	if raw, present := head["crewship_version_at_backup"]; present {
		var v string
		// Shown in an error message, so only a plain version string.
		if json.Unmarshal(raw, &v) == nil && len(v) <= 64 && strings.IndexFunc(v, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(".-+_", r))
		}) < 0 {
			crewshipVersion = v
		}
	}
	return written, crewshipVersion, true
}

// countingWriter wraps an io.Writer to count how many bytes have passed
// through it. Used internally for manifest serialization where the
// *json.Encoder does not expose a byte counter.
type countingWriter struct {
	w io.Writer
	n int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n += int64(n)
	return n, err
}
