//go:build !clionly

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/database"
)

// newDoctorSetupLinksCmd shows before an upgrade what the upgrade will do.
func newDoctorSetupLinksCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "setup-links",
		Short: "Show which accounts the upgrade suspends or lists (read-only, run it before upgrading)",
		Long: `Reads the local database and changes nothing. Run it with the new version
before the server starts with it.

Earlier versions handed the link that sets a person's first password to whoever
added them to a workspace. The upgrade suspends an account that can be used and
that is known to have been in two or more workspaces, when such a link is on
record or a membership has no record of how it began. It only lists the others.
A suspended person signs in again after an instance administrator checks them
and renews their access.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmdContext(cmd), time.Minute)
			defer cancel()
			db, err := openLocalDBReadOnly(ctx)
			if err != nil {
				return err
			}
			defer db.Close()
			accounts, err := database.SetupLinkAccounts(ctx, db)
			if err != nil {
				return err
			}
			administrator, err := database.AdministratorLeft(ctx, db, accounts)
			if err != nil {
				return err
			}
			report := struct {
				// Whether an instance administrator can sign in after the upgrade.
				AdministratorLeft database.AdministratorSignIn `json:"administrator_left" yaml:"administrator_left"`
				RestoreCommand    string                       `json:"restore_command" yaml:"restore_command"`
				// Needed as well when administrator_left is none_named.
				NameCommand string                      `json:"name_administrator_command" yaml:"name_administrator_command"`
				Accounts    []database.SetupLinkAccount `json:"accounts" yaml:"accounts"`
			}{administrator, database.RestoreAccountCommand, database.NameAdministratorCommand, accounts}
			return resolvedFormatter(cmd).AutoHuman(report, func() { printSetupLinkAccounts(cmd, administrator, accounts) })
		},
	}
}

func printSetupLinkAccounts(cmd *cobra.Command, administrator database.AdministratorSignIn, accounts []database.SetupLinkAccount) {
	out := cmd.OutOrStdout()
	if !slices.ContainsFunc(accounts, func(a database.SetupLinkAccount) bool { return a.Suspend }) {
		administrator = database.AdministratorSignsIn // nothing changes for them
	}
	switch administrator {
	case database.AdministratorUnconfirmed:
		fmt.Fprintf(out, "After the upgrade the instance administrators who are left sign in only through another service, which was not checked. Have access to this machine ready. If none of them gets in, stop the server and run there:\n  %s\n\n", database.RestoreAccountCommand)
	case database.NoAdministratorNamed:
		fmt.Fprintf(out, "AFTER THE UPGRADE THERE IS NO INSTANCE ADMINISTRATOR. Have access to this machine ready. %s\n\n", database.NameAdministratorAdvice)
	case database.NoAdministratorSignsIn:
		fmt.Fprintf(out, "AFTER THE UPGRADE NO INSTANCE ADMINISTRATOR CAN SIGN IN. Have access to this machine ready. With the server stopped, run there:\n  %s\n\n", database.RestoreAccountCommand)
	}
	if len(accounts) == 0 {
		fmt.Fprintln(out, "The upgrade suspends and lists nobody.")
		return
	}
	for _, group := range []struct {
		suspend bool
		title   string
	}{{true, "Suspended by the upgrade"}, {false, "Only listed, they keep their access"}} {
		var lines []string
		for _, a := range accounts {
			if a.Suspend != group.suspend {
				continue
			}
			line := fmt.Sprintf("  %s: %s, %d workspace(s)", a.Email, linkEvidence[a.Evidence], len(a.Workspaces))
			if a.Administrator {
				line += ", instance administrator"
			}
			lines = append(lines, line)
		}
		if len(lines) > 0 {
			fmt.Fprintf(out, "%s (%d):\n%s\n", group.title, len(lines), strings.Join(lines, "\n"))
		}
	}
}

var linkEvidence = map[string]string{
	database.LinkToWorkspace:     "a workspace received the first sign-in link",
	database.LinkToAdministrator: "an instance administrator received the first sign-in link",
	database.LinkUnrecorded:      "cannot be verified, a membership has no record of how it began",
}

// checkAccountReviews reminds of them until each person has been checked.
func checkAccountReviews(ctx context.Context) checkResult {
	const name = "suspended accounts"
	db, err := openLocalDBReadOnly(ctx)
	if errors.Is(err, errNoLocalDB) {
		return checkResult{name: name, status: "INFO", detail: "no local database"}
	}
	if err != nil {
		return checkResult{name: name, status: "WARN", detail: "could not open local DB"}
	}
	defer db.Close()
	lines, err := database.OpenAccountReviews(ctx, db)
	if err != nil {
		return checkResult{name: name, status: "WARN", detail: "could not read them: " + err.Error()}
	}
	if len(lines) == 0 {
		return checkResult{name: name, status: "PASS", detail: "nobody waits to be checked after the upgrade"}
	}
	return checkResult{name: name, status: "WARN", detail: lines[0], hint: strings.Join(lines[1:], " ")}
}

func init() { doctorCmd.AddCommand(newDoctorSetupLinksCmd()) }
