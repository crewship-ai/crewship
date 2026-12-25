package main

import (
	"errors"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

var authSignupCmd = &cobra.Command{
	Use:   "signup <email> --full-name <name>",
	Short: "Request an account on a server with open registration",
	Long:  "Enter the password at the hidden prompt or provide one line on stdin. The server does not reveal whether the address was already registered.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := publicAccountClient(cmd)
		if err != nil {
			return err
		}
		name, _ := cmd.Flags().GetString("full-name")
		name = strings.TrimSpace(name)
		if len(name) < 2 {
			return errors.New("--full-name must contain at least two characters")
		}
		password, err := accountSecretReader(cmd)("Password")
		if err != nil {
			return err
		}
		if err := checkAccountPassword(password); err != nil {
			return err
		}
		return postPublicAccount(cmd, client, "/api/v1/auth/signup", map[string]string{
			"email": args[0], "full_name": name, "password": password,
		}, http.StatusAccepted, "Registration request accepted. Use crewship login to sign in.")
	},
}

func init() {
	authSignupCmd.Flags().String("full-name", "", "Your full name (required)")
	authCmd.AddCommand(authSignupCmd)
}
