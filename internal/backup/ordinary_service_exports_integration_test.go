//go:build integration && linux

package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/serviceconfig"
)

// The hosted job preloads these linux/amd64 manifests. Only the operator
// transfers service data. Crewship sees the declarations alone.
const (
	pgManifest    = "postgres@sha256:e8a7960781a4aeb21928aa4565124f0e469bd27e0bcc4321d8b9102145312f84"
	redisManifest = "redis@sha256:db5f4f7bb77caf012de2902f3b4667ff020a9e6b67e4216a027b58f72ba90eb4"
)

func TestOrdinaryServiceExportsRealDocker(t *testing.T) {
	// Reserve time for cleanup inside the six-minute package timeout.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	d := newOrdinaryDocker(t, ctx)
	pgImage := d.image(pgManifest, "postgres:16")
	redisImage := d.image(redisManifest, "redis:7")
	const pgMount = "/var/lib/postgresql/data"
	const socket = "/tmp/redis.sock"
	startPG := func(vol string) string {
		id := d.create(vol, pgMount, "-e", "POSTGRES_HOST_AUTH_METHOD=trust", pgImage, "postgres", "-c", "listen_addresses=")
		d.run(nil, "start", id)
		// The entrypoint also starts a transient initialization server.
		d.ready(id, "sh", "-ec", `test "$(cat /proc/1/comm)" = postgres && pg_isready -U postgres -d postgres`)
		return id
	}
	redis := func(id string, args ...string) string {
		return d.text(append([]string{"exec", id, "redis-cli", "-s", socket, "--raw", "-e"}, args...)...)
	}
	startRedis := func(vol string) string {
		id := d.create(vol, "/data", redisImage, "redis-server", "--port", "0", "--unixsocket", socket,
			"--dir", "/data", "--dbfilename", "dump.rdb", "--appendonly", "no", "--save", "")
		d.run(nil, "start", id)
		d.ready(id, "redis-cli", "-s", socket, "-e", "PING")
		d.want(redis(id, "CONFIG", "GET", "appendonly"), "appendonly\nno")
		return id
	}
	sql := func(id, q string) string {
		return d.text("exec", id, "psql", "-XAt", "-U", "postgres", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", q)
	}
	const key = "fixture:key"
	payload := "synthetic-" + d.owner
	verify := func(pg, cache string) {
		t.Helper()
		d.want(sql(pg, "SELECT id, payload FROM public.fixture ORDER BY id"), "42|"+payload+"\n43|"+payload+"-second")
		d.want(redis(cache, "DBSIZE"), "2")
		d.want(redis(cache, "GET", key), payload)
		d.want(redis(cache, "TTL", key), "-1")
		d.want(redis(cache, "GET", key+":second"), payload+"-second")
		d.want(redis(cache, "TTL", key+":second"), "-1")
	}
	pg, cache := startPG(d.volume()), startRedis(d.volume())
	sql(pg, "CREATE TABLE public.fixture(id integer PRIMARY KEY, payload text NOT NULL); INSERT INTO public.fixture VALUES(42,'"+payload+"'),(43,'"+payload+"-second')")
	d.want(redis(cache, "SET", key, payload), "OK")
	d.want(redis(cache, "SET", key+":second", payload+"-second"), "OK")
	verify(pg, cache)

	// No dump bytes or Docker handles enter the native backup or recovery.
	checkOrdinaryRecovery(t, ctx)

	const dump = "/tmp/fixture.dump"
	const rdb = "/data/dump.rdb"
	d.run(nil, "exec", pg, "pg_dump", "-Fc", "-U", "postgres", "-d", "postgres", "-f", dump)
	d.want(redis(cache, "SAVE"), "OK")
	pgData := d.export(pg, dump, "PGDMP")
	redisData := d.export(cache, rdb, "REDIS")
	d.remove(pg, cache)

	pgVol, redisVol := d.volume(), d.volume()
	emptyPG, emptyRedis := startPG(pgVol), startRedis(redisVol)
	d.want(sql(emptyPG, "SELECT to_regclass('public.fixture') IS NULL"), "t")
	d.want(redis(emptyRedis, "DBSIZE"), "0")
	d.want(redis(emptyRedis, "EXISTS", key), "0")
	d.remove(emptyRedis)

	// Only this manual transfer can populate the fresh volumes. Stage the RDB
	// offline so no Redis shutdown can replace it with an empty snapshot.
	d.run(pgData.verified(t), "exec", "-i", emptyPG, "sh", "-ec", "cat > "+dump)
	d.want(d.text("exec", emptyPG, "sha256sum", dump), pgData.digest+"  "+dump)
	d.run(nil, "exec", emptyPG, "pg_restore", "--exit-on-error", "-U", "postgres", "-d", "postgres", dump)
	d.remove(emptyPG)
	writer := d.create(redisVol, "/data", "-i", "--entrypoint", "/bin/sh", redisImage, "-ec", "cat > "+rdb+" && sha256sum "+rdb)
	d.want(strings.TrimSuffix(string(d.run(redisData.verified(t), "start", "-ai", writer)), "\n"), redisData.digest+"  "+rdb)
	d.remove(writer)
	finalPG := startPG(pgVol)
	// Install the RDB only once. Each fresh Redis process must load both
	// keys from the same volume, including after a clean shutdown.
	for range 2 {
		restoredRedis := startRedis(redisVol)
		d.want(d.text("exec", restoredRedis, "sha256sum", rdb), redisData.digest+"  "+rdb)
		verify(finalPG, restoredRedis)
		d.remove(restoredRedis)
	}
	d.remove(finalPG)
}

func checkOrdinaryRecovery(t *testing.T, ctx context.Context) {
	t.Helper()
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("11", 32))
	db := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, db, "ordinary-export")
	const declarations = `[{"name":"postgres","image":"postgres:16","volumes":[{"name":"pgdata","mount":"/var/lib/postgresql/data"}]},{"name":"redis","image":"redis:7","volumes":[{"name":"cache","mount":"/data"}]}]`
	if _, err := db.ExecContext(ctx, "UPDATE crews SET services_json=? WHERE id=?", declarations, crew); err != nil {
		t.Fatal(err)
	}
	check := func(step string, items []IncompleteItem) {
		t.Helper()
		missing := map[string]bool{"postgres/pgdata": true, "redis/cache": true}
		for _, item := range items {
			if item.Kind == IncompleteServiceUnverified {
				t.Fatalf("%s: unverified declaration", step)
			}
			if item.Kind != IncompleteServiceVolume {
				continue
			}
			if item.Count != 1 || item.Workspace != ws || !strings.Contains(item.Detail, crew) {
				t.Fatalf("%s: invalid gap %+v", step, item)
			}
			found := false
			for name := range missing {
				if strings.Contains(item.Detail, name) {
					delete(missing, name)
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: duplicate or unexpected gap %+v", step, item)
			}
		}
		if len(missing) != 0 {
			t.Fatalf("%s: missing gaps %v", step, missing)
		}
	}
	key, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	probe := &snapshotProbe{}
	res, err := CreateInstanceBackup(ctx, db, InstanceOptions{OutputDir: t.TempDir(), Actor: covAdminActor(), Recipients: []age.Recipient{key.Recipient()}, ServiceSnapshots: probe})
	if err != nil {
		t.Fatal(err)
	}
	if res.Manifest.Contents.ServiceSnapshots != 0 || probe.export != 0 || probe.stop != 0 {
		t.Fatal("ordinary services entered quota snapshot path")
	}
	check("create", res.ReportedGaps())
	checkPublicServiceSummary(t, res.Path, 2, "postgres", "pgdata", "redis")
	identities := []age.Identity{key}
	proof, err := CheckBundleContents(ctx, res.Path, identities, "")
	if err != nil || !proof.OK {
		t.Fatalf("bundle check failed: %v", err)
	}
	check("check", proof.Absent)
	r, err := RecoverInstance(ctx, RecoverOptions{BundlePath: res.Path, Identities: identities, DataDir: t.TempDir(), Drill: true})
	if err != nil {
		t.Fatal(err)
	}
	if r.Result != RestoreResultPartial {
		t.Fatalf("expected partial recovery, got %s", r.Result)
	}
	check("recover", r.Incomplete)
	restored, err := database.Open("file:" + r.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	var raw string
	if err := restored.QueryRowContext(ctx, "SELECT services_json FROM crews WHERE id=?", crew).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if got, err := serviceconfig.Open(raw); err != nil || got != declarations {
		t.Fatalf("service declarations changed during recovery: %v", err)
	}
}

type ordinaryDocker struct {
	t           *testing.T
	ctx         context.Context
	owner, home string
}

const ordinaryOwner = "crewship.test.ordinary"

func newOrdinaryDocker(t *testing.T, ctx context.Context) ordinaryDocker {
	t.Helper()
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || os.Getenv("CREWSHIP_TEST_SERVICE_EXPORTS") != "isolated" {
		t.Fatal("requires an explicitly isolated GitHub-hosted Docker runner")
	}
	const socket = "/var/run/docker.sock"
	info, err := os.Lstat(socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Fatal("expected a local root-owned Docker socket")
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		t.Fatal("missing local hostname")
	}
	d := ordinaryDocker{t, ctx, strings.ToLower(rand.Text()), t.TempDir()}
	d.want(d.text("info", "--format", "{{.OSType}}/{{.Name}}"), "linux/"+host)
	// Register by unique label before any create. A lost CLI response may
	// leave a resource whose ID was never returned to the caller.
	t.Cleanup(d.cleanup)
	return d
}

func (d ordinaryDocker) image(ref, tag string) string {
	id := d.text("image", "inspect", "--format", "{{.Id}}", ref)
	d.want(d.text("image", "inspect", "--format", "{{.Os}}/{{.Architecture}}/{{.Id}}", tag), "linux/amd64/"+id)
	return id
}

type ordinaryOutput struct{ buf bytes.Buffer }

func (b *ordinaryOutput) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 2<<20 {
		return 0, fmt.Errorf("Docker output exceeds 2 MiB")
	}
	return b.buf.Write(p)
}

func (d ordinaryDocker) command(input []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(d.ctx, "docker", append([]string{"--host=unix:///var/run/docker.sock", "--config", d.home}, args...)...)
	cmd.Env = []string{"HOME=" + d.home, "PATH=/usr/bin:/bin"}
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr ordinaryOutput
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("docker %v: %w: %.1024s", args, err, stderr.buf.String())
	}
	return stdout.buf.Bytes(), nil
}

func (d ordinaryDocker) run(input []byte, args ...string) []byte {
	d.t.Helper()
	out, err := d.command(input, args...)
	if err != nil {
		d.t.Fatal(err)
	}
	return out
}

func (d ordinaryDocker) text(args ...string) string {
	d.t.Helper()
	return strings.TrimSuffix(string(d.run(nil, args...)), "\n")
}

func (d ordinaryDocker) want(got, want string) {
	d.t.Helper()
	if got != want {
		d.t.Fatalf("got %.256q, want %q", got, want)
	}
}

type ordinaryExport struct {
	data   []byte
	digest string
}

func (e ordinaryExport) valid() bool { return fmt.Sprintf("%x", sha256.Sum256(e.data)) == e.digest }

func (e ordinaryExport) verified(t *testing.T) []byte {
	t.Helper()
	if !e.valid() {
		t.Fatal("refusing corrupt service export")
	}
	return e.data
}

func (d ordinaryDocker) export(id, path, magic string) ordinaryExport {
	d.t.Helper()
	data := d.run(nil, "exec", id, "cat", path)
	if !bytes.HasPrefix(data, []byte(magic)) {
		d.t.Fatalf("invalid export %s", path)
	}
	digest := strings.TrimSuffix(d.text("exec", id, "sha256sum", path), "  "+path)
	result := ordinaryExport{data, digest}
	result.verified(d.t)
	corrupt := ordinaryExport{bytes.Clone(data), digest}
	corrupt.data[len(data)/2] ^= 1
	if corrupt.valid() {
		d.t.Fatal("corrupt transfer accepted")
	}
	return result
}

func (d ordinaryDocker) ready(id string, args ...string) {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(d.ctx, 45*time.Second)
	defer cancel()
	d.ctx = ctx
	for {
		_, err := d.command(nil, append([]string{"exec", id}, args...)...)
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
			d.t.Fatalf("%s readiness: %v", id, err)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (d ordinaryDocker) checkVolume(vol string) {
	d.want(d.text("volume", "inspect", "--format", `{{.Driver}}/{{index .Labels "crewship.test.ordinary"}}`, vol), "local/"+d.owner)
}

func (d ordinaryDocker) volume() string {
	name := "ordinary-" + d.owner + "-" + strings.ToLower(rand.Text())
	d.want(d.text("volume", "create", "--driver", "local", "--label", ordinaryOwner+"="+d.owner, name), name)
	d.checkVolume(name)
	return name
}

func (d ordinaryDocker) create(vol, mount string, args ...string) string {
	d.checkVolume(vol)
	id := d.text(append([]string{"create", "--pull=never", "--network", "none", "--label", ordinaryOwner + "=" + d.owner,
		"--mount", "type=volume,source=" + vol + ",target=" + mount + ",volume-nocopy"}, args...)...)
	d.want(d.text("container", "inspect", "--format", `{{index .Config.Labels "crewship.test.ordinary"}}/{{.HostConfig.NetworkMode}}/{{len .Mounts}}/{{range .Mounts}}{{.Type}}/{{.Name}}:{{.Destination}}:{{.RW}}{{end}}`, id),
		d.owner+"/none/1/volume/"+vol+":"+mount+":true")
	d.checkVolume(vol)
	return id
}

func (d ordinaryDocker) remove(ids ...string) {
	for _, id := range ids {
		d.run(nil, "stop", "--time", "15", id)
		d.want(d.text("container", "inspect", "--format", `{{index .Config.Labels "crewship.test.ordinary"}}/{{.State.Status}}/{{.State.ExitCode}}/{{.State.OOMKilled}}`, id), d.owner+"/exited/0/false")
		d.run(nil, "rm", id)
	}
}

func (d ordinaryDocker) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	d.ctx = ctx
	filter := "label=" + ordinaryOwner + "=" + d.owner
	for _, kind := range []string{"container", "volume"} {
		list := []string{kind, "ls", "--filter", filter, "--quiet"}
		if kind == "container" {
			list = append(list, "--all", "--no-trunc")
		}
		out, err := d.command(nil, list...)
		if err != nil {
			d.t.Error(err)
			continue
		}
		for _, id := range strings.Fields(string(out)) {
			label := `{{index .Labels "crewship.test.ordinary"}}`
			if kind == "container" {
				label = `{{index .Config.Labels "crewship.test.ordinary"}}`
			}
			owner, err := d.command(nil, kind, "inspect", "--format", label, id)
			if err != nil || strings.TrimSpace(string(owner)) != d.owner {
				d.t.Errorf("cannot verify ownership of %s %q: %v", kind, id, err)
				continue
			}
			remove := []string{kind, "rm"}
			if kind == "container" {
				remove = append(remove, "--force")
			} else if !strings.HasPrefix(id, "ordinary-"+d.owner+"-") {
				d.t.Errorf("unexpected volume %q", id)
				continue
			}
			if _, err := d.command(nil, append(remove, id)...); err != nil {
				d.t.Error(err)
			}
		}
		if left, err := d.command(nil, list...); err != nil || len(bytes.TrimSpace(left)) != 0 {
			d.t.Errorf("failed to confirm %s cleanup: %v, %.256s", kind, err, left)
		}
	}
}
