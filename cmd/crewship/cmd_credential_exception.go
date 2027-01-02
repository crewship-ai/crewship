package main

// `crewship credential exception approve|revoke` — the CLI counterpart of
// PUT/DELETE /api/v1/credentials/{credentialId}/agent-delivery/exception.
//
// An exception is an OWNER/ADMIN's written acceptance that an agent receives
// a credential in plaintext because it has no protected path. Approving needs
// a reason; revoking returns the credential to protected or refused. The
// server refuses SEALED and handle-only credentials and any caller that is not
// a signed-in person or an unrestricted operator token; the CLI only relays.

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

type credentialExceptionOut struct {
	CredentialID   string `json:"credential_id" yaml:"credential_id"`
	AgentDelivery  string `json:"agent_delivery" yaml:"agent_delivery"`
	Reason         string `json:"reason" yaml:"reason"`
	ApprovedBy     string `json:"approved_by" yaml:"approved_by"`
	ApprovedAt     string `json:"approved_at" yaml:"approved_at"`
	DeliveryMode   string `json:"delivery_mode" yaml:"delivery_mode"`
	DeliveryReason string `json:"delivery_reason" yaml:"delivery_reason"`
}

var credExceptionReason string

var credExceptionCmd = &cobra.Command{
	Use:   "exception",
	Short: "Approve or revoke plaintext delivery of a credential to agents",
	Long: `Approve or revoke an agent delivery exception.

A credential with no protected path (no sidecar proxy, no MCP gateway) is
refused to agents once credential delivery v2 is enforced. An exception is an
OWNER or ADMIN accepting, with a written reason, that the agent's process
receives the value in plaintext. Revoking it returns the credential to
protected or refused.

SEALED and handle-only credentials can never become an exception. Only a
signed-in OWNER/ADMIN or an unrestricted operator token can approve or revoke.`,
}

var credExceptionApproveCmd = &cobra.Command{
	Use:   "approve <name-or-id>",
	Short: "Allow agents to receive a credential in plaintext, with a reason",
	Example: `  crewship credential exception approve legacy-db --reason "vendor CLI reads it from env; no proxy support"
  crewship credential exception approve legacy-db --reason "..." --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		reason := strings.TrimSpace(credExceptionReason)
		if reason == "" {
			return fmt.Errorf("--reason is required: say why the agent must receive this credential in plaintext")
		}
		return runCredentialException(cmd, args[0], true, reason)
	},
}

var credExceptionRevokeCmd = &cobra.Command{
	Use:   "revoke <name-or-id>",
	Short: "Remove a credential's plaintext delivery exception",
	Example: `  crewship credential exception revoke legacy-db
  crewship credential exception revoke legacy-db --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runCredentialException(cmd, args[0], false, "")
	},
}

func runCredentialException(cmd *cobra.Command, ref string, approve bool, reason string) error {
	client, err := requireAuthAndWorkspace()
	if err != nil {
		return err
	}
	credID, err := resolveCredentialID(client, ref)
	if err != nil {
		return err
	}
	path := "/api/v1/credentials/" + credID + "/agent-delivery/exception"
	var resp *http.Response
	if approve {
		resp, err = client.Put(path, map[string]any{"reason": reason})
	} else {
		resp, err = client.Delete(path)
	}
	if err != nil {
		return err
	}
	if err := cli.CheckError(resp); err != nil {
		return err
	}
	var out credentialExceptionOut
	if err := cli.ReadJSON(resp, &out); err != nil {
		return err
	}
	return resolvedFormatter(cmd).AutoHuman(out, func() {
		if approve {
			cli.PrintSuccess(fmt.Sprintf("Exception approved for %s: agents receive it in plaintext.", ref))
		} else {
			cli.PrintSuccess(fmt.Sprintf("Exception revoked for %s.", ref))
		}
		mode := out.DeliveryMode
		if mode == "" {
			mode = "unknown"
		}
		fmt.Printf("Delivery mode: %s\n", mode)
		if out.DeliveryReason != "" {
			fmt.Printf("Why: %s\n", out.DeliveryReason)
		}
		if out.Reason != "" {
			fmt.Printf("Exception reason: %s (approved by %s at %s)\n", out.Reason, out.ApprovedBy, out.ApprovedAt)
		}
	})
}

func init() {
	credExceptionApproveCmd.Flags().StringVar(&credExceptionReason, "reason", "", "Why the agent must receive the value in plaintext (required, max 1000 characters)")
	credExceptionCmd.AddCommand(credExceptionApproveCmd)
	credExceptionCmd.AddCommand(credExceptionRevokeCmd)
	credentialCmd.AddCommand(credExceptionCmd)
}
