package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// Public account endpoints must not inherit a signed-in profile's identity.
func publicAccountClient(cmd *cobra.Command) (*cli.Client, error) {
	server := cli.EffectiveServer(flagServer, flagProfile, cliCfg)
	if server == "" {
		return nil, errors.New("specify the server with --server or configure the selected profile")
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
