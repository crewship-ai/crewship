package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

func checkAccountServer(cmd *cobra.Command, server string) error {
	u, err := url.Parse(strings.TrimSpace(server))
	if err != nil || u.User != nil {
		return errors.New("use a valid server URL without embedded credentials")
	}
	return preflightServerURL(cmd.ErrOrStderr(), server)
}

func checkAccountPassword(password string) error {
	if utf8.RuneCountInString(password) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	if len(password) > 72 {
		return errors.New("password must be at most 72 bytes")
	}
	return nil
}

// Public account endpoints must not inherit a signed-in profile's identity.
func publicAccountClient(cmd *cobra.Command) (*cli.Client, error) {
	server := cli.EffectiveServer(flagServer, flagProfile, cliCfg)
	if server == "" {
		return nil, errors.New("specify the server with --server or configure the selected profile")
	}
	if err := checkAccountServer(cmd, server); err != nil {
		return nil, err
	}
	c := cli.NewClient(strings.TrimRight(server, "/"), "", "").WithContext(cmd.Context())
	c.HTTPClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return c, nil
}

var systemSetupStatusCmd = &cobra.Command{
	Use:   "setup-status",
	Short: "Check first-admin setup and public registration before signing in",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := publicAccountClient(cmd)
		if err != nil {
			return err
		}
		resp, err := client.Get("/api/v1/system/setup-status")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var status struct {
			NeedsBootstrap *bool `json:"needs_bootstrap" yaml:"needs_bootstrap"`
			AllowSignup    *bool `json:"allow_signup" yaml:"allow_signup"`
		}
		if err := cli.ReadJSON(resp, &status); err != nil {
			return err
		}
		if status.NeedsBootstrap == nil || status.AllowSignup == nil {
			return errors.New("incomplete server setup status")
		}
		return resolvedFormatter(cmd).AutoDetail(status, [][]string{
			{"First admin needed", fmt.Sprint(*status.NeedsBootstrap)},
			{"Public registration enabled", fmt.Sprint(*status.AllowSignup)},
		})
	},
}

func init() {
	systemCmd.AddCommand(systemSetupStatusCmd)
}
