package main

// GET /api/v1/mooring/apps mooring apps
// POST /api/v1/mooring/documents mooring create
// GET /api/v1/pages/{slug}/mooring mooring read
// POST /api/v1/pages/{slug}/mooring/commands mooring command
// POST /api/v1/pages/{slug}/mooring/mandates mooring admit
// DELETE /api/v1/pages/{slug}/mooring/mandates/{mandate} mooring revoke
// POST /api/v1/internal/mooring mooring agent
// POST /api/v1/pages/{slug}/mooring/session mooring session
// POST /api/v1/pages/{slug}/mooring/session/reauthorize mooring session --reauthorize
// POST /api/v1/pages/{slug}/mooring/command-session mooring command-session
// GET /api/v1/pages/{slug}/mooring/ws mooring connect
// GET /api/v1/pages/{slug}/mooring/provenance mooring provenance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/crewship-ai/crewship/internal/appengine"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

func newMooringCommand() *cobra.Command {
	root := &cobra.Command{Use: "mooring", Short: "Manifest-driven experimental application documents"}
	short := map[string]string{
		"apps":            "List the installed document applications and their commands",
		"create":          "Create an empty private document of an installed application",
		"read":            "Read a document's manifest and its last confirmed state",
		"command":         "Change a document with one command; keep the same packet for a retry",
		"admit":           "Allow one agent run to use one declared command on a document",
		"revoke":          "Withdraw a permission given with admit",
		"session":         "Request a live editing session, or refresh one with --reauthorize",
		"command-session": "Open a native command editor session (experimental, default-off profile)",
		"provenance":      "List recent agent edits to a non-private Word document and their source chat and message IDs",
	}
	for _, op := range []string{"apps", "create", "read", "command", "admit", "revoke", "session", "command-session", "provenance"} {
		operation := op
		cmd := &cobra.Command{Use: op, Short: short[op], Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			client, e := humanWorkbookClient()
			if e != nil {
				return e
			}

			var response *http.Response
			var raw []byte
			if operation == "create" || operation == "command" || operation == "admit" || operation == "session" || operation == "command-session" {
				raw, e = workbookInput(cmd)
				if e != nil {
					return e
				}
			}
			switch operation {
			case "apps":
				response, e = client.Get("/api/v1/mooring/apps")
			case "provenance":
				response, e = client.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/mooring/provenance")
			case "read":
				response, e = client.Get("/api/v1/pages/" + pagePathEscape(args[0]) + "/mooring")
			case "create":
				response, e = client.Post("/api/v1/mooring/documents", json.RawMessage(raw))
			case "command":
				response, e = client.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/mooring/commands", json.RawMessage(raw))
			case "session":
				if reauthorize, _ := cmd.Flags().GetBool("reauthorize"); reauthorize {
					// Same-origin browser transport maintenance: the host
					// requires Origin to equal its own public origin.
					client, e = mooringSameOriginClient(client)
					if e != nil {
						return e
					}
					response, e = client.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/mooring/session/reauthorize", bytes.NewReader(raw))
					break
				}
				response, e = client.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/mooring/session", bytes.NewReader(raw))
			case "command-session":
				client, e = mooringSameOriginClient(client)
				if e != nil {
					return e
				}
				response, e = client.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/mooring/command-session", bytes.NewReader(raw))
			case "admit":
				response, e = client.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/mooring/mandates", json.RawMessage(raw))
			case "revoke":
				response, e = client.Delete("/api/v1/pages/" + pagePathEscape(args[0]) + "/mooring/mandates/" + url.PathEscape(args[1]))
			}

			if e != nil {
				return e
			}
			return printPageArtifactResponse(cmd, response)
		}}
		if op == "apps" || op == "create" {
			cmd.Args = cobra.NoArgs
		} else {
			cmd.Use += " <page-slug|@ID>"
		}
		if op == "revoke" {
			cmd.Args = cobra.ExactArgs(2)
			cmd.Use += " <mandate>"
		}
		if op == "create" || op == "command" || op == "admit" || op == "session" || op == "command-session" {
			cmd.Flags().String("file", "", "Exact JSON packet; - reads stdin")
		}
		if op == "session" {
			cmd.Flags().Bool("reauthorize", false, "Refresh a still-live joined connection: --file holds {\"connection_ref\":…}")
		}
		root.AddCommand(cmd)
	}
	root.AddCommand(newMooringConnectCommand(), newMooringTaskCommand())
	agent := &cobra.Command{Use: "agent", Args: cobra.NoArgs, Short: "Run an explicitly admitted generic application command", RunE: func(cmd *cobra.Command, _ []string) error {
		token := os.Getenv("CREWSHIP_AGENT_TOKEN")
		if token == "" {
			return errors.New("live agent token required")
		}
		raw, e := workbookInput(cmd)
		if e != nil {
			return e
		}
		base := os.Getenv("CREWSHIP_SIDECAR_URL")
		if base == "" {
			base = "http://127.0.0.1:9119"
		}
		u, e := url.Parse(base)
		if e != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.RawQuery != "" || u.Path != "" || u.User != nil || u.Fragment != "" {
			return errors.New("loopback sidecar URL required")
		}
		req, e := http.NewRequestWithContext(cmd.Context(), "POST", base+"/api/v1/mooring", bytes.NewReader(raw))
		if e != nil {
			return e
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		transport := &http.Transport{Proxy: nil}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, Timeout: 35 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}
		response, e := client.Do(req)
		if e != nil {
			return e
		}
		defer response.Body.Close()
		body, e := io.ReadAll(io.LimitReader(response.Body, appengine.MaxSnapshotBytes+16385))
		if e != nil || len(body) > appengine.MaxSnapshotBytes+16384 || !json.Valid(body) {
			return errors.New("invalid Mooring response")
		}
		if response.StatusCode != 200 {
			return fmt.Errorf("Mooring HTTP%d; retain exact packet", response.StatusCode)
		}
		formatter := cli.NewFormatter(cli.ResolveFormat(flagFormat, nil))
		formatter.Writer = cmd.OutOrStdout()
		return formatter.Machine(cli.RawJSON(bytes.ReplaceAll(body, []byte(token), []byte("[REDACTED]"))))
	}}
	agent.Flags().String("file", "", "Retained agent packet; - reads stdin")
	root.AddCommand(agent)
	return root
}
func init() { rootCmd.AddCommand(newMooringCommand()) }

// mooringSameOriginClient adds the Origin header the host requires on its
// browser-transport routes: the configured server's own scheme://host, the
// same value `mooring connect` sends on the WebSocket upgrade.
func mooringSameOriginClient(client *cli.Client) (*cli.Client, error) {
	u, err := url.Parse(client.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("HTTP or HTTPS server required")
	}
	return client.WithHeader("Origin", u.Scheme+"://"+u.Host), nil
}
