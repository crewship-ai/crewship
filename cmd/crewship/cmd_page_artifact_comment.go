package main

import (
	"encoding/json"
	"errors"
	"fmt"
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
		var raw json.RawMessage
		if err := artifactJSONRequest(client.WithContext(cmd.Context()), "POST", path, body, &raw); err != nil {
			var apiErr *cli.APIError
			if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 {
				return err
			}
			return cli.WithExitCode(errors.New("Task submission unconfirmed. Check the comments before trying again."), cli.ExitCodeFor(err))
		}
		var receipt artifactQueuedComment
		if json.Unmarshal(raw, &receipt) != nil || receipt.ID == "" || receipt.Version != body.Version || receipt.Status != "pending" {
			return errors.New("Task submission unconfirmed. Check the comments before trying again.")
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
	addArtifactCommentWaitFlags(cmd)
	return cmd
}
