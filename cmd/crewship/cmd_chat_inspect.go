package main

import (
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/spf13/cobra"
)

func newChatContentRequestCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "content-request <agent-id> <chat-id> <request-id>",
		Short: "Read an agent's request to add content in your private chat",
		Long:  "Read the server's request, eligible pages and current permission. Only a signed-in person can allow or decline on the chat card in the web app.",
		Args:  cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, id := range args {
				if err := validateEntityCLIIdentifier(id); err != nil {
					return err
				}
			}
			return printChatResult(cmd, "/api/v1/agents/"+url.PathEscape(args[0])+"/chats/"+url.PathEscape(args[1])+"/content-requests/"+url.PathEscape(args[2]))
		},
	}
}

func newChatArtifactRefsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "artifact-refs <chat-id>",
		Short: "List artifacts visible to you in a chat, oldest first",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			limit, _ := cmd.Flags().GetInt("limit")
			if limit < 1 || limit > 100 {
				return apiValidation("--limit must be between 1 and 100")
			}
			if err := validateEntityCLIIdentifier(args[0]); err != nil {
				return err
			}
			q := url.Values{"limit": {fmt.Sprint(limit)}}
			if cursor, _ := cmd.Flags().GetString("cursor"); cursor != "" {
				q.Set("cursor", cursor)
			}
			return printChatResult(cmd, "/api/v1/chats/"+url.PathEscape(args[0])+"/artifact-refs?"+q.Encode())
		},
	}
	cmd.Flags().Int("limit", 100, "Maximum references to return (1–100)")
	cmd.Flags().String("cursor", "", "Opaque next_cursor from the preceding response")
	return cmd
}

func newChatRunAuditCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run-audit <chat-id> <run-id>",
		Short: "Read a private run audit visible to the chat audience",
		Long:  "Read the run's archive status and available events. Output may contain private chat content. Use --sheet-only to omit the event transcript.",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, id := range args {
				if err := validateEntityCLIIdentifier(id); err != nil {
					return err
				}
			}
			path := "/api/v1/chats/" + url.PathEscape(args[0]) + "/runs/" + url.PathEscape(args[1]) + "/audit"
			if only, _ := cmd.Flags().GetBool("sheet-only"); only {
				path += "?sheet_only=1"
			}
			client, err := requireAuthAndWorkspace()
			if err != nil {
				return err
			}
			if resolvedFormat(cmd) == "quiet" {
				var audit struct {
					Status string `json:"status" yaml:"status"`
				}
				if err := getJSON(client, path, &audit); err != nil {
					return err
				}
				_, err := fmt.Fprintln(cmd.OutOrStdout(), audit.Status)
				return err
			}
			// Preserve event numbers exactly when rendering the audit as JSON.
			var audit json.RawMessage
			if err := getJSON(client, path, &audit); err != nil {
				return err
			}
			return apiStructuredOutput(cmd, audit)
		},
	}
	cmd.Flags().Bool("sheet-only", false, "Request Sheet changes and status without archived events")
	return cmd
}

func newChatNetworkRequestsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "network-requests <chat-id>",
		Short: "List network requests and approval status visible in this chat",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateEntityCLIIdentifier(args[0]); err != nil {
				return err
			}
			return printChatResult(cmd, "/api/v1/chats/"+url.PathEscape(args[0])+"/network-requests")
		},
	}
}

func printChatResult(cmd *cobra.Command, path string) error {
	client, err := requireAuthAndWorkspace()
	if err != nil {
		return err
	}
	var result any
	if err := getJSON(client, path, &result); err != nil {
		return err
	}
	return resolvedFormatter(cmd).Machine(result)
}

func init() {
	chatCmd.AddCommand(newChatContentRequestCommand(), newChatArtifactRefsCommand(), newChatRunAuditCommand(), newChatNetworkRequestsCommand())
}
