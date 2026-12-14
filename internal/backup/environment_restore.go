package backup

import (
	"archive/tar"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
)

// Environment restore outcomes.
const (
	// EnvRestored: the image was loaded (and, for a container Crewship
	// does not manage, the container recreated and started).
	EnvRestored = "restored"
	// EnvRebuilt: the environment could not come back as captured
	// (architecture, missing layers); the crew's data is restored and its
	// environment is built again from the crew image.
	EnvRebuilt = "rebuilt"
	// EnvSkipped: nothing was done for the environment (no Docker, or an
	// error); the reason says which.
	EnvSkipped = "skipped"
)

// BlobOpener opens an environment blob by digest.
type BlobOpener func(ctx context.Context, digest string) (io.ReadCloser, int64, error)

// BlobSources chains stores: the first that holds a blob serves it. A nil
// store is skipped.
func BlobSources(stores ...*EnvironmentStore) (BlobOpener, func(string) bool) {
	var live []*EnvironmentStore
	for _, s := range stores {
		if s != nil {
			live = append(live, s)
		}
	}
	has := func(d string) bool {
		for _, s := range live {
			if s.Has(d) {
				return true
			}
		}
		return false
	}
	open := func(ctx context.Context, d string) (io.ReadCloser, int64, error) {
		for _, s := range live {
			if s.Has(d) {
				return s.Open(ctx, d)
			}
		}
		return nil, 0, fmt.Errorf("%w: %s", ErrBlobMissing, d)
	}
	return open, has
}

// EnvironmentCheck is one crew's runtime check before a restore.
type EnvironmentCheck struct {
	Crew         string `json:"crew"`
	Action       string `json:"action"` // restore | rebuild | skip
	Platform     string `json:"platform"`
	HostPlatform string `json:"host_platform"`
	MissingBlobs int    `json:"missing_blobs"`
	NeedBytes    int64  `json:"need_bytes"`
	Detail       string `json:"detail"`
}

// Check actions.
const (
	EnvActionRestore = "restore"
	EnvActionRebuild = "rebuild"
	EnvActionSkip    = "skip"
)

// platformMatches compares os and architecture (variant ignored: the
// daemon reports none for amd64 and a restore of arm64/v8 onto arm64 is
// fine).
func platformMatches(envPlatform, host string) bool {
	if envPlatform == "" || host == "" {
		return true
	}
	e := strings.Split(envPlatform, "/")
	h := strings.Split(host, "/")
	if len(e) < 2 || len(h) < 2 {
		return envPlatform == host
	}
	return e[0] == h[0] && normArch(e[1]) == normArch(h[1])
}

func normArch(a string) string {
	switch a {
	case "x86_64":
		return "amd64"
	case "aarch64":
		return "arm64"
	}
	return a
}

// CheckEnvironment decides what a restore does with one environment.
func CheckEnvironment(s EnvironmentSummary, host string, dockerErr error, has func(string) bool) EnvironmentCheck {
	c := EnvironmentCheck{Crew: s.Crew, Platform: s.Platform, HostPlatform: host}
	for _, d := range s.Blobs {
		if has == nil || !has(d) {
			c.MissingBlobs++
		}
	}
	c.NeedBytes = s.Bytes
	switch {
	case dockerErr != nil:
		c.Action = EnvActionSkip
		c.Detail = "Docker is not available: the crew's data comes back, its environment waits until Docker is (" + dockerErr.Error() + ")"
	case !platformMatches(s.Platform, host):
		c.Action = EnvActionRebuild
		c.Detail = fmt.Sprintf("built for %s and this server is %s: its data comes back, its environment is rebuilt from the crew image", s.Platform, host)
	case c.MissingBlobs > 0:
		c.Action = EnvActionRebuild
		c.Detail = fmt.Sprintf("%d of %d image layer file(s) are not available here: its data comes back, its environment is rebuilt from the crew image", c.MissingBlobs, len(s.Blobs))
	default:
		c.Action = EnvActionRestore
		c.Detail = fmt.Sprintf("%s, %s of image layers", s.Platform, humanBytes(s.Bytes))
	}
	return c
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// EnvironmentRestoreOptions configure RestoreEnvironment.
type EnvironmentRestoreOptions struct {
	// Open reads a stored object as it is; Has reports whether one is
	// available.
	Open BlobOpener
	Has  func(string) bool
	// Keys holds the store generation keys (from the bundle's payload) that
	// decrypt the environment's layers.
	Keys EnvironmentKeys
	// Host is the daemon's platform; zero asks the daemon.
	Host RuntimeInfo
	// Recreate creates and starts a container from the environment when
	// Crewship does not manage it. A managed crew's container is always
	// left to Crewship, which recreates it from the restored image with the
	// runtime settings it owns.
	Recreate bool
	// Name is the recreated container's name.
	Name string
	// VolumePrefix names the recreated container's volumes
	// <prefix>-<n>; empty makes anonymous volumes.
	VolumePrefix string
	// MountData opens a mount's captured content (entries relative to the
	// mount point).
	MountData func(ctx context.Context, m EnvironmentMount) (io.ReadCloser, bool, error)
	// DryRun checks only.
	DryRun bool
}

// EnvironmentOutcome reports one crew's environment restore.
type EnvironmentOutcome struct {
	Crew      string   `json:"crew"`
	Result    string   `json:"result"`
	Reason    string   `json:"reason,omitempty"`
	Image     string   `json:"image,omitempty"`
	Container string   `json:"container,omitempty"`
	Volumes   []string `json:"volumes,omitempty"`
	// Unsafe lists what was NOT carried over, as sentences.
	Unsafe []string `json:"unsafe"`
	Notes  []string `json:"notes,omitempty"`
}

// UnsafeSentences renders an environment's unsafe list.
func (e *Environment) UnsafeSentences() []string {
	out := []string{}
	for _, u := range e.Unsafe {
		out = append(out, u.Sentence(e.Crew))
	}
	return out
}

// RestoreEnvironment brings one environment back: check, load the image
// from its blobs, and — for a container Crewship does not manage, when
// asked — create the container with the sanitized configuration, land its
// mounts' content and start it. It never returns an error: every failure
// is an outcome with a reason, so one crew cannot fail another's restore.
func RestoreEnvironment(ctx context.Context, ops DockerOps, env *Environment, opts EnvironmentRestoreOptions) EnvironmentOutcome {
	out := EnvironmentOutcome{Crew: env.Crew, Unsafe: env.UnsafeSentences(), Notes: []string{"processes start fresh: what was only in memory is not restored"}}
	eo, ok := ops.(EnvironmentOps)
	if !ok {
		out.Result, out.Reason = EnvSkipped, ErrEnvironmentUnsupported.Error()
		return out
	}
	host := opts.Host
	var dockerErr error
	if host.Platform() == "" {
		host, dockerErr = eo.RuntimeInfo(ctx)
	}
	chk := CheckEnvironment(env.Summary(false), host.Platform(), dockerErr, opts.Has)
	if chk.Action == EnvActionSkip {
		out.Result, out.Reason = EnvSkipped, chk.Detail
		return out
	}
	// A record this Crewship cannot read correctly, or one naming an image
	// outside Crewship's environment repository, is refused before any
	// other answer, so the outcome says why.
	if err := validateEnvironmentRecord(env); err != nil {
		out.Result, out.Reason = EnvSkipped, err.Error()
		return out
	}
	if chk.Action == EnvActionRebuild {
		out.Result, out.Reason = EnvRebuilt, chk.Detail
		return out
	}
	if env.StoreKey != "" && len(opts.Keys[env.StoreKey]) != storeKeySize {
		out.Result = EnvRebuilt
		out.Reason = "its image layers are encrypted and the key that opens them (store generation " + env.StoreKey + ") is not in the bundle: its data comes back, its environment is rebuilt from the crew image"
		return out
	}
	if opts.DryRun {
		if !env.Managed && !opts.Recreate {
			// Report what the real restore will: the image comes back,
			// the container does not.
			out.Result, out.Reason = EnvSkipped, "dry run: "+unrecreatedReason(env, "would be loaded")
			return out
		}
		out.Result, out.Reason = EnvRestored, "dry run: "+chk.Detail
		return out
	}
	if err := loadEnvironmentImage(ctx, eo, env, EnvironmentBlobOpener(env, opts.Keys, opts.Open)); err != nil {
		out.Result, out.Reason = EnvSkipped, err.Error()
		return out
	}
	out.Image = env.ImageRef
	if env.Managed && env.SourceImage != "" && env.SourceImage != env.ImageRef {
		out.Notes = append(out.Notes, tagAsSourceImage(ctx, eo, env))
	}
	if env.Managed {
		out.Result = EnvRestored
		out.Notes = append(out.Notes, "Crewship recreates the crew container from this image with the runtime settings it manages; the crew's files land through the restore")
		return out
	}
	if !opts.Recreate {
		// The image is back, but nothing runs from it: Crewship does not
		// manage this container, and this restore does not recreate one.
		out.Result, out.Reason = EnvSkipped, unrecreatedReason(env, "was loaded")
		return out
	}
	id, vols, notes, dropped, err := recreateContainer(ctx, eo, env, opts)
	for _, u := range dropped {
		out.Unsafe = append(out.Unsafe, u.Sentence(env.Crew))
	}
	out.Notes = append(out.Notes, notes...)
	out.Volumes = vols
	if err != nil {
		out.Result, out.Reason = EnvSkipped, err.Error()
		return out
	}
	out.Result, out.Container = EnvRestored, id
	return out
}

// tagAsSourceImage gives a managed crew's restored image the tag Crewship
// addresses the crew's image by, when the host has none, so the crew runs
// from the captured environment instead of a rebuild. Only a Crewship cache
// or feature tag is ever given: the record is read from the bundle, and any
// other name could be one the host's other containers run from. It returns
// the note the outcome carries.
func tagAsSourceImage(ctx context.Context, eo EnvironmentOps, env *Environment) string {
	if !sourceImagePattern.MatchString(env.SourceImage) {
		return "not tagged as " + env.SourceImage + ": a restored image only gets a Crewship crew image name (crewship-cache:, crewship-feat:); the captured image is " + env.ImageRef
	}
	exists, err := eo.ImageExists(ctx, env.SourceImage)
	switch {
	case err != nil:
		return "could not check for " + env.SourceImage + ": " + err.Error()
	case exists:
		return env.SourceImage + " is already on this server and was left as it is; the captured image is " + env.ImageRef
	}
	if err := eo.TagImage(ctx, env.ImageRef, env.SourceImage); err != nil {
		return "could not tag the restored image as " + env.SourceImage + ": " + err.Error()
	}
	return "tagged as " + env.SourceImage + ", the image the crew runs from"
}

// unrecreatedReason says why a workspace or crew restore leaves an
// unmanaged environment's container alone.
func unrecreatedReason(env *Environment, loaded string) string {
	r := "the image " + loaded + " as " + env.ImageRef + ", but the container was not recreated: Crewship does not manage it and this restore does not recreate unmanaged containers"
	if n := envDataMounts(env); n > 0 {
		r += fmt.Sprintf("; the captured content of %d mount(s) was not landed", n)
	}
	return r
}

// envDataMounts counts the mounts whose captured content a recreate lands.
func envDataMounts(env *Environment) int {
	n := 0
	for _, m := range env.Mounts {
		if m.Restore == MountRestoreVolume && m.Data != "" {
			n++
		}
	}
	return n
}

// validateEnvironmentRecord checks what a restore takes from a bundle's
// environment record before it reaches the daemon: a record from a newer
// Crewship is refused (its fields may mean something this reader does not
// know), and the image reference must be the capture tag shape, the only
// name the reassembled archive may carry.
func validateEnvironmentRecord(env *Environment) error {
	if env.Format > EnvironmentFormat {
		return fmt.Errorf("%w: the environment record of %s is format %d and this Crewship reads up to format %d; upgrade Crewship to restore this environment", ErrFormatTooNew, env.Crew, env.Format, EnvironmentFormat)
	}
	if !environmentImageRefPattern.MatchString(env.ImageRef) {
		return fmt.Errorf("backup: environment of %s names image %q, which is not a Crewship environment tag (crewship-env/<crew>:<id>); it is not loaded", env.Crew, env.ImageRef)
	}
	return nil
}

// restoreBundleEnvironments brings back every environment a workspace or
// crew bundle carries. Layers come from the bundle's inline blobs, the
// store beside the bundle file, then opts.EnvironmentStore. A managed crew
// gets its image loaded and tagged; its container is Crewship's to create.
func restoreBundleEnvironments(ctx context.Context, opts RestoreOptions, ex *ExtractedPayload, dryRun bool) []EnvironmentOutcome {
	if ex == nil || len(ex.EnvironmentBySlug) == 0 {
		return nil
	}
	var besides *EnvironmentStore
	if opts.Path != "" {
		besides = EnvironmentStoreFor(filepath.Dir(opts.Path))
	}
	open, has := BlobSources(ex.InlineEnvironmentBlobs(), besides, opts.EnvironmentStore)
	keys := ex.EnvironmentKeys()
	var out []EnvironmentOutcome
	for _, slug := range ex.Environments() {
		env := ex.EnvironmentBySlug[slug]
		var o EnvironmentOutcome
		if opts.DockerOps == nil {
			o = EnvironmentOutcome{Crew: env.Crew, Result: EnvSkipped, Reason: "no Docker on this server: the crew's data comes back, its environment waits until Docker is", Unsafe: env.UnsafeSentences()}
		} else {
			o = RestoreEnvironment(ctx, opts.DockerOps, env, EnvironmentRestoreOptions{Open: open, Has: has, Keys: keys, DryRun: dryRun})
		}
		if opts.Logger != nil {
			line := fmt.Sprintf("environment %s: %s", o.Crew, o.Result)
			if o.Reason != "" {
				line += " — " + o.Reason
			}
			if len(o.Unsafe) > 0 {
				line += "; not carried over for safety: " + strings.Join(o.Unsafe, ", ")
			}
			opts.Logger(line)
		}
		out = append(out, o)
	}
	return out
}

// loadEnvironmentImage reassembles the saved archive and docker-loads it.
func loadEnvironmentImage(ctx context.Context, eo EnvironmentOps, env *Environment, open BlobOpener) error {
	if open == nil {
		return errors.New("backup: no blob source for the environment")
	}
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(AssembleImageArchive(ctx, env, pw, open))
	}()
	_, err := eo.LoadImage(ctx, pr)
	_ = pr.CloseWithError(err)
	if err != nil {
		return fmt.Errorf("backup: load environment image %s: %w", env.ImageRef, err)
	}
	ok, err := eo.ImageExists(ctx, env.ImageRef)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	// Podman names a committed short name localhost/<name>, and that is the
	// name its saved archive carries; Docker may keep the fully qualified
	// Docker Hub spelling. AssembleImageArchive allowed only spellings of
	// ImageRef, so a loaded image under one of them is this environment's.
	for _, alt := range qualifiedImageNames(env.ImageRef) {
		found, err := eo.ImageExists(ctx, alt)
		if err != nil || !found {
			continue
		}
		if err := eo.TagImage(ctx, alt, env.ImageRef); err != nil {
			return fmt.Errorf("backup: docker load named the image %s; tag it as %s: %w", alt, env.ImageRef, err)
		}
		if ok, err := eo.ImageExists(ctx, env.ImageRef); err == nil && ok {
			return nil
		}
	}
	return fmt.Errorf("backup: docker load finished but %s is not on this server", env.ImageRef)
}

// qualifiedImageNames returns the fully qualified spellings an engine may
// give a short image name after a load: Podman's localhost/<name>, and the
// Docker Hub form, which is docker.io/library/<name> for a single-component
// repository but docker.io/<name> when the repository already has a path
// (crewship-env/<crew>), as Docker's reference normalisation does. A name
// whose first component is already a registry host gets no alternates.
func qualifiedImageNames(ref string) []string {
	repo := ref
	if i := strings.LastIndex(repo, "@"); i >= 0 {
		repo = repo[:i]
	}
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	first, _, hasPath := strings.Cut(repo, "/")
	if hasPath && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return nil
	}
	hub := "docker.io/" + ref
	if !hasPath {
		hub = "docker.io/library/" + ref
	}
	return []string{"localhost/" + ref, hub}
}

// AssembleImageArchive writes the saved image archive back out from its
// entries, reading each file from open.
func AssembleImageArchive(ctx context.Context, env *Environment, w io.Writer, open BlobOpener) error {
	if !environmentImageRefPattern.MatchString(env.ImageRef) {
		return fmt.Errorf("backup: environment image %q is not a Crewship environment tag", env.ImageRef)
	}
	tw := tar.NewWriter(RestoreWriter(ctx, w))
	epoch := time.Unix(0, 0)
	names := 0
	for _, e := range env.Image.Entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !safeEntryName(e.Path) {
			return fmt.Errorf("backup: environment archive entry %q is not relative", e.Path)
		}
		hdr := &tar.Header{Name: e.Path, Mode: e.Mode, ModTime: epoch}
		if imageNameBase(e.Path) && (e.Type != "file" || !imageNameFile(e.Path)) {
			// A link, a directory or a copy below the root (reachable through
			// a link to the root) would let the daemon read names this check
			// never saw. A saved image has its naming files at the root only.
			return fmt.Errorf("backup: environment archive entry %s (%s) is not a naming file at the archive root", e.Path, e.Type)
		}
		switch e.Type {
		case "dir":
			hdr.Typeflag = tar.TypeDir
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
		case "symlink":
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, e.Link
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
		case "file":
			rc, n, err := open(ctx, e.Digest)
			if err != nil {
				return err
			}
			hdr.Typeflag, hdr.Size = tar.TypeReg, n
			// Stored layers are replayed work, including decrypted external files.
			// Charge the same operation budget as archive decoding.
			input := &restoreReadGuard{ctx: ctx, r: rc, b: readBudget(ctx), decoded: true}
			if imageNameFile(e.Path) {
				// docker load gives the image every name these files list:
				// read them first and refuse any name but ImageRef.
				body, err := readImageNameFile(input, n)
				_ = rc.Close()
				if err != nil {
					return fmt.Errorf("backup: environment archive %s: %w", e.Path, err)
				}
				c, err := checkImageNames(e.Path, body, env.ImageRef)
				if err != nil {
					return err
				}
				names += c
				if err := tw.WriteHeader(hdr); err != nil {
					return err
				}
				if _, err := tw.Write(body); err != nil {
					return err
				}
				continue
			}
			if err := tw.WriteHeader(hdr); err != nil {
				_ = rc.Close()
				return err
			}
			_, err = io.CopyN(tw, input, n)
			_ = rc.Close()
			if err != nil {
				return fmt.Errorf("backup: environment blob %s: %w", e.Digest, err)
			}
		}
	}
	if names == 0 {
		return fmt.Errorf("backup: environment archive names no image; it must name %s", env.ImageRef)
	}
	return tw.Close()
}

// recreateContainer creates the container from the restored image with the
// sanitized configuration, lands every mount's content, and starts it.
func recreateContainer(ctx context.Context, eo EnvironmentOps, env *Environment, opts EnvironmentRestoreOptions) (string, []string, []string, []UnsafeSetting, error) {
	var notes, vols []string
	// The record comes from the bundle: filter it again exactly as a
	// capture does, so a crafted record cannot switch host namespaces or
	// confinement back on.
	cfg, dropped := SanitizeRestoredConfig(env.Config)
	if cfg.Labels == nil {
		cfg.Labels = map[string]string{}
	}
	if cfg.Tmpfs != nil {
		tmpfs := make(map[string]string, len(cfg.Tmpfs))
		for k, v := range cfg.Tmpfs {
			tmpfs[k] = v
		}
		cfg.Tmpfs = tmpfs
	}
	cfg.Labels["crewship.restored-environment"] = env.ID
	spec := ContainerCreateSpec{Name: opts.Name, Image: env.ImageRef, Volumes: map[string]string{}, ReadOnly: map[string]bool{}}
	for i, m := range env.Mounts {
		switch m.Restore {
		case MountRestoreVolume:
			name := ""
			if opts.VolumePrefix != "" {
				name = fmt.Sprintf("%s-%d", opts.VolumePrefix, i)
				vols = append(vols, name)
			}
			spec.Volumes[m.Destination] = name
			if !m.RW {
				spec.ReadOnly[m.Destination] = true
			}
		case MountRestoreTmpfs:
			if cfg.Tmpfs == nil {
				cfg.Tmpfs = map[string]string{}
			}
			if _, ok := cfg.Tmpfs[m.Destination]; !ok {
				cfg.Tmpfs[m.Destination] = ""
			}
		case MountRestoreManaged:
			notes = append(notes, "Crewship's own bind at "+m.Destination+" is not recreated outside Crewship")
		}
	}
	spec.Config = cfg
	id, err := eo.CreateContainer(ctx, spec)
	if err != nil && cfg.NetworkMode != "" && !isBuiltinNetwork(cfg.NetworkMode) && strings.Contains(strings.ToLower(err.Error()), "network") {
		notes = append(notes, "network "+cfg.NetworkMode+" is not on this server; the container is on the default bridge")
		spec.Config.NetworkMode = "bridge"
		id, err = eo.CreateContainer(ctx, spec)
	}
	if err != nil && cfg.Runtime != "" && cfg.Runtime != "runc" && strings.Contains(strings.ToLower(err.Error()), "runtime") {
		notes = append(notes, "runtime "+cfg.Runtime+" is not on this server; the container uses the default runtime")
		spec.Config.Runtime = ""
		id, err = eo.CreateContainer(ctx, spec)
	}
	if err != nil {
		return "", vols, notes, dropped, err
	}
	fail := func(err error) (string, []string, []string, []UnsafeSetting, error) {
		rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = eo.RemoveContainer(rctx, id)
		return "", vols, notes, dropped, err
	}
	for _, m := range env.Mounts {
		if m.Restore != MountRestoreVolume || m.Data == "" || opts.MountData == nil {
			continue
		}
		rc, ok, err := opts.MountData(ctx, m)
		if err != nil {
			return fail(fmt.Errorf("backup: open content of %s: %w", m.Destination, err))
		}
		if !ok {
			notes = append(notes, "no content for "+m.Destination+" in the bundle; it starts empty")
			continue
		}
		err = eo.CopyTo(ctx, id, m.Destination, dropRootEntry(rc, ctx))
		_ = rc.Close()
		if err != nil {
			return fail(fmt.Errorf("backup: restore content of %s: %w", m.Destination, err))
		}
	}
	if err := eo.StartContainer(ctx, id); err != nil {
		return fail(err)
	}
	return id, vols, notes, dropped, nil
}

func isBuiltinNetwork(mode string) bool {
	switch mode {
	case "bridge", "default", "none", "host":
		return true
	}
	return false
}

// dropRootEntry filters a section tar's "." entry: extracting it onto a
// mount point would try to change the mount point itself.
func dropRootEntry(r io.Reader, contexts ...context.Context) io.Reader {
	ctx := context.Background()
	if len(contexts) > 0 {
		ctx = contexts[0]
	}
	pr, pw := io.Pipe()
	go func() {
		tr := newRestoreTarReader(ctx, r)
		defer tr.Close()
		tw := tar.NewWriter(RestoreWriter(ctx, pw))
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				pw.CloseWithError(tw.Close())
				return
			}
			if err != nil {
				pw.CloseWithError(err)
				return
			}
			name := strings.TrimPrefix(hdr.Name, "./")
			if name == "" || name == "." {
				continue
			}
			hdr.Name = name
			if err := tw.WriteHeader(hdr); err != nil {
				pw.CloseWithError(err)
				return
			}
			if hdr.Typeflag == tar.TypeReg {
				if _, err := io.Copy(tw, tr); err != nil {
					pw.CloseWithError(err)
					return
				}
			}
		}
	}()
	return pr
}

// selectRestoredEnvironments publishes the captured snapshot, not the source
// image ID from before docker commit. Immutable source IDs cannot be recreated
// by tagging an imported snapshot. Called inside the database restore tx.
func selectRestoredEnvironments(ctx context.Context, tx *sql.Tx, ex *ExtractedPayload, outcomes []EnvironmentOutcome, inserted map[string]bool) error {
	for _, out := range outcomes {
		if out.Result != EnvRestored {
			continue
		}
		env := ex.EnvironmentBySlug[out.Crew]
		if env == nil || env.Crew != out.Crew || out.Image != env.ImageRef || out.Image == "" {
			return fmt.Errorf("backup: captured environment outcome does not match its descriptor")
		}
		if !env.Managed {
			continue
		}
		var crewID, workspaceID, slug string
		if ex.DBDump != nil {
			for _, row := range ex.DBDump.Tables["crews"] {
				if rowString(row, "slug") == out.Crew {
					crewID = rowString(row, "id")
					workspaceID = rowString(row, "workspace_id")
					slug = out.Crew
					break
				}
			}
		}
		if crewID == "" || workspaceID == "" || (env.CrewID != "" && env.CrewID != crewID) {
			return fmt.Errorf("backup: environment %s does not match a restored crew", out.Crew)
		}
		if !inserted[crewID] {
			continue
		} // never modify a row ignored because it already existed
		_, err := tx.ExecContext(ctx, `UPDATE crews SET cached_image=? WHERE id=? AND workspace_id=? AND slug=? AND (cached_image IS NULL OR cached_image='' OR cached_image=? OR cached_image=?)`, out.Image, crewID, workspaceID, slug, env.SourceImage, env.SourceImageID)
		if err != nil {
			return fmt.Errorf("backup: select captured environment for %s: %w", env.Crew, err)
		}
	}
	return nil
}
