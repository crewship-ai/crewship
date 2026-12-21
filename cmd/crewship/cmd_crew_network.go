package main

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// `crewship crew network` is the CLI side of Crew → Environment → Network
// and of the network requests in chat and the Inbox. Every change goes
// through the same API as the web app, so the server applies the same role
// rules: adding a site needs an owner, admin or a manager of the crew; Open
// and private endpoints need an owner or admin; any crew manager can narrow.

type crewNetworkView struct {
	Crew                  string   `json:"crew" yaml:"crew"`
	Access                string   `json:"access" yaml:"access"`
	NetworkMode           string   `json:"network_mode" yaml:"network_mode"`
	AllowedDomains        []string `json:"allowed_domains" yaml:"allowed_domains"`
	AllowPrivateEndpoints bool     `json:"allow_private_endpoints" yaml:"allow_private_endpoints"`
	ApplyState            string   `json:"network_apply_state,omitempty" yaml:"network_apply_state,omitempty"`
	ApplyError            string   `json:"network_apply_error,omitempty" yaml:"network_apply_error,omitempty"`
}

type crewNetworkRecord struct {
	ID                    string   `json:"id" yaml:"id"`
	Slug                  string   `json:"slug" yaml:"slug"`
	NetworkMode           string   `json:"network_mode" yaml:"network_mode"`
	AllowedDomains        []string `json:"allowed_domains" yaml:"allowed_domains"`
	AllowPrivateEndpoints bool     `json:"allow_private_endpoints" yaml:"allow_private_endpoints"`
	NetworkApplyState     string   `json:"network_apply_state" yaml:"network_apply_state"`
	NetworkApplyError     string   `json:"network_apply_error" yaml:"network_apply_error"`
}

// networkAccessLabel names the three choices the web app offers.
func networkAccessLabel(mode string, domains []string) string {
	switch {
	case mode == "free":
		return "Open internet"
	case len(domains) == 0:
		return "Provider APIs only"
	default:
		return "Selected hosts"
	}
}

var networkApplyLabels = map[string]string{
	"saved":                 "saved; Crewship is still applying it to the running crew",
	"pending_idle":          "saved; applies when the crew's current work finishes",
	"applied_on_next_start": "in effect; no crew work is running, the next run uses it",
	"active":                "in effect",
	"apply_failed":          "not applied",
}

// networkSettleWait bounds how long a change command waits for the server to
// apply a saved change before it prints the state. Applying to a running
// crew restarts its sidecar, which takes a few seconds.
var networkSettleWait = 20 * time.Second

// waitNetworkSettled polls the crew while its last network change is still
// being applied ("saved"), so the printed state says what is true now
// instead of "saved" for a change that is about to take effect.
func waitNetworkSettled(client *cli.Client, crewID string) {
	deadline := time.Now().Add(networkSettleWait)
	for time.Now().Before(deadline) {
		crew, err := fetchCrewNetwork(client, crewID)
		if err != nil || crew.NetworkApplyState != "saved" {
			return
		}
		time.Sleep(time.Second)
	}
}

func fetchCrewNetwork(client *cli.Client, ref string) (crewNetworkRecord, error) {
	var crew crewNetworkRecord
	id, err := resolveCrewID(client, ref)
	if err != nil {
		return crew, err
	}
	resp, err := client.Get("/api/v1/crews/" + url.PathEscape(id))
	if err != nil {
		return crew, err
	}
	if err := cli.CheckError(resp); err != nil {
		return crew, err
	}
	if err := cli.ReadJSON(resp, &crew); err != nil {
		return crew, err
	}
	if crew.ID == "" {
		crew.ID = id
	}
	return crew, nil
}

func patchCrewNetwork(client *cli.Client, crewID string, body map[string]any) error {
	resp, err := client.Patch("/api/v1/crews/"+url.PathEscape(crewID), body)
	if err != nil {
		return err
	}
	if err := cli.CheckError(resp); err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func printCrewNetwork(cmd *cobra.Command, client *cli.Client, ref string) error {
	crew, err := fetchCrewNetwork(client, ref)
	if err != nil {
		return err
	}
	view := crewNetworkView{
		Crew: crew.Slug, Access: networkAccessLabel(crew.NetworkMode, crew.AllowedDomains), NetworkMode: crew.NetworkMode,
		AllowedDomains: crew.AllowedDomains, AllowPrivateEndpoints: crew.AllowPrivateEndpoints,
		ApplyState: crew.NetworkApplyState, ApplyError: crew.NetworkApplyError,
	}
	if view.AllowedDomains == nil {
		view.AllowedDomains = []string{}
	}
	return resolvedFormatter(cmd).AutoHuman(view, func() {
		hosts := "-"
		if len(view.AllowedDomains) > 0 {
			hosts = strings.Join(view.AllowedDomains, "\n")
		}
		private := "blocked"
		if view.AllowPrivateEndpoints {
			private = "allowed"
		}
		pairs := [][]string{{"Crew", view.Crew}, {"Access", view.Access}}
		if view.NetworkMode != "free" {
			pairs = append(pairs, []string{"Allowed hosts", hosts})
		}
		pairs = append(pairs, []string{"Private endpoints", private})
		if label := networkApplyLabels[view.ApplyState]; label != "" {
			pairs = append(pairs, []string{"Last change", label})
		}
		if view.ApplyError != "" {
			pairs = append(pairs, []string{"Error", view.ApplyError})
		}
		resolvedFormatter(cmd).Detail(pairs)
	})
}

func networkCmdSetup() (*cli.Client, error) {
	if err := requireAuth(); err != nil {
		return nil, err
	}
	if err := requireWorkspace(); err != nil {
		return nil, err
	}
	return newAPIClient(), nil
}

var crewNetworkCmd = &cobra.Command{
	Use:   "network",
	Short: "Show and change which sites a crew can reach",
	Long: `Show and change a crew's network access, the same settings as Crew → Environment → Network.

Access is one of:
  Open internet        network_mode free
  Provider APIs only   restricted, no allowed hosts
  Selected hosts       restricted, plus the allowed hosts

Adding a site applies once the crew's current work finishes; removing one applies at once and stops running work.`,
}

var crewNetworkShowCmd = &cobra.Command{
	Use:   "show <crew>",
	Short: "Show a crew's network access and allowed hosts",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := networkCmdSetup()
		if err != nil {
			return err
		}
		return printCrewNetwork(cmd, client, args[0])
	},
}

var crewNetworkAllowCmd = &cobra.Command{
	Use:   "allow <crew> <host>...",
	Short: "Allow one or more hosts (owner, admin or a manager of the crew)",
	Args:  cobra.MinimumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := networkCmdSetup()
		if err != nil {
			return err
		}
		crew, err := fetchCrewNetwork(client, args[0])
		if err != nil {
			return err
		}
		for _, host := range args[1:] {
			host = strings.TrimSpace(host)
			if host == "" {
				continue
			}
			body := map[string]any{"add_allowed_domain": host}
			// The add path takes one exact host. A wildcard goes in with
			// the whole list, as the Selected hosts editor sends it.
			if strings.Contains(host, "*") {
				current, err := fetchCrewNetwork(client, crew.ID)
				if err != nil {
					return err
				}
				body = map[string]any{"allowed_domains": mergeDomains(current.AllowedDomains, []string{host})}
			}
			if err := patchCrewNetwork(client, crew.ID, body); err != nil {
				return fmt.Errorf("allow %s: %w", host, err)
			}
		}
		waitNetworkSettled(client, crew.ID)
		return printCrewNetwork(cmd, client, crew.ID)
	},
}

var crewNetworkRemoveCmd = &cobra.Command{
	Use:   "remove <crew> <host>...",
	Short: "Remove hosts; running work stops and continues under the narrower access",
	Args:  cobra.MinimumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := networkCmdSetup()
		if err != nil {
			return err
		}
		crew, err := fetchCrewNetwork(client, args[0])
		if err != nil {
			return err
		}
		drop := map[string]bool{}
		for _, host := range args[1:] {
			drop[strings.ToLower(strings.TrimSpace(host))] = true
		}
		kept := make([]string, 0, len(crew.AllowedDomains))
		var missing []string
		for _, d := range crew.AllowedDomains {
			if drop[strings.ToLower(d)] {
				delete(drop, strings.ToLower(d))
				continue
			}
			kept = append(kept, d)
		}
		for host := range drop {
			missing = append(missing, host)
		}
		if len(missing) > 0 {
			return cli.WithExitCode(fmt.Errorf("not in the crew's allowed hosts: %s", strings.Join(missing, ", ")), cli.ExitValidation)
		}
		if err := patchCrewNetwork(client, crew.ID, map[string]any{"allowed_domains": kept}); err != nil {
			return err
		}
		waitNetworkSettled(client, crew.ID)
		return printCrewNetwork(cmd, client, crew.ID)
	},
}

var crewNetworkAccessCmd = &cobra.Command{
	Use:   "access <crew> open|providers|hosts",
	Short: "Switch between Open internet, Provider APIs only and Selected hosts",
	Long: `Switch a crew's network access.

  open       Open internet (owner or admin); removes the allowed hosts, which
             Open internet does not use, and lists them so you can add them back
  providers  Provider APIs only; clears the allowed hosts
  hosts      Selected hosts; needs at least one allowed host (add them with "allow")`,
	Args:      cobra.ExactArgs(2),
	ValidArgs: []string{"open", "providers", "hosts"},
	RunE: func(cmd *cobra.Command, args []string) error {
		var body map[string]any
		switch args[1] {
		case "open":
			body = map[string]any{"network_mode": "free"}
		case "providers":
			body = map[string]any{"network_mode": "restricted", "allowed_domains": []string{}}
		case "hosts":
			body = map[string]any{"network_mode": "restricted"}
		default:
			return cli.WithExitCode(fmt.Errorf("access must be open, providers or hosts"), cli.ExitValidation)
		}
		client, err := networkCmdSetup()
		if err != nil {
			return err
		}
		crew, err := fetchCrewNetwork(client, args[0])
		if err != nil {
			return err
		}
		crewID := crew.ID
		// Selected hosts with no host is Provider APIs only: say so instead
		// of printing a state that looks unchanged.
		if args[1] == "hosts" && (crew.NetworkMode == "free" || len(crew.AllowedDomains) == 0) {
			return cli.WithExitCode(fmt.Errorf("selected hosts needs at least one allowed host: run `crewship crew network allow %s <host>`", args[0]), cli.ExitValidation)
		}
		if err := patchCrewNetwork(client, crewID, body); err != nil {
			return err
		}
		if args[1] == "open" && crew.NetworkMode != "free" && len(crew.AllowedDomains) > 0 {
			fmt.Fprintf(cmd.ErrOrStderr(), "Removed the allowed hosts, which Open internet does not use: %s\nTo restrict the crew to them again: crewship crew network access %s providers && crewship crew network allow %s %s\n",
				strings.Join(crew.AllowedDomains, ", "), args[0], args[0], strings.Join(crew.AllowedDomains, " "))
		}
		waitNetworkSettled(client, crewID)
		return printCrewNetwork(cmd, client, crewID)
	},
}

var crewNetworkPrivateCmd = &cobra.Command{
	Use:       "private <crew> on|off",
	Short:     "Allow or block private and LAN addresses (turning on needs an owner or admin)",
	Args:      cobra.ExactArgs(2),
	ValidArgs: []string{"on", "off"},
	RunE: func(cmd *cobra.Command, args []string) error {
		on, err := strconv.ParseBool(map[string]string{"on": "true", "off": "false"}[args[1]])
		if err != nil {
			return cli.WithExitCode(fmt.Errorf("use on or off"), cli.ExitValidation)
		}
		client, err := networkCmdSetup()
		if err != nil {
			return err
		}
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}
		if err := patchCrewNetwork(client, crewID, map[string]any{"allow_private_endpoints": on}); err != nil {
			return err
		}
		waitNetworkSettled(client, crewID)
		return printCrewNetwork(cmd, client, crewID)
	},
}

type networkRequestRow struct {
	ID              string   `json:"id" yaml:"id"`
	CrewID          string   `json:"crew_id" yaml:"crew_id"`
	CrewName        string   `json:"crew_name" yaml:"crew_name"`
	Host            string   `json:"host" yaml:"host"`
	Port            int      `json:"port" yaml:"port"`
	State           string   `json:"state" yaml:"state"`
	CanApprove      bool     `json:"can_approve" yaml:"can_approve"`
	AgentName       string   `json:"agent_name,omitempty" yaml:"agent_name,omitempty"`
	Attempts        int      `json:"attempts" yaml:"attempts"`
	Reasons         []string `json:"reasons,omitempty" yaml:"reasons,omitempty"`
	LastRequestedAt string   `json:"last_requested_at" yaml:"last_requested_at"`
	ApprovedByName  string   `json:"approved_by_name,omitempty" yaml:"approved_by_name,omitempty"`
}

var crewNetworkRequestsCmd = &cobra.Command{
	Use:   "requests [crew]",
	Short: "List sites agents asked for: without a crew, the ones you can approve (your Inbox)",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := networkCmdSetup()
		if err != nil {
			return err
		}
		path := "/api/v1/network-requests"
		if len(args) == 1 {
			crewID, err := resolveCrewID(client, args[0])
			if err != nil {
				return err
			}
			path = "/api/v1/crews/" + url.PathEscape(crewID) + "/network-requests"
		}
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var rows []networkRequestRow
		if err := cli.ReadJSON(resp, &rows); err != nil {
			return err
		}
		table := make([][]string, 0, len(rows))
		for _, r := range rows {
			who := r.AgentName
			if who == "" {
				who = "-"
			}
			approve := "no"
			if r.CanApprove && r.State == "pending_approval" {
				approve = "yes"
			}
			table = append(table, []string{r.ID, r.CrewName, who, r.Host + ":" + strconv.Itoa(r.Port), r.State, strconv.Itoa(r.Attempts), approve})
		}
		return resolvedFormatter(cmd).Auto(rows, []string{"ID", "CREW", "AGENT", "SITE", "STATE", "ATTEMPTS", "YOU CAN APPROVE"}, table)
	},
}

var crewNetworkApproveCmd = &cobra.Command{
	Use:   "approve <crew> <request-id>",
	Short: "Approve a site an agent asked for (owner, admin or a manager of the crew)",
	Long:  "Allows the requested host for every agent of the crew, on every port, once the crew's current work finishes. The waiting chat continues by itself. The server checks your role again.",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := networkCmdSetup()
		if err != nil {
			return err
		}
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}
		resp, err := client.Post("/api/v1/crews/"+url.PathEscape(crewID)+"/network-requests/"+url.PathEscape(args[1])+"/approve", map[string]string{"source": "cli"})
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		resp.Body.Close()
		if resolvedFormatter(cmd).RoutesToHuman() {
			cli.PrintSuccess("Approved. The site applies once the crew's current work finishes, and the waiting chat continues.")
		}
		return printCrewNetwork(cmd, client, crewID)
	},
}

var crewNetworkReplyCmd = &cobra.Command{
	Use:   "reply <chat-id> <request-id> (--reason TEXT | --remind)",
	Short: "Answer a site request in a chat: tell approvers why it is needed, or remind them",
	Long:  "The same as the reason field and the Remind button on the network card in a chat. Use it when you cannot approve the site yourself.",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		reason, _ := cmd.Flags().GetString("reason")
		remind, _ := cmd.Flags().GetBool("remind")
		if (reason != "") == remind {
			return cli.WithExitCode(fmt.Errorf("give exactly one of --reason or --remind"), cli.ExitValidation)
		}
		body := map[string]any{"remind": true}
		if reason != "" {
			body = map[string]any{"reason": reason}
		}
		client, err := networkCmdSetup()
		if err != nil {
			return err
		}
		resp, err := client.Post("/api/v1/chats/"+url.PathEscape(args[0])+"/network-requests/"+url.PathEscape(args[1])+"/feedback", body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		resp.Body.Close()
		if resolvedFormatter(cmd).RoutesToHuman() {
			if remind {
				cli.PrintSuccess("Reminder sent to the people who can approve this site.")
			} else {
				cli.PrintSuccess("Reason saved; approvers see it on the request.")
			}
			return nil
		}
		return resolvedFormatter(cmd).JSON(map[string]any{"ok": true})
	},
}

func init() {
	crewNetworkReplyCmd.Flags().String("reason", "", "Why the crew needs the site (up to 2000 bytes)")
	crewNetworkReplyCmd.Flags().Bool("remind", false, "Remind the people who can approve it")
	crewNetworkCmd.AddCommand(crewNetworkReplyCmd)
	crewNetworkCmd.AddCommand(crewNetworkShowCmd, crewNetworkAllowCmd, crewNetworkRemoveCmd, crewNetworkAccessCmd,
		crewNetworkPrivateCmd, crewNetworkRequestsCmd, crewNetworkApproveCmd)
	crewCmd.AddCommand(crewNetworkCmd)
}
