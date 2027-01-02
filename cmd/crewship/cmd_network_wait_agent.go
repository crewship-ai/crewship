package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// newNetworkWaitCommand registers the current agent run's wait for a refused
// host. It reads CREWSHIP_AGENT_TOKEN itself, so the agent never builds the
// authenticated request by hand (a quoted heredoc delimiter there sent the
// variable's name and the sidecar refused the wait).
func newNetworkWaitCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "network-wait",
		Short: "Wait for approval of a host the network policy refused (agent runs only)",
		Long:  "Registers the current agent run's wait for a host the crew's proxy refused. Crewship continues the chat after a person approves the site. Uses CREWSHIP_AGENT_TOKEN through the local sidecar; no human profile.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			host, _ := cmd.Flags().GetString("host")
			request, _ := cmd.Flags().GetString("request-id")
			host, request = strings.TrimSpace(host), strings.TrimSpace(request)
			if (host == "") == (request == "") || len(host) > 253 || len(request) > 128 || strings.ContainsAny(host+request, " \t\r\n/\x00") {
				return cli.WithExitCode(errors.New("give exactly one of --host or --request-id"), cli.ExitValidation)
			}
			endpoint, _ := cmd.Flags().GetString("sidecar")
			if err := validateAgentSidecarOrigin(endpoint); err != nil {
				return cli.WithExitCode(err, cli.ExitValidation)
			}
			token := os.Getenv("CREWSHIP_AGENT_TOKEN")
			if token == "" || strings.ContainsAny(token, " \r\n\t") {
				return cli.WithExitCode(errors.New("CREWSHIP_AGENT_TOKEN of the current agent run is required"), cli.ExitAuth)
			}
			body := map[string]string{"host": host}
			if request != "" {
				body = map[string]string{"request_id": request}
			}
			raw, err := json.Marshal(body)
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, endpoint+"/agent/run/network-wait", bytes.NewReader(raw))
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			resp, err := client.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			reply, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			if resp.StatusCode < 200 || resp.StatusCode > 299 {
				code := cli.ExitValidation
				if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
					code = cli.ExitAuth
				}
				return cli.WithExitCode(fmt.Errorf("network wait refused (%d): %s", resp.StatusCode, strings.TrimSpace(string(reply))), code)
			}
			var result map[string]any
			if json.Unmarshal(reply, &result) != nil {
				result = map[string]any{"status": "waiting_for_network"}
			}
			return resolvedFormatter(cmd).Machine(result)
		},
	}
	cmd.Flags().String("host", "", "The refused host, for example api.example.com")
	cmd.Flags().String("request-id", "", "The X-Crewship-Network-Request ID of the refusal, instead of --host")
	cmd.Flags().String("sidecar", "http://127.0.0.1:9119", "Local sidecar HTTP origin (loopback only)")
	return cmd
}

func init() { rootCmd.AddCommand(newNetworkWaitCommand()) }
