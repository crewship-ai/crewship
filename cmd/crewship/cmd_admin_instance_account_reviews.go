//go:build !clionly

package main

import (
	"cmp"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

type accountReview struct {
	UserID        string   `json:"user_id" yaml:"user_id"`
	Email         string   `json:"email" yaml:"email"`
	FullName      string   `json:"full_name" yaml:"full_name"`
	Result        string   `json:"result" yaml:"result"`
	Evidence      string   `json:"evidence" yaml:"evidence"`
	Administrator bool     `json:"instance_administrator" yaml:"instance_administrator"`
	Workspaces    []string `json:"workspaces" yaml:"workspaces"`
	// Suspended by an administrator too, for a reason of their own.
	OtherwiseSuspended bool   `json:"otherwise_suspended" yaml:"otherwise_suspended"`
	SuspendedReason    string `json:"suspended_reason" yaml:"suspended_reason"`
}

const accountReviewsPath = "/api/v1/admin/instance/account-reviews"

var adminInstanceAccountReviewsCmd = &cobra.Command{
	Use:   "account-reviews",
	Short: "List the accounts to check after the upgrade",
	Long: `Earlier versions handed the link that sets a first password to whoever added
the person to a workspace. SUSPENDED accounts cannot sign in until you check
the person and run renew-access. LISTED ones keep their access. The
last column gives an administrator's own reason, which renew-access keeps.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthInstance()
		if err != nil {
			return err
		}
		list, err := readAccountReviews(client)
		if err != nil {
			return err
		}
		rows := [][]string{}
		for _, a := range list {
			reason := ""
			if a.OtherwiseSuspended {
				reason = cmp.Or(a.SuspendedReason, "no reason given")
			}
			rows = append(rows, []string{a.Email, strings.ToUpper(a.Result), a.Evidence, strings.Join(a.Workspaces, ", "), reason})
		}
		return resolvedFormatter(cmd).Auto(list, []string{"EMAIL", "STATE", "FIRST LINK", "WORKSPACES", "ADMINISTRATOR SUSPENDED IT"}, rows)
	},
}

func readAccountReviews(client *cli.Client) ([]accountReview, error) {
	resp, err := client.Get(accountReviewsPath)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	var list []accountReview
	return list, cli.ReadJSON(resp, &list)
}

func newSettleReviewCmd(use, decision, short, long, warning string) *cobra.Command {
	cmd := &cobra.Command{Use: use + " <email>", Short: short, Long: long, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthInstance()
		if err != nil {
			return err
		}
		list, err := readAccountReviews(client)
		if err != nil {
			return err
		}
		var review *accountReview
		for i := range list {
			if strings.EqualFold(list[i].Email, args[0]) {
				review = &list[i]
			}
		}
		if review == nil {
			return fmt.Errorf("%s is not waiting to be checked; see crewship admin instance account-reviews", args[0])
		}
		if yes, _ := cmd.Flags().GetBool("yes"); !yes {
			return fmt.Errorf("%s Repeat with --yes", fmt.Sprintf(warning, review.Email))
		}
		var out struct {
			UserID    string `json:"user_id" yaml:"user_id"`
			Email     string `json:"email" yaml:"email"`
			SetupURL  string `json:"setup_url" yaml:"setup_url"`
			ExpiresAt string `json:"expires_at" yaml:"expires_at"`
			Suspended bool   `json:"suspended" yaml:"suspended"`
		}
		if err := postJSON(client, accountReviewsPath+"/"+url.PathEscape(review.UserID), map[string]string{"email": review.Email, "decision": decision}, &out); err != nil {
			return err
		}
		return resolvedFormatter(cmd).AutoHuman(out, func() {
			if out.Suspended {
				cli.PrintSuccess(fmt.Sprintf("Everything that signed in as %s is out. An administrator had suspended the account, so it stays suspended.", out.Email))
				fmt.Printf("To let them in:\n  crewship admin instance reactivate %[1]s\n  crewship admin instance setup-link %[1]s\n", out.Email)
				return
			}
			if out.SetupURL == "" {
				cli.PrintSuccess(fmt.Sprintf("%s keeps their access and is off the list.", out.Email))
				return
			}
			cli.PrintSuccess(fmt.Sprintf("Everything that signed in as %s is out. They choose a new password with this link.", out.Email))
			fmt.Printf("Hand it to them yourself (valid until %s, shown once):\n  %s\n", out.ExpiresAt, out.SetupURL)
		})
	}}
	cmd.Flags().Bool("yes", false, "You have checked the person")
	return cmd
}

func init() {
	adminInstanceCmd.AddCommand(adminInstanceAccountReviewsCmd,
		newSettleReviewCmd("renew-access", "renew", "Let a checked person in again with a new password",
			"Ends the password, linked sign-ins, sessions and CLI tokens of the account, lifts the\nsuspension by the upgrade and prints a new setup link. An account that an administrator\nsuspended stays suspended. Check first, outside Crewship, that you\nare handing it to the right person.",
			"The password, sessions and CLI tokens of %s end and you get a new setup link. Check that you hand it to the right person."),
		newSettleReviewCmd("keep-access", "keep", "Take a listed account off the list, unchanged",
			"For an account that is only listed. It keeps its password and its sessions.",
			"%s keeps the password and sessions they have. Do this only when you know that the person set that password."))
}
