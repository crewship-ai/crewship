package main

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// PendingInvite is an invitation as the server answers whoever sent it. Its
// code is never part of the answer. Exported: yaml.v3 cannot read an embedded
// struct that is not.
type PendingInvite struct {
	ID           string   `json:"id,omitempty" yaml:"id,omitempty"`
	InvitationID string   `json:"invitation_id,omitempty" yaml:"invitation_id,omitempty"`
	Status       string   `json:"status" yaml:"status"`
	Email        string   `json:"email" yaml:"email"`
	Role         string   `json:"role" yaml:"role"`
	ExpiresAt    string   `json:"expires_at" yaml:"expires_at"`
	Delivery     string   `json:"delivery" yaml:"delivery"`
	Contacts     []string `json:"contacts,omitempty" yaml:"contacts,omitempty"`
}

func (p PendingInvite) print() {
	cli.PrintSuccess(fmt.Sprintf("Invited %s as %s. They have no access until they accept.", p.Email, p.Role))
	if p.Delivery == "email" {
		fmt.Printf("The invitation is on its way to that address and is valid until %s.\n", p.ExpiresAt)
		return
	}
	who := "an instance administrator"
	if len(p.Contacts) > 0 {
		who = strings.Join(p.Contacts, ", ")
	}
	cli.PrintWarning(fmt.Sprintf("This server sends no email. Ask %s to check the person and approve the invitation: crewship admin instance invitations", who))
}

func addConfirmAdminFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("confirm-admin", false, "Confirm that the invited person is to administer the workspace (required with --role ADMIN)")
}

func confirmAdmin(cmd *cobra.Command, body map[string]any) {
	if yes, _ := cmd.Flags().GetBool("confirm-admin"); yes {
		body["confirm_admin"] = true
	}
}

// invitedInstead reads the answer to an account request from somebody who
// does not administer the instance: the person was invited, not added.
func invitedInstead(cmd *cobra.Command, resp *http.Response) error {
	var inv PendingInvite
	if err := cli.ReadJSON(resp, &inv); err != nil {
		return err
	}
	f := newFormatter()
	if !f.RoutesToHuman() {
		return f.Machine(inv)
	}
	if f.Format == "quiet" {
		_, err := fmt.Fprintln(f.Writer, inv.Email)
		return err
	}
	inv.print()
	return nil
}
