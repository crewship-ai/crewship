package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

func init() {
	var fromStdin, confirmGuest, switchWorkspace bool
	command := &cobra.Command{
		Use: "accept --token-stdin", Short: "Accept an invitation with proof read from standard input", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireAuth(); err != nil {
				return err
			}
			if !fromStdin {
				return fmt.Errorf("read invitation proof with --token-stdin; do not put it in command arguments")
			}
			input, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 8193))
			if err != nil {
				return fmt.Errorf("read invitation proof: %w", err)
			}
			token := strings.TrimSpace(string(input))
			if len(input) > 8192 || token == "" {
				return fmt.Errorf("invitation proof must be non-empty and at most 8192 bytes")
			}
			response, err := newAPIClient().Post("/api/v1/auth/invitation/accept", map[string]any{"token": token, "confirm_account_restriction": confirmGuest})
			if err != nil {
				return err
			}
			defer response.Body.Close()
			if err := cli.CheckError(response); err != nil {
				return err
			}
			var result struct {
				OK          bool   `json:"ok" yaml:"ok"`
				WorkspaceID string `json:"workspace_id,omitempty" yaml:"workspace_id,omitempty"`
			}
			if err := cli.ReadJSON(response, &result); err != nil {
				return err
			}
			if !result.OK {
				return fmt.Errorf("server did not confirm invitation acceptance")
			}
			message := "Invitation accepted. Refresh your workspace list to select it."
			if result.WorkspaceID != "" {
				message = fmt.Sprintf("Invitation accepted for workspace %q.", result.WorkspaceID)
			}
			if switchWorkspace {
				if result.WorkspaceID == "" {
					return fmt.Errorf("invitation accepted but no workspace ID was returned. Use crewship workspace use to select it")
				}
				local, err := cli.LoadConfig()
				if err != nil {
					return fmt.Errorf("invitation accepted for %q but could not read CLI settings: %w", result.WorkspaceID, err)
				}
				local.SetWorkspaceTarget(flagProfile, result.WorkspaceID)
				if err := cli.SaveConfig(local); err != nil {
					return fmt.Errorf("invitation accepted for %q but could not save the default workspace: %w", result.WorkspaceID, err)
				}
				message += " Saved as the default workspace."
			}
			return resolvedFormatter(cmd).AutoHuman(result, func() { cli.PrintSuccess(message) })
		},
	}
	command.Flags().BoolVar(&fromStdin, "token-stdin", false, "Read invitation proof from standard input (avoids shell history and process arguments)")
	command.Flags().BoolVar(&confirmGuest, "confirm-account-restriction", false, "Explicitly consent to Guest restrictions across all workspaces; OWNER/ADMIN accounts are refused")
	command.Flags().BoolVar(&switchWorkspace, "switch", false, "Save the accepted workspace as the default for this profile")
	workspaceInviteCmd.AddCommand(command)
}
