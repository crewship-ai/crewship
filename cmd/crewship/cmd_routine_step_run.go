package main

// Routine step-run subcommand. The "unit test for one step": execute a
// single step — agent_run, http, script, or transform (#1423 item 3
// widened this beyond agent_run only) — against a supplied input fixture:
// no DAG, no upstream steps, no persisted run record — and print its
// output + validation verdict (+ cost, for agent_run). Closes the
// recurring-cost half of the debug loop that dry-run (no execution) and a
// full run (~8 min, real tokens) leave open — and for http/script/
// transform, which never had a "run just this step" option at all before
// item 3, since they're deterministic and token-zero, the cheapest steps
// to unit-test are the ones this used to skip. See POST
// /pipelines/{slug}/step_run.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

var (
	stepRunInput        string
	stepRunOutputs      string
	stepRunTierOverride string
)

var routineStepRunCmd = &cobra.Command{
	Use:   "step-run <slug> <step>",
	Short: "Execute one step live using supplied inputs, without the full pipeline",
	Long: `Run a SINGLE step of a routine live against supplied input data —
no upstream steps, no DAG, no persisted run record — and print its output +
validation verdict (+ cost, for agent_run).

External writes and model costs can occur. If the result is unknown, check
the external system first. The CLI blocks another execution of this step
under the same local configuration until you supply --confirm-repeat with
the attempt ID shown in the warning. Confirmation starts a new live execution.

Supports agent_run, http, script, and transform steps (#1423 item 3 — the
"unit test for a step" used to cover only agent_run, leaving the cheapest,
most deterministic step types impossible to debug without running the
whole pipeline). wait, notify, call_pipeline, and code aren't supported —
they either have side effects step-run's isolation can't make sense of, or
(code) need container wiring this doesn't have yet.

  crewship routine step-run parse-invoice extract --input @sample.json
  crewship routine step-run reconcile-invoices reconcile \
    --input @sample.json --outputs @upstream.json
  crewship routine step-run parse-invoice extract --input '{"name":"a.pdf"}' --tier-override fast
  crewship routine step-run fetch-and-transform normalize --input @raw.json   # transform step
  crewship routine step-run notify-webhook post-it --input @payload.json     # http step

--input is a JSON object (the step's inputs fixture), inline or @file.json.
--outputs seeds upstream {{ steps.X.output }} refs — a JSON object mapping
step_id → that step's output (string, or any JSON value; objects are
stringified). Most non-first steps consume an upstream output, so without it
the ref renders empty and the command warns that you're debugging against
different input than a real run.
--tier-override swaps the step's tier (trivial|fast|moderate|smart) for cheap
structural iteration on an agent_run step; a step-level model_override still
wins. Ignored for http/script/transform (no tier to override).

An http step-run still goes through the real egress/SSRF guard — it's not a
lighter-weight check, and a script step-run still executes for real, in the
crew's container (real side effects; only the "this belongs to a run"
bookkeeping is skipped).`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		slug, stepID := args[0], args[1]
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		inputs, err := parseInputFixture(stepRunInput)
		if err != nil {
			return err
		}
		outputs, err := parseOutputsFixture(stepRunOutputs)
		if err != nil {
			return err
		}

		client := newAPIClient()
		confirm, _ := cmd.Flags().GetString("confirm-repeat")
		res, err := runLiveStep(client, slug, stepID, confirm, func() (*cli.StepRunResult, error) {
			return client.WithSinglePost().StepRunRoutine(cmd.Context(), slug, stepID, inputs, outputs, stepRunTierOverride)
		})
		if err != nil {
			return err
		}

		// Older servers omit this field; step-run has always executed live.
		res.ExecutionMode = "live"
		f := resolvedFormatter(cmd)
		switch f.Format {
		case "json":
			return f.JSON(res)
		case "yaml":
			return f.YAML(res)
		case "ndjson":
			return f.NDJSON(res)
		}

		// Human view: verdict + resolved model line, cost line, then the
		// full deliverable (like `routine result` / `logs --show-outputs`).
		verdict := "PASS"
		if !res.Valid {
			verdict = "FAIL"
		}
		// Adapter/Model/token counts are agent_run-only — the server leaves
		// them zero-valued for http/script/transform (#1423 item 3), so the
		// human view drops that clause entirely instead of printing a
		// misleading "[ ]" / "0→0 tok".
		if res.Adapter != "" || res.Model != "" {
			fmt.Printf("Step %s (%s) → %s  [%s %s]\n", res.StepID, res.StepType, verdict, res.Adapter, res.Model)
			cost := ""
			if res.CostUSD != nil {
				cost = fmt.Sprintf("cost $%.4f · ", *res.CostUSD)
			}
			fmt.Printf("  %s%d→%d tok · %dms · live execution (no run record)\n",
				cost, res.TokensIn, res.TokensOut, res.DurationMs)
		} else {
			fmt.Printf("Step %s (%s) → %s\n", res.StepID, res.StepType, verdict)
			fmt.Printf("  %dms · live execution (no run record)\n", res.DurationMs)
		}
		if !res.Valid && res.ValidationReason != "" {
			fmt.Printf("  validation: %s\n", res.ValidationReason)
		}
		// Loud, up-front warnings: an unseeded upstream ref means you're
		// debugging a prompt that never saw production's real input.
		for _, warn := range res.Warnings {
			fmt.Printf("  ⚠ %s\n", warn)
		}
		fmt.Println("\nOutput:")
		fmt.Println(indent(prettyOutput(res.Output), "  "))
		return nil
	},
}

// A step has no server-side run record. Keep a local marker even across a
// crash, without persisting inputs, upstream outputs or model responses.
func runLiveStep(client *cli.Client, slug, step, confirm string, run func() (*cli.StepRunResult, error)) (*cli.StepRunResult, error) {
	path, lease, err := lockCommandAttempt(client, "step-run", slug, step)
	if errors.Is(err, errAttemptIdentity) {
		return nil, fmt.Errorf("%w. No step executed. Check external effects before confirming a pending attempt with --confirm-repeat <attempt-id>", err)
	}
	if err != nil {
		return nil, err
	}
	defer lease.Close()
	var previous string
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if confirm != "" {
			return nil, errors.New("no matching unresolved step attempt; nothing executed")
		}
	case err != nil || json.Unmarshal(raw, &previous) != nil || len(previous) != 32:
		return nil, invalidCommandAttempt(path)
	default:
		if _, err := hex.DecodeString(previous); err != nil {
			return nil, invalidCommandAttempt(path)
		}
		if previous != confirm {
			return nil, unknownStepOutcome(previous)
		}
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	id := hex.EncodeToString(nonce[:])
	if err := saveCommandAttempt(path, id); err != nil {
		return nil, err
	}
	result, err := run()
	var mismatch *cli.ServerMismatchError
	var missing *cli.WorkspaceNotFoundError
	var apiErr *cli.APIError
	local := errors.As(err, &mismatch) || errors.As(err, &missing)
	refused := errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 && apiErr.Status != 408
	if local || refused {
		// A refusal says nothing about an earlier, uncertain execution.
		if previous != "" {
			if restoreErr := saveCommandAttempt(path, previous); restoreErr != nil {
				return nil, fmt.Errorf("step refused; unable to restore the previous warning in %q; check external effects before proceeding", path)
			}
		} else if cleanupErr := clearCommandAttempt(path, "step refused"); cleanupErr != nil {
			return nil, cleanupErr
		}
		if local {
			return nil, err
		}
		return nil, fmt.Errorf("step-run refused (HTTP %d)", apiErr.Status)
	}
	if err != nil || result == nil || result.StepID != step || result.StepType == "" {
		return nil, unknownStepOutcome(id)
	}
	if err := clearCommandAttempt(path, "live step completed"); err != nil {
		return nil, err
	}
	return result, nil
}

func unknownStepOutcome(id string) error {
	return fmt.Errorf("live step outcome unknown (attempt %s); no server run record exists. Check external writes and model charges. Only to execute again, use --confirm-repeat %s", id, id)
}

// parseInputFixture reads the --input fixture: an inline JSON object, or
// @file.json. Empty is allowed (a step with no {{ inputs.* }} refs). The
// fixture must be a JSON object — the shape `{{ inputs.X }}` resolves against.
func parseInputFixture(spec string) (map[string]any, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	raw := spec
	if strings.HasPrefix(spec, "@") {
		b, err := os.ReadFile(spec[1:])
		if err != nil {
			return nil, fmt.Errorf("read fixture %q: %w", spec[1:], err)
		}
		raw = string(b)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("--input must be a JSON object (inline or @file.json): %w", err)
	}
	return m, nil
}

// parseOutputsFixture reads the --outputs fixture: a JSON object mapping
// upstream step_id → that step's output, inline or @file.json. Values are
// coerced to the raw string a step output actually is — a string passes
// through verbatim; any other JSON value is re-serialized (so an object
// fixture becomes the JSON text the downstream prompt would see). Empty is
// allowed (a first step, or one with no {{ steps.* }} refs).
func parseOutputsFixture(spec string) (map[string]string, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	raw := spec
	if strings.HasPrefix(spec, "@") {
		b, err := os.ReadFile(spec[1:])
		if err != nil {
			return nil, fmt.Errorf("read outputs fixture %q: %w", spec[1:], err)
		}
		raw = string(b)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("--outputs must be a JSON object of step_id → output (inline or @file.json): %w", err)
	}
	out := make(map[string]string, len(m))
	for stepID, v := range m {
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			out[stepID] = s // it was a JSON string — use it verbatim
		} else {
			out[stepID] = string(v) // object/array/number — pass the JSON text
		}
	}
	return out, nil
}

func init() {
	routineStepRunCmd.Flags().StringVar(&stepRunInput, "input", "", "input fixture: JSON object inline or @file.json")
	routineStepRunCmd.Flags().StringVar(&stepRunOutputs, "outputs", "", "seed upstream {{ steps.X.output }}: JSON object step_id→output, inline or @file.json")
	routineStepRunCmd.Flags().StringVar(&stepRunTierOverride, "tier-override", "", "override the step tier (trivial|fast|moderate|smart)")
	routineStepRunCmd.Flags().String("confirm-repeat", "", "Confirm a new live execution after checking the named unresolved attempt")
	pipelineCmd.AddCommand(routineStepRunCmd)
}
