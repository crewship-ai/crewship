package skills

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// ImportRequest specifies a skill to import — either from a URL or pasted content.
// Exactly one of URL or Content must be non-empty. AllowUnsafeLicense bypasses
// the SPDX allowlist gate (same semantics as BulkImport's flag).
type ImportRequest struct {
	URL                string
	Content            string
	AllowUnsafeLicense bool
	// SourceType overrides the skills.source origin marker on INSERT. Empty
	// keeps the default (CUSTOM). The proposed-approve path sets GENERATED so
	// agent-authored / memory-promoted skills are distinguishable in the UI.
	SourceType string
}

// ImportResult is returned by a successful Import call.
type ImportResult struct {
	SkillID string `json:"skill_id"`
	Name    string `json:"name"`
	Slug    string `json:"slug"`
	Created bool   `json:"created"`
}

// Importer fetches, parses, and upserts skills into the database.
type Importer struct {
	db        *sql.DB
	logger    *slog.Logger
	client    *http.Client
	gitPolicy GitImportPolicy
	// SkipURLValidation disables SSRF checks (testing only).
	SkipURLValidation bool
	// MayRewrite is asked before an import replaces the text of a skill that
	// exists, in the transaction that writes it: the text is what the agents
	// holding the skill are told. An error stops the import. Without it nothing
	// is replaced; work of the system itself that nobody asked for sets
	// TrustedRewrite.
	MayRewrite func(ctx context.Context, tx *sql.Tx, skillID string) error
}

// TrustedRewrite lets an import replace any skill of its workspace. It is for
// work of the system itself, never for one a person or an agent started.
func TrustedRewrite(context.Context, *sql.Tx, string) error { return nil }

var errRewriteUnchecked = errors.New("this import may not replace an existing skill")

// rewriteAttempts is how often a replacement starts over when another writer
// holds the database.
const rewriteAttempts = 3

func isBusy(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "SQLITE_BUSY") || strings.Contains(err.Error(), "database is locked"))
}

// NewImporter creates an Importer with a 30-second HTTP timeout.
//
// SSRF defense is layered:
//   - ValidateImportURL is the cheap string-level reject (HTTPS-only, no
//     literal localhost / private IP) and runs before any DNS lookup.
//   - The Transport's DialContext goes a layer deeper: it inspects the
//     resolved IP at connect time and refuses private/loopback/link-local
//     ranges. This catches DNS aliases (localtest.me → 127.0.0.1),
//     split-horizon DNS, and DNS rebinding — none of which the URL string
//     alone can see.
//   - CheckRedirect re-runs ValidateImportURL on every 3xx so an attacker
//     can't bounce off a permissive host into an internal one.
//
// The dialer is rebuilt lazily on first use so tests that flip
// SkipURLValidation after construction (the convention in skills_test.go)
// get an unrestricted client. Production code never flips the flag.
func NewImporter(db *sql.DB, logger *slog.Logger) *Importer {
	imp := &Importer{
		db:     db,
		logger: logger,
	}
	imp.rebuildClient()
	return imp
}

// SetSkipURLValidation flips the test-only flag and rebuilds the http
// client so the dial-time SSRF guard is also disabled. Production code
// must never call this.
//
// NOTE: as of the CodeQL go/request-forgery hardening, fetchURL
// validates the URL string unconditionally — SkipURLValidation only
// affects the Import() entry, NormalizeSkillURL, and the dial-time
// guard. Tests targeting loopback should use SetHTTPClientForTesting
// with a rewriteRoundTripper so the production fetchURL path sees a
// validation-passing URL.
func (imp *Importer) SetSkipURLValidation(v bool) {
	imp.SkipURLValidation = v
	imp.rebuildClient()
}

// SetHTTPClientForTesting installs a test http.Client (typically with a
// custom RoundTripper that rewrites loopback URLs) so the production
// fetchURL path can drive against httptest servers without disabling
// the inline httpsafe-equivalent ValidateImportURL guard. Production
// code must not call this.
func (imp *Importer) SetHTTPClientForTesting(c *http.Client) {
	imp.client = c
}

// rebuildClient constructs the http.Client with or without the SSRF
// dial-time guard depending on SkipURLValidation. Called from NewImporter
// and again from any code path that flips the flag.
func (imp *Importer) rebuildClient() {
	transport := &http.Transport{
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
	}
	if !imp.SkipURLValidation {
		transport.DialContext = safeDialContext()
	}
	imp.client = &http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if imp.SkipURLValidation {
				return nil
			}
			return ValidateImportURL(req.Context(), req.URL.String())
		},
	}
}

// Import imports a skill from the given request and upserts it into the database
// as a skill owned by workspaceID. It creates the skill or updates the one this
// workspace already owns under the same slug; a slug that is bundled or owned
// by anyone else is refused (see scope.go). userID is unused.
//
// Both the single-skill paths (URL and pasted content) run through the
// same prompt-injection scanner + SPDX detection that BulkImport uses.
// Earlier this branch had a "lite" upsert that skipped both gates; that
// regression let single-file imports land with scan_status=UNSCANNED
// even on bodies the bulk path would have flagged. The single-skill API
// keeps the SPDX gate optional via AllowUnsafeLicense — the UI surfaces
// the same checkbox as the bulk-repo tab.
func (imp *Importer) Import(ctx context.Context, workspaceID, _ string, req ImportRequest) (*ImportResult, error) {
	var content string
	source := ""

	switch {
	case req.URL != "" && req.Content != "":
		return nil, fmt.Errorf("provide either url or content, not both")
	case req.Content != "":
		content = req.Content
	case req.URL != "":
		if !imp.SkipURLValidation {
			if err := ValidateImportURL(ctx, req.URL); err != nil {
				return nil, fmt.Errorf("validate import URL: %w", err)
			}
		}
		normalised, err := NormalizeSkillURL(req.URL)
		if err != nil {
			return nil, fmt.Errorf("normalize skill URL: %w", err)
		}
		fetched, err := imp.fetchURL(ctx, normalised)
		if err != nil {
			return nil, err
		}
		content = fetched
		source = normalised
	default:
		return nil, fmt.Errorf("either url or content is required")
	}

	parsed, err := ParseSKILLMD(content)
	if err != nil {
		return nil, fmt.Errorf("parse skill: %w", err)
	}

	spdx := DetectSPDX(parsed.Meta.License)
	if !req.AllowUnsafeLicense && parsed.Meta.License != "" && !LicenseAllowed(spdx) {
		return nil, &LicenseError{Detected: spdx, Raw: parsed.Meta.License}
	}

	scan := ScanContent(parsed.Content)
	vendor := parsed.Meta.Vendor
	if vendor == "" {
		vendor = "community"
	}

	return imp.upsertEnriched(ctx, workspaceID, parsed, vendor, spdx, scan, source, req.SourceType)
}

func (imp *Importer) fetchURL(ctx context.Context, rawURL string) (string, error) {
	// Re-validate at the network boundary. Import() already calls
	// ValidateImportURL upstream, but fetchURL is also reachable from
	// upsertEnriched + future code paths; the redundant check makes
	// the safety property local to this function rather than a
	// property of the caller chain. CodeQL's go/request-forgery rule
	// reads it the same way — without this it cannot prove the URL
	// is safe.
	//
	// Unconditional (no SkipURLValidation short-circuit): CodeQL's
	// taint analysis flags the call as a sink unless the sanitiser is
	// reachable on every path. Tests that need to drive against a
	// loopback fake should set imp.SetSkipURLValidation(true) AND
	// supply a custom http.Client.Transport that rewrites the URL —
	// see oauth_test.go's rewriteRoundTripper for the pattern.
	if err := ValidateImportURL(ctx, rawURL); err != nil {
		return "", fmt.Errorf("validate fetch URL: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}

	resp, err := imp.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("fetch url: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch url %q: status %d", rawURL, resp.StatusCode)
	}

	const limit = int64(512 * 1024)
	lr := &io.LimitedReader{R: resp.Body, N: limit + 1}
	body, err := io.ReadAll(lr)
	if err != nil {
		return "", fmt.Errorf("read response body: %w", err)
	}
	if int64(len(body)) > limit {
		return "", fmt.Errorf("response body exceeds 512 KB limit")
	}
	return string(body), nil
}

// upsertEnriched is the v65-aware writer used by both single-skill and
// bulk-repo import paths. It populates vendor / spdx_license /
// scan_status / description_quality alongside the core columns. The
// pre-v65 "lite" upsert that wrote those as NULL was removed when the
// scanner gate was wired into the single path — every import now lands
// with a real scan result.
//
// Identity is still by slug — composite (vendor, slug) lookup is
// future work once we have multi-source imports producing collisions.
// For now bulk imports under different vendors are upserted by slug,
// which means the LAST import wins on a conflict. The CLI surfaces
// this via the "updated" flag in ImportResult so users can spot
// shadowed skills.
func (imp *Importer) upsertEnriched(
	ctx context.Context,
	workspaceID string,
	parsed *ParsedSkill,
	vendor string,
	spdx string,
	scan ScanResult,
	homepage string,
	sourceType string,
) (*ImportResult, error) {
	// sourceType is the origin marker for the skills.source column (CUSTOM |
	// GENERATED | ...). Empty defaults to CUSTOM so plain user imports are
	// unchanged; the proposed-approve path passes GENERATED so agent-authored
	// and memory-promoted skills are distinguishable in the catalog (and show
	// in the "Generated" tab). Only applied on INSERT — re-importing an
	// existing skill preserves its original source.
	if sourceType == "" {
		sourceType = "CUSTOM"
	}
	if workspaceID == "" {
		return nil, fmt.Errorf("import skill: a workspace is required")
	}
	// Row values come from deriveImportFields, the same function `crewship
	// apply` uses to plan an unchanged skill as unchanged (#5334).
	fields, err := deriveImportFields(parsed, vendor, spdx, scan)
	if err != nil {
		return nil, err
	}
	slug := fields.Slug
	displayName := fields.DisplayName
	version := fields.Version
	category := fields.Category
	credReqJSON := fields.CredentialRequirements
	tagsJSON := fields.Tags
	scanStatus := fields.ScanStatus
	descQuality := fields.DescriptionQuality
	now := time.Now().UTC().Format(time.RFC3339)

	var existingID, existingSource string
	var existingWorkspace sql.NullString
	err = imp.db.QueryRowContext(ctx,
		"SELECT id, source, workspace_id FROM skills WHERE slug = ?", slug).Scan(&existingID, &existingSource, &existingWorkspace)

	// BUNDLED skills are the curated set we ship in the binary
	// (anthropic/* under Apache-2.0). Letting an arbitrary import
	// silently overwrite their content is a supply-chain footgun:
	// the slug stays "official" in the UI but the body is whatever
	// a user pasted. Block the upsert and tell the caller the
	// concrete remediation — pick a different slug, or `crewship
	// skill delete` first if they really meant to replace it.
	if err == nil && existingSource == "BUNDLED" {
		return nil, fmt.Errorf( //nolint:staticcheck // ST1005: user-facing API error rendered verbatim to the operator
			"skill %q is BUNDLED (curated, ships with the binary); "+
				"refusing to overwrite. Pick a different slug, or delete the bundled "+
				"row first if this is intentional.", slug)
	}
	// A workspace may not claim a name a bundled skill needs, even before the
	// catalogue seeds it: seeding would then fail for every workspace.
	if ReservedName(slug, vendor) || ReservedName(slug, fields.Vendor) || ReservedName(displayName, "") {
		return nil, &OwnedElsewhereError{Slug: slug}
	}
	// Slugs are unique across the instance, but a skill belongs to one
	// workspace: an import never rewrites a skill this workspace does not own.
	if err == nil && existingWorkspace.String != workspaceID {
		return nil, &OwnedElsewhereError{Slug: slug}
	}

	if errors.Is(err, sql.ErrNoRows) {
		newID := generateSkillID()
		_, insertErr := imp.db.ExecContext(ctx, `
			INSERT INTO skills (
				id, name, slug, display_name, description, version, author,
				category, source, icon, credential_requirements, tags, content,
				vendor, homepage, spdx_license, runtime, maturity, scan_status,
				description_quality, license,
				created_at, updated_at, workspace_id
			) VALUES (
				?, ?, ?, ?, ?, ?, ?,
				?, ?, ?, ?, ?, ?,
				?, ?, ?, 'INSTRUCTIONS', 'COMMUNITY', ?,
				?, ?,
				?, ?, ?
			)`,
			// name MUST match displayName for both INSERT and UPDATE
			// branches — the bare upsert at line 182 uses displayName,
			// and the GENERATED-source insert in skills_generate.go
			// also wants displayName. Setting name=slug here (as the
			// pre-fix code did) caused the column to silently diverge
			// between create and edit flows.
			newID, displayName, slug, displayName,
			nullableStr(fields.Description), version, nullableStr(fields.Author),
			category, sourceType, nullableStr(fields.Icon),
			credReqJSON, tagsJSON, fields.Content,
			nullableStr(fields.Vendor), nullableStr(homepage), nullableStr(fields.SPDXLicense), scanStatus,
			nullableStr(descQuality), nullableStr(fields.License),
			now, now, workspaceID,
		)
		if insertErr != nil {
			if IsNameConflict(insertErr) {
				return nil, &OwnedElsewhereError{Slug: slug}
			}
			return nil, fmt.Errorf("insert skill: %w", insertErr)
		}
		return &ImportResult{
			SkillID: newID,
			Name:    displayName,
			Slug:    slug,
			Created: true,
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("check skill existence: %w", err)
	}

	// A locked skill is never rewritten by an import (#5045). The WHERE guard
	// below closes the window between this read and the write.
	if lockErr := CheckUnlocked(ctx, imp.db, slug); lockErr != nil {
		return nil, lockErr
	}

	args := []any{
		displayName, displayName,
		nullableStr(fields.Description), version, nullableStr(fields.Author),
		category, nullableStr(fields.Icon),
		credReqJSON, tagsJSON, fields.Content,
		nullableStr(fields.Vendor), nullableStr(homepage), nullableStr(fields.SPDXLicense), scanStatus,
		nullableStr(descQuality), nullableStr(fields.License),
		now, existingID, workspaceID,
	}
	// Each attempt is a transaction of its own and asks for the right again.
	for attempt := 1; ; attempt++ {
		err = imp.rewrite(ctx, existingID, slug, args)
		if !isBusy(err) || attempt == rewriteAttempts || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	return &ImportResult{
		SkillID: existingID,
		Name:    displayName,
		Slug:    slug,
		Created: false,
	}, nil
}

// rewrite replaces the text of one skill in the transaction that asked whether
// it may.
func (imp *Importer) rewrite(ctx context.Context, skillID, slug string, args []any) error {
	if imp.MayRewrite == nil {
		return errRewriteUnchecked
	}
	tx, err := imp.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin skill update: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	if err := imp.MayRewrite(ctx, tx, skillID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE skills SET
			name = ?, display_name = ?, description = ?, version = ?, author = ?,
			category = ?, icon = ?,
			credential_requirements = ?, tags = ?, content = ?,
			vendor = COALESCE(?, vendor),
			homepage = COALESCE(?, homepage),
			spdx_license = COALESCE(?, spdx_license),
			scan_status = ?,
			description_quality = ?,
			license = COALESCE(?, license),
			updated_at = ?
		WHERE id = ? AND workspace_id = ? AND locked = 0`, args...)
	if err != nil {
		if IsNameConflict(err) {
			return &OwnedElsewhereError{Slug: slug}
		}
		return fmt.Errorf("update skill: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return &LockedError{Slug: slug}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit skill update: %w", err)
	}
	return nil
}

// nullableStr returns nil for an empty string, enabling NULL storage in SQLite.
func nullableStr(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// generateSkillID produces a short random hex ID with a "sk_" prefix.
// crypto/rand failure is exceptional on any production system (means
// /dev/urandom isn't available or the entropy pool is broken). The
// previous fallback wrote two nearly-identical UnixNano timestamps into
// the bytes, producing highly predictable IDs and easy collisions on
// rapid imports — strictly worse than failing loudly. Panic instead so
// callers learn about the underlying problem rather than later
// debugging duplicate "sk_" rows.
func generateSkillID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic("skills: crypto/rand unavailable: " + err.Error())
	}
	return "sk_" + hex.EncodeToString(b)
}

// NewImporterWithGitPolicy snapshots administrator-owned boot policy. Request
// bodies cannot change the private-host allowlist.
func NewImporterWithGitPolicy(db *sql.DB, logger *slog.Logger, policy GitImportPolicy) (*Importer, error) {
	if err := ValidateGitImportPolicy(policy); err != nil {
		return nil, err
	}
	imp := NewImporter(db, logger)
	imp.gitPolicy = GitImportPolicy{PrivateHosts: append([]string(nil), policy.PrivateHosts...)}
	return imp, nil
}
