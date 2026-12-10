package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const hardeningRef = "crewship-env/ops:20261210t101010-abcdef"

// memArchive builds an environment whose image entries are served from
// memory, so a test can put any bytes into the reassembled archive.
func memArchive(ref string, files []ArchiveEntry, bodies map[string]string) (*Environment, BlobOpener) {
	env := &Environment{Format: EnvironmentFormat, Crew: "ops", ImageRef: ref}
	byDigest := map[string]string{}
	for i, e := range files {
		if e.Type == "file" {
			body := bodies[e.Path]
			sum := sha256.Sum256([]byte(e.Path + "\x00" + body))
			e.Digest = "sha256:" + hex.EncodeToString(sum[:])
			byDigest[e.Digest] = body
			files[i] = e
		}
	}
	env.Image.Entries = files
	open := func(_ context.Context, d string) (io.ReadCloser, int64, error) {
		b, ok := byDigest[d]
		if !ok {
			return nil, 0, ErrBlobMissing
		}
		return io.NopCloser(strings.NewReader(b)), int64(len(b)), nil
	}
	return env, open
}

func archiveFile(p string) ArchiveEntry { return ArchiveEntry{Path: p, Type: "file", Mode: 0o644} }

func TestAssembleImageArchiveRejectsForeignRepoTags(t *testing.T) {
	_, tag, _ := strings.Cut(hardeningRef, ":")
	goodIndex := `{"manifests":[{"annotations":{"io.containerd.image.name":"docker.io/` + hardeningRef + `","org.opencontainers.image.ref.name":"` + tag + `"}}]}`
	cases := []struct {
		name    string
		ref     string
		entries []ArchiveEntry
		bodies  map[string]string
		wantErr string // empty: accepted
	}{
		{
			name:    "own tag in every spelling is accepted",
			entries: []ArchiveEntry{archiveFile("blobs/sha256/aa"), archiveFile("index.json"), archiveFile("manifest.json"), archiveFile("repositories")},
			bodies: map[string]string{"blobs/sha256/aa": "layer", "index.json": goodIndex,
				"manifest.json": `[{"RepoTags":["localhost/` + hardeningRef + `"]}]`, "repositories": `{"crewship-env/ops":{"` + tag + `":"x"}}`},
		},
		{
			name:    "an extra RepoTag is refused",
			entries: []ArchiveEntry{archiveFile("manifest.json")},
			bodies:  map[string]string{"manifest.json": `[{"RepoTags":["` + hardeningRef + `","postgres:16"]}]`},
			wantErr: "postgres:16",
		},
		{
			name:    "another crew's cache tag in index.json is refused",
			entries: []ArchiveEntry{archiveFile("index.json")},
			bodies:  map[string]string{"index.json": `{"manifests":[{"annotations":{"io.containerd.image.name":"docker.io/library/crewship-cache:ns-123"}}]}`},
			wantErr: "crewship-cache:ns-123",
		},
		{
			name:    "a full reference in the OCI ref.name annotation is refused",
			entries: []ArchiveEntry{archiveFile("index.json")},
			bodies:  map[string]string{"index.json": `{"manifests":[{"annotations":{"org.opencontainers.image.ref.name":"ghcr.io/x/sidecar:1"}}]}`},
			wantErr: "ghcr.io/x/sidecar:1",
		},
		{
			name:    "a legacy repositories name is refused",
			entries: []ArchiveEntry{archiveFile("manifest.json"), archiveFile("repositories")},
			bodies:  map[string]string{"manifest.json": `[{"RepoTags":["` + hardeningRef + `"]}]`, "repositories": `{"busybox":{"latest":"x"}}`},
			wantErr: "busybox:latest",
		},
		{
			name:    "a naming file that is a link is refused",
			entries: []ArchiveEntry{archiveFile("index.json"), {Path: "manifest.json", Type: "symlink", Link: "blobs/sha256/aa"}},
			bodies:  map[string]string{"index.json": goodIndex},
			wantErr: "naming file at the archive root",
		},
		{
			name:    "a naming file below the root is refused",
			entries: []ArchiveEntry{archiveFile("index.json"), {Path: "up", Type: "symlink", Link: "."}, archiveFile("up/manifest.json")},
			bodies:  map[string]string{"index.json": goodIndex, "up/manifest.json": `[{"RepoTags":["postgres:16"]}]`},
			wantErr: "naming file at the archive root",
		},
		{
			name:    "an archive that names no image is refused",
			entries: []ArchiveEntry{archiveFile("blobs/sha256/aa"), archiveFile("index.json")},
			bodies:  map[string]string{"blobs/sha256/aa": "layer", "index.json": `{"schemaVersion":2}`},
			wantErr: "names no image",
		},
		{
			name:    "an image reference outside crewship-env is refused",
			ref:     "postgres:16",
			entries: []ArchiveEntry{archiveFile("manifest.json")},
			bodies:  map[string]string{"manifest.json": `[{"RepoTags":["postgres:16"]}]`},
			wantErr: "not a Crewship environment tag",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref := tc.ref
			if ref == "" {
				ref = hardeningRef
			}
			env, open := memArchive(ref, tc.entries, tc.bodies)
			var buf bytes.Buffer
			err := AssembleImageArchive(context.Background(), env, &buf, open)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("refused a genuine archive: %v", err)
				}
				tr := tar.NewReader(&buf)
				n := 0
				for {
					h, err := tr.Next()
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					body, _ := io.ReadAll(tr)
					if want := tc.bodies[h.Name]; string(body) != want {
						t.Errorf("%s = %q, want %q", h.Name, body, want)
					}
					n++
				}
				if n != len(tc.entries) {
					t.Errorf("archive has %d entries, want %d", n, len(tc.entries))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one naming %q", err, tc.wantErr)
			}
		})
	}
}

// A hostile record must not reach the daemon as it is: the restore filters
// it again exactly as a capture would have.
func TestRecreateContainerResanitizesHostileRecord(t *testing.T) {
	for _, mode := range []string{"host", "container:crewship-server", "ns:/proc/1/ns/net"} {
		t.Run(mode, func(t *testing.T) {
			ops := newFakeEnvOps()
			env := &Environment{Format: EnvironmentFormat, ID: "e1", Crew: "ops", ImageRef: hardeningRef, Config: EnvironmentConfig{
				User: "0", NetworkMode: mode,
				SecurityOpt: []string{"no-new-privileges", "seccomp=unconfined", "apparmor=unconfined", "label=disable", "label=type:spc_t", "label:type:unconfined_t", "label=level:s0:c1,c2", `seccomp={"defaultAction":"SCMP_ACT_ALLOW"}`, "seccomp=builtin"},
				Labels:      map[string]string{"managed-by": "crewship", "crewship.crew-id": "c-other", "app": "db", FlushHookLabel: "sync"},
			}}
			id, _, _, dropped, err := recreateContainer(context.Background(), ops, env, EnvironmentRestoreOptions{Name: "restored"})
			if err != nil || id == "" {
				t.Fatalf("recreate: %v", err)
			}
			spec := ops.created[len(ops.created)-1]
			if spec.Config.NetworkMode != "bridge" {
				t.Errorf("network = %q", spec.Config.NetworkMode)
			}
			if want := []string{"no-new-privileges", "label=level:s0:c1,c2", "seccomp=builtin"}; !slices.Equal(spec.Config.SecurityOpt, want) {
				t.Errorf("security opts = %v, want %v", spec.Config.SecurityOpt, want)
			}
			if spec.Config.Labels["managed-by"] != "" || spec.Config.Labels["crewship.crew-id"] != "" {
				t.Errorf("management labels reached the daemon: %v", spec.Config.Labels)
			}
			if spec.Config.Labels["app"] != "db" || spec.Config.Labels[FlushHookLabel] != "sync" || spec.Config.Labels["crewship.restored-environment"] != "e1" {
				t.Errorf("labels = %v", spec.Config.Labels)
			}
			// one network mode, six options (one an allow-all profile), two labels
			if len(dropped) != 9 {
				t.Errorf("dropped = %+v", dropped)
			}
			if env.Config.NetworkMode != mode || len(env.Config.SecurityOpt) != 9 || env.Config.Labels["managed-by"] != "crewship" {
				t.Errorf("the record itself was changed: %+v", env.Config)
			}
		})
	}
}

// RestoreEnvironment lists what the restore-side filter dropped as not
// carried over.
func TestRestoreEnvironmentReportsResanitizedSettings(t *testing.T) {
	ops := newFakeEnvOps()
	ops.snap = crewSnapshot()
	delete(ops.snap.Labels, "managed-by")
	ops.snap.Mounts = nil
	store := &EnvironmentStore{Dir: t.TempDir()}
	env, _ := captureWithFake(t, ops, store, nil, "")
	env.Config.NetworkMode = "host"
	env.Config.SecurityOpt = append(env.Config.SecurityOpt, "seccomp=unconfined")
	open, has := BlobSources(store)
	out := RestoreEnvironment(context.Background(), ops, env, EnvironmentRestoreOptions{Open: open, Has: has, Keys: store.ServerKeys(), Recreate: true, Name: "x"})
	if out.Result != EnvRestored {
		t.Fatalf("out = %+v", out)
	}
	joined := strings.Join(out.Unsafe, "|")
	if !strings.Contains(joined, "host network on ops") || !strings.Contains(joined, "security option seccomp=unconfined on ops") {
		t.Errorf("unsafe = %v", out.Unsafe)
	}
	if last := ops.created[len(ops.created)-1]; last.Config.NetworkMode != "bridge" || slices.Contains(last.Config.SecurityOpt, "seccomp=unconfined") {
		t.Errorf("create spec = %+v", last.Config)
	}
}

func TestSanitizeContainerDropsSpcT(t *testing.T) {
	s := ContainerSnapshot{ID: "abc", SecurityOpt: []string{
		"label=type:spc_t", "label:type:unconfined_t", "LABEL=TYPE:SPC_T", "label=level:s0:c1,c2", "label=type:container_t", "no-new-privileges", "systempaths=unconfined",
	}}
	cfg, unsafe, _ := SanitizeContainer(s)
	if want := []string{"label=level:s0:c1,c2", "label=type:container_t", "no-new-privileges"}; !slices.Equal(cfg.SecurityOpt, want) {
		t.Errorf("kept = %v, want %v", cfg.SecurityOpt, want)
	}
	var got []string
	for _, u := range unsafe {
		if u.Kind != UnsafeSecurityOpt {
			t.Errorf("kind = %s", u.Kind)
		}
		got = append(got, u.Detail)
	}
	if want := []string{"label=type:spc_t", "label:type:unconfined_t", "LABEL=TYPE:SPC_T", "systempaths=unconfined"}; !slices.Equal(got, want) {
		t.Errorf("unsafe = %v, want %v", got, want)
	}
	// Podman's arbitrary namespace path joins a namespace outside the
	// container, like host and container: do.
	cfg, unsafe, _ = SanitizeContainer(ContainerSnapshot{NetworkMode: "ns:/run/netns/x"})
	if cfg.NetworkMode != "bridge" || len(unsafe) != 1 || unsafe[0].Kind != UnsafeHostNetwork {
		t.Errorf("ns: network = %q, unsafe %+v", cfg.NetworkMode, unsafe)
	}
}

// podmanLoadOps loads an archive the way Docker does when Podman saved it:
// the image lands under localhost/<name>, not under the short name.
type podmanLoadOps struct{ *fakeEnvOps }

func (o *podmanLoadOps) LoadImage(ctx context.Context, r io.Reader) (string, error) {
	tr := tar.NewReader(r)
	var tags []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		if h.Name == "manifest.json" {
			b, _ := io.ReadAll(tr)
			var m []struct{ RepoTags []string }
			if err := json.Unmarshal(b, &m); err != nil {
				return "", err
			}
			for _, x := range m {
				tags = append(tags, x.RepoTags...)
			}
		}
	}
	for _, t := range tags {
		o.images[t] = true
	}
	return "Loaded image", nil
}

func TestRestoreEnvironment_PodmanQualifiedTag(t *testing.T) {
	src := newFakeEnvOps()
	src.snap = crewSnapshot()
	src.snap.Mounts = nil
	src.savePrefix = "localhost/"
	store := &EnvironmentStore{Dir: t.TempDir()}
	env, _ := captureWithFake(t, src, store, nil, "")

	dst := &podmanLoadOps{fakeEnvOps: newFakeEnvOps()}
	open, has := BlobSources(store)
	out := RestoreEnvironment(context.Background(), dst, env, EnvironmentRestoreOptions{Open: open, Has: has, Keys: store.ServerKeys()})
	if out.Result != EnvRestored || out.Image != env.ImageRef {
		t.Fatalf("out = %+v", out)
	}
	if dst.tagged[env.ImageRef] != "localhost/"+env.ImageRef {
		t.Errorf("not retagged to the capture tag: %v", dst.tagged)
	}
}

func TestEnvironmentRecordFormatTooNewRefused(t *testing.T) {
	ops := newFakeEnvOps()
	ops.snap = crewSnapshot()
	ops.snap.Mounts = nil
	store := &EnvironmentStore{Dir: t.TempDir()}
	env, _ := captureWithFake(t, ops, store, nil, "")
	env.Format = EnvironmentFormat + 1
	if err := validateEnvironmentRecord(env); !errors.Is(err, ErrFormatTooNew) {
		t.Fatalf("validate = %v, want ErrFormatTooNew", err)
	}
	open, has := BlobSources(store)
	for _, dry := range []bool{true, false} {
		out := RestoreEnvironment(context.Background(), ops, env, EnvironmentRestoreOptions{Open: open, Has: has, Keys: store.ServerKeys(), DryRun: dry})
		if out.Result != EnvSkipped || !strings.Contains(out.Reason, "upgrade Crewship") {
			t.Errorf("dry=%v out = %+v", dry, out)
		}
	}
	if len(ops.loaded) != 0 {
		t.Errorf("a too-new record was loaded")
	}
	env.Format = EnvironmentFormat
	env.ImageRef = "postgres:16"
	if out := RestoreEnvironment(context.Background(), ops, env, EnvironmentRestoreOptions{Open: open, Has: has, Keys: store.ServerKeys()}); out.Result != EnvSkipped || len(ops.loaded) != 0 {
		t.Errorf("a foreign image ref was loaded: %+v", out)
	}
}

// A service snapshot section from a newer writer is reported as too new,
// not as damage.
func TestServiceSnapshotUnknownFieldsAreFormatTooNew(t *testing.T) {
	id := strings.Repeat("a", 64)
	run := func(name, body string) error {
		p := &ExtractedPayload{}
		var total int64
		hdr := &tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(body))}
		return p.extractServiceSnapshot(context.Background(), strings.NewReader(body), hdr, serviceSnapshotsPrefix+name, &total)
	}
	if err := run(id+".json", `{"filesystem":"xfs"}`); !errors.Is(err, ErrFormatTooNew) || !strings.Contains(err.Error(), `"filesystem"`) {
		t.Errorf("unknown field = %v", err)
	}
	if err := run(id+".xfs", "x"); !errors.Is(err, ErrFormatTooNew) {
		t.Errorf("unknown entry kind = %v", err)
	}
	if err := run("../"+id+".json", "{}"); err == nil || errors.Is(err, ErrFormatTooNew) {
		t.Errorf("a malformed name must stay invalid: %v", err)
	}
	if err := run(id+".json", `{"bytes":`); err == nil || errors.Is(err, ErrFormatTooNew) {
		t.Errorf("broken metadata must stay invalid: %v", err)
	}
}

// writeGCBundle writes an unencrypted bundle into dir whose manifest names
// the given environment layers.
func writeGCBundle(t *testing.T, dir, name string, formatVersion int, blobs []string) string {
	t.Helper()
	var payload bytes.Buffer
	tw, err := NewTarZstWriter(&payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteFile("environments/ops.json", 0o600, time.Now(), []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var sealed bytes.Buffer
	sha, size, err := SealPayload(&sealed, bytes.NewReader(payload.Bytes()), WriteBundleOptions{NoEncrypt: true})
	if err != nil {
		t.Fatal(err)
	}
	m := minValidManifest(ScopeWorkspace, "cafe")
	m.FormatVersion = formatVersion
	m.Checksums.PayloadSHA256 = sha
	m.Encryption = Encryption{Enabled: false}
	m.Contents.Environments = []EnvironmentSummary{{Crew: "ops", ID: "e1", Platform: "linux/amd64", Blobs: blobs}}
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteBundleStream(f, m, bytes.NewReader(sealed.Bytes()), size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// gcOrphan stores a layer no database row knows, older than the orphan
// grace period, so only a bundle on disk protects it.
func gcOrphan(t *testing.T, store *EnvironmentStore) string {
	t.Helper()
	d, _, err := store.Put(strings.NewReader("layer only a forgotten bundle needs"), "")
	if err != nil {
		t.Fatal(err)
	}
	p, _ := store.BlobPath(d)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestEnvironmentGCKeepsLayersWhenInspectIsBusy(t *testing.T) {
	db := openEnvDB(t)
	dir := t.TempDir()
	store := EnvironmentStoreFor(dir)
	d := gcOrphan(t, store)
	path := writeGCBundle(t, dir, "forgotten.tar.zst", FormatVersion, []string{d})

	// Another restore, drill or check holds the only restore slot.
	_, release, err := BeginRestoreRead(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, _, err := BeginRestoreRead(context.Background()); !errors.Is(err, ErrRestoreBusy) {
		t.Fatalf("fixture wants the slot taken: %v", err)
	}
	if _, err := CollectEnvironmentGarbage(context.Background(), db, store, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !store.Has(d) {
		t.Fatal("a layer of a bundle on disk was collected while the restore slot was busy")
	}
	if refCount(t, db, path) != 1 {
		t.Errorf("refs of the forgotten bundle not reconciled")
	}
}

func TestEnvironmentGCKeepsLayersOfTooNewBundle(t *testing.T) {
	db := openEnvDB(t)
	dir := t.TempDir()
	store := EnvironmentStoreFor(dir)
	d := gcOrphan(t, store)
	path := writeGCBundle(t, dir, "future.tar.zst", FormatVersion+1, []string{d})
	if _, err := Inspect(context.Background(), path); !errors.Is(err, ErrFormatTooNew) {
		t.Fatalf("fixture wants a too-new bundle: %v", err)
	}
	if _, err := CollectEnvironmentGarbage(context.Background(), db, store, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !store.Has(d) {
		t.Fatal("a layer a too-new bundle names was collected")
	}
	gc, err := CollectEnvironmentGarbage(context.Background(), db, store, time.Now())
	if err != nil || gc.Deferred != "" {
		t.Fatalf("a too-new bundle must be read, not defer collection: %+v %v", gc, err)
	}
	if refCount(t, db, path) != 1 {
		t.Errorf("refs of the too-new bundle not taken from its manifest")
	}
}

func TestEnvironmentGCFailsClosedOnUnreadableBundle(t *testing.T) {
	db := openEnvDB(t)
	dir := t.TempDir()
	store := EnvironmentStoreFor(dir)
	d := gcOrphan(t, store)
	bad := filepath.Join(dir, "damaged.tar.zst")
	if err := os.WriteFile(bad, []byte("not a bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	gc, err := CollectEnvironmentGarbage(context.Background(), db, store, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gc.Deferred, "damaged.tar.zst") || len(gc.Removed) != 0 {
		t.Fatalf("gc = %+v, want collection deferred, naming the unreadable bundle", gc)
	}
	if !store.Has(d) {
		t.Fatal("a layer was collected although a bundle on disk could not be read")
	}
}

// A workspace restore does not recreate a container Crewship does not
// manage, so it must not report that environment as restored.
func TestRestoreBundleEnvironments_UnmanagedNotReportedRestored(t *testing.T) {
	ops := newFakeEnvOps()
	ops.snap = crewSnapshot()
	delete(ops.snap.Labels, "managed-by")
	ops.snap.Mounts = ops.snap.Mounts[2:3]
	ops.otherPaths = map[string]map[string][]byte{"/var/lib/postgresql": {"PG_VERSION": []byte("16")}}
	store := &EnvironmentStore{Dir: t.TempDir()}
	env, _ := captureWithFake(t, ops, store, nil, "")
	ex := &ExtractedPayload{}
	ex.EnvironmentBySlug = map[string]*Environment{"ops": env}
	ex.envKeys = store.ServerKeys()
	dry := restoreBundleEnvironments(context.Background(), RestoreOptions{DockerOps: ops, EnvironmentStore: store}, ex, true)
	if len(dry) != 1 || dry[0].Result != EnvSkipped || !strings.Contains(dry[0].Reason, "would be loaded") || len(ops.loaded) != 0 {
		t.Errorf("dry run must say what the restore does: %+v", dry)
	}
	var logged []string
	outs := restoreBundleEnvironments(context.Background(), RestoreOptions{DockerOps: ops, EnvironmentStore: store, Logger: func(s string) { logged = append(logged, s) }}, ex, false)
	if len(outs) != 1 {
		t.Fatalf("outcomes = %+v", outs)
	}
	o := outs[0]
	if o.Result != EnvSkipped || !strings.Contains(o.Reason, "not recreated") || !strings.Contains(o.Reason, "1 mount(s) was not landed") {
		t.Errorf("outcome = %+v", o)
	}
	if len(ops.created) != 0 || len(ops.loaded) != 1 {
		t.Errorf("created %d containers, loaded %d images", len(ops.created), len(ops.loaded))
	}
	if ClassifyRestore(&RestoreResult{Environments: outs}, nil) != RestoreResultPartial {
		t.Errorf("an unrecreated environment must make the restore partial")
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "skipped") {
		t.Errorf("log = %v", logged)
	}
}
