package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/pages"
	pageprofile "github.com/crewship-ai/crewship/tools/pages-build"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

func newPageProjectCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "project", Short: "Create, save and build a Page application draft"}
	get := &cobra.Command{Use: "get <slug>", Args: cobra.ExactArgs(1), Short: "Read a project draft and its revision", RunE: func(cmd *cobra.Command, args []string) error {
		client, err := pageClient()
		if err != nil {
			return err
		}
		endpoint := "/api/v1/pages/" + pagePathEscape(args[0]) + "/project"
		revision, _ := cmd.Flags().GetInt64("revision")
		if revision < 0 {
			return fmt.Errorf("revision must be positive")
		}
		if revision > 0 {
			endpoint += fmt.Sprintf("/history/%d", revision)
		}
		sourceOnly, _ := cmd.Flags().GetBool("source-only")
		if sourceOnly {
			endpoint += "/source"
		}
		resp, err := client.Get(endpoint)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, pages.MaxTransferBytes+1))
		if err != nil {
			return err
		}
		if len(b) > pages.MaxTransferBytes {
			return fmt.Errorf("project response exceeds limit")
		}
		var payload any
		if err := json.Unmarshal(b, &payload); err != nil {
			return err
		}
		var writeErr error
		err = resolvedFormatter(cmd).AutoHuman(payload, func() {
			_, writeErr = fmt.Fprintln(cmd.OutOrStdout(), string(b))
		})
		if err != nil {
			return err
		}
		return writeErr
	}}
	get.Flags().Bool("source-only", false, "Read shared source without the full panel definition; supports --revision")
	get.Flags().Int64("revision", 0, "Read a historical source revision instead of the current draft")
	set := &cobra.Command{Use: "set <slug>", Args: cobra.ExactArgs(1), Short: "Save a source YAML/JSON document against an expected draft revision", RunE: func(cmd *cobra.Command, args []string) error {
		file, _ := cmd.Flags().GetString("file")
		revision, _ := cmd.Flags().GetInt64("revision")
		if file == "" || revision < 0 {
			return fmt.Errorf("--file and --revision (0 for a new draft) are required")
		}
		var reader io.Reader = cmd.InOrStdin()
		if file != "-" {
			f, err := os.Open(file)
			if err != nil {
				return err
			}
			defer f.Close()
			reader = f
		}
		p, err := pages.ParseSourceProject(reader)
		if err != nil {
			return err
		}
		body := map[string]any{"expected_revision": revision, "project": p}
		definitionFile, _ := cmd.Flags().GetString("definition")
		if definitionFile != "" {
			f, err := os.Open(definitionFile)
			if err != nil {
				return err
			}
			raw, readErr := io.ReadAll(io.LimitReader(f, pages.MaxSpecBytes+1))
			f.Close()
			if readErr != nil {
				return readErr
			}
			if len(raw) > pages.MaxSpecBytes {
				return fmt.Errorf("definition exceeds spec limit")
			}
			definition, err := pages.ParseDocument(raw)
			if err != nil {
				return err
			}
			body["definition"] = definition
		}
		client, err := pageClient()
		if err != nil {
			return err
		}
		resp, err := client.Put("/api/v1/pages/"+pagePathEscape(args[0])+"/project", body)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil {
			return err
		}
		var payload any
		if err := json.Unmarshal(b, &payload); err != nil {
			return err
		}
		var writeErr error
		err = resolvedFormatter(cmd).AutoHuman(payload, func() {
			_, writeErr = fmt.Fprintln(cmd.OutOrStdout(), string(b))
		})
		if err != nil {
			return err
		}
		return writeErr
	}}
	set.Flags().String("definition", "", "Optional authored Page YAML to update the draft definition")
	set.Flags().String("file", "", "Source project YAML/JSON; - reads stdin")
	set.Flags().Int64("revision", -1, "Expected revision; 0 creates the first draft")
	init := &cobra.Command{Use: "init", Args: cobra.NoArgs, Short: "Print the supported React/TypeScript source starter as one YAML document", RunE: func(cmd *cobra.Command, args []string) error {
		source := pageprofile.Source()
		directory, _ := cmd.Flags().GetString("dir")
		if directory != "" {
			return unpackPageProject(source, directory)
		}
		f := resolvedFormatter(cmd)
		if f.Format == "json" || f.Format == "ndjson" {
			return f.JSON(source)
		}
		b, err := source.MarshalYAMLSource()
		if err != nil {
			return err
		}
		_, err = fmt.Fprint(cmd.OutOrStdout(), string(b))
		return err
	}}
	init.Flags().String("dir", "", "Write starter files into a new working directory instead of stdout")
	build := &cobra.Command{Use: "build <slug>", Args: cobra.ExactArgs(1), Short: "Start an isolated preview build against a source revision", RunE: func(cmd *cobra.Command, args []string) error {
		rev, _ := cmd.Flags().GetInt64("revision")
		if rev < 1 {
			return fmt.Errorf("--revision is required")
		}
		client, err := pageClient()
		if err != nil {
			return err
		}
		key, _ := cmd.Flags().GetString("idempotency-key")
		if key == "" {
			key = uuid.NewString()
		}
		if len(key) > 128 || strings.IndexFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
			return fmt.Errorf("--idempotency-key must be at most 128 visible ASCII characters")
		}
		uncertain := func() error {
			return fmt.Errorf("Page build unconfirmed. Retry the same page and revision with --idempotency-key %s", shellArg(key))
		}
		client = client.WithHeader("Idempotency-Key", key)
		// A keyed POST with a rewindable body can be replayed automatically
		// by net/http. Leave the decision to retry to the operator.
		body := io.NopCloser(strings.NewReader(fmt.Sprintf(`{"expected_revision":%d}`, rev)))
		resp, err := client.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/project/build", body)
		if err != nil {
			return cli.WithExitCode(uncertain(), cli.ExitCodeFor(err))
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return cli.WithExitCode(fmt.Errorf("HTTP %d. %w", resp.StatusCode, uncertain()), (&cli.APIError{Status: resp.StatusCode}).ExitCode())
		}
		if err := pageCheckError(resp); err != nil {
			return err
		}
		// A failed job can contain 64 KiB of diagnostics before JSON
		// escaping, which can expand a single byte to six bytes.
		const maxBuildReceipt = 512 << 10
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxBuildReceipt+1))
		var receipt struct {
			ID       string `json:"id" yaml:"id"`
			Revision int64  `json:"source_revision" yaml:"source_revision"`
		}
		if err != nil || resp.StatusCode != http.StatusAccepted || len(b) > maxBuildReceipt || json.Unmarshal(b, &receipt) != nil || receipt.ID == "" || receipt.Revision != rev {
			return uncertain()
		}
		return pageEmitMachine(resolvedFormatter(cmd), b, "{}")
	}}
	build.Flags().Int64("revision", 0, "Expected source revision")
	build.Flags().String("idempotency-key", "", "Reuse this request key to recover a build receipt (default: a new key)")
	preview := &cobra.Command{Use: "preview <slug>", Args: cobra.ExactArgs(1), Short: "Read the latest preview build status and artifact", RunE: func(cmd *cobra.Command, args []string) error {
		client, err := pageClient()
		if err != nil {
			return err
		}
		resp, err := client.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/project/preview")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := pageCheckError(resp); err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, (9<<20)+1))
		if err != nil {
			return err
		}
		if len(b) > 9<<20 {
			return fmt.Errorf("preview exceeds limit")
		}
		return pageEmitMachine(resolvedFormatter(cmd), b, "{}")
	}}

	history := &cobra.Command{Use: "history <slug>", Args: cobra.ExactArgs(1), Short: "List audited source revisions and Git checkpoints", RunE: func(cmd *cobra.Command, args []string) error {
		before, _ := cmd.Flags().GetInt64("before")
		if before < 0 {
			return fmt.Errorf("before must be positive")
		}
		endpoint := "/api/v1/pages/" + pagePathEscape(args[0]) + "/project/history"
		if before > 0 {
			endpoint += fmt.Sprintf("?before=%d", before)
		}
		return projectCLIRequest(cmd, "GET", endpoint, nil)
	}}
	history.Flags().Int64("before", 0, "List older revisions before this revision")
	restore := &cobra.Command{Use: "restore <slug>", Args: cobra.ExactArgs(1), Short: "Restore a source revision as a new draft; never publish it", RunE: func(cmd *cobra.Command, args []string) error {
		revision, _ := cmd.Flags().GetInt64("revision")
		expected, _ := cmd.Flags().GetInt64("expected-revision")
		if revision < 1 || expected < 1 {
			return fmt.Errorf("--revision and --expected-revision are required")
		}
		return projectCLIRequest(cmd, "POST", "/api/v1/pages/"+pagePathEscape(args[0])+"/project/restore", map[string]any{"revision": revision, "expected_revision": expected})
	}}
	restore.Flags().Int64("revision", 0, "Historical source revision to restore")
	restore.Flags().Int64("expected-revision", 0, "Current draft revision; a stale value returns 409")

	check := &cobra.Command{Use: "check <slug>", Args: cobra.ExactArgs(1), Short: "Verify a built candidate's sources, artifact and current bindings", RunE: func(cmd *cobra.Command, args []string) error {
		buildID, _ := cmd.Flags().GetString("build")
		revision, _ := cmd.Flags().GetInt64("revision")
		if buildID == "" || revision < 1 {
			return fmt.Errorf("--build and --revision are required")
		}
		return projectCLIRequest(cmd, "POST", "/api/v1/pages/"+pagePathEscape(args[0])+"/project/check", map[string]any{"build_id": buildID, "expected_revision": revision})
	}}
	check.Flags().String("build", "", "Build receipt ID")
	check.Flags().Int64("revision", 0, "Source revision of the build")
	review := &cobra.Command{Use: "review <slug>", Args: cobra.ExactArgs(1), Short: "Read the authorized review snapshot a publication is fenced against", RunE: func(cmd *cobra.Command, args []string) error {
		version, _ := cmd.Flags().GetInt64("publication")
		if version < 0 {
			return fmt.Errorf("--publication must be positive")
		}
		return projectCLIRequest(cmd, "GET", pageReviewEndpoint(args[0], version), nil)
	}}
	review.Flags().Int64("publication", 0, "Review a retained publication as a rollback candidate instead of the current draft")
	publish := &cobra.Command{Use: "publish <slug>", Args: cobra.ExactArgs(1), Short: "Publish reviewed application code and its declared Page definition", RunE: func(cmd *cobra.Command, args []string) error {
		buildID, _ := cmd.Flags().GetString("build")
		revision, _ := cmd.Flags().GetInt64("revision")
		expected, _ := cmd.Flags().GetInt64("expected-publication")
		reviewed, _ := cmd.Flags().GetBool("reviewed-code")
		if buildID == "" || revision < 1 || expected < 0 || !reviewed {
			return fmt.Errorf("--build, --revision, --expected-publication and --reviewed-code are required")
		}
		approvals, err := pageRuleApprovalsFrom(cmd)
		if err != nil {
			return err
		}
		fence, err := pageResolveFence(cmd, args[0], 0)
		if err != nil {
			return err
		}
		return projectCLIRequest(cmd, "POST", "/api/v1/pages/"+pagePathEscape(args[0])+"/project/publish", pageWithApprovals(map[string]any{"build_id": buildID, "expected_revision": revision, "expected_publication": expected, "reviewed_code": true, "expected_definition_digest": fence.Definition, "expected_routine_digests": fence.Routines, "acknowledged_unavailable_baseline": fence.Acknowledged}, approvals))
	}}
	publish.Flags().String("build", "", "Reviewed build ID")
	publish.Flags().Int64("revision", 0, "Reviewed source revision")
	publish.Flags().Int64("expected-publication", -1, "Current publication version; 0 for first publication")
	publish.Flags().Bool("reviewed-code", false, "Confirm this exact source/build was reviewed for execution by Page readers")
	pageAddFenceFlags(publish)
	pageAddApproveRuleFlag(publish)
	rollback := &cobra.Command{Use: "rollback <slug>", Args: cobra.ExactArgs(1), Short: "Republish an earlier application version without undoing routine effects", RunE: func(cmd *cobra.Command, args []string) error {
		version, _ := cmd.Flags().GetInt64("publication")
		expected, _ := cmd.Flags().GetInt64("expected-publication")
		reviewed, _ := cmd.Flags().GetBool("reviewed-code")
		if version < 1 || expected < 1 || !reviewed {
			return fmt.Errorf("--publication, --expected-publication and --reviewed-code are required")
		}
		approvals, err := pageRuleApprovalsFrom(cmd)
		if err != nil {
			return err
		}
		fence, err := pageResolveFence(cmd, args[0], version)
		if err != nil {
			return err
		}
		return projectCLIRequest(cmd, "POST", "/api/v1/pages/"+pagePathEscape(args[0])+"/project/publish", pageWithApprovals(map[string]any{"rollback_version": version, "expected_publication": expected, "reviewed_code": true, "expected_definition_digest": fence.Definition, "expected_routine_digests": fence.Routines, "acknowledged_unavailable_baseline": fence.Acknowledged}, approvals))
	}}
	rollback.Flags().Int64("publication", 0, "Earlier publication version to restore")
	rollback.Flags().Int64("expected-publication", 0, "Current publication version")
	rollback.Flags().Bool("reviewed-code", false, "Confirm the earlier application code was reviewed")
	pageAddFenceFlags(rollback)
	pageAddApproveRuleFlag(rollback)
	application := &cobra.Command{Use: "application <slug>", Args: cobra.ExactArgs(1), Short: "Read the published application and publication receipt", RunE: func(cmd *cobra.Command, args []string) error {
		return projectCLIRequest(cmd, "GET", "/api/v1/pages/"+pagePathEscape(args[0])+"/application", nil)
	}}
	status := &cobra.Command{Use: "action-status <slug> <pending-id>", Args: cobra.ExactArgs(2), Short: "Read your own published application's pending and run status", RunE: func(cmd *cobra.Command, args []string) error {
		return projectCLIRequest(cmd, "GET", "/api/v1/pages/"+pagePathEscape(args[0])+"/application/actions/"+pagePathEscape(args[1]), nil)
	}}
	// The panel ring as the published application reads it: the same route
	// the SDK's getPanelHistory calls, fenced on the publication the caller
	// says it is looking at. `--publication` is required rather than resolved
	// here because the fence is the point — a reader of version 2 must not be
	// handed version 3's answer without noticing the application moved.
	panelHistory := &cobra.Command{Use: "panel-history <slug> <panel>", Args: cobra.ExactArgs(2), Short: "Read a panel's readable payload ring through the published application", RunE: func(cmd *cobra.Command, args []string) error {
		publication, _ := cmd.Flags().GetInt64("publication")
		limit, _ := cmd.Flags().GetInt("limit")
		before, _ := cmd.Flags().GetInt64("before")
		if publication < 1 {
			return fmt.Errorf("--publication is required: the mounted application version, see `crewship page project application %s`", args[0])
		}
		if cmd.Flags().Changed("limit") && (limit < 1 || limit > 20) {
			return fmt.Errorf("--limit must be between 1 and 20")
		}
		if before < 0 {
			return fmt.Errorf("--before must be a positive sequence")
		}
		query := url.Values{}
		query.Set("publication", strconv.FormatInt(publication, 10))
		if limit > 0 {
			query.Set("limit", strconv.Itoa(limit))
		}
		if before > 0 {
			query.Set("before", strconv.FormatInt(before, 10))
		}
		return projectCLIRequest(cmd, "GET", "/api/v1/pages/"+pagePathEscape(args[0])+"/application/panels/"+pagePathEscape(args[1])+"/history?"+query.Encode(), nil)
	}}
	panelHistory.Flags().Int64("publication", 0, "Mounted application version the read is fenced on; a stale or withdrawn one returns 409")
	panelHistory.Flags().Int("limit", 0, "Entries per page, 1-20 (server default 20)")
	panelHistory.Flags().Int64("before", 0, "Return entries older than this sequence; the previous response's next_before")
	publications := &cobra.Command{Use: "publications <slug>", Args: cobra.ExactArgs(1), Short: "List application publication receipts", RunE: func(cmd *cobra.Command, args []string) error {
		before, _ := cmd.Flags().GetInt64("before")
		if before < 0 {
			return fmt.Errorf("--before must be positive")
		}
		path := "/api/v1/pages/" + pagePathEscape(args[0]) + "/project/publications"
		if before > 0 {
			path += fmt.Sprintf("?before=%d", before)
		}
		return projectCLIRequest(cmd, "GET", path, nil)
	}}
	publications.Flags().Int64("before", 0, "Return publications older than this version")
	withdraw := &cobra.Command{Use: "unpublish <slug>", Args: cobra.ExactArgs(1), Short: "Withdraw the custom application while preserving panels and history", RunE: func(cmd *cobra.Command, args []string) error {
		version, _ := cmd.Flags().GetInt64("expected-publication")
		confirmed, _ := cmd.Flags().GetBool("yes")
		if version < 1 || !confirmed {
			return fmt.Errorf("--expected-publication and --yes are required")
		}
		return projectCLIRequest(cmd, "POST", "/api/v1/pages/"+pagePathEscape(args[0])+"/project/unpublish", map[string]any{"expected_publication": version})
	}}
	withdraw.Flags().Int64("expected-publication", 0, "Current publication version")
	withdraw.Flags().Bool("yes", false, "Confirm withdrawing the application for all viewers")
	fsck := &cobra.Command{Use: "fsck <slug>", Args: cobra.ExactArgs(1), Short: "Verify a Page's SQL source, checkpoint and artifact integrity", RunE: func(cmd *cobra.Command, args []string) error {
		client, err := pageClient()
		if err != nil {
			return err
		}
		response, err := client.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/project/fsck")
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if err := pageCheckError(response); err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		if err != nil {
			return err
		}
		var report struct {
			Healthy bool `json:"healthy" yaml:"healthy"`
		}
		if err := json.Unmarshal(data, &report); err != nil {
			return err
		}
		if err := pageEmitMachine(resolvedFormatter(cmd), data, "{}"); err != nil {
			return err
		}
		if !report.Healthy {
			return fmt.Errorf("Page storage integrity check failed; see the reported roots")
		}
		return nil
	}}
	compact := &cobra.Command{Use: "compact", Args: cobra.NoArgs, Short: "Reclaim Page storage across the current workspace (administrator)", RunE: func(cmd *cobra.Command, _ []string) error {
		discard, _ := cmd.Flags().GetBool("discard-history")
		confirmed, _ := cmd.Flags().GetBool("yes")
		if discard && !confirmed {
			return fmt.Errorf("--discard-history removes optional history across the workspace; pass --yes to confirm")
		}
		return projectCLIRequest(cmd, "POST", "/api/v1/pages/maintenance", map[string]any{"discard_history": discard, "confirm": confirmed})
	}}
	compact.Flags().Bool("discard-history", false, "Discard optional history while retaining drafts, live publications and running builds")
	compact.Flags().Bool("yes", false, "Confirm discarding optional history across this workspace")
	cmd.AddCommand(fsck, compact)
	cmd.AddCommand(publications, withdraw, status, panelHistory, newPageProjectPackCommand(), newPageProjectUnpackCommand(), get, set, init, build, preview, history, restore, review, check, publish, rollback, application)
	return cmd
}

func init() { pageCmd.AddCommand(newPageProjectCommand()) }

// projectCLIRequest waits for the answer at least as long as a given wait.
func projectCLIRequest(cmd *cobra.Command, method, endpoint string, body any, wait ...time.Duration) error {
	client, err := pageClient()
	if err != nil {
		return err
	}
	for _, d := range wait {
		if client.HTTPClient.Timeout < d {
			client = client.WithTimeout(d)
		}
	}
	var response *http.Response
	if method == "GET" {
		response, err = client.Get(endpoint)
	} else {
		response, err = client.Do(method, endpoint, body)
	}
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if err := pageCheckError(response); err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(response.Body, (9<<20)+1))
	if err != nil {
		return err
	}
	if len(b) > 9<<20 {
		return fmt.Errorf("project response exceeds limit")
	}
	return pageEmitMachine(resolvedFormatter(cmd), b, "{}")
}

// pageFence is what a publication attests to: the Page definition the reviewer
// read, and the routine definitions its `call` actions would have run.
type pageFence struct {
	Definition string
	Routines   map[string]string
	// Acknowledged is whatever the operator typed, never anything this
	// command worked out for them. See pageResolveFence.
	Acknowledged bool
}

func pageAddFenceFlags(cmd *cobra.Command) {
	cmd.Flags().String("expected-definition-digest", "", "sha256 of the reviewed Page definition; read from the review snapshot when omitted")
	cmd.Flags().StringArray("expected-routine-digest", nil, "routine=sha256 the reviewed candidate calls; repeatable, read from the review snapshot when omitted")
	cmd.Flags().Bool("acknowledge-unavailable-baseline", false, "Publish even though the live publication's retained source cannot be read back, so nobody compared this candidate with what is running")
}

// pageResolveFence builds the publish fence.
//
// A human must not be made to copy 64 hex characters by hand, so an omitted
// flag is read from `project review`. A human must also never attest to a value
// they were not shown, so whatever is resolved is printed to stderr before the
// publication is sent. Passing either flag turns that half off entirely: an
// explicit value is the caller's own attestation and is sent verbatim.
//
// rollbackVersion is 0 for a normal publish. The candidate whose routines are
// fenced is the current draft for a publish and the retained publication's own
// source revision for a rollback — they are different documents, and reading
// the wrong one produces a 409 that names routines nobody moved.
func pageResolveFence(cmd *cobra.Command, slug string, rollbackVersion int64) (pageFence, error) {
	fence := pageFence{Routines: map[string]string{}}
	// Never inferred, never filled in from the snapshot: the digests are facts
	// the server can restate, and this is a statement only a person can make.
	fence.Acknowledged, _ = cmd.Flags().GetBool("acknowledge-unavailable-baseline")
	definition, _ := cmd.Flags().GetString("expected-definition-digest")
	pairs, _ := cmd.Flags().GetStringArray("expected-routine-digest")
	explicitRoutines := cmd.Flags().Changed("expected-routine-digest")
	for _, pair := range pairs {
		name, digest, ok := strings.Cut(pair, "=")
		if !ok || name == "" || digest == "" {
			return fence, fmt.Errorf("--expected-routine-digest expects routine=sha256, got %q", pair)
		}
		if _, seen := fence.Routines[name]; seen {
			return fence, fmt.Errorf("--expected-routine-digest names routine %q twice", name)
		}
		fence.Routines[name] = digest
	}
	fence.Definition = definition
	if definition != "" && explicitRoutines {
		return fence, nil
	}

	var snapshot struct {
		Baseline struct {
			DefinitionDigest        string  `json:"definition_digest" yaml:"definition_digest"`
			SourceAvailable         bool    `json:"source_available" yaml:"source_available"`
			SourceUnavailableReason *string `json:"source_unavailable_reason" yaml:"source_unavailable_reason"`
			ExcludedPanels          int     `json:"excluded_panels" yaml:"excluded_panels"`
			WithheldChanged         bool    `json:"withheld_changed" yaml:"withheld_changed"`
		} `json:"baseline" yaml:"baseline"`
		InitialPublication bool `json:"initial_publication" yaml:"initial_publication"`
		Routines           []struct {
			Routine       string  `json:"routine" yaml:"routine"`
			CurrentDigest *string `json:"current_digest" yaml:"current_digest"`
			InCandidate   bool    `json:"in_candidate" yaml:"in_candidate"`
		} `json:"routines" yaml:"routines"`
	}
	if err := pageGetJSON(pageReviewEndpoint(slug, rollbackVersion), &snapshot); err != nil {
		return fence, fmt.Errorf("read review snapshot for the publication fence: %w", err)
	}
	if definition == "" {
		if snapshot.Baseline.DefinitionDigest == "" {
			return fence, fmt.Errorf("the review snapshot carries no definition digest; pass --expected-definition-digest explicitly")
		}
		fence.Definition = snapshot.Baseline.DefinitionDigest
	}
	if !explicitRoutines {
		// `in_candidate` is the server saying which rows belong in the fence:
		// exactly the routines the document being published declares. The list
		// is a union, so it also carries routines the live publication called
		// and this candidate drops — sending one of those is a key the
		// server's map does not have, and the publication is refused naming a
		// routine nobody moved. This used to be worked around here by
		// re-reading the draft and intersecting, which is a second guess at
		// the server's own choice of candidate document; the flag replaced it.
		for _, row := range snapshot.Routines {
			if !row.InCandidate {
				continue
			}
			if row.CurrentDigest == nil {
				return fence, fmt.Errorf("routine %q has no current definition; restore it or remove the action before publishing", row.Routine)
			}
			fence.Routines[row.Routine] = *row.CurrentDigest
		}
	}
	out := cmd.ErrOrStderr()
	// Say what is missing and what acknowledging it would and would not mean.
	// The flag is not set here; a sentence the operator reads after the fact
	// is not a decision they made.
	if !snapshot.InitialPublication && !snapshot.Baseline.SourceAvailable {
		reason := "the retained source could not be read back"
		if snapshot.Baseline.SourceUnavailableReason != nil {
			reason = *snapshot.Baseline.SourceUnavailableReason
		}
		fmt.Fprintf(out, "The live publication's retained source is unavailable: %s\n", strings.Join(strings.Fields(reason), " "))
		if fence.Acknowledged {
			fmt.Fprintln(out, "Nothing can be compared with what is running. Publishing anyway, as --acknowledge-unavailable-baseline was given: the publication records that nobody made that comparison, which says nothing about the candidate itself.")
		} else {
			fmt.Fprintln(out, "Nothing can be compared with what is running. The server refuses this publication unless you pass --acknowledge-unavailable-baseline, which records that nobody made that comparison and proves nothing about the candidate itself.")
		}
	}
	// Say what the server is about to refuse, and why it is not the same kind
	// of thing as the baseline acknowledgement above. There is no flag here on
	// purpose: that one says "I know nobody made this comparison", this one
	// would say "I know I am not allowed to see what I am signing for", and a
	// publisher cannot waive that on their own behalf. The refusal itself is
	// the server's — this only stops it arriving unexplained.
	if snapshot.Baseline.WithheldChanged {
		fmt.Fprintf(out, "Part of this Page is withheld from you and this publication changes it (%d withheld from this comparison).\n", snapshot.Baseline.ExcludedPanels)
		fmt.Fprintln(out, "reviewed_code attests that the whole change was reviewed, so the server refuses this publication with 403. Publishing is yours to do; this claim is not yours to make. There is no flag for it: ask a workspace administrator, or a member of the crew that owns the withheld part, to publish.")
	}
	if rollbackVersion > 0 {
		fmt.Fprintf(out, "Fencing on the retained source of publication %d.\n", rollbackVersion)
	}
	fmt.Fprintf(out, "Fencing this publication on definition sha256 %s\n", fence.Definition)
	if len(fence.Routines) == 0 {
		fmt.Fprintln(out, "Fencing on no routine definitions: this candidate declares no call actions.")
	}
	for _, name := range pageSortedKeys(fence.Routines) {
		fmt.Fprintf(out, "Fencing on routine %s sha256 %s\n", name, fence.Routines[name])
	}
	return fence, nil
}

func pageReviewEndpoint(slug string, publication int64) string {
	endpoint := "/api/v1/pages/" + pagePathEscape(slug) + "/project/review"
	if publication > 0 {
		endpoint += fmt.Sprintf("?publication=%d", publication)
	}
	return endpoint
}

func pageGetJSON(endpoint string, out any) error {
	client, err := pageClient()
	if err != nil {
		return err
	}
	response, err := client.Get(endpoint)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if err := pageCheckError(response); err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(response.Body, pages.MaxTransferBytes+1))
	if err != nil {
		return err
	}
	if len(b) > pages.MaxTransferBytes {
		return fmt.Errorf("response from %s exceeds limit", endpoint)
	}
	return json.Unmarshal(b, out)
}

func pageSortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
