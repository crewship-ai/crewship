package main

// Cross-crew relations + collaboration commands: connect /
// disconnect / connections (the crew→crew permission graph), plus
// standup and peer-convs which surface inter-agent activity. Extracted
// from cmd_crew.go.

import (
	"fmt"
	"net/url"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

var crewConnectCmd = &cobra.Command{
	Use:   "connect <crew-slug-A> <crew-slug-B>",
	Short: "Create a connection between two crews (enables cross-crew task dispatch)",
	Long: "Create a connection between two crews. The crews can hand work to each other " +
		"(one way with --direction unidirectional). Shared-file access starts at none " +
		"(\"Work only\"), as for links made in Settings: pass --file-access read to let a " +
		"crew read the other's shared files, or read_write (\"Deliver files\") to also " +
		"deliver files into its shared/incoming folder. Change it later with " +
		"`crewship crew file-access`.",
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		fromID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}
		toID, err := resolveCrewID(client, args[1])
		if err != nil {
			return err
		}

		direction, _ := cmd.Flags().GetString("direction")
		access, _ := cmd.Flags().GetString("file-access")
		if access != "none" && access != "read" && access != "read_write" {
			return cli.WithExitCode(fmt.Errorf("--file-access must be none, read or read_write"), cli.ExitValidation)
		}
		body := map[string]interface{}{
			"from_crew_id":        fromID,
			"to_crew_id":          toID,
			"direction":           direction,
			"forward_file_access": access,
			"reverse_file_access": access,
		}

		resp, err := client.Post("/api/v1/crew-connections", body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var created struct {
			ID string `json:"id" yaml:"id"`
		}
		if err := cli.ReadJSON(resp, &created); err != nil {
			return err
		}

		arrow := "<->"
		if direction == "unidirectional" {
			arrow = "->"
		}
		cli.PrintSuccess(fmt.Sprintf("Crews connected: %s %s %s (id: %s, shared-file access: %s)", args[0], arrow, args[1], created.ID, fileAccessLabel(access)))
		return nil
	},
}

var crewDisconnectCmd = &cobra.Command{
	Use:   "disconnect <connection-id>",
	Short: "Remove a crew connection",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		resp, err := client.Delete("/api/v1/crew-connections/" + args[0])
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		resp.Body.Close()

		cli.PrintSuccess("Crew connection removed.")
		return nil
	},
}

var crewConnectionsCmd = &cobra.Command{
	Use:   "connections",
	Short: "List all crew connections in the workspace",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		resp, err := client.Get("/api/v1/crew-connections")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var conns []struct {
			ID                string `json:"id" yaml:"id"`
			FromCrewSlug      string `json:"from_crew_slug" yaml:"from_crew_slug"`
			ToCrewSlug        string `json:"to_crew_slug" yaml:"to_crew_slug"`
			Direction         string `json:"direction" yaml:"direction"`
			Status            string `json:"status" yaml:"status"`
			CreatedAt         string `json:"created_at" yaml:"created_at"`
			ForwardFileAccess string `json:"forward_file_access" yaml:"forward_file_access"`
			ReverseFileAccess string `json:"reverse_file_access" yaml:"reverse_file_access"`
			AccessVersion     int64  `json:"access_version" yaml:"access_version"`
		}
		if err := cli.ReadJSON(resp, &conns); err != nil {
			return err
		}

		f := newFormatter()
		headers := []string{"ID", "FROM", "TO", "DIRECTION", "STATUS", "CREATED"}
		var rows [][]string
		for _, c := range conns {
			rows = append(rows, []string{c.ID, c.FromCrewSlug, c.ToCrewSlug, c.Direction, c.Status, c.CreatedAt})
		}
		return f.Auto(conns, headers, rows)
	},
}

// Explicit version prevents a stale admin command from overwriting a newer grant.
var crewFileAccessCmd = &cobra.Command{
	Use:   "file-access <connection-id> <requester-crew> <none|read|read_write> <expected-version>",
	Short: "Set directed access to a linked crew's shared files (read_write also allows delivery)",
	Args:  cobra.ExactArgs(4),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		if args[2] != "none" && args[2] != "read" && args[2] != "read_write" {
			return fmt.Errorf("invalid file access level")
		}
		version, err := strconv.ParseInt(args[3], 10, 64)
		if err != nil || version < 1 {
			return fmt.Errorf("expected-version must be a positive integer from crew connections --format json")
		}
		client := newAPIClient()
		requester, err := resolveCrewID(client, args[1])
		if err != nil {
			return err
		}
		resp, err := client.Put("/api/v1/crew-connections/"+url.PathEscape(args[0])+"/file-access", map[string]interface{}{
			"requester_crew_id": requester, "level": args[2], "expected_version": version,
		})
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		defer resp.Body.Close()
		cli.PrintSuccess("Shared-file access updated.")
		return nil
	},
}

var crewStandupCmd = &cobra.Command{
	Use:   "standup <slug-or-id>",
	Short: "Show crew standup summary (last 24h activity)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}

		path := "/api/v1/crews/" + crewID + "/standup"
		if since, _ := cmd.Flags().GetString("since"); since != "" {
			path += "?since=" + since
		}

		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var result map[string]interface{}
		if err := cli.ReadJSON(resp, &result); err != nil {
			return err
		}

		f := newFormatter()
		return f.AutoHuman(result, func() {
			// Standup returns a text summary; fall back to a JSON dump
			// when the expected text field is absent so the operator
			// still gets something actionable.
			if text, ok := result["standup"].(string); ok {
				fmt.Println(text)
			} else {
				_ = f.JSON(result)
			}
		})
	},
}

var crewPeerConvsCmd = &cobra.Command{
	Use:   "peer-conversations <slug-or-id>",
	Short: "List peer conversations in a crew",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}

		limit, _ := cmd.Flags().GetInt("limit")
		path := fmt.Sprintf("/api/v1/crews/%s/peer-conversations?limit=%d", crewID, limit)
		// The route pages with limit/offset (parsePagination) and always has;
		// without --offset the CLI could only ever read the newest page.
		if offset, _ := cmd.Flags().GetInt("offset"); offset > 0 {
			path += fmt.Sprintf("&offset=%d", offset)
		} else if offset < 0 {
			return fmt.Errorf("--offset must be 0 or more")
		}
		// `agent_id` is matched on either side of the conversation and
		// applied before the page is cut, so it is sent as a query parameter
		// rather than filtered out of the rows that came back — a page of 50
		// filtered client-side can be 50 rows about somebody else.
		if agentRef, _ := cmd.Flags().GetString("agent"); agentRef != "" {
			agentID, err := resolveAgentID(client, agentRef)
			if err != nil {
				return err
			}
			path += "&agent_id=" + url.QueryEscape(agentID)
		}

		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		type peerConv struct {
			ID        string  `json:"id" yaml:"id"`
			FromName  string  `json:"from_name" yaml:"from_name"`
			ToName    string  `json:"to_name" yaml:"to_name"`
			Question  string  `json:"question" yaml:"question"`
			Response  *string `json:"response" yaml:"response"`
			Status    string  `json:"status" yaml:"status"`
			Escalated bool    `json:"escalated" yaml:"escalated"`
			CreatedAt string  `json:"created_at" yaml:"created_at"`
		}
		var items []peerConv
		if err := cli.ReadJSON(resp, &items); err != nil {
			return err
		}

		f := newFormatter()
		headers := []string{"ID", "FROM", "TO", "QUESTION", "STATUS", "ESCALATED", "CREATED"}
		rows := make([][]string, len(items))
		for i, item := range items {
			q := item.Question
			if len(q) > 60 {
				q = q[:57] + "..."
			}
			esc := ""
			if item.Escalated {
				esc = "YES"
			}
			// truncateID is the package's one id shortener, and it already
			// carries the short-id guard this column needs (an id the server
			// returns shorter than the cut renders whole instead of panicking a
			// list command). A second private copy of it here is how the next fix
			// to quiet-mode or length handling lands on one shortener and not the
			// other. Eight characters is what this table has always shown; column
			// 0 goes through Formatter.ShortID so `--format quiet` still emits the
			// whole id for the next command in the pipe.
			rows[i] = []string{f.ShortID(item.ID, truncateID(item.ID, 8)), item.FromName, item.ToName, q, item.Status, esc, item.CreatedAt}
		}
		return f.Auto(items, headers, rows)
	},
}

// fileAccessLabel names a shared-file access level the way Settings does.
func fileAccessLabel(level string) string {
	switch level {
	case "read":
		return "read (View files)"
	case "read_write":
		return "read_write (Deliver files)"
	default:
		return "none (Work only)"
	}
}
