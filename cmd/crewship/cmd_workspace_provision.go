package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/emailidentity"
)

// `crewship workspace member invite <email>` — the CLI half of the
// provisioning endpoint (API↔CLI parity, CLAUDE.md core rule #3).
//
// Distinct from `member add <user-id>`, which needs the person to already
// have an account, and from `workspace invite`, which writes an invitation
// row nobody delivers because no mailer is wired. This one creates the
// account if the email is new, adds the membership, and prints a setup link
// to hand over. The link is only for an instance administrator; from anybody
// else the request becomes an invitation.
var workspaceMemberInviteCmd = &cobra.Command{
	Use:   "invite <email>",
	Short: "Add someone by email, creating their account if needed",
	Long: "For an instance administrator: creates the account when the email is new,\n" +
		"adds it to the current workspace, and prints a one-time setup link to hand\n" +
		"over. For any other workspace OWNER or ADMIN: sends an invitation that the\n" +
		"person has to accept. It prints no link.\n" +
		"If the reply is lost, the CLI checks membership and role without issuing another link.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		role, _ := cmd.Flags().GetString("role")
		if role == "" {
			role = "MEMBER"
		}

		client := newAPIClient()
		wsID := client.GetWorkspaceID()
		body := map[string]any{"email": args[0], "role": role}
		if name, _ := cmd.Flags().GetString("full-name"); strings.TrimSpace(name) != "" {
			body["full_name"] = strings.TrimSpace(name)
		}
		if err := addGuestPolicy(cmd, body); err != nil {
			return err
		}
		confirmAdmin(cmd, body)
		if createOnly, _ := cmd.Flags().GetBool("create-only"); createOnly {
			if err := requireCreateOnlyProvision(client); err != nil {
				return err
			}
			body["create_only"] = true
		}
		verify := func() error { return verifyProvisionMembership(client, wsID, args[0], role) }
		resp, err := client.WithSinglePost().Post("/api/v1/workspaces/"+wsID+"/members/provision", body)
		if err != nil {
			return verify()
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusAccepted {
			return invitedInstead(cmd, resp)
		}
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusForbidden {
			return cli.CheckError(resp)
		}
		if resp.StatusCode != http.StatusCreated {
			resp.Body.Close()
			if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode != http.StatusConflict {
				return fmt.Errorf("member invite refused (HTTP %d)", resp.StatusCode)
			}
			return verify()
		}

		var out struct {
			UserID      string  `json:"user_id" yaml:"user_id"`
			Email       string  `json:"email" yaml:"email"`
			Role        string  `json:"role" yaml:"role"`
			CreatedUser *bool   `json:"created_user" yaml:"created_user"`
			SetupURL    *string `json:"setup_url" yaml:"setup_url"`
			ExpiresAt   string  `json:"expires_at" yaml:"expires_at"`
		}
		// Omitted or null fields cannot establish that the account is claimed.
		if err := cli.ReadJSON(resp, &out); err != nil ||
			emailidentity.Canonical(out.Email) != emailidentity.Canonical(args[0]) ||
			out.Role != strings.ToUpper(strings.TrimSpace(role)) ||
			out.CreatedUser == nil || out.SetupURL == nil || (*out.CreatedUser && *out.SetupURL == "") {
			return verify()
		}

		f := newFormatter()
		if !f.RoutesToHuman() {
			return f.Machine(out)
		}
		if f.Format == "quiet" {
			// Quiet identifies the member without disclosing the setup token.
			_, err := fmt.Fprintln(f.Writer, out.Email)
			return err
		}

		// Two independent facts come back, and this used to conflate them.
		// `created_user` says whether a row had to be made; `setup_url` says
		// whether there is a link to hand over. An account that EXISTS but is
		// unclaimed — no password, no linked provider, no verified address,
		// the exact shape this endpoint creates — answers false and a fresh
		// link, because re-issuing is how you recover a link that went astray
		// before it was used. Branching on `created_user` dropped that link on
		// the floor and told the operator the person signs in with a password
		// they do not have. See ProvisionMember for the claimed predicate.
		switch {
		case *out.CreatedUser:
			cli.PrintSuccess(fmt.Sprintf("Created %s as %s.", out.Email, out.Role))
		case *out.SetupURL != "":
			cli.PrintSuccess(fmt.Sprintf("Added %s as %s — the account existed but had never been set up, so here is a fresh link.", out.Email, out.Role))
		default:
			// Genuinely claimed: no link, and one would reset the credential
			// of somebody who is already using this account.
			cli.PrintSuccess(fmt.Sprintf("Added existing account %s as %s. They sign in with the credential they already have.", out.Email, out.Role))
			return nil
		}
		// Printed on its own line, unadorned, so it survives a copy-paste and
		// a pipe into another command. It is the only time it is shown.
		fmt.Println()
		fmt.Println(*out.SetupURL)
		fmt.Println()
		fmt.Printf("Send that link to %s — it expires %s and is shown only once.\n", out.Email, out.ExpiresAt)
		return nil
	},
}

func init() {
	addGuestPolicyFlags(workspaceMemberInviteCmd)
	addConfirmAdminFlag(workspaceMemberInviteCmd)
	workspaceMemberInviteCmd.Flags().String("full-name", "", "Display name for a new account (existing names stay unchanged)")
	workspaceMemberInviteCmd.Flags().String("role", "MEMBER", "Role to grant: ADMIN, MANAGER, MEMBER, VIEWER")
	workspaceMemberInviteCmd.Flags().Bool("create-only", false, "Reject existing accounts without changing their membership or setup tokens")
	workspaceMemberCmd.AddCommand(workspaceMemberInviteCmd)
}

// A roster can confirm current membership, never who added the account or
// whether a setup link is needed. Leave reissue to the guarded admin route.
func verifyProvisionMembership(client *cli.Client, wsID, email, role string) error {
	unknown := errors.New("invite outcome unknown; check workspace member list and role before any new invitation")
	resp, err := client.Get("/api/v1/workspaces/" + wsID + "/members")
	if err != nil {
		return unknown
	}
	defer resp.Body.Close()
	var members []workspaceMemberRow
	if resp.StatusCode != http.StatusOK || cli.ReadJSON(resp, &members) != nil {
		return unknown
	}
	var match *workspaceMemberRow
	for i := range members {
		if emailidentity.Canonical(members[i].email()) != emailidentity.Canonical(email) {
			continue
		}
		if match != nil {
			return unknown
		}
		match = &members[i]
	}
	if match == nil || match.Role == "" {
		return unknown
	}
	if match.Role != strings.ToUpper(strings.TrimSpace(role)) {
		return errors.New("membership exists with a different role; review workspace member list before making changes")
	}
	return errors.New("membership and requested role confirmed, but the invitation receipt is unavailable. Do not invite again. Only for an unclaimed account, ask an instance administrator to run crewship admin instance setup-link <email> to replace the old link. Claimed accounts use their existing sign-in")
}
