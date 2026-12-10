package api

// Revocation → running-container reconciliation (#814).
//
// Non-LLM credentials (DB passwords, GH_TOKEN, SSH keys, certs) are
// materialized as files under /secrets/{agent-slug}/ at agent-run boot
// (internal/orchestrator/exec_sidecar.go buildCredFileScript), owned by the
// agent UID (1001) in a 0700 dir. They are never re-reconciled, so a revoked
// file stays readable to the agent for the container's whole lifetime.
//
// The sidecar (UID 1002) cannot remove them — the dir is 0700/1001. So the
// removal runs SERVER-SIDE: on revoke we `docker exec` into the crew's
// running container AS UID 1001 (the only principal that can unlink inside
// that dir) and `rm -f` the secret file(s). This mirrors the exec-as-1001
// path the keeper already uses (internal/api/keeper_execute.go).
//
// Best-effort by design: a stopped/absent container or a failed exec is
// logged, never fatal — the credential is already revoked in the DB (its
// deleted_at is set), so it will not be re-materialized on the next boot;
// this pass only closes the window for containers running at revoke time.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/codexauth"
	"github.com/crewship-ai/crewship/internal/credhostgate"
	"github.com/crewship-ai/crewship/internal/credname"
	"github.com/crewship-ai/crewship/internal/geminiauth"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// Defensive validator — an agent slug comes from our own DB (validated at
// creation), but the value lands in a shell `rm` command, so re-check the
// charset and single-quote the paths regardless.
//
// The env-var half of this pair used to be `^[A-Za-z_][A-Za-z0-9_]*$` — mixed
// case legal, unlike the writer it is supposed to mirror (#1657). It is now
// credname, and the difference is not cosmetic: this file removes files that
// buildCredFileScript WROTE, so it has to spell the name the way delivery did.
// A revoke that looks for /secrets/<agent>/gh_token while delivery wrote
// /secrets/<agent>/GH_TOKEN removes nothing on a case-sensitive filesystem and,
// being a best-effort `rm -f`, reports success — the operator believes a live
// container no longer holds a secret it is still reading.
var credSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// credSecretPaths returns the absolute in-container paths a file-mounted
// credential occupies, mirroring buildCredFileScript's per-type layout
// (internal/orchestrator/exec_sidecar.go). API_KEY / AI_CLI_TOKEN / OAUTH2 and
// unknown types return nil — those never touch disk (sidecar-injected).
//
// fieldKeys are the credential's multi-part field keys (PRD §2.2). Each becomes
// one more flat file, named by deliveredFieldEnvVar — the SAME function the
// delivery path used to write it, because a revoke that spells the name its own
// way removes nothing and, being a best-effort `rm -f`, reports success anyway.
// Without this a revoked AWS credential would leave its secret access key on
// disk in a live container while the vault showed it gone.
//
// A key whose derived name fails the charset check is skipped rather than
// interpolated: delivery refused to write that file for the same reason, so
// there is nothing to remove, and the one outcome that matters is that it never
// reaches the shell.
func credSecretPaths(agentSlug, envVar, credType, provider, mode string, fieldKeys []string) []string {
	// A Codex login (#2428) is the one credential written OUTSIDE /secrets:
	// Codex reads it only from $CODEX_HOME, which is the agent's HOME. The
	// file carries no parts — it is rendered from the credential as a whole
	// (codexauth.Render) — so the field loop below has nothing to add. Both
	// shapes of the login (the legacy blob and the PROVIDER_LOGIN in
	// subscription mode) write that one file; a login in api_key mode and
	// an Anthropic login never touch disk.
	if codexauth.IsLogin(credType, provider) || isCodexProviderLogin(credType, provider, mode) {
		return agentHomeCredPaths(agentSlug, codexauth.FileRel)
	}
	// A Gemini login is the same shape one directory over: rendered whole
	// into ~/.gemini/oauth_creds.json by the orchestrator's AuthDelivery.
	if geminiauth.IsLogin(credType, provider) || (credType == providerlogin.Type && strings.EqualFold(provider, "GOOGLE") && mode == providerlogin.ModeSubscription) {
		return agentHomeCredPaths(agentSlug, geminiauth.FileRel)
	}
	if credType == providerlogin.Type {
		return nil
	}
	// Both layouts. Runs get their own directory under the agent's, but a
	// container that started before that change still has the flat one, and a
	// revoke has to reach the credential wherever it actually is.
	dirs := []string{"/secrets/" + agentSlug, "/secrets/" + agentSlug + "/*"}
	var paths []string
	switch credType {
	case "SSH_KEY":
		paths = eachDir(dirs, "/ssh/"+envVar)
	case "CERTIFICATE":
		paths = eachDir(dirs, "/certs/"+envVar+".pem")
	case "USERPASS":
		paths = append(eachDir(dirs, "/"+envVar+"_USERNAME"), eachDir(dirs, "/"+envVar+"_PASSWORD")...)
	case "CLI_TOKEN", "SECRET", "GENERIC_SECRET":
		paths = eachDir(dirs, "/"+envVar)
	default:
		// The credential itself never touches disk, so neither do its parts —
		// buildCredFileScript skips the whole credential before reaching them.
		return nil
	}
	for _, key := range fieldKeys {
		name := deliveredFieldEnvVar(envVar, key)
		if !credname.Valid(name) {
			continue
		}
		paths = append(paths, eachDir(dirs, "/"+name)...)
	}
	return paths
}

// eachDir joins suffix onto every directory form.
func eachDir(dirs []string, suffix string) []string {
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		out = append(out, d+suffix)
	}
	return out
}

// agentHomeCredPaths returns the login file's path under both HOME layouts:
// the per-run home each run now gets, and the shared one a container started
// before that change still has.
func agentHomeCredPaths(agentSlug, fileRel string) []string {
	return []string{
		"/crew/runs/" + agentSlug + "/*/" + fileRel,
		"/crew/agents/" + agentSlug + "/" + fileRel,
	}
}

// isCodexProviderLogin reports whether a PROVIDER_LOGIN row is a ChatGPT
// subscription — the one login shape that lives on disk in a container. The
// orchestrator makes the same call from the delivered parts
// (credentialOAuthKind); here the mode comes from the row's fields.
func isCodexProviderLogin(credType, provider, mode string) bool {
	return credType == providerlogin.Type &&
		providerlogin.Canonical(provider) == codexauth.ProviderID &&
		mode == providerlogin.ModeSubscription
}

// buildCredRemoveScript emits the `sh -c` body that removes a credential's
// file(s) from a running container. Paths are single-quoted (the segments are
// validated safe by the caller). Returns "" when the type has no on-disk form.
//
// The .env hint-map (envvar → path) is intentionally left alone: the agent
// reads secrets by path and .env is advisory, so a now-dangling entry is inert
// (the file it points at is gone) and rewriting a 0400 file adds shell/portability
// risk for no security gain. It clears on the next container boot.
func buildCredRemoveScript(agentSlug, envVar, credType, provider, mode string, fieldKeys []string) string {
	return credRemoveScript(credSecretPaths(agentSlug, envVar, credType, provider, mode, fieldKeys), sql.NullInt64{})
}

// credRemoveScript removes paths and fails if any removal failed. A run writes
// its /secrets files when it starts, so one written credRunStartMargin after
// undeliveredSince holds another credential and stays; an older one, or one
// whose time cannot be read, is removed. Login files in a HOME are rewritten by
// their CLI, so their time proves nothing and they are always removed.
func credRemoveScript(paths []string, undeliveredSince sql.NullInt64) string {
	if len(paths) == 0 {
		return ""
	}
	quoted := make([]string, len(paths))
	guard := undeliveredSince.Valid
	for i, p := range paths {
		quoted[i] = quoteWithGlob(p)
		guard = guard && strings.HasPrefix(p, "/secrets/")
	}
	list := strings.Join(quoted, " ")
	if !guard {
		return "rm -f " + list
	}
	return fmt.Sprintf(`(rc=0; for f in %s; do [ "$(stat -c %%Y "$f" 2>/dev/null)" -gt %d ] 2>/dev/null || rm -f "$f" || rc=1; done; exit $rc)`,
		list, undeliveredSince.Int64+int64(credRunStartMargin/time.Second))
}

// credRunStartMargin covers a run that read its credentials just before the
// change and wrote the files after it.
const credRunStartMargin = 2 * time.Minute

// joinCredRemovals runs every removal and fails if any of them did.
func joinCredRemovals(lines []string) string {
	return "rc=0\n" + strings.Join(lines, " || rc=1\n") + " || rc=1\nexit $rc"
}

// quoteWithGlob single-quotes a path while leaving any `*` outside the quotes,
// so the shell expands it: `/secrets/writer/*/GH_TOKEN` becomes
// `'/secrets/writer/'*'/GH_TOKEN'`.
//
// The glob is load-bearing rather than convenient. Runs no longer share a
// secrets directory or a HOME — each has its own, named by its run id — so a
// revoke that names one fixed path removes a file from one run and leaves the
// same credential sitting in every other live run's directory. There is no list
// of live run ids here to substitute, and asking for one would be a round trip
// per agent to remove a file that may not exist.
//
// Every attacker-influenced component stays inside the quotes. The only
// unquoted character is the `*` this function put there, and the segments
// around it come from credname-validated names. A glob that matches nothing
// leaves rm the literal pattern, which `-f` swallows silently — the same
// outcome as a path that was already gone.
func quoteWithGlob(p string) string {
	parts := strings.Split(p, "*")
	var b strings.Builder
	for i, part := range parts {
		if i > 0 {
			b.WriteString("*")
		}
		if part == "" {
			continue
		}
		b.WriteString("'")
		b.WriteString(part)
		b.WriteString("'")
	}
	return b.String()
}

// reconcileRevokedCredentialFiles removes a revoked credential's files from
// every running container that has them: a sidecar-observed REVOKED must remove
// files just like an operator delete. It needs the credential's links to be in
// place; the DELETE handler, which erases them, lists the files first instead.
// workspaceID may be empty (the internal caller doesn't always send it); it is
// then resolved from the credential row.
func reconcileRevokedCredentialFiles(ctx context.Context, db *sql.DB, logger *slog.Logger, ctr provider.ContainerProvider, credentialID, workspaceID string) {
	reconcileCredentialFiles(ctx, db, logger, ctr, credentialID, workspaceID, nil)
}

// reconcileHostBoundCredential applies a changed approved-hosts list to running
// containers (#5045): the credential's /secrets files are removed from every
// crew the credential is no longer deliverable to, and left in place for crews
// whose boundary still satisfies the list. A check that cannot be answered
// removes the file (fail closed). Best-effort, like revocation.
func (h *CredentialHandler) reconcileHostBoundCredential(ctx context.Context, credentialID, workspaceID string) {
	reconcileCredentialFiles(ctx, h.db, h.logger, h.container, credentialID, workspaceID, func(crewID string) bool {
		w, err := credhostgate.WithholdsForCrew(ctx, h.db, crewID, []string{credentialID})
		return err == nil && len(w) == 0
	})
}

// reconcileCredentialFiles is the shared core. keepCrew, when non-nil, names
// crews whose copy must stay (nil removes from every crew, as revocation does).
func reconcileCredentialFiles(ctx context.Context, db *sql.DB, logger *slog.Logger, ctr provider.ContainerProvider, credentialID, workspaceID string, keepCrew func(crewID string) bool) {
	if ctr == nil {
		return
	}
	if workspaceID == "" {
		if err := db.QueryRowContext(ctx,
			`SELECT workspace_id FROM credentials WHERE id = ?`, credentialID).Scan(&workspaceID); err != nil {
			logger.Warn("revoke reconcile: resolve workspace", "credential_id", credentialID, "error", err)
			return
		}
	}
	files, err := listCredentialFiles(ctx, db, credentialID, workspaceID)
	if err != nil {
		// An incomplete removal must be loud: it is the difference between "the
		// secret is gone from the container" and "the operator believes it is".
		// What was listed is still removed; a partial revoke beats none.
		logger.Warn("revoke reconcile: list files — some may survive in running containers",
			"credential_id", credentialID, "error", err)
	}
	removeCredentialFiles(ctx, logger, ctr, files, keepCrew)
}

// credentialFiles is everything needed to remove a credential's files from
// running containers without asking the database again.
type credentialFiles struct {
	credentialID string
	targets      []credentialFileTarget
	fieldKeys    []string
	loginMode    string
}

type credentialFileTarget struct {
	agentSlug, crewID, crewSlug, envVar, credType, provider, adapter string
	// undeliveredSince is the Unix second from which no new run gets this
	// credential in this slot, or NULL: a more specific binding took the slot
	// over, or the credential stopped being ACTIVE (every status change sets
	// updated_at; a later write only moves the time towards removal).
	undeliveredSince sql.NullInt64
}

// listCredentialFiles reads who holds the credential and which files it has.
// Deleting a credential removes its links and its fields, so a delete calls
// this before it writes. On error the result holds what was read until then.
func listCredentialFiles(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, credentialID, workspaceID string) (credentialFiles, error) {
	files := credentialFiles{credentialID: credentialID}

	// Which agents hold this credential, and where. Whether it lives on disk
	// is decided by the credential TYPE (credSecretPaths, mirroring the boot
	// materializer exec_sidecar.go), NOT by agent_credentials.mount_type —
	// that column is vestigial: migration v94 adds it DEFAULT 'env' but no
	// code path ever sets it to 'file', so filtering on it here would match
	// nothing and remove nothing. Non-file types (API_KEY/AI_CLI_TOKEN/OAUTH2)
	// fall out below when credSecretPaths returns no paths. Only live agents
	// in live crews have a running container to reach.
	rows, err := q.QueryContext(ctx, `
		SELECT a.slug, cr.id, cr.slug, ac.env_var_name, c.type, c.provider, a.cli_adapter, NULL,
		  CASE WHEN c.status <> 'ACTIVE' THEN CAST(strftime('%s', c.updated_at) AS INTEGER) END
		FROM agent_credentials ac
		JOIN agents a       ON a.id = ac.agent_id AND a.deleted_at IS NULL
		JOIN credentials c  ON c.id = ac.credential_id
		JOIN crews cr       ON cr.id = a.crew_id AND cr.deleted_at IS NULL
		WHERE ac.credential_id = ? AND c.workspace_id = ?
		UNION
		SELECT a.slug, cr.id, cr.slug, b.slot, c.type, c.provider, a.cli_adapter,
		  (SELECT MIN(CAST(strftime('%s', x.created_at) AS INTEGER)) FROM credential_bindings x
		    WHERE x.workspace_id = b.workspace_id AND x.slot = b.slot AND x.credential_id <> b.credential_id
		      AND ((x.scope = 'AGENT' AND x.agent_id = a.id AND b.scope <> 'AGENT')
		        OR (x.scope = 'CREW' AND x.crew_id = a.crew_id AND b.scope = 'WORKSPACE'))),
		  CASE WHEN c.status <> 'ACTIVE' THEN CAST(strftime('%s', c.updated_at) AS INTEGER) END
		FROM credential_bindings b
		JOIN credentials c ON c.id = b.credential_id
		JOIN agents a ON a.workspace_id = b.workspace_id AND a.deleted_at IS NULL
		  AND ((b.scope = 'AGENT' AND b.agent_id = a.id)
		    OR (b.scope = 'CREW' AND b.crew_id = a.crew_id)
		    OR b.scope = 'WORKSPACE')
		JOIN crews cr ON cr.id = a.crew_id AND cr.deleted_at IS NULL
		WHERE b.credential_id = ? AND c.workspace_id = ?
		UNION
		SELECT a.slug, cr.id, cr.slug, c.name, c.type, c.provider, a.cli_adapter, NULL,
		  CASE WHEN c.status <> 'ACTIVE' THEN CAST(strftime('%s', c.updated_at) AS INTEGER) END
		FROM credential_crews cc
		JOIN credentials c ON c.id = cc.credential_id
		JOIN agents a ON a.crew_id = cc.crew_id AND a.workspace_id = c.workspace_id AND a.deleted_at IS NULL
		JOIN crews cr ON cr.id = a.crew_id AND cr.deleted_at IS NULL
		WHERE cc.credential_id = ? AND c.workspace_id = ?`,
		credentialID, workspaceID, credentialID, workspaceID, credentialID, workspaceID)
	if err != nil {
		return files, fmt.Errorf("query holders: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var t credentialFileTarget
		var inactiveSince sql.NullInt64
		if err := rows.Scan(&t.agentSlug, &t.crewID, &t.crewSlug, &t.envVar, &t.credType, &t.provider, &t.adapter, &t.undeliveredSince, &inactiveSince); err != nil {
			return files, fmt.Errorf("scan holder: %w", err)
		}
		if inactiveSince.Valid && (!t.undeliveredSince.Valid || inactiveSince.Int64 < t.undeliveredSince.Int64) {
			t.undeliveredSince = inactiveSince
		}
		files.targets = append(files.targets, t)
	}
	if err := rows.Err(); err != nil {
		return files, fmt.Errorf("read holders: %w", err)
	}
	rows.Close()

	// The credential's multi-part field keys (PRD §2.2), read once for all
	// targets — they belong to the credential, not to the grant, so the same
	// list applies to every agent holding it. Only the KEYS are read; the
	// values are irrelevant to a delete and there is no reason to pull a
	// secret's ciphertext into this process to build an `rm`.
	//
	// The cleartext value column rides along for ONE key: a provider login's
	// mode part decides whether the login is the Codex file on disk or an
	// env-only key. Secret parts have NULL there by the table's CHECK, so no
	// ciphertext is read.
	fieldRows, err := q.QueryContext(ctx,
		`SELECT key, COALESCE(value, '') FROM credential_fields WHERE credential_id = ? ORDER BY ordinal ASC, key ASC`,
		credentialID)
	if err != nil {
		return files, fmt.Errorf("query field keys: %w", err)
	}
	defer fieldRows.Close()
	for fieldRows.Next() {
		var key, value string
		if err := fieldRows.Scan(&key, &value); err != nil {
			return files, fmt.Errorf("scan field key: %w", err)
		}
		files.fieldKeys = append(files.fieldKeys, key)
		if key == providerlogin.PartMode {
			files.loginMode = value
		}
	}
	if err := fieldRows.Err(); err != nil {
		return files, fmt.Errorf("read field keys: %w", err)
	}
	return files, nil
}

// removeCredentialFiles removes the listed files from every running container
// except those of crews keepCrew names. One exec per container, several at a
// time, so one that hangs does not use up the time of the others.
func removeCredentialFiles(ctx context.Context, logger *slog.Logger, ctr provider.ContainerProvider, files credentialFiles, keepCrew func(crewID string) bool) {
	type crewScript struct {
		crewID, container string
		lines             []string
	}
	var scripts []*crewScript
	byCrew := map[string]*crewScript{}
	for _, t := range files.targets {
		// The stored env_var_name is normalised the SAME way the delivery path
		// normalises it (credential_slot_delivery.go), because the file on disk
		// carries the delivered name, not the stored one. Rows written before
		// #1657 hold whatever the assign endpoint accepted when it checked
		// nothing but non-emptiness; those are exactly the rows whose files
		// would otherwise survive a revoke.
		envVar, ok := credname.Canonical(t.envVar)
		if !credSlugRE.MatchString(t.agentSlug) || !ok {
			logger.Warn("revoke reconcile: skipping unsafe identifiers",
				"agent_slug", t.agentSlug, "env_var", t.envVar)
			continue
		}
		paths := credSecretPaths(t.agentSlug, envVar, t.credType, t.provider, files.loginMode, files.fieldKeys)
		var lines []string
		if script := credRemoveScript(paths, t.undeliveredSince); script != "" {
			lines = append(lines, script)
		}
		if t.adapter == "OPENCODE" {
			// This file is a complete per-run projection of authorized keys.
			// Removing it is conservative when one grant is revoked; the next
			// run reconstructs it from the remaining grants, never stale disk.
			lines = append(lines, credRemoveScript(agentHomeCredPaths(t.agentSlug, orchestrator.OpenCodeAuthFileRel), sql.NullInt64{}))
		}
		if len(lines) == 0 {
			continue // type has no on-disk form
		}
		cs := byCrew[t.crewID]
		if cs == nil {
			cs = &crewScript{crewID: t.crewID, container: ctr.CrewContainerName(t.crewID, t.crewSlug)}
			byCrew[t.crewID] = cs
			scripts = append(scripts, cs)
		}
		cs.lines = append(cs.lines, lines...)
	}

	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, cs := range scripts {
		if keepCrew != nil && keepCrew(cs.crewID) {
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			cctx, cancel := context.WithTimeout(ctx, credRemoveTimeout)
			defer cancel()
			err := execCredRemove(cctx, ctr, cs.container, joinCredRemovals(cs.lines))
			switch {
			case err == nil:
			case cctx.Err() != nil || errors.Is(err, errCredRemoveFailed):
				logger.Warn("revoke reconcile: removal did not finish, the secret may still be readable in this container",
					"credential_id", files.credentialID, "crew_id", cs.crewID, "error", err)
			default:
				// Overwhelmingly "container not running" — expected and benign
				// (nothing to remove; won't re-materialize post-revoke).
				logger.Debug("revoke reconcile: exec skipped (container likely stopped)",
					"credential_id", files.credentialID, "crew_id", cs.crewID, "error", err)
			}
		}()
	}
	wg.Wait()
}

// credRemoveTimeout bounds the removal in one container.
const credRemoveTimeout = 5 * time.Second

var errCredRemoveFailed = errors.New("removal script failed")

// execCredRemove runs script in the container as the agent UID and waits for it.
func execCredRemove(ctx context.Context, ctr provider.ContainerProvider, container, script string) error {
	res, err := ctr.Exec(ctx, provider.ExecConfig{
		ContainerID: container,
		Cmd:         []string{"sh", "-c", script},
		User:        "1001:1001",
	})
	if err != nil || res == nil {
		return err
	}
	if res.Reader != nil {
		// The attached stream does not follow ctx; closing it ends the copy.
		stop := context.AfterFunc(ctx, func() { _ = res.Reader.Close() })
		_, _ = io.Copy(io.Discard, res.Reader)
		if stop() {
			_ = res.Reader.Close()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if running, code, err := ctr.ExecInspect(ctx, res.ExecID); err == nil && !running && code != 0 {
		return fmt.Errorf("%w: exit code %d", errCredRemoveFailed, code)
	}
	return nil
}
