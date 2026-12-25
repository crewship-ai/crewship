package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/writerlease"
)

var routineCompareCmd = &cobra.Command{
	Use: "compare <slug>", Short: "Run the same cases against two archived versions, one live run at a time",
	Long: "Supply 1–20 JSON cases with unique id, inputs object and optional expected_output text. These runs may incur costs. Repeat with the same state file to resume.",
	Args: cobra.ExactArgs(1), RunE: runRoutineCompare,
}

func init() {
	f := routineCompareCmd.Flags()
	f.Int("left", 0, "First published version")
	f.Int("right", 0, "Second published version")
	f.String("cases", "", "JSON case file")
	f.String("state", "", "Private checkpoint file to create or resume")
	f.Bool("yes", false, "Confirm live runs without prompting")
	pipelineCmd.AddCommand(routineCompareCmd)
}

type comparisonCase struct {
	ID       string                     `json:"id"`
	Inputs   map[string]json.RawMessage `json:"inputs"`
	Expected *string                    `json:"expected_output"`
}

type comparisonRow struct {
	Case     string   `json:"case_id" yaml:"case_id"`
	Side     string   `json:"side" yaml:"side"`
	Version  int      `json:"version" yaml:"version"`
	RunID    string   `json:"run_id" yaml:"run_id"`
	Status   string   `json:"status" yaml:"status"`
	Match    *bool    `json:"exact_match,omitempty" yaml:"exact_match,omitempty"`
	Cost     *float64 `json:"cost_usd,omitempty" yaml:"cost_usd,omitempty"`
	Duration *int64   `json:"duration_ms,omitempty" yaml:"duration_ms,omitempty"`
}

// Only the request fingerprint and dispatch identities are persisted. A nonempty
// key without an ID means the server may have received the POST.
type comparisonState struct {
	Fingerprint string               `json:"fingerprint"`
	Batch       string               `json:"batch"`
	Jobs        []comparisonDispatch `json:"jobs"`
}
type comparisonDispatch struct {
	Key string `json:"key"`
	ID  string `json:"run_id"`
}

func (s *comparisonState) save(path string, first bool) error {
	f, err := cli.NewAtomicFile(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = json.NewEncoder(f).Encode(s); err != nil {
		return err
	}
	if first {
		return f.CommitIfAbsent()
	}
	return f.Commit()
}

func loadComparison(path, fingerprint string, n int) (*comparisonState, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		s := &comparisonState{fingerprint, uuid.NewString(), make([]comparisonDispatch, n)}
		return s, s.save(path, true)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, errors.New("use a regular state file with mode 0600")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s comparisonState
	if json.Unmarshal(data, &s) != nil || s.Fingerprint != fingerprint || len(s.Jobs) != n || uuid.Validate(s.Batch) != nil {
		return nil, errors.New("invalid checkpoint or changed server, workspace, routine, versions or case file. Restore the original selection to resume")
	}
	for i, j := range s.Jobs {
		if j.Key == "" && j.ID != "" || j.Key != "" && j.Key != s.key(i) {
			return nil, errors.New("invalid comparison dispatch key")
		}
	}
	return &s, nil
}
func (s *comparisonState) key(i int) string {
	return fmt.Sprintf("compare-%s-%d-%d", s.Batch, i/2, i%2)
}

func comparisonGet(c *cli.Client, path string, out any) error {
	resp, err := c.Get(path)
	if err != nil {
		return err
	}
	if err = cli.CheckError(resp); err != nil {
		return err
	}
	return cli.ReadJSON(resp, out)
}

func runRoutineCompare(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	if err := requireWorkspace(); err != nil {
		return err
	}
	flags := cmd.Flags()
	left, _ := flags.GetInt("left")
	right, _ := flags.GetInt("right")
	file, _ := flags.GetString("cases")
	path, _ := flags.GetString("state")
	slug := args[0]
	if left < 1 || right < 1 || left == right || path == "" || file == "" || slug == "" || slug == "." || slug == ".." {
		return errors.New("provide a routine, two distinct positive versions (--left and --right), --cases and --state")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var cases []comparisonCase
	if json.Unmarshal(raw, &cases) != nil || len(cases) < 1 || len(cases) > 20 {
		return errors.New("provide a JSON array with 1–20 cases")
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		if strings.TrimSpace(tc.ID) == "" || seen[tc.ID] || tc.Inputs == nil {
			return errors.New("each case needs a unique id and an inputs object")
		}
		seen[tc.ID] = true
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "%d cases × 2 versions = %d live runs in this comparison. Runs may incur costs.\n", len(cases), 2*len(cases))
	if yes, _ := flags.GetBool("yes"); !yes {
		ok, err := routineApprovalConfirm("Start or resume this comparison?")
		if err != nil || !ok {
			return errors.New("comparison not confirmed. Use --yes to authorize live runs")
		}
	}
	lease, err := writerlease.Acquire(path + ".lock")
	if err != nil {
		return fmt.Errorf("cannot lock comparison checkpoint: %w", err)
	}
	defer lease.Close()
	c := newAPIClient().WithContext(cmd.Context())
	transport := *c.HTTPClient
	transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.HTTPClient = &transport
	ws, err := c.ResolveWorkspaceIDStrict(cmd.Context())
	if err != nil {
		return err
	}
	base := "/api/v1/workspaces/" + url.PathEscape(ws)
	routine := base + "/pipelines/" + url.PathEscape(slug)
	var versions []struct {
		Version int    `json:"version"`
		Hash    string `json:"definition_hash"`
	}
	if err = comparisonGet(c, routine+"/versions", &versions); err != nil {
		return err
	}
	hashes := map[int]string{}
	for _, v := range versions {
		hashes[v.Version] = v.Hash
	}
	if hashes[left] == "" || hashes[right] == "" {
		return errors.New("both published versions are required")
	}
	identity, err := json.Marshal([]any{c.BaseURL, ws, slug, left, hashes[left], right, hashes[right], sha256.Sum256(raw)})
	if err != nil {
		return err
	}
	state, err := loadComparison(path, fmt.Sprintf("%x", sha256.Sum256(identity)), 2*len(cases))
	if err != nil {
		return err
	}
	rows := []comparisonRow{}
	failed := false
	for i := range state.Jobs {
		tc := cases[i/2]
		row := comparisonRow{Case: tc.ID, Side: []string{"A", "B"}[i%2], Version: []int{left, right}[i%2]}
		if err = lease.Verify(); err != nil {
			return err
		}
		if err = cmd.Context().Err(); err != nil {
			return err
		}
		if err = state.dispatch(c, path, routine, i, tc, row, hashes[row.Version]); err != nil {
			return err
		}
		row.RunID = state.Jobs[i].ID
		if err = waitComparison(cmd, c, base, ws, slug, state.Jobs[i].Key, hashes[row.Version], tc.Expected, &row); err != nil {
			return err
		}
		rows = append(rows, row)
		failed = failed || row.Status != "completed"
	}
	f := resolvedFormatter(cmd)
	if !f.RoutesToHuman() {
		if err = f.Machine(rows); err != nil {
			return err
		}
	} else {
		for _, r := range rows {
			if f.Format == "quiet" {
				fmt.Fprintln(f.Writer, r.RunID)
				continue
			}
			fmt.Fprintf(f.Writer, "%q %s v%d %s %s", r.Case, r.Side, r.Version, r.RunID, r.Status)
			if r.Match != nil {
				fmt.Fprintf(f.Writer, " exact_match=%t", *r.Match)
			}
			if r.Cost != nil {
				fmt.Fprintf(f.Writer, " cost_usd=%g", *r.Cost)
			}
			if r.Duration != nil {
				fmt.Fprintf(f.Writer, " duration_ms=%d", *r.Duration)
			}
			fmt.Fprintln(f.Writer)
		}
	}
	if failed {
		return errors.New("one or more comparison runs did not complete successfully")
	}
	return nil
}

// A lost response cannot be retried safely after the server's deduplication
// window. Recover only by a matching history record, never by another POST.
func (s *comparisonState) dispatch(c *cli.Client, path, routine string, i int, tc comparisonCase, row comparisonRow, hash string) error {
	job := &s.Jobs[i]
	if job.ID != "" {
		return nil
	}
	if job.Key != "" {
		var records []struct {
			ID  string `json:"id"`
			Key string `json:"idempotency_key"`
		}
		if err := comparisonGet(c, routine+"/run-records?limit=500", &records); err != nil {
			return fmt.Errorf("cannot check History. Repeat with the same --state: %w", err)
		}
		for _, r := range records {
			if r.Key != job.Key {
				continue
			}
			if job.ID != "" && job.ID != r.ID {
				return errors.New("multiple runs share a key. Check History before continuing")
			}
			job.ID = r.ID
		}
	} else {
		job.Key = s.key(i)
		if err := s.save(path, false); err != nil {
			return err
		}
		client := c.WithHeader("Idempotency-Key", job.Key).WithHeader("Prefer", "respond-async")
		resp, err := client.Post(routine+"/run", map[string]any{
			"inputs": tc.Inputs, "pinned_version": row.Version, "expected_definition_hash": hash,
			"metadata": map[string]string{"comparison_id": s.Batch, "case_id": tc.ID, "side": row.Side},
		})
		if err == nil {
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				var ack struct {
					ID string `json:"run_id"`
				}
				if cli.ReadJSON(resp, &ack) == nil {
					job.ID = ack.ID
				}
			} else {
				resp.Body.Close()
			}
		}
	}
	if job.ID == "" {
		return fmt.Errorf("start unconfirmed. Check History for key %s and repeat with the same --state to recover the run. Do not start a new batch", job.Key)
	}
	return s.save(path, false)
}

func waitComparison(cmd *cobra.Command, c *cli.Client, base, ws, slug, key, hash string, expected *string, row *comparisonRow) error {
	for {
		var run struct {
			ID        string   `json:"id"`
			Workspace string   `json:"workspace_id"`
			Slug      string   `json:"pipeline_slug"`
			Version   int      `json:"pipeline_version"`
			Hash      string   `json:"definition_hash"`
			Key       string   `json:"idempotency_key"`
			Status    string   `json:"status"`
			Output    *string  `json:"output"`
			Cost      *float64 `json:"cost_usd"`
			Duration  *int64   `json:"duration_ms"`
		}
		if err := comparisonGet(c, base+"/pipeline-runs/"+url.PathEscape(row.RunID), &run); err != nil {
			return fmt.Errorf("cannot read accepted run. Repeat with the same --state: %w", err)
		}
		if run.ID != row.RunID || run.Workspace != ws || run.Slug != slug || run.Version != row.Version || run.Hash != hash || run.Key != key {
			return errors.New("run identity or archived definition mismatch. Check History before continuing")
		}
		row.Status = strings.ToLower(run.Status)
		switch row.Status {
		case "completed", "failed", "cancelled", "interrupted", "dry_run":
			row.Cost, row.Duration = run.Cost, run.Duration
			if expected != nil && row.Status == "completed" {
				if run.Output == nil {
					return errors.New("missing output for exact comparison")
				}
				match := *expected == *run.Output
				row.Match = &match
			}
			return nil
		case "running", "in_progress", "queued":
			select {
			case <-cmd.Context().Done():
				return cmd.Context().Err()
			case <-time.After(2 * time.Second):
			}
		default:
			return fmt.Errorf("run %s needs attention. Check History and repeat with the same --state", row.RunID)
		}
	}
}
