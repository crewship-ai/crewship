package backup

// Checks a restore runs before anything changes: is there room, can this
// server read the bundle (directly or through a converter), can it run the
// crews it carries, which host settings must NOT come back on by themselves,
// and does the target collide with something.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"runtime"
	"sort"
	"strings"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/database"
)

// RestoreChecks is the answer to POST …/backups/restore/checks.
type RestoreChecks struct {
	Space  SpaceCheck  `json:"space"`
	Format FormatCheck `json:"format"`
	// Schema: whether this binary knows every database migration the bundle
	// records and, for a workspace or crew target, whether this server's
	// database has applied them (the restore's own gate). A bundle from a
	// newer Crewship also fails Format, so a client that predates this check
	// still stops.
	Schema    SchemaCheck    `json:"schema"`
	Runtime   RuntimeCheck   `json:"runtime"`
	Unsafe    []string       `json:"unsafe"`
	Conflicts ConflictsCheck `json:"conflicts"`
	// Environments is one runtime check per complete container environment
	// the bundle carries: restore, rebuild (architecture or layers missing:
	// data back, environment rebuilt from the crew image) or skip (no
	// Docker). Always an array.
	Environments []EnvironmentCheck `json:"environments"`
}

// SpaceCheck: room on the data directory.
type SpaceCheck struct {
	OK        bool  `json:"ok"`
	NeedBytes int64 `json:"need_bytes"`
	FreeBytes int64 `json:"free_bytes"`
}

// FormatCheck: whether this server reads the bundle directly or through a
// converter first.
type FormatCheck struct {
	OK        bool `json:"ok"`
	Version   int  `json:"version"`
	Converter bool `json:"converter"`
}

// SchemaCheck: the bundle's recorded schema against this binary's migration
// registry. Unknown lists the versions this binary does not know.
type SchemaCheck struct {
	OK      bool   `json:"ok"`
	Detail  string `json:"detail"`
	Unknown []int  `json:"unknown,omitempty"`
	// Missing are migrations this binary declares that the target database
	// has not applied (workspace and crew targets only); PendingPostDeploy
	// are post-deployment migrations still running on the target.
	Missing           []int `json:"missing,omitempty"`
	PendingPostDeploy []int `json:"pending_post_deploy,omitempty"`
}

// RuntimeCheck: Docker and architecture.
type RuntimeCheck struct {
	OK       bool     `json:"ok"`
	Detail   string   `json:"detail"`
	Warnings []string `json:"warnings"`
	// ImagesChecked is how many of the archive's crews could be compared with
	// the image this server resolves today (the archive pinned a digest and
	// the server knows the image); ImagesOlder how many of those were built
	// on a different, older one. Zero checked says nothing either way.
	ImagesChecked int `json:"images_checked"`
	ImagesOlder   int `json:"images_older"`
}

// ConflictsCheck: what the target already holds.
type ConflictsCheck struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// Restore targets (RestoreTarget in the UI model).
const (
	TargetEmptyServer  = "empty_server"
	TargetIsolated     = "isolated"
	TargetReplace      = "replace"
	TargetNewWorkspace = "new_workspace"
	TargetCrew         = "crew"
	// TargetInPlace is the backup back under its own names: a crew archive
	// as the crew it was, a workspace archive as its workspace (no replace).
	TargetInPlace = "in_place"
)

// ValidRestoreTarget reports whether t is a known target.
func ValidRestoreTarget(t string) bool {
	switch t {
	case TargetEmptyServer, TargetIsolated, TargetReplace, TargetNewWorkspace, TargetCrew, TargetInPlace:
		return true
	}
	return false
}

// RestoreCheckInput is what EvaluateRestoreChecks needs; the caller gathers
// the host facts.
type RestoreCheckInput struct {
	Manifest   *Manifest
	BundleSize int64
	Target     string
	FreeBytes  int64
	// DockerErr is nil when the daemon answered.
	DockerErr error
	// HostPlatform is os/arch of this server (default runtime.GOOS/GOARCH);
	// the Docker daemon's platform when it answered.
	HostPlatform string
	// DockerVersion is the daemon's version, when known.
	DockerVersion string
	// HasBlob reports whether an environment layer is available to this
	// server (inline in the bundle, or in the store beside it). Nil: none.
	HasBlob func(digest string) bool
	// Unsafe is what ScanUnsafeSettings found; UnsafeChecked says whether it
	// ran at all (it needs the key).
	Unsafe        []string
	UnsafeChecked bool
	// WorkspaceExists reports whether a workspace with this id or slug is on
	// the server.
	WorkspaceExists func(idOrSlug string) bool
	// AsWorkspace / AsCrew are the new names a new_workspace / crew target
	// lands under — the same values the restore itself is given.
	AsWorkspace string
	AsCrew      string
	// Slugs answers what the server holds under a workspace slug, deleted
	// rows included (the slug stays UNIQUE after a soft delete).
	Slugs SlugLookup
	// WorkspaceByID answers the same for a workspace id.
	WorkspaceByID WorkspaceIDLookup
	// CurrentImageDigest resolves an image reference to the digest this server
	// holds for it now; false when it cannot (no Docker, image not pulled).
	// Nil: the archive's image age is not compared.
	CurrentImageDigest func(image string) (digest string, ok bool)
	// TargetLedger reads this server's applied migration versions. For a
	// workspace or crew target the schema check then applies the same gate
	// the restore does (checkRestoreSchema). Nil: the bundle is judged
	// against this binary's registry only.
	TargetLedger func() ([]int, error)
}

// RestoreNeedBytes estimates the room a restore needs on the data directory.
// Instance bundles record exactly what they land; for the rest the payload
// expands, so three times the bundle is allowed.
func RestoreNeedBytes(m *Manifest, bundleSize int64) int64 {
	if m != nil && m.Contents.Instance != nil {
		n := m.Contents.Instance.DatabaseBytes + bundleSize
		for _, s := range m.Contents.Instance.Stores {
			n += s.Bytes
		}
		return n
	}
	return bundleSize * 3
}

// EvaluateRestoreChecks turns the gathered facts into the five checks.
func EvaluateRestoreChecks(in RestoreCheckInput) RestoreChecks {
	m := in.Manifest
	out := RestoreChecks{Unsafe: []string{}, Runtime: RuntimeCheck{Warnings: []string{}}, Environments: []EnvironmentCheck{}}
	need := RestoreNeedBytes(m, in.BundleSize)
	// Room for the environment layers that are loaded back.
	for _, e := range m.Contents.Environments {
		need += e.Bytes
	}
	out.Space = SpaceCheck{OK: in.FreeBytes >= need, NeedBytes: need, FreeBytes: in.FreeBytes}

	out.Format.Version = m.FormatVersion
	switch {
	case IsCompatible(m.FormatVersion):
		out.Format.OK = true
	case m.FormatVersion >= OldestRecoverableFormatVersion && m.FormatVersion < FormatVersion:
		out.Format.OK, out.Format.Converter = true, true
	}
	out.Schema = evaluateSchemaCheck(m, in.Target, in.TargetLedger)
	if len(out.Schema.Unknown) > 0 {
		// The bundle's database cannot be read by this binary either.
		out.Format.OK = false
	}

	host := in.HostPlatform
	if host == "" {
		host = runtime.GOOS + "/" + runtime.GOARCH
	}
	crews := len(m.Contents.Crews)
	switch {
	case in.DockerErr == nil:
		out.Runtime.OK = true
		out.Runtime.Detail = "Docker is available on this server (" + host + ")"
	case crews == 0:
		out.Runtime.OK = true
		out.Runtime.Detail = "Docker is not available, and the bundle carries no crews that need it"
	default:
		out.Runtime.Detail = fmt.Sprintf("Docker is not available (%v): %d crew(s) restore without their environment until it is", in.DockerErr, crews)
	}
	withEnv := map[string]bool{}
	for _, e := range m.Contents.Environments {
		withEnv[e.Crew] = true
		c := CheckEnvironment(e, host, in.DockerErr, in.HasBlob)
		out.Environments = append(out.Environments, c)
		if c.Action == EnvActionRebuild {
			out.Runtime.Warnings = append(out.Runtime.Warnings, e.Crew+": "+c.Detail)
		}
	}
	if n := len(m.Contents.Environments); n > 0 && in.DockerErr == nil {
		v := "Docker"
		if in.DockerVersion != "" {
			v += " " + in.DockerVersion
		}
		out.Runtime.Detail = fmt.Sprintf("%s, %s for %d environment(s)", v, host, n)
	}
	if src := m.SourceInstance.Platform; src != "" && crews > 0 && archOf(src) != archOf(host) {
		for _, c := range m.Contents.Crews {
			if withEnv[c.Slug] {
				continue // its environment check above already says so
			}
			out.Runtime.Warnings = append(out.Runtime.Warnings, fmt.Sprintf("crew %s was built on %s and this server is %s: its environment is rebuilt from the crew image", c.Slug, src, host))
		}
	}
	if in.CurrentImageDigest != nil {
		for _, c := range m.Contents.Crews {
			if c.RuntimeImage == "" || c.BaseImageDigest == "" {
				continue
			}
			cur, ok := in.CurrentImageDigest(c.RuntimeImage)
			if !ok || cur == "" {
				continue
			}
			out.Runtime.ImagesChecked++
			if cur != c.BaseImageDigest {
				out.Runtime.ImagesOlder++
				out.Runtime.Warnings = append(out.Runtime.Warnings, fmt.Sprintf("%s: built on an older image than this server's %s", c.Slug, c.RuntimeImage))
			}
		}
	}
	if !in.UnsafeChecked && crews > 0 {
		out.Runtime.Warnings = append(out.Runtime.Warnings, "host settings in the crews' configuration were not checked: give the key to check them")
	}
	out.Unsafe = append(out.Unsafe, in.Unsafe...)

	// What the target collides with is decided by the same rule the restore
	// applies (ValidateRestoreTarget), so a target approved here is never
	// refused there.
	slugs := in.Slugs
	if slugs == nil && in.WorkspaceExists != nil {
		slugs = func(_ context.Context, s string) (SlugState, error) {
			if in.WorkspaceExists(s) {
				return SlugLive, nil
			}
			return SlugFree, nil
		}
	}
	spec := RestoreTargetSpec{Target: in.Target, WorkspaceByID: in.WorkspaceByID}
	switch in.Target {
	case TargetInPlace:
		spec.Target = ""
	case TargetNewWorkspace:
		spec.NewName = in.AsWorkspace
	case TargetCrew:
		spec.NewName = in.AsCrew
	}
	if !ValidRestoreTarget(in.Target) {
		out.Conflicts = ConflictsCheck{Detail: "unknown target " + in.Target}
	} else if detail, err := ValidateRestoreTarget(context.Background(), m, spec, slugs); err != nil {
		var te *RestoreTargetError
		if errors.As(err, &te) {
			out.Conflicts = ConflictsCheck{Detail: te.Detail}
		} else {
			out.Conflicts = ConflictsCheck{Detail: err.Error()}
		}
	} else {
		out.Conflicts = ConflictsCheck{OK: true, Detail: detail}
	}
	return out
}

func evaluateSchemaCheck(m *Manifest, target string, ledger func() ([]int, error)) SchemaCheck {
	if len(m.SchemaMigrationVersions) > 0 && restoreTargetUsesLedger(target) && ledger != nil {
		// Workspace and crew restores land rows in this server's live
		// database, so they are judged by the gate RestoreBackup applies.
		applied, err := ledger()
		if err != nil {
			return SchemaCheck{Detail: "this server's migration ledger could not be read: " + err.Error()}
		}
		gap := database.CompareBundleSchema(m.SchemaMigrationVersions, applied)
		if err := restoreSchemaGateError(gap, m.CrewshipVersionAtBackup); err != nil {
			return SchemaCheck{Detail: err.Error(), Unknown: gap.Unknown, Missing: gap.Missing, PendingPostDeploy: gap.PendingPostDeploy}
		}
		return SchemaCheck{OK: true, Detail: fmt.Sprintf("this server's database has every migration the bundle records (%d)", len(m.SchemaMigrationVersions))}
	}
	if err := checkBundleSchemaKnown(m.SchemaMigrationVersions, m.CrewshipVersionAtBackup); err != nil {
		return SchemaCheck{Detail: err.Error(), Unknown: database.UnknownVersions(m.SchemaMigrationVersions)}
	}
	if len(m.SchemaMigrationVersions) == 0 {
		return SchemaCheck{OK: true, Detail: "the bundle records no schema versions"}
	}
	return SchemaCheck{OK: true, Detail: fmt.Sprintf("this Crewship knows all %d migration(s) the bundle records", len(m.SchemaMigrationVersions))}
}

// restoreTargetUsesLedger reports whether a restore to target writes into
// this server's live database (and is gated by its migration ledger), as
// opposed to recovering an instance into a fresh data directory.
func restoreTargetUsesLedger(target string) bool {
	switch target {
	case TargetReplace, TargetNewWorkspace, TargetCrew, TargetInPlace:
		return true
	}
	return false
}

// ErrSchemaPostDeployPending: the bundle's database finished a
// post-deployment migration this server declares but is still running in the
// background. Waiting is the fix, not an upgrade. errors.Is(err,
// ErrSchemaTooOld) holds for it, so the API keeps answering 400.
var ErrSchemaPostDeployPending error = schemaPostDeployPendingError{}

type schemaPostDeployPendingError struct{}

func (schemaPostDeployPendingError) Error() string {
	return "backup: a post-deployment migration is still running on this server"
}

func (schemaPostDeployPendingError) Is(target error) bool { return target == ErrSchemaTooOld }

// checkRestoreSchema is the schema gate for a restore into a live database:
// the bundle's recorded migrations against the target's applied ledger,
// decided by database.CompareBundleSchema. The restore checks use the same
// comparison, so a target they approve is not refused here.
func checkRestoreSchema(bundleVersions, applied []int, producedBy string) error {
	if len(bundleVersions) == 0 {
		return nil
	}
	return restoreSchemaGateError(database.CompareBundleSchema(bundleVersions, applied), producedBy)
}

func restoreSchemaGateError(gap database.BundleSchemaGap, producedBy string) error {
	switch {
	case len(gap.Unknown) > 0:
		by := ""
		if producedBy != "" {
			by = " (" + producedBy + ")"
		}
		return fmt.Errorf("%w: the bundle's database has %d migration(s) this Crewship does not know (%s): a newer or differently built release made it. Install the Crewship version that made the bundle%s or a newer one on this host, then retry the restore",
			ErrSchemaTooNew, len(gap.Unknown), versionList(gap.Unknown), by)
	case len(gap.Missing) > 0:
		return fmt.Errorf("%w: this server's database has not applied migration(s) %s that the bundle's database ran. This Crewship applies them when crewshipd starts: restart crewshipd, wait until it is serving, then retry the restore",
			ErrSchemaTooOld, namedVersionList(gap.Missing))
	case len(gap.PendingPostDeploy) > 0:
		return fmt.Errorf("%w: the bundle's database already finished the post-deployment migration(s) %s, which this server is still applying in the background. Wait until they finish (crewship db migration-status shows them), then retry the restore",
			ErrSchemaPostDeployPending, namedVersionList(gap.PendingPostDeploy))
	}
	return nil
}

// namedVersionList renders versions as "v1 (name), v2 (name)", eliding past
// eight like versionList.
func namedVersionList(versions []int) string {
	const limit = 8
	parts := make([]string, 0, min(len(versions), limit)+1)
	for i, v := range versions {
		if i == limit {
			parts = append(parts, fmt.Sprintf("and %d more", len(versions)-limit))
			break
		}
		if name := database.MigrationName(v); name != "" {
			parts = append(parts, fmt.Sprintf("v%d (%s)", v, name))
		} else {
			parts = append(parts, fmt.Sprintf("v%d", v))
		}
	}
	return strings.Join(parts, ", ")
}

func archOf(platform string) string {
	if i := strings.LastIndex(platform, "/"); i >= 0 {
		return platform[i+1:]
	}
	return platform
}

// ScanUnsafeSettings decrypts the bundle and reads every crew's devcontainer
// configuration for host settings a restore must NOT switch back on by
// itself: a Docker socket mount, privileged mode, host path binds. For an
// instance bundle the per-workspace crew archives are read too.
func ScanUnsafeSettings(ctx context.Context, bundlePath string, identities []age.Identity, passphrase string) ([]string, error) {
	ctx, release, limitErr := BeginRestoreRead(ctx)
	if limitErr != nil {
		return nil, limitErr
	}
	defer release()

	_, tr, closeAll, err := openInstancePayload(bundlePath, identities, passphrase, ctx)
	if err != nil {
		return nil, err
	}
	defer closeAll()
	found := map[string]bool{}
	if err := scanDevcontainers(ctx, tr, "", found); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(found))
	for s := range found {
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

func scanDevcontainers(ctx context.Context, tr *TarZstReader, where string, found map[string]bool) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("backup: read payload: %w", err)
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		switch {
		case strings.HasPrefix(name, "devcontainer/") && strings.HasSuffix(name, "/devcontainer.json"):
			data, err := io.ReadAll(io.LimitReader(RestoreBufferedReader(ctx, tr), maxBackupDevcontainerEntryBytes))
			if err != nil {
				return err
			}
			crew := path.Base(path.Dir(name))
			if where != "" {
				crew = where + "/" + crew
			}
			for _, s := range UnsafeDevcontainerSettings(crew, data) {
				found[s] = true
			}
		case strings.HasPrefix(name, environmentsPrefix) && strings.HasSuffix(name, ".json") && !strings.Contains(strings.TrimPrefix(name, environmentsPrefix), "/"):
			// A complete environment's recorded container settings: what
			// was captured from `docker inspect` and is restored off.
			data, err := io.ReadAll(io.LimitReader(RestoreBufferedReader(ctx, tr), maxEnvironmentRecordBytes))
			if err != nil {
				return err
			}
			var env Environment
			if err := json.Unmarshal(data, &env); err != nil {
				found["unreadable environment record "+name] = true
				continue
			}
			if where != "" {
				env.Crew = where + "/" + env.Crew
			}
			for _, s := range env.UnsafeSentences() {
				found[s] = true
			}
		case (strings.HasPrefix(name, instanceCrewsPrefix) || strings.HasPrefix(name, instanceEnvPrefix)) && strings.HasSuffix(name, instanceCrewsSuffix):
			inner, err := NewTarZstReader(tr, ctx)
			if err != nil {
				return err
			}
			ws := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(name, instanceCrewsPrefix), instanceEnvPrefix), instanceCrewsSuffix)
			err = scanDevcontainers(ctx, inner, ws, found)
			_ = inner.Close()
			if err != nil {
				return err
			}
		}
	}
}

// UnsafeDevcontainerSettings lists the host-level settings in one crew's
// devcontainer.json, as sentences for the Recovery page ("Docker socket
// mount on ops"). Unparseable JSON is itself reported: nothing in it can be
// vouched for.
func UnsafeDevcontainerSettings(crew string, data []byte) []string {
	var doc map[string]any
	if err := json.Unmarshal(stripJSONComments(data), &doc); err != nil {
		return []string{"unreadable devcontainer configuration on " + crew}
	}
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if b, ok := doc["privileged"].(bool); ok && b {
		add("privileged mode on " + crew)
	}
	for _, arg := range stringList(doc["runArgs"]) {
		switch {
		case arg == "--privileged":
			add("privileged mode on " + crew)
		case strings.Contains(arg, "docker.sock"):
			add("Docker socket mount on " + crew)
		case strings.HasPrefix(arg, "--network=host"), arg == "--pid=host", strings.HasPrefix(arg, "--cap-add"):
			add("host-level runtime option " + arg + " on " + crew)
		}
	}
	for _, m := range mountStrings(doc["mounts"]) {
		switch {
		case strings.Contains(m, "docker.sock"):
			add("Docker socket mount on " + crew)
		case strings.Contains(m, "type=bind"), strings.HasPrefix(m, "/"):
			add("host path mount on " + crew)
		}
	}
	return out
}

func stringList(v any) []string {
	arr, _ := v.([]any)
	var out []string
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// mountStrings flattens devcontainer mounts, which are strings
// ("source=/x,target=/y,type=bind") or objects ({source,target,type}).
func mountStrings(v any) []string {
	arr, _ := v.([]any)
	var out []string
	for _, x := range arr {
		switch m := x.(type) {
		case string:
			out = append(out, m)
		case map[string]any:
			src, _ := m["source"].(string)
			typ, _ := m["type"].(string)
			out = append(out, "source="+src+",type="+typ)
		}
	}
	return out
}

// stripJSONComments removes // line comments devcontainer.json allows
// (outside strings), which encoding/json refuses.
func stripJSONComments(b []byte) []byte {
	var out []byte
	inStr, esc := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inStr {
			out = append(out, c)
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(b) && b[i+1] == '/' {
			for i < len(b) && b[i] != '\n' {
				i++
			}
			if i < len(b) {
				out = append(out, '\n')
			}
			continue
		}
		out = append(out, c)
	}
	return out
}
