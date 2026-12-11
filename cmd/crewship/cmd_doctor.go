//go:build !clionly

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/crashreport"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/preflight"
	"github.com/crewship-ai/crewship/internal/provider/apple"
	"github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/crewship-ai/crewship/internal/secrets"
	"github.com/crewship-ai/crewship/internal/update"
	"github.com/spf13/cobra"
)

// checkResult is one row in the doctor output. status is one of
// "PASS" / "WARN" / "FAIL" / "INFO"; detail is the human-readable
// explanation. INFO is treated like PASS for exit-code purposes (only
// FAIL exits non-zero, see doctorFailedErr) but
// rendered in a neutral colour — it surfaces purely informational
// findings (e.g. "update check failed, harmless") that should not be
// confused with a real warning the operator must act on.
//
// The struct exists so each check can be a discrete function that
// returns a single value, making the doctor easy to extend (add
// another `runX()` call to the dispatch list) and test (the table
// driver in cmd_doctor_test.go can compare a slice of results without
// caring about ordering or rendering details).
type checkResult struct {
	name   string
	status string // PASS / WARN / FAIL / INFO
	detail string
	hint   string
}

func (r checkResult) print() {
	var color string
	switch r.status {
	case "PASS":
		color = cli.Green
	case "WARN":
		color = cli.Yellow
	case "FAIL":
		color = cli.Red
	case "INFO":
		color = cli.Dim
	default:
		color = cli.Gray
	}
	fmt.Printf("  %s[%-4s]%s  %-32s  %s\n", color, r.status, cli.Reset, r.name, r.detail)
	if r.hint != "" {
		fmt.Printf("           %s%s%s\n", cli.Dim, r.hint, cli.Reset)
	}
}

var doctorCmd = &cobra.Command{
	Use:   "doctor",
	Short: "Check system requirements and health (--fix to attempt safe auto-repair)",
	Long: `Run a battery of system checks: container runtime, data directory,
database schema version, server reachability, sidecar binary presence,
write-perm on the data dir, and the NEXTAUTH_SECRET trap.

Each check is PASS / WARN / FAIL with a hint for failures. --fix attempts
only safe, reversible repairs (creating the missing data directory).
Unsafe fixes (installing Docker, repairing networks, setting env vars)
are deliberately left to the operator with actionable URLs in the output.

With --json, emits a structured object instead of the colored table:

  {
    "checks": [
      {"name": "container runtime", "status": "PASS", "detail": "...", "hint": ""},
      ...
    ],
    "failed":  0,
    "warned":  0,
    "version": "<crewship version>",
    "os":      "<runtime.GOOS>",
    "arch":    "<runtime.GOARCH>"
  }

The status enum is PASS / WARN / FAIL / INFO, identical to the human
table. CI gates can branch on the top-level "failed" / "warned"
counters or filter the per-check array.

Exit codes: 0 when no check FAILs (WARN and INFO do not change it), 1 when
one or more checks FAIL. Every check still runs, and in JSON mode the full
document is written to stdout before the command exits 1.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		fixMode, _ := cmd.Flags().GetBool("fix")
		// Doctor's machine output is a bespoke JSON document (checks +
		// counters), not a formatter-rendered list — fail fast on formats
		// it can't honor rather than silently degrading to the color table.
		doctorFormat := resolvedFormat(cmd)
		if doctorFormat != "json" && doctorFormat != "table" {
			return fmt.Errorf("doctor supports --format table|json (got %q)", doctorFormat)
		}
		jsonOut := doctorFormat == "json"
		parentCtx := cmd.Context()
		if parentCtx == nil {
			parentCtx = context.Background()
		}

		// withTimeout derives a fresh per-probe context so one slow probe
		// can't consume the whole budget and parent cancellation
		// (SIGINT etc.) still flows.
		withTimeout := func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(parentCtx, 10*time.Second)
		}

		// Header banner — gives the operator a moment to read what we're
		// running before the result table scrolls past. Match width to the
		// widest expected detail string (~64 chars) so terminals narrower
		// than that wrap gracefully and wider ones don't waste real estate.
		//
		// Suppressed in --json mode: stdout is reserved for the JSON
		// payload there. The header survives if --json was forgotten;
		// keeping it human-side only is a stronger contract.
		if !jsonOut {
			fmt.Println()
			fmt.Printf("  %sCrewship doctor%s — environment check\n", cli.Bold, cli.Reset)
			fmt.Printf("  %sbinary:%s  %s   %sos:%s %s/%s\n",
				cli.Dim, cli.Reset, version,
				cli.Dim, cli.Reset, runtime.GOOS, runtime.GOARCH)
			fmt.Println()
		}

		results := make([]checkResult, 0, 12)
		runProbe := func(fn func(context.Context) checkResult) {
			ctx, cancel := withTimeout()
			defer cancel()
			results = append(results, fn(ctx))
		}
		runProbe(checkContainerRuntime)
		// Immediately after, and reading as its pair: the check above says
		// whether there is a runtime, this one says what that runtime will not
		// do (#1672). Advisory — WARN at worst, because a known limitation is
		// not a broken install.
		runProbe(runCheckRuntimeGaps)
		// Pages Apps (#3108): optional, so "not enabled" is INFO. Lists
		// images only — never builds or starts a container.
		runProbe(runCheckPagesApps)
		results = append(results, checkDataDir(fixMode))
		results = append(results, checkDataDirWritable())
		runProbe(checkDBMigrationVersion)
		results = append(results, checkSidecarBinary())
		results = append(results, checkNextAuthSecret())
		runProbe(checkServerReachable)
		// Episodic recall mode (W2): reads the `episodic` field off the
		// server's /healthz. WARN when recall runs sparse-only (no
		// embedder configured), INFO when the server is down or older
		// (the reachable check above already covers a dead daemon).
		runProbe(runCheckEpisodicRecallMode)

		// Legacy C1 crew resources: reads `legacy_resources` off /healthz.
		// WARN when orphaned pre-C1 slug-only volumes/containers survive (they
		// block agent container start); INFO when unknown/older server.
		runProbe(runCheckLegacyResources)

		// Same-host workbook editor: reads `workbook_editor` off /healthz and
		// checks from this machine that nothing in front of Crewship
		// redirects or rewrites /_editor/. INFO when the editor is off.
		runProbe(runCheckWorkbookEditorProxy)

		// New checks (CRE-XXX): telemetry visibility, DSN reachability,
		// data-dir perm drift, and CLI staleness. Each one is implemented
		// as a thin wrapper around a testable helper that accepts state via
		// parameters; doctor wires in the production state here.
		runProbe(runCheckTelemetryStatus)
		runProbe(runCheckSentryDSNWiring)
		runProbe(runCheckDsnReachability)
		results = append(results, runCheckDataDirPerms())
		runProbe(runCheckUpdateAvailable)

		// CLI-side security audit: server URL scheme (plaintext token
		// over non-loopback) and cli-config.yaml perms (token at-rest).
		// Both are pure local-config checks — no network, fast — so we
		// run them unconditionally on every doctor invocation.
		results = append(results, runCheckCLIConfigServerScheme())
		results = append(results, checkCLIConfigPerms(fixMode))

		// Local-model endpoint reachability: if the workspace has an
		// ENDPOINT_URL credential (Ollama / OpenAI-compatible), ask the server
		// to probe it so a down/misconfigured endpoint surfaces here instead of
		// as an opaque mid-run failure. Advisory (WARN at worst) and skipped
		// cleanly when unauthenticated or no endpoint is configured.
		runProbe(runCheckLocalModelEndpoint)

		var failed, warned int
		for _, r := range results {
			switch r.status {
			case "FAIL":
				failed++
			case "WARN":
				warned++
			}
		}

		if jsonOut {
			// JSON mode: emit a single object on stdout, no human
			// header/footer/per-check lines. The structure matches
			// the contract documented in the command's Long. The exit
			// code follows only once the whole document is on stdout.
			if err := emitDoctorJSON(cmd.OutOrStdout(), results, failed, warned); err != nil {
				return err
			}
			return doctorFailedErr(failed)
		}

		for _, r := range results {
			r.print()
		}
		fmt.Println()
		switch {
		case failed > 0:
			fmt.Printf("  %s%d failed, %d warned%s — fix the FAILs and re-run.\n",
				cli.Red, failed, warned, cli.Reset)
			fmt.Println()
			fmt.Printf("  %sNeed help?%s  https://docs.crewship.ai/troubleshooting\n", cli.Dim, cli.Reset)
		case warned > 0:
			fmt.Printf("  %s%d warned%s — review and re-run.\n", cli.Yellow, warned, cli.Reset)
			fmt.Println()
			fmt.Printf("  %sNext steps:%s\n", cli.Bold, cli.Reset)
			fmt.Printf("    1. crewship start\n")
			fmt.Printf("    2. open http://localhost:8080\n")
			fmt.Printf("    3. follow the onboarding wizard (workspace → crew → agent → credentials)\n")
		default:
			fmt.Printf("  %sAll checks passed.%s\n", cli.Green, cli.Reset)
			fmt.Println()
			fmt.Printf("  %sNext steps:%s\n", cli.Bold, cli.Reset)
			fmt.Printf("    1. crewship start\n")
			fmt.Printf("    2. open http://localhost:8080\n")
			fmt.Printf("    3. follow the onboarding wizard (workspace → crew → agent → credentials)\n")
			fmt.Println()
			fmt.Printf("  %sCLI walkthrough:%s  https://docs.crewship.ai/guides/onboarding\n", cli.Dim, cli.Reset)
		}
		fmt.Println()
		return doctorFailedErr(failed)
	},
}

// doctorFailedErr is doctor's exit-code contract: exit 1 (ExitGeneric) when
// any check FAILs, 0 otherwise. WARN and INFO never fail the command.
func doctorFailedErr(failed int) error {
	if failed == 0 {
		return nil
	}
	return cli.WithExitCode(fmt.Errorf("doctor: %d check(s) failed", failed), cli.ExitGeneric)
}

// preflightInstalled is the indirection that lets tests stub the
// installed-runtime scan — it reads real host state (PATH, /Applications),
// which a unit test can't control via env vars alone.
var preflightInstalled = preflight.Installed

// checkContainerRuntime probes both Docker-compatible runtimes and Apple
// Containers. Either one is enough to run crews, so finding any container
// runtime is a PASS — but they are not equivalent: the crew isolation controls
// and the `restricted` egress fence are applied on the Docker path only, which
// is why this reports Docker first, the same order `container.provider: auto`
// selects in (#1647).
func checkContainerRuntime(ctx context.Context) checkResult {
	if d, err := docker.Detect(ctx); err == nil {
		return checkResult{
			name:   "container runtime",
			status: "PASS",
			detail: fmt.Sprintf("%s %s (%s)", d.Runtime, d.Version, d.Socket),
		}
	}
	if a, err := apple.Detect(ctx); err == nil {
		return checkResult{
			name:   "container runtime",
			status: "PASS",
			detail: fmt.Sprintf("apple %s (host_ip=%s)", a.Version, a.HostIP),
		}
	}
	// No live runtime answered. Distinguish "installed but not running"
	// (start it) from "not installed" (install one) — the fixes are
	// opposites and a wrong hint sends the user reinstalling software
	// they already have.
	if installed := preflightInstalled(); len(installed) > 0 {
		names := make([]string, 0, len(installed))
		for _, rt := range installed {
			names = append(names, rt.Name)
		}
		return checkResult{
			name:   "container runtime",
			status: "FAIL",
			detail: fmt.Sprintf("%s installed but not running", strings.Join(names, ", ")),
			hint:   fmt.Sprintf("start it: %s", installed[0].StartHint),
		}
	}
	return checkResult{
		name:   "container runtime",
		status: "FAIL",
		// Same list `system info` prints (probedRuntimeNames in cmd_system.go),
		// so the two surfaces cannot name different runtimes — which is how
		// containerd/nerdctl outlived its removal from the detector (#1689).
		detail: "no container runtime installed (" + strings.Join(probedRuntimeNames, ", ") + ")",
		hint:   installHintForOS(runtime.GOOS),
	}
}

// installHintForOS picks the one-line install pointer doctor prints when no
// runtime is installed at all. The full multi-line guidance lives in
// internal/preflight (printed by `crewship start`); doctor's hint column is
// single-line, so this is the condensed OS-specific version.
func installHintForOS(goos string) string {
	switch goos {
	case "darwin":
		return "install one: https://docs.docker.com/desktop/setup/install/mac-install/  OR  brew install --cask orbstack  OR  brew install colima docker"
	case "linux":
		return "install Docker Engine: curl -fsSL https://get.docker.com | sh && sudo systemctl enable --now docker"
	case "windows":
		return "install Docker Desktop (WSL 2 backend): https://docs.docker.com/desktop/setup/install/windows-install/"
	default:
		return "install one: https://docs.docker.com/get-docker/"
	}
}

// checkDataDir verifies the data directory exists. With fixMode, it
// creates the directory if missing — the only auto-fix doctor performs.
func checkDataDir(fixMode bool) checkResult {
	// ResolveDefaultDataDir resolves the path without creating it. With
	// DefaultDataDir the "does not exist" branch below was unreachable — the
	// resolve call had already created the root (and output/chats/logs/skills)
	// at 0755, so doctor reported PASS on a directory it had just made and
	// --fix, which creates it at 0700, never got to run. See B-02.
	dataDir, err := database.ResolveDefaultDataDir()
	if err != nil {
		return checkResult{
			name:   "data directory",
			status: "FAIL",
			detail: err.Error(),
		}
	}
	if _, err := os.Stat(dataDir.Root); err == nil {
		return checkResult{
			name:   "data directory",
			status: "PASS",
			detail: dataDir.Root,
		}
	} else if os.IsNotExist(err) {
		if fixMode {
			if mkErr := os.MkdirAll(dataDir.Root, 0o700); mkErr != nil {
				return checkResult{
					name:   "data directory",
					status: "FAIL",
					detail: fmt.Sprintf("missing, mkdir failed: %v", mkErr),
				}
			}
			return checkResult{
				name:   "data directory",
				status: "PASS",
				detail: dataDir.Root + " (created via --fix)",
			}
		}
		return checkResult{
			name:   "data directory",
			status: "WARN",
			detail: dataDir.Root + " does not exist",
			hint:   "re-run with --fix to create, or 'mkdir -p " + dataDir.Root + "'",
		}
	} else {
		return checkResult{
			name:   "data directory",
			status: "FAIL",
			detail: err.Error(),
		}
	}
}

// checkDataDirWritable does a touch-test on the data directory by
// creating a temp file. Catches the "directory exists but root mounted
// it read-only" footgun before crewshipd hits it at runtime.
func checkDataDirWritable() checkResult {
	// Path-only resolve: the touch test is meaningless if getting the path
	// created the directory being tested.
	dataDir, err := database.ResolveDefaultDataDir()
	if err != nil {
		return checkResult{name: "data dir writable", status: "FAIL", detail: err.Error()}
	}
	if _, err := os.Stat(dataDir.Root); os.IsNotExist(err) {
		return checkResult{
			name:   "data dir writable",
			status: "WARN",
			detail: "data dir does not exist (skipped)",
		}
	}
	f, err := os.CreateTemp(dataDir.Root, ".doctor-write-*.tmp")
	if err != nil {
		return checkResult{
			name:   "data dir writable",
			status: "FAIL",
			detail: fmt.Sprintf("create test file failed: %v", err),
			hint:   "fix permissions on " + dataDir.Root + " (chmod u+rwX)",
		}
	}
	path := f.Name()
	_ = f.Close()
	_ = os.Remove(path)
	return checkResult{
		name:   "data dir writable",
		status: "PASS",
		detail: "touch test ok",
	}
}

// checkDBMigrationVersion opens the local SQLite DB (if present) and
// reads the latest applied migration version from the _migrations
// table. We don't open the DB through the package's Migrate helper
// because we explicitly do NOT want to apply migrations — doctor is
// diagnostic-only. A missing _migrations table means crewshipd has
// never run; that's a WARN, not a FAIL.
//
// The "expected" version is the highest migration THIS binary can apply,
// read from the registry compiled into it — so an outdated CLI talking to a
// freshly-migrated DB surfaces visibly. It used to be a hand-bumped constant
// that stopped at v85, roughly eighty migrations before #1645 was filed:
// every healthy install was told its schema was "newer than the CLI knows
// about", which is the false alarm that makes a real one unreadable.
//
// Note the number is a migration timestamp (YYYYMMDDHHMMSS) for anything
// past the closed legacy sequential block — see
// internal/database/migrate_registry.go.
func checkDBMigrationVersion(ctx context.Context) checkResult {
	expectedLatest := database.MaxKnownMigrationVersion()
	// Resolved first, and without creating anything, for two reasons. An
	// unresolvable target (no DATABASE_URL and a data dir root that is a file,
	// or an unreadable parent) stays a FAIL: that is an environment fault the
	// operator must fix, not the transient-lock WARN the open failures below
	// describe. And a version number is only meaningful next to the file it
	// was read from — see `where` below.
	target, err := resolveLocalDBTarget()
	if err != nil {
		return checkResult{name: "db migration version", status: "FAIL", detail: err.Error()}
	}
	// The row reports on one specific file, and until #2109 it did not say
	// which — so on a dev clone (DATABASE_URL=file:./crewship.db) doctor
	// reported a months-stale ~/.crewship/crewship.db as the instance's schema
	// and nothing in the output gave it away. openLocalDBReadOnly has no gate
	// to refuse with, deliberately, so naming the file is the guard.
	where := fmt.Sprintf(" — %s (%s)", target.Path, target.Origin)
	// Through openLocalDBReadOnly rather than a hand-rolled sql.Open, so this
	// probe behaves like the three telemetry probes under a live server. Its
	// own DSN omitted _pragma=busy_timeout(5000) and never Pinged, so a
	// SQLITE_BUSY from a concurrent checkpoint surfaced at row.Scan below and
	// was rendered "could not read _migrations …" with the hint "crewshipd may
	// not have run against this DB yet" — telling an operator whose server is
	// demonstrably running that the database has never been migrated.
	//
	// The shared helper also stats before opening and uses a "file:" URI, which
	// is what makes mode=ro stick: modernc.org/sqlite strips the query string
	// off a BARE path before handing it to sqlite3_open_v2 and always passes
	// SQLITE_OPEN_CREATE, so the `dbPath+"?mode=ro"` this used to open with was
	// silently read-write. Nothing was harmed — we only ever SELECT — but the
	// comment promised a guarantee the code did not provide, which is how B-02
	// happened one probe over.
	db, err := openLocalDBReadOnly(ctx)
	if errors.Is(err, errNoLocalDB) {
		return checkResult{
			name:   "db migration version",
			status: "WARN",
			detail: "database file does not exist (crewshipd has never run)" + where,
			hint:   "run 'crewship start' to initialise the database",
		}
	}
	if err != nil {
		return checkResult{
			name:   "db migration version",
			status: "WARN",
			detail: fmt.Sprintf("could not open DB: %v", err) + where,
			hint:   "ensure crewshipd is not holding an exclusive lock",
		}
	}
	defer db.Close()
	var v int
	row := db.QueryRowContext(ctx, "SELECT MAX(version) FROM _migrations")
	if err := row.Scan(&v); err != nil {
		// _migrations missing → DB was just created or is the wrong file.
		return checkResult{
			name:   "db migration version",
			status: "WARN",
			detail: fmt.Sprintf("could not read _migrations: %v", err) + where,
			hint:   "crewshipd may not have run against this DB yet",
		}
	}
	// The ledger is a set: timestamped migrations merge out of order, so the
	// highest version alone neither proves the database is current (a
	// back-dated migration can still be pending) nor that this CLI knows every
	// migration in it (a newer build's back-dated one). Both are read as sets,
	// the same way the server's boot guard and Migrate read them.
	unknown, err := database.UnknownAppliedVersions(ctx, db)
	if err != nil {
		return checkResult{
			name:   "db migration version",
			status: "WARN",
			detail: fmt.Sprintf("could not read _migrations: %v", err) + where,
			hint:   "crewshipd may not have run against this DB yet",
		}
	}
	_, _, pending, err := database.PendingMigrations(ctx, db)
	if err != nil {
		return checkResult{
			name:   "db migration version",
			status: "WARN",
			detail: fmt.Sprintf("could not read _migrations: %v", err) + where,
			hint:   "crewshipd may not have run against this DB yet",
		}
	}
	switch {
	case v > expectedLatest:
		return checkResult{
			name:   "db migration version",
			status: "WARN",
			detail: fmt.Sprintf("v%d (newer than CLI knows about — expected ≤ v%d)", v, expectedLatest) + where,
			hint:   "upgrade the CLI binary to match the server",
		}
	case len(unknown) > 0:
		return checkResult{
			name:   "db migration version",
			status: "WARN",
			detail: fmt.Sprintf("v%d (newer than CLI knows about — %d applied migration(s) this CLI does not declare: %s)",
				v, len(unknown), versionList(unknown)) + where,
			hint: "upgrade the CLI binary to match the server",
		}
	case pending == 0:
		return checkResult{
			name:   "db migration version",
			status: "PASS",
			detail: fmt.Sprintf("v%d (latest)", v) + where,
		}
	default:
		return checkResult{
			name:   "db migration version",
			status: "WARN",
			detail: fmt.Sprintf("v%d (CLI expects v%d); %d migration(s) pending", v, expectedLatest, pending) + where,
			hint:   "start crewshipd to apply pending migrations",
		}
	}
}

// versionList renders migration versions for a doctor line, eliding the
// middle of a long list.
func versionList(versions []int) string {
	const limit = 5
	parts := make([]string, 0, limit+1)
	for i, v := range versions {
		if i == limit {
			parts = append(parts, fmt.Sprintf("and %d more", len(versions)-limit))
			break
		}
		parts = append(parts, fmt.Sprintf("v%d", v))
	}
	return strings.Join(parts, ", ")
}

// checkSidecarBinary looks for the sidecar in the conventional paths.
// We don't fail hard if it's missing because crewshipd can embed the
// sidecar at build time — a separate file isn't required. WARN with
// the search paths is the honest signal.
func checkSidecarBinary() checkResult {
	// names captures both Unix and Windows (.exe) filenames so the probe
	// works cross-platform. On non-Windows hosts the .exe variants are
	// harmless extras that just won't exist.
	names := []string{"crewship-sidecar", "sidecar"}
	if runtime.GOOS == "windows" {
		names = append(names, "crewship-sidecar.exe", "sidecar.exe")
	}
	candidates := []string{}
	if home, err := os.UserHomeDir(); err == nil {
		for _, name := range names {
			candidates = append(candidates, filepath.Join(home, ".crewship", "bin", name))
		}
	}
	// Also check next to the CLI binary itself — useful in tarball installs.
	if exe, err := os.Executable(); err == nil {
		for _, name := range names {
			candidates = append(candidates, filepath.Join(filepath.Dir(exe), name))
		}
	}
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return checkResult{
				name:   "sidecar binary",
				status: "PASS",
				detail: p,
			}
		}
	}
	return checkResult{
		name:   "sidecar binary",
		status: "WARN",
		detail: "not found on disk (may be embedded in crewshipd)",
		hint:   "searched: " + strings.Join(candidates, ", "),
	}
}

// checkNextAuthSecret used to FAIL/WARN when NEXTAUTH_SECRET was unset
// because the old startup path took the process down on a missing
// secret. As of the zero-friction-install change, `crewship start`
// auto-generates the secret on first boot and persists it under
// <dataDir>/secrets.env, so an empty env is no longer a problem
// post-start — doctor's job is now to surface where the value lives
// (env vs persisted file) and confirm it's at least minimum strength.
func checkNextAuthSecret() checkResult {
	if v := os.Getenv("NEXTAUTH_SECRET"); v != "" {
		if len(v) < 32 {
			return checkResult{
				name:   "NEXTAUTH_SECRET",
				status: "WARN",
				detail: fmt.Sprintf("env-provided value is short (%d chars)", len(v)),
				hint:   "regenerate with openssl rand -hex 32 (≥32 chars recommended)",
			}
		}
		return checkResult{
			name:   "NEXTAUTH_SECRET",
			status: "PASS",
			detail: fmt.Sprintf("env-provided (%d chars)", len(v)),
		}
	}

	// Not in env — check the persisted secrets file the auto-bootstrap
	// would write. Missing == "crewship start hasn't been run yet on
	// this data dir", which is fine; the next `crewship start` will
	// generate the value.
	dataDir, err := database.ResolveDefaultDataDir()
	if err != nil {
		return checkResult{
			name:   "NEXTAUTH_SECRET",
			status: "WARN",
			detail: "not in env; could not locate data dir to check persisted file",
			hint:   fmt.Sprintf("resolve data dir error: %v", err),
		}
	}
	path := secrets.SecretsFilePath(dataDir.Root)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return checkResult{
				name:   "NEXTAUTH_SECRET",
				status: "INFO",
				detail: "not yet bootstrapped",
				hint:   "first `crewship start` will generate and persist this to " + path,
			}
		}
		// File exists but we can't stat it — most commonly a
		// permission problem on the data dir. Surface the real
		// error so the operator can fix it, not "not yet bootstrapped"
		// which would lie about a healthy state.
		return checkResult{
			name:   "NEXTAUTH_SECRET",
			status: "WARN",
			detail: fmt.Sprintf("cannot inspect persisted secret file: %v", err),
			hint:   "check permissions / ownership on " + path,
		}
	}

	// File exists — inspect its contents and mirror the env-branch
	// validation. A stale or hand-edited secrets.env with the key
	// missing or too short would otherwise pass this check while
	// silently bricking the next server start.
	persisted, err := secrets.ReadPersisted(path)
	if err != nil {
		return checkResult{
			name:   "NEXTAUTH_SECRET",
			status: "WARN",
			detail: fmt.Sprintf("cannot parse persisted secret file: %v", err),
			hint:   "inspect " + path + " for malformed lines",
		}
	}
	v, ok := persisted[secrets.NextAuthSecretKey]
	if !ok || v == "" {
		return checkResult{
			name:   "NEXTAUTH_SECRET",
			status: "WARN",
			detail: "persisted secret file exists but " + secrets.NextAuthSecretKey + " entry is missing",
			hint:   "delete " + path + " so the next `crewship start` regenerates it (any encrypted credentials encrypted under the missing key are unrecoverable)",
		}
	}
	if err := secrets.ValidateNextAuthSecret(v); err != nil {
		return checkResult{
			name:   "NEXTAUTH_SECRET",
			status: "WARN",
			detail: fmt.Sprintf("persisted value invalid: %v", err),
			hint:   "regenerate with openssl rand -hex 32 and replace the entry in " + path,
		}
	}
	return checkResult{
		name:   "NEXTAUTH_SECRET",
		status: "PASS",
		detail: fmt.Sprintf("auto-managed in %s (%d chars)", path, len(v)),
	}
}

// checkServerReachable does a TCP dial against the configured server's
// host:port. We can't do a full HTTP probe because doctor must work
// runCheckLocalModelEndpoint probes the workspace's configured local-model
// endpoint (an ENDPOINT_URL credential — Ollama / OpenAI-compatible) by asking
// the server to test it. This turns "my agent run failed opaquely" into an
// up-front "endpoint X unreachable". It is advisory: INFO (skip) when the CLI
// isn't authenticated, the server is unreachable, or no endpoint is configured;
// PASS when reachable; WARN when configured-but-unreachable.
func runCheckLocalModelEndpoint(ctx context.Context) checkResult {
	const name = "local-model endpoint"
	client := newAPIClient()

	resp, err := client.Get("/api/v1/credentials")
	if err != nil {
		return checkResult{name: name, status: "INFO", detail: "skipped (could not reach the server to list credentials)"}
	}
	if err := cli.CheckError(resp); err != nil {
		return checkResult{name: name, status: "INFO", detail: "skipped (not authenticated — run `crewship login`)"}
	}
	var creds []struct {
		ID     string `json:"id" yaml:"id"`
		Name   string `json:"name" yaml:"name"`
		Type   string `json:"type" yaml:"type"`
		Status string `json:"status" yaml:"status"`
	}
	if err := cli.ReadJSON(resp, &creds); err != nil {
		return checkResult{name: name, status: "INFO", detail: "skipped (could not parse credential list)"}
	}

	var endpointID, endpointName string
	for _, c := range creds {
		if c.Type == "ENDPOINT_URL" && (c.Status == "" || c.Status == "ACTIVE") {
			endpointID, endpointName = c.ID, c.Name
			break
		}
	}
	if endpointID == "" {
		return checkResult{name: name, status: "INFO", detail: "no local-model endpoint configured (skip)"}
	}

	tResp, err := client.Post("/api/v1/credentials/"+endpointID+"/test", nil)
	if err != nil {
		return checkResult{name: name, status: "INFO", detail: fmt.Sprintf("skipped (could not test %q)", endpointName)}
	}
	if err := cli.CheckError(tResp); err != nil {
		return checkResult{name: name, status: "INFO", detail: fmt.Sprintf("skipped (test call failed for %q)", endpointName)}
	}
	var res struct {
		Valid bool   `json:"valid" yaml:"valid"`
		Error string `json:"error" yaml:"error"`
	}
	if err := cli.ReadJSON(tResp, &res); err != nil {
		return checkResult{name: name, status: "INFO", detail: "skipped (could not parse test result)"}
	}
	if res.Valid {
		detail := endpointName + " reachable"
		if res.Error != "" {
			detail = endpointName + ": " + res.Error
		}
		return checkResult{name: name, status: "PASS", detail: detail}
	}
	msg := res.Error
	if msg == "" {
		msg = "unreachable"
	}
	return checkResult{
		name:   name,
		status: "WARN",
		detail: fmt.Sprintf("%s: %s", endpointName, msg),
		hint:   "start the endpoint (e.g. `ollama serve`) or fix the URL with `crewship credential update`",
	}
}

// even when the user isn't logged in (unauthenticated /healthz endpoints
// aren't universal). A successful TCP connect is enough to distinguish
// "server is down / wrong port" from "auth issue".
func checkServerReachable(ctx context.Context) checkResult {
	// EffectiveServer (flag > profile > env > cfg) — probe the host commands
	// actually dial, not env>cfg, so the reachability check reflects the active
	// profile. (#1003)
	server := cli.EffectiveServer(flagServer, flagProfile, cliCfg)
	u, err := url.Parse(server)
	if err != nil {
		return checkResult{
			name:   "server reachable",
			status: "FAIL",
			detail: fmt.Sprintf("invalid server URL %q: %v", server, err),
		}
	}
	host := u.Host
	if host == "" {
		return checkResult{
			name:   "server reachable",
			status: "FAIL",
			detail: fmt.Sprintf("could not parse host from %q", server),
		}
	}
	// Default ports for http/https when the URL omits them — net.Dial
	// would otherwise fail on a bare "host" string.
	if _, _, splitErr := net.SplitHostPort(host); splitErr != nil {
		switch u.Scheme {
		case "https":
			host += ":443"
		case "http", "":
			host += ":80"
		}
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return checkResult{
			name:   "server reachable",
			status: "FAIL",
			detail: fmt.Sprintf("dial %s: %v", host, err),
			hint:   "check that crewshipd is running and the port is open",
		}
	}
	_ = conn.Close()
	return checkResult{
		name:   "server reachable",
		status: "PASS",
		detail: "TCP " + host + " ok",
	}
}

// runCheckTelemetryStatus surfaces the crashreport consent state from the
// local DB. The check is split into a thin wrapper that resolves the
// production DB + DSN and an inner helper (checkTelemetryStatus) that
// accepts both as parameters so unit tests can drive every branch with a
// seeded temp DB.
//
// The "not asked" path is a WARN rather than PASS because operators reading
// `crewship doctor` output after install should see *something* about
// telemetry — the first `crewship start` will flip it to default-on per
// the beta opt-out policy, and we want that visible before it happens.
//
// The database is opened through openLocalDBReadOnly, not openLocalDB: a
// diagnostic must not create the database it is reporting on (B-02 — see the
// comment on openLocalDBReadOnly). When there is no database at all we answer
// from that fact instead of from a file we just made: consent lives in
// app_settings, so no database is proof consent has never been recorded, which
// is precisely the "not asked" state. Same row, same hint, nothing written.
func runCheckTelemetryStatus(ctx context.Context) checkResult {
	db, err := openLocalDBReadOnly(ctx)
	if errors.Is(err, errNoLocalDB) {
		return telemetryNotConfiguredResult()
	}
	if err != nil {
		return checkResult{
			name:   "telemetry status",
			status: "WARN",
			detail: fmt.Sprintf("could not open local DB: %v", err),
			hint:   "run 'crewship start' once to initialise the database",
		}
	}
	defer db.Close()
	return checkTelemetryStatus(ctx, db, crashreport.ResolveDSN())
}

// telemetryNotConfiguredResult is the row for "consent has never been
// recorded", shared by the no-database path above and the !asked branch below
// so the two cannot drift into describing the same situation differently.
//
// WARN rather than PASS is deliberate: operators reading `crewship doctor`
// after install should see *something* about telemetry before the first
// `crewship start` settles the default for them.
func telemetryNotConfiguredResult() checkResult {
	// Default-by-version (crashreport.DefaultOptIn): prerelease/dev builds
	// flip to ENABLED on next start, stable builds stay off until the
	// operator opts in. Surface the one that applies.
	if crashreport.DefaultOptIn(version) {
		return checkResult{
			name:   "telemetry status",
			status: "WARN",
			detail: "telemetry not yet configured (prerelease/dev build: will default to ENABLED on next start)",
			hint:   "run 'crewship telemetry status' for details, or opt out with 'crewship telemetry off'",
		}
	}
	return checkResult{
		name:   "telemetry status",
		status: "WARN",
		detail: "telemetry not yet configured (stable build: stays DISABLED until you opt in)",
		hint:   "opt in with 'crewship telemetry on'",
	}
}

// checkTelemetryStatus is the testable inner form. dsn is the resolved DSN
// (vendor default OR CREWSHIP_SENTRY_DSN override) — passed in rather than
// re-resolved internally so tests can simulate "no DSN compiled" and
// "DSN set" without touching env vars.
func checkTelemetryStatus(ctx context.Context, db *sql.DB, dsn string) checkResult {
	enabled, asked, _, err := crashreport.Status(ctx, db)
	if err != nil {
		return checkResult{
			name:   "telemetry status",
			status: "WARN",
			detail: fmt.Sprintf("read consent: %v", err),
		}
	}
	if !asked {
		return telemetryNotConfiguredResult()
	}
	if !enabled {
		return checkResult{
			name:   "telemetry status",
			status: "PASS",
			detail: "disabled by operator",
		}
	}
	if dsn == "" {
		return checkResult{
			name:   "telemetry status",
			status: "WARN",
			detail: "enabled but no DSN compiled in or set",
			hint:   "set CREWSHIP_SENTRY_DSN, or rebuild with -X crashreport.DSN=...",
		}
	}
	return checkResult{
		name:   "telemetry status",
		status: "PASS",
		detail: fmt.Sprintf("enabled, endpoint %s", dsnEndpointHost(dsn)),
	}
}

// runCheckSentryDSNWiring closes the gap that crashreport.Init logs once at
// boot and then silently swallows: "enabled by consent but no DSN compiled in
// or set". In production that line scrolls past systemd-journal noise and
// the operator never learns that crashes are routing to /dev/null. `crewship
// doctor` is the surface where that trap should surface explicitly.
//
// This check is intentionally narrower than the broader "telemetry status"
// row above — that one reports the consent state from the operator's POV
// (have they been asked, did they say yes/no). This one asks the orthogonal
// question: regardless of consent, is the DSN actually wired? Both rows can
// fire in the same run and that's by design — they describe different
// failure modes and a fix for one (set CREWSHIP_SENTRY_DSN) is irrelevant
// to the other (operator hasn't opted in yet).
//
// Splitting the wrapper from the inner helper mirrors checkTelemetryStatus:
// the inner form takes db + dsn as parameters so tests can drive every
// branch without touching env vars or rebuilding with ldflags.
//
// Read-only open, and a missing database answers the same way an unasked
// consent row does — see runCheckTelemetryStatus for why that is exact rather
// than a convenient guess.
func runCheckSentryDSNWiring(ctx context.Context) checkResult {
	db, err := openLocalDBReadOnly(ctx)
	if errors.Is(err, errNoLocalDB) {
		return dsnWiringNotConfiguredResult()
	}
	if err != nil {
		return checkResult{
			name:   "sentry DSN wiring",
			status: "INFO",
			detail: fmt.Sprintf("skipped (local DB unavailable: %v)", err),
		}
	}
	defer db.Close()
	return checkSentryDSNWiring(ctx, db, crashreport.ResolveDSN())
}

// dsnWiringNotConfiguredResult is the "consent not recorded yet" row, shared by
// the no-database path and the !asked branch. Prerelease/dev builds flip
// consent on at first start and a stable-build operator may opt in at any
// time — either way the DSN should be wired before it matters. INFO + hint is
// the right shape: nothing is broken yet, but here is what to set.
func dsnWiringNotConfiguredResult() checkResult {
	return checkResult{
		name:   "sentry DSN wiring",
		status: "INFO",
		detail: "telemetry not yet configured; DSN wiring will matter on first start",
		hint:   dsnWiringHint,
	}
}

// dsnWiringHint is the single source of truth for the "how do I fix this"
// line. Both the WARN (enabled-but-empty) and the INFO (not-yet-configured)
// paths reuse it so operators see the same remediation regardless of which
// state surfaced the missing DSN.
const dsnWiringHint = "set CREWSHIP_SENTRY_DSN in /etc/crewship/<env-file> + systemctl restart, " +
	"or rebuild with -X github.com/crewship-ai/crewship/internal/crashreport.DSN=https://..."

func checkSentryDSNWiring(ctx context.Context, db *sql.DB, dsn string) checkResult {
	enabled, asked, _, err := crashreport.Status(ctx, db)
	if err != nil {
		// Don't escalate a transient DB read failure into a WARN here — the
		// telemetry-status row above already surfaces that, and duplicating
		// the warning would just train operators to ignore both.
		return checkResult{
			name:   "sentry DSN wiring",
			status: "INFO",
			detail: fmt.Sprintf("skipped (could not read consent: %v)", err),
		}
	}
	if !asked {
		return dsnWiringNotConfiguredResult()
	}
	if !enabled {
		// Operator deliberately opted out. No DSN required, no hint —
		// surfacing one here would second-guess their consent decision.
		return checkResult{
			name:   "sentry DSN wiring",
			status: "INFO",
			detail: "telemetry disabled by operator (DSN not required)",
		}
	}
	if dsn == "" {
		return checkResult{
			name:   "sentry DSN wiring",
			status: "WARN",
			detail: "telemetry enabled but no Sentry DSN compiled in or set — crashes will not be reported",
			hint:   dsnWiringHint,
		}
	}
	return checkResult{
		name:   "sentry DSN wiring",
		status: "PASS",
		detail: fmt.Sprintf("DSN resolved (%s)", dsnEndpointHost(dsn)),
	}
}

// runCheckDsnReachability does a best-effort TCP probe to the configured
// Sentry-style DSN host:443. Skipped (no row in output) when telemetry is
// disabled or no DSN is configured — there's no useful signal to emit and
// adding a noisy "skipped" line every run trains operators to ignore the
// section.
//
// Result is intentionally never FAIL: an unreachable Sentry endpoint is a
// soft problem (events buffer or drop locally) that should not gate
// `crewship doctor` for the rest of the system.
//
// Read-only open. With no database there is nothing to probe and nothing to
// create: consent cannot have been granted, so telemetry is off by definition
// and the row is skipped exactly as it would be for a recorded opt-out.
func runCheckDsnReachability(ctx context.Context) checkResult {
	db, err := openLocalDBReadOnly(ctx)
	if errors.Is(err, errNoLocalDB) {
		return checkResult{
			name:   "telemetry endpoint",
			status: "INFO",
			detail: "skipped (telemetry not yet configured)",
		}
	}
	if err != nil {
		return checkResult{
			name:   "telemetry endpoint",
			status: "INFO",
			detail: "skipped (local DB unavailable)",
		}
	}
	defer db.Close()
	return checkDsnReachability(ctx, db, crashreport.ResolveDSN())
}

// dialTCP is the indirection through which checkDsnReachability opens its
// probe connection. Production always dials the real network; tests
// substitute a stub (saving/restoring the var) so the WARN/PASS branches
// are deterministic — independent of the host's DNS resolver (a wildcard
// search domain can make every hostname "resolve") and of whatever
// happens to be listening on the network.
var dialTCP = func(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return dialer.DialContext(ctx, network, address)
}

func checkDsnReachability(ctx context.Context, db *sql.DB, dsn string) checkResult {
	enabled, asked, _, err := crashreport.Status(ctx, db)
	if err != nil || !asked || !enabled {
		return checkResult{
			name:   "telemetry endpoint",
			status: "INFO",
			detail: "skipped (telemetry off)",
		}
	}
	if dsn == "" {
		return checkResult{
			name:   "telemetry endpoint",
			status: "INFO",
			detail: "skipped (no DSN configured)",
		}
	}
	host := dsnEndpointHost(dsn)
	if host == "" || host == "unknown" {
		return checkResult{
			name:   "telemetry endpoint",
			status: "WARN",
			detail: "could not parse DSN host",
			hint:   "verify CREWSHIP_SENTRY_DSN follows https://<key>@<host>/<project>",
		}
	}
	target := host + ":443"
	conn, err := dialTCP(ctx, "tcp", target)
	if err != nil {
		return checkResult{
			name:   "telemetry endpoint",
			status: "WARN",
			detail: fmt.Sprintf("dial %s: %v", target, err),
			hint:   "Sentry being unreachable will silently drop crash events; check egress firewall",
		}
	}
	_ = conn.Close()
	return checkResult{
		name:   "telemetry endpoint",
		status: "PASS",
		detail: "TCP " + target + " ok",
	}
}

// runCheckDataDirPerms surfaces drift in the strict permissions
// internal/database.Open applies on every boot: 0700 on the directory and
// 0600 on the .db file. TestOpenChmodsDBFile asserts the *initial* set;
// this check catches the operator footgun where a backup restore, a chmod
// fat-finger, or an rsync without --perms re-loosens the file underneath
// a running install.
//
// Posix-only semantics: we skip the perm bits entirely on Windows where
// the SQLite file inherits ACLs we can't usefully assert on with os.FileMode.
func runCheckDataDirPerms() checkResult {
	// Path-only resolve, or the "data dir does not exist (skipped)" branch in
	// checkDataDirPerms could never fire and doctor would be reporting the
	// permissions of a directory it had just created itself.
	dataDir, err := database.ResolveDefaultDataDir()
	if err != nil {
		return checkResult{name: "data dir perms", status: "FAIL", detail: err.Error()}
	}
	return checkDataDirPerms(dataDir.Root, dataDir.DatabasePath())
}

func checkDataDirPerms(root, dbPath string) checkResult {
	if runtime.GOOS == "windows" {
		return checkResult{
			name:   "data dir perms",
			status: "INFO",
			detail: "skipped (POSIX perm bits don't apply on Windows)",
		}
	}
	dirInfo, err := os.Stat(root)
	if os.IsNotExist(err) {
		return checkResult{
			name:   "data dir perms",
			status: "WARN",
			detail: "data dir does not exist (skipped)",
		}
	}
	if err != nil {
		return checkResult{name: "data dir perms", status: "FAIL", detail: err.Error()}
	}
	dirMode := dirInfo.Mode().Perm()
	if dirMode != 0o700 {
		return checkResult{
			name:   "data dir perms",
			status: "WARN",
			detail: fmt.Sprintf("%s mode = %#o (want 0700)", root, dirMode),
			hint:   "chmod 0700 " + root,
		}
	}
	fileInfo, err := os.Stat(dbPath)
	if os.IsNotExist(err) {
		// Directory is correct but the DB hasn't been created yet — the
		// next crewshipd boot will chmod it. PASS on the dir alone.
		return checkResult{
			name:   "data dir perms",
			status: "PASS",
			detail: fmt.Sprintf("%s 0700 (db file not yet created)", root),
		}
	}
	if err != nil {
		return checkResult{name: "data dir perms", status: "FAIL", detail: err.Error()}
	}
	fileMode := fileInfo.Mode().Perm()
	if fileMode != 0o600 {
		return checkResult{
			name:   "data dir perms",
			status: "WARN",
			detail: fmt.Sprintf("%s mode = %#o (want 0600)", dbPath, fileMode),
			hint:   "chmod 0600 " + dbPath,
		}
	}
	return checkResult{
		name:   "data dir perms",
		status: "PASS",
		detail: fmt.Sprintf("dir 0700, db file 0600 (%s)", root),
	}
}

// runCheckUpdateAvailable hits the GitHub Releases API (cached on disk for
// 24h by internal/update). The version-check semantics:
//
//   - version == "dev"               → skipped silently (developer build)
//   - network failure                → INFO, not WARN — being offline isn't a
//     health signal
//   - newer release exists           → WARN with "vX available, you're on vY"
//   - equal or newer-than-latest     → PASS
//
// Network calls in doctor are bounded by the 10s probe timeout from
// run(); internal/update further caps at 5s for the HTTP request.
func runCheckUpdateAvailable(ctx context.Context) checkResult {
	return checkUpdateAvailable(ctx, version, update.Check)
}

// checkFunc is the indirection that lets tests stub update.Check without
// invoking the real GitHub Releases API.
type checkFunc func(ctx context.Context, currentVersion string) (*update.Result, error)

func checkUpdateAvailable(ctx context.Context, currentVersion string, fn checkFunc) checkResult {
	if currentVersion == "" || currentVersion == "dev" {
		return checkResult{
			name:   "update check",
			status: "INFO",
			detail: "skipped (development build)",
		}
	}
	result, err := fn(ctx, currentVersion)
	if err != nil {
		// Network/parse failure is not a health signal — version checks
		// have no operational consequence when they fail.
		return checkResult{
			name:   "update check",
			status: "INFO",
			detail: fmt.Sprintf("could not check for updates: %v", err),
		}
	}
	if result == nil {
		// update.Check returns (nil, nil) when the binary is "dev" or
		// CREWSHIP_SKIP_UPDATE_CHECK is set. Mirror as a skipped INFO.
		return checkResult{
			name:   "update check",
			status: "INFO",
			detail: "skipped",
		}
	}
	if result.Newer {
		return checkResult{
			name:   "update check",
			status: "WARN",
			detail: fmt.Sprintf("%s available, you're on %s", result.Latest, result.Current),
			hint:   "brew upgrade crewship  OR  docker pull ghcr.io/crewship-ai/crewship:latest",
		}
	}
	return checkResult{
		name:   "update check",
		status: "PASS",
		detail: fmt.Sprintf("%s is current", result.Current),
	}
}

func init() {
	doctorCmd.Flags().Bool("fix", false, "Attempt safe auto-repairs (e.g. create missing data directory)")
	doctorCmd.Flags().Bool("json", false, "Deprecated alias for --format json")
}

// doctorCheckJSON is the per-check shape in the --json payload.
// Mirrors checkResult but with JSON tags so the field names land in
// snake_case (idiomatic for the CLI's JSON outputs everywhere else).
// hint is omitempty so consumers can branch on its presence rather
// than its emptiness.
type doctorCheckJSON struct {
	Name   string `json:"name" yaml:"name"`
	Status string `json:"status" yaml:"status"`
	Detail string `json:"detail" yaml:"detail"`
	Hint   string `json:"hint,omitempty" yaml:"hint,omitempty"`
}

// doctorJSON is the top-level --json output shape. failed + warned
// are the canonical CI gate inputs; the per-check array is for
// callers that need richer filtering.
type doctorJSON struct {
	Checks  []doctorCheckJSON `json:"checks" yaml:"checks"`
	Failed  int               `json:"failed" yaml:"failed"`
	Warned  int               `json:"warned" yaml:"warned"`
	Version string            `json:"version" yaml:"version"`
	OS      string            `json:"os" yaml:"os"`
	Arch    string            `json:"arch" yaml:"arch"`
}

// emitDoctorJSON marshals the doctor result into the documented
// --json shape and writes it to out. Pulled out as a helper so a
// future test can drive it with hand-built results without standing
// up the full check battery (which touches Docker, the data dir,
// the network, and the DB).
//
// Returns the encode error so the cobra RunE handler can surface a
// non-zero exit if stdout is closed mid-write (CI piping into a
// killed reader) or json.Marshal balks on a non-marshalable field.
// Silent failure here would let automation receive empty/truncated
// JSON, miss the missing top-level fields, and miscount failures.
func emitDoctorJSON(out io.Writer, results []checkResult, failed, warned int) error {
	checks := make([]doctorCheckJSON, 0, len(results))
	for _, r := range results {
		checks = append(checks, doctorCheckJSON{
			Name:   r.name,
			Status: r.status,
			Detail: r.detail,
			Hint:   r.hint,
		})
	}
	payload := doctorJSON{
		Checks:  checks,
		Failed:  failed,
		Warned:  warned,
		Version: version,
		OS:      runtime.GOOS,
		Arch:    runtime.GOARCH,
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		return fmt.Errorf("emit doctor JSON: %w", err)
	}
	return nil
}
