package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// The person's answer to an agent write that changes a document's original
// content, each route with a CLI caller:
//
//	crewship chat craft-confirmation <chat> <id>                GET  /api/v1/agents/{agentId}/chats/{chatId}/craft-confirmations/{confirmationId}
//	crewship chat craft-confirmation <chat> <id> --confirm|--cancel  POST /api/v1/agents/{agentId}/chats/{chatId}/craft-confirmations/{confirmationId}

type chatCraftConfirmationOut struct {
	ID          string `json:"id" yaml:"id"`
	PageID      string `json:"page_id" yaml:"page_id"`
	App         string `json:"app" yaml:"app"`
	Tool        string `json:"tool" yaml:"tool"`
	BaseVersion int64  `json:"base_version" yaml:"base_version"`
	Summary     string `json:"summary" yaml:"summary"`
	State       string `json:"state" yaml:"state"`
	ExpiresAt   string `json:"expires_at" yaml:"expires_at"`
	Version     int64  `json:"version,omitempty" yaml:"version,omitempty"`
	Reason      string `json:"reason,omitempty" yaml:"reason,omitempty"`
	Message     string `json:"message,omitempty" yaml:"message,omitempty"`
}

var chatCraftConfirmationCmd = &cobra.Command{
	Use:   "craft-confirmation <chat-id> <confirmation-id>",
	Short: "Show or answer an agent's request to change a document's original content",
	Long: `An agent's write that changes a Craft document's original content (deleting
PDF pages, replacing or redacting text …) runs only after the person whose
message started the run confirms it. The chat shows the question with
Confirm / Cancel; this command shows it and answers it the same way. On
--confirm Crewship makes the change at once and the answer names the new
version, or why nothing was changed.

Without --confirm or --cancel it only shows the question and its state
(pending, confirmed, declined, used, expired).

Examples:
  crewship chat craft-confirmation c_abc123 cfm_0123abcd
  crewship chat craft-confirmation c_abc123 cfm_0123abcd --confirm
  crewship chat craft-confirmation c_abc123 cfm_0123abcd --cancel --format json`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		for _, id := range args {
			if err := validateEntityCLIIdentifier(id); err != nil {
				return err
			}
		}
		confirm, _ := cmd.Flags().GetBool("confirm")
		cancel, _ := cmd.Flags().GetBool("cancel")
		if confirm && cancel {
			return apiValidation("use either --confirm or --cancel")
		}
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		agentID, err := resolveChatAgent(cmd, client, args[0])
		if err != nil {
			return err
		}
		path := "/api/v1/agents/" + url.PathEscape(agentID) + "/chats/" + url.PathEscape(args[0]) + "/craft-confirmations/" + url.PathEscape(args[1])
		var out chatCraftConfirmationOut
		if confirm || cancel {
			decision := "confirm"
			if cancel {
				decision = "cancel"
			}
			raw, _ := json.Marshal(map[string]string{"decision": decision})
			resp, err := client.Post(path, bytes.NewReader(raw))
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if err := cli.CheckError(resp); err != nil {
				return err
			}
			if err := cli.ReadJSON(resp, &out); err != nil {
				return err
			}
		} else {
			resp, err := client.Get(path)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if err := cli.CheckError(resp); err != nil {
				return err
			}
			if err := cli.ReadJSON(resp, &out); err != nil {
				return err
			}
		}
		return resolvedFormatter(cmd).AutoHuman(out, func() {
			line := fmt.Sprintf("%s: %s (%s, expires %s).", sanitizeTerminal(out.ID), sanitizeTerminal(out.Summary), sanitizeTerminal(out.State), sanitizeTerminal(out.ExpiresAt))
			switch {
			case out.Message != "":
				cli.PrintWarning(line + " " + sanitizeTerminal(out.Message))
			case out.Version > 0:
				cli.PrintSuccess(fmt.Sprintf("%s Saved as version %d.", line, out.Version))
			default:
				cli.PrintSuccess(line)
			}
		})
	},
}

func init() {
	chatCraftConfirmationCmd.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")
	chatCraftConfirmationCmd.Flags().Bool("confirm", false, "Confirm the change; Crewship makes it at once")
	chatCraftConfirmationCmd.Flags().Bool("cancel", false, "Decline the change")
	chatCmd.AddCommand(chatCraftConfirmationCmd)
}
