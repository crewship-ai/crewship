package orchestrator

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"path"
	"regexp"
	"strings"

	"github.com/crewship-ai/crewship/internal/provider"
)

// safeSlugRe is the strict allowlist used to gate every slug before we
// build a filesystem path from it. Skills are written to several
// filesystem roots inside a multi-tenant container; an attacker-
// controlled slug containing path separators or "../" would let a
// malicious skill scribble outside its own folder. Match the slugify
// rules from internal/skills/parser.go (lowercase letters, digits,
// hyphen, underscore — kebab-case).
var safeSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

const (
	cursorRules        = ".cursor/rules"
	cursorSkillIndex   = ".cursor/.crewship-skill-rules"
	cursorSkillPending = cursorSkillIndex + "/.pending"
	cursorRuleDirs     = "[ ! -L '.cursor' ] && [ ! -L '" + cursorRules + "' ] && [ ! -L '" +
		cursorSkillIndex + "' ] && [ ! -L '" + cursorSkillPending + "' ]"
)

type freshSkillDirKey struct{}

// withFreshSkillDir marks ctx for a writeAgentSkills call whose workDir was
// created in this same preflight (RunAgent's per-run output directory). No
// earlier assignment can have left skill folders there, so the prune listing
// would always come back empty while still costing a read exec and a forced
// flush of the merged preflight script.
func withFreshSkillDir(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshSkillDirKey{}, true)
}

func freshSkillDir(ctx context.Context) bool {
	v, _ := ctx.Value(freshSkillDirKey{}).(bool)
	return v
}

// writeAgentSkills materialises every installed skill into the per-CLI
// discovery paths inside the agent's container. Six of the eight CLIs
// Crewship integrates use the SKILL.md folder convention with minor
// differences in the parent directory; we write the same content to each
// so the same agent can swap CLIs without losing skill access.
//
// Targets covered (May 2026 spec):
//
//	.claude/skills/<slug>/SKILL.md     (Claude Code)
//	.agents/skills/<slug>/SKILL.md     (OpenAI Codex CLI; OpenCode also walks this)
//	.opencode/skills/<slug>/SKILL.md   (sst/opencode native path)
//	.factory/skills/<slug>/SKILL.md    (Factory Droid)
//	.cursor/rules/<slug>.mdc           (Cursor — flat .mdc file, same body)
//
// Gemini CLI's TOML extension format and other adapters' bespoke
// skill mechanisms are out of scope for this pass; their adapters
// fall back to the [SKILLS AVAILABLE] block already injected into
// the system prompt via writeCanonicalMemoryFiles.
//
// Best-effort like writeCanonicalMemoryFiles: a single skill or path
// failing logs a warning but does not abort. The caller is one of the
// adapters' SetupSystemPrompt — we do not want a flaky chmod on one
// path to block agent startup.
func writeAgentSkills(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	workDir string,
	skills []SkillBundle,
	logger *slog.Logger,
) error {
	folderRoots := []string{
		".claude/skills",
		".agents/skills",
		".opencode/skills",
		".factory/skills",
	}

	// Prune stale skill folders BEFORE writing the current set so that a
	// skill removed via `crewship skill unassign` no longer survives in
	// .claude/skills/<slug>/. Without this pass, Claude Code's filesystem
	// auto-discovery would still pick up the orphaned SKILL.md and the
	// agent could keep activating a skill that the operator believes is
	// gone — same hazard for .opencode and .factory which also walk
	// these dirs. A directory the caller just created (withFreshSkillDir)
	// has nothing to prune, so it skips the listing exec.
	keep := make(map[string]struct{}, len(skills))
	for _, s := range skills {
		if s.Slug != "" && safeSlugRe.MatchString(s.Slug) {
			keep[s.Slug] = struct{}{}
		}
	}
	if !freshSkillDir(ctx) {
		pruneStaleSkillFolders(ctx, container, containerID, workDir, folderRoots, keep, logger)
	}

	if len(skills) == 0 {
		return nil
	}
	written := 0
	skipped := 0
	// firstWriteErr captures the first concrete write failure so the
	// final "zero of N landed" error wraps a real root cause. Without
	// this, callers with a nil logger had no signal at all (the
	// per-path warnings were the only place the underlying reason
	// showed up).
	var firstWriteErr error
	for _, skill := range skills {
		if skill.Slug == "" || skill.Content == "" {
			skipped++
			continue
		}
		if !safeSlugRe.MatchString(skill.Slug) {
			// Untrusted slug — refuse to build paths from it. This
			// catches "../etc/passwd", "x/y/z", absolute paths, and
			// non-ASCII shenanigans before they reach mkdir/echo.
			if logger != nil {
				logger.Warn("skill slug rejected by safety regex", "slug", skill.Slug)
			}
			skipped++
			continue
		}
		// Check legacy ownership before replacing its SKILL.md mirrors.
		mdcPath := path.Join(cursorRules, skill.Slug+".mdc")
		if err := writeCursorSkillRule(ctx, container, containerID, workDir, skill, folderRoots); err != nil {
			if firstWriteErr == nil {
				firstWriteErr = err
			}
			if logger != nil {
				logger.Warn("write skill failed", "skill", skill.Slug, "path", mdcPath, "error", err)
			}
		} else {
			written++
		}
		for _, root := range folderRoots {
			rel := path.Join(root, skill.Slug, "SKILL.md")
			if err := writeFileViaContainer(ctx, container, containerID, workDir, rel, skill.Content, containerFileReadable, logger); err != nil {
				if firstWriteErr == nil {
					firstWriteErr = err
				}
				if logger != nil {
					logger.Warn("write skill failed", "skill", skill.Slug, "path", rel, "error", err)
				}
				continue
			}
			written++
		}
	}
	if logger != nil {
		logger.Debug("agent skills materialised", "written", written, "skipped", skipped, "skills", len(skills))
	}
	if written == 0 && len(skills) > 0 {
		if firstWriteErr != nil {
			return fmt.Errorf("write agent skills: zero of %d skills landed in any path: %w", len(skills), firstWriteErr)
		}
		return fmt.Errorf("write agent skills: zero of %d skills landed in any path", len(skills))
	}
	return nil
}

func cursorSkillMatches(rule, body string) string {
	return fmt.Sprintf("[ -f '%s' ] && [ ! -L '%s' ] && cmp -s '%s' '%s'", body, body, rule, body)
}

// The current and pending snapshots both prove ownership across a stopped
// write. Older containers can use the identical bytes in their skill mirrors.
func cursorSkillOwnership(rule, slug string, folderRoots []string) string {
	index := path.Join(cursorSkillIndex, slug)
	pending := path.Join(cursorSkillPending, slug)
	legacy := make([]string, 0, len(folderRoots))
	for _, root := range folderRoots {
		mirrorDir := path.Join(root, slug)
		mirror := path.Join(mirrorDir, "SKILL.md")
		legacy = append(legacy, fmt.Sprintf(
			"[ ! -L '%s' ] && [ -f '%s' ] && [ ! -L '%s' ] && cmp -s '%s' '%s'",
			mirrorDir, mirror, mirror, rule, mirror))
	}
	check := "{ " + cursorSkillMatches(rule, index) + "; } || { " + cursorSkillMatches(rule, pending) + "; }"
	if len(legacy) > 0 {
		check += fmt.Sprintf(" || { [ ! -e '%s' ] && [ ! -L '%s' ] && { { %s; }; }; }",
			index, index, strings.Join(legacy, "; } || { "))
	}
	return fmt.Sprintf("[ -f '%s' ] && [ ! -L '%s' ] && { %s; }", rule, rule, check)
}

func writeCursorSkillRule(ctx context.Context, container provider.ContainerProvider, containerID, workDir string,
	skill SkillBundle, folderRoots []string,
) error {
	rule := path.Join(cursorRules, skill.Slug+".mdc")
	index := path.Join(cursorSkillIndex, skill.Slug)
	pending := path.Join(cursorSkillPending, skill.Slug)
	encoded := base64.StdEncoding.EncodeToString([]byte(skill.Content))
	// Preserve the prior snapshot until the replacement is on disk. If an
	// earlier write already installed its pending rule, finalize that snapshot
	// before staging another body so it survives a second interruption.
	script := fmt.Sprintf(`rule='%s'
index='%s'
pending='%s'
if %s && { { [ ! -e "$rule" ] && [ ! -L "$rule" ]; } || { %s; }; }; then
	(
		[ ! -L "$index" ] && [ ! -d "$index" ] &&
		[ ! -L "$pending" ] && [ ! -d "$pending" ] &&
		mkdir -p '%s' '%s' || exit 1
		if %s; then
			mv -f "$pending" "$index" || exit 1
		fi
		stage='' candidate=''
		trap 'rm -f "$stage" "$candidate"' 0
		stage=$(mktemp '%s/.body.XXXXXXXX') &&
		candidate=$(mktemp '%s/.crewship-rule.XXXXXXXX') &&
		printf '%%s' '%s' | base64 -d > "$stage" &&
		cp "$stage" "$candidate" && chmod 644 "$candidate" &&
		mv -f "$stage" "$pending" && mv -f "$candidate" "$rule" &&
		mv -f "$pending" "$index"
	)
fi`, rule, index, pending, cursorRuleDirs, cursorSkillOwnership(rule, skill.Slug, folderRoots),
		cursorRules, cursorSkillPending, cursorSkillMatches(rule, pending), cursorSkillPending, cursorRules, encoded)
	return runOrBatch(ctx, container, "file:"+rule, provider.ExecConfig{
		ContainerID: containerID, Cmd: []string{"sh", "-c", script}, WorkingDir: workDir, User: "1001:1001",
	})
}

// pruneStaleSkillFolders removes <root>/<slug>/ entries (and the matching
// .cursor/rules/<slug>.mdc) for slugs no longer in `keep`. Best-effort:
// failures log a warning but never abort the agent setup since the
// [SKILLS AVAILABLE] system prompt is the authoritative surface — the
// filesystem layer is the bonus discovery path.
//
// One listing exec covers every root and one rm covers every orphan, so
// the cost is two round-trips at most regardless of skill count — and the
// rm rides the merged preflight script when one is active, making it one
// (#1646; it used to be one ls per root plus one rm per root, i.e. five to
// ten execs on EVERY agent run whether or not any skill was assigned). We
// restrict the rm to slugs that pass safeSlugRe so a corrupted directory
// entry can never escape the rooted folder.
func pruneStaleSkillFolders(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	workDir string,
	folderRoots []string,
	keep map[string]struct{},
	logger *slog.Logger,
) {
	// Cursor rules are flat .mdc files, not folders, so they are listed with
	// the rest but filtered differently below.
	roots := make([]string, 0, len(folderRoots)+3)
	roots = append(roots, folderRoots...)
	roots = append(roots, cursorRules, cursorSkillIndex, cursorSkillPending)

	var lsScript strings.Builder
	for _, root := range roots {
		fmt.Fprintf(&lsScript, "printf '%%s\\n' '%s%s'\nls -1 '%s' 2>/dev/null || true\n",
			skillListingMarker, shellEscape(root), shellEscape(root))
	}
	listing, err := execCapture(ctx, container, containerID, workDir, lsScript.String())
	if err != nil {
		if logger != nil {
			logger.Warn("skill prune: list failed", "error", err)
		}
		return
	}
	byRoot := parseSkillListing(listing)

	var orphans []string
	mirrors := make(map[string][]string)
	for _, root := range folderRoots {
		for _, name := range byRoot[root] {
			if !safeSlugRe.MatchString(name) {
				continue
			}
			if _, ok := keep[name]; ok {
				continue
			}
			orphans = append(orphans, path.Join(root, name))
			mirrors[name] = append(mirrors[name], root)
		}
	}
	indexed := make(map[string]bool)
	for _, root := range []string{cursorSkillIndex, cursorSkillPending} {
		for _, slug := range byRoot[root] {
			if _, live := keep[slug]; safeSlugRe.MatchString(slug) && !live {
				indexed[slug] = true
			}
		}
	}
	var prune []string
	for _, name := range byRoot[cursorRules] {
		if !strings.HasSuffix(name, ".mdc") {
			continue
		}
		slug := strings.TrimSuffix(name, ".mdc")
		if !safeSlugRe.MatchString(slug) {
			continue
		}
		if _, ok := keep[slug]; ok {
			continue
		}
		if !indexed[slug] && len(mirrors[slug]) == 0 {
			continue
		}
		rule := path.Join(cursorRules, name)
		prune = append(prune, fmt.Sprintf("if %s; then rm -f '%s'; fi",
			cursorSkillOwnership(rule, slug, mirrors[slug]), rule))
	}
	for slug := range indexed {
		prune = append(prune, fmt.Sprintf("rm -f '%s' '%s'", path.Join(cursorSkillIndex, slug), path.Join(cursorSkillPending, slug)))
	}
	if len(prune) > 0 {
		prune = []string{"if " + cursorRuleDirs + "; then " + strings.Join(prune, " && ") + "; fi"}
	}
	if len(orphans) == 0 && len(prune) == 0 {
		return
	}

	args := make([]string, 0, len(orphans))
	for _, p := range orphans {
		args = append(args, "'"+shellEscape(p)+"'")
	}
	if len(args) > 0 {
		prune = append(prune, "rm -rf "+strings.Join(args, " "))
	}
	cfg := provider.ExecConfig{
		ContainerID: containerID,
		Cmd:         []string{"sh", "-c", strings.Join(prune, " && ")},
		WorkingDir:  workDir,
		User:        "1001:1001",
	}
	if err := runOrBatch(ctx, container, preflightStepSkillsPrune, cfg); err != nil {
		if logger != nil {
			logger.Warn("skill prune: rm failed", "error", err)
		}
		return
	}
	if logger != nil {
		logger.Debug("skill prune: checked stale skill paths")
	}
}

// skillListingMarker separates one root's entries from the next in the single
// listing exec's output. Chosen to be impossible as a directory entry produced
// by `ls -1` on its own line only when we emit it: safeSlugRe rejects "@" so a
// real entry can never be mistaken for a header.
const skillListingMarker = "@@"

// parseSkillListing turns the combined listing transcript back into
// root → entry names.
func parseSkillListing(out string) map[string][]string {
	byRoot := map[string][]string{}
	current := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, skillListingMarker) {
			current = strings.TrimPrefix(line, skillListingMarker)
			if _, ok := byRoot[current]; !ok {
				byRoot[current] = nil
			}
			continue
		}
		if current == "" {
			continue
		}
		byRoot[current] = append(byRoot[current], line)
	}
	return byRoot
}

// execCapture runs a shell snippet inside the container and returns
// stdout as a string. Used for the prune pass which needs to read
// directory listings (writeFileViaContainer discards stdout).
func execCapture(
	ctx context.Context,
	container provider.ContainerProvider,
	containerID string,
	workDir string,
	script string,
) (string, error) {
	cfg := provider.ExecConfig{
		ContainerID: containerID,
		Cmd:         []string{"sh", "-c", script},
		WorkingDir:  workDir,
		User:        "1001:1001",
	}
	result, err := container.Exec(ctx, cfg)
	if err != nil {
		return "", err
	}
	defer result.Reader.Close()
	buf, err := io.ReadAll(result.Reader)
	if err != nil {
		return "", err
	}
	return string(buf), nil
}
