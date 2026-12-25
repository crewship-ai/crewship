package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

type artifactCommentRequest struct {
	Version     int64  `json:"version" yaml:"version"`
	Path        string `json:"path" yaml:"path"`
	Selector    string `json:"selector" yaml:"selector"`
	Quote       string `json:"quote" yaml:"quote"`
	Text        string `json:"text" yaml:"text"`
	SendToAgent bool   `json:"send_to_agent" yaml:"send_to_agent"`
}

func newPageArtifactCommentCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "comment <slug>", Args: cobra.ExactArgs(1), Short: "Comment on an exact version and selected element", RunE: func(cmd *cobra.Command, args []string) error {
		var body artifactCommentRequest
		body.Version, _ = cmd.Flags().GetInt64("version")
		body.Path, _ = cmd.Flags().GetString("path")
		body.Selector, _ = cmd.Flags().GetString("selector")
		body.Quote, _ = cmd.Flags().GetString("quote")
		body.Text, _ = cmd.Flags().GetString("text")
		body.SendToAgent, _ = cmd.Flags().GetBool("send-to-agent")
		for _, value := range []string{args[0], body.Path, body.Selector, body.Quote, body.Text} {
			if !utf8.ValidString(value) {
				return cli.WithExitCode(errors.New("artifact comment arguments must be valid UTF-8"), cli.ExitValidation)
			}
		}
		if body.Version < 1 || strings.TrimSpace(body.Path) == "" || strings.TrimSpace(body.Selector) == "" || strings.TrimSpace(body.Quote) == "" || strings.TrimSpace(body.Text) == "" {
			return cli.WithExitCode(errors.New("positive --version and nonempty --path, --selector, --quote and --text are required"), cli.ExitValidation)
		}
		wait, timeout, err := artifactCommentWaitRequested(cmd, body.SendToAgent)
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("idempotency-key") && (!body.SendToAgent || os.Getenv("CREWSHIP_AGENT_TOKEN") != "") {
			return cli.WithExitCode(errors.New("--idempotency-key requires a human --send-to-agent request"), cli.ExitValidation)
		}
		if wait {
			return artifactCommentDispatch(cmd, "project", args[0], body, timeout)
		}
		path := "/api/v1/pages/" + pagePathEscape(args[0]) + "/artifact/comments"
		if !body.SendToAgent || os.Getenv("CREWSHIP_AGENT_TOKEN") != "" {
			return artifactCLIRequest(cmd, "POST", path, body)
		}
		client, err := pageClient()
		if err != nil {
			return err
		}
		var receipt artifactQueuedComment
		raw, err := submitArtifactTask(cmd, client.WithContext(cmd.Context()), path, body, &receipt)
		if err != nil {
			return err
		}
		if receipt.Status != "pending" {
			return errors.New("The saved task is no longer pending. Check the comments before trying again.")
		}
		fmt.Fprintln(cmd.ErrOrStderr(), "task queued. It starts when its source chat receives the task message. Pass --wait to send it now, or use `crewship run --artifact-target`.")
		return pageEmitMachine(resolvedFormatter(cmd), raw, "{}")
	}}
	cmd.Flags().Int64("version", 0, "Exact selected project version")
	cmd.Flags().String("path", "", "Canonical file path in that version")
	cmd.Flags().String("selector", "", "Stable unique element ID selector, for example #artifact-heading")
	cmd.Flags().String("quote", "", "Selected element text from that exact version")
	cmd.Flags().String("text", "", "Requested change or comment")
	cmd.Flags().Bool("send-to-agent", false, "Queue an exact version-bound task for the agent")
	cmd.Flags().String("idempotency-key", "", "Reuse the original key when retrying a task submission")
	addArtifactCommentWaitFlags(cmd)
	return cmd
}

func submitArtifactTask(cmd *cobra.Command, client *cli.Client, path string, body artifactCommentRequest, receipt *artifactQueuedComment) (json.RawMessage, error) {
	given, _ := cmd.Flags().GetString("idempotency-key")
	key := newCLIIdempotencyKey(given)
	var raw json.RawMessage
	err := artifactJSONRequest(client.WithHeader("Idempotency-Key", key), http.MethodPost, path, body, &raw)
	var apiErr *cli.APIError
	if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 && apiErr.Status != http.StatusRequestTimeout {
		return nil, err
	}
	if err != nil || json.Unmarshal(raw, receipt) != nil || receipt.ID == "" || receipt.Version != body.Version || receipt.Status == "" {
		code := cli.ExitGeneric
		if err != nil {
			code = cli.ExitCodeFor(err)
		}
		return nil, cli.WithExitCode(fmt.Errorf("Task submission unconfirmed. Check the comments before retrying with the same arguments and --idempotency-key %s", shellArg(key)), code)
	}
	return raw, nil
}
