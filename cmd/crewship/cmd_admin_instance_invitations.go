//go:build !clionly

package main

import (
	"fmt"
	"net/url"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

type instanceInvitation struct {
	ID            string `json:"id" yaml:"id"`
	WorkspaceID   string `json:"workspace_id" yaml:"workspace_id"`
	WorkspaceName string `json:"workspace_name" yaml:"workspace_name"`
	Email         string `json:"email" yaml:"email"`
	Role          string `json:"role" yaml:"role"`
	RoleMeaning   string `json:"role_meaning" yaml:"role_meaning"`
	Guest         bool   `json:"guest" yaml:"guest"`
	InvitedBy     string `json:"invited_by" yaml:"invited_by"`
	CreatedAt     string `json:"created_at" yaml:"created_at"`
	ExpiresAt     string `json:"expires_at" yaml:"expires_at"`
	Approved      bool   `json:"approved" yaml:"approved"`
	Account       string `json:"account" yaml:"account"`
}

const instanceInvitationsPath = "/api/v1/admin/instance/invitations"

var adminInstanceInvitationsCmd = &cobra.Command{
	Use:   "invitations",
	Short: "List the open invitations of every workspace",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthInstance()
		if err != nil {
			return err
		}
		list, err := readInstanceInvitations(client)
		if err != nil {
			return err
		}
		f := resolvedFormatter(cmd)
		rows := [][]string{}
		for _, i := range list {
			approved := "no"
			if i.Approved {
				approved = "yes"
			}
			rows = append(rows, []string{i.ID, i.Email, i.WorkspaceName, i.Role, i.InvitedBy, i.Account, approved, i.ExpiresAt})
		}
		return f.Auto(list, []string{"ID", "EMAIL", "WORKSPACE", "ROLE", "INVITED BY", "ACCOUNT", "APPROVED", "EXPIRES"}, rows)
	},
}

func readInstanceInvitations(client *cli.Client) ([]instanceInvitation, error) {
	resp, err := client.Get(instanceInvitationsPath)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var list []instanceInvitation
	return list, cli.ReadJSON(resp, &list)
}

var adminInstanceApproveInvitationCmd = &cobra.Command{
	Use:   "approve-invitation <invitation-id>",
	Short: "Approve an invitation after checking the person",
	Long: `Approves one open invitation. Check first, outside Crewship, that the address
belongs to the person who was meant. An account is created if there is none,
and its setup link is printed for you to hand over. The person joins the
workspace only by signing in and accepting.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthInstance()
		if err != nil {
			return err
		}
		list, err := readInstanceInvitations(client)
		if err != nil {
			return err
		}
		var inv *instanceInvitation
		for i := range list {
			if list[i].ID == args[0] {
				inv = &list[i]
			}
		}
		if inv == nil {
			return fmt.Errorf("no open invitation %q; see crewship admin instance invitations", args[0])
		}
		if yes, _ := cmd.Flags().GetBool("yes"); !yes {
			return fmt.Errorf("%s would join %q as %s, invited by %s. Check that the address belongs to the right person, then repeat with --yes",
				inv.Email, inv.WorkspaceName, inv.RoleMeaning, inv.InvitedBy)
		}
		var out struct {
			ID        string `json:"id" yaml:"id"`
			UserID    string `json:"user_id" yaml:"user_id"`
			Email     string `json:"email" yaml:"email"`
			SetupURL  string `json:"setup_url" yaml:"setup_url"`
			ExpiresAt string `json:"expires_at" yaml:"expires_at"`
		}
		if err := postJSON(client, instanceInvitationsPath+"/"+url.PathEscape(inv.ID)+"/approve",
			map[string]any{"workspace_id": inv.WorkspaceID, "email": inv.Email, "role": inv.Role}, &out); err != nil {
			return err
		}
		return resolvedFormatter(cmd).AutoHuman(out, func() {
			cli.PrintSuccess(fmt.Sprintf("Approved the invitation of %s to %q.", out.Email, inv.WorkspaceName))
			if out.SetupURL != "" {
				fmt.Printf("They have not set up their account yet. Hand them this link (valid until %s, shown once):\n  %s\n", out.ExpiresAt, out.SetupURL)
			}
			fmt.Println("They join by signing in, opening /join and accepting.")
		})
	},
}

func init() {
	adminInstanceApproveInvitationCmd.Flags().Bool("yes", false, "You have checked that the address belongs to the right person")
	adminInstanceCmd.AddCommand(adminInstanceInvitationsCmd, adminInstanceApproveInvitationCmd)
}
