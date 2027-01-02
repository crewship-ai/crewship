package main

import (
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// Read-only Chat v5 routes, each with a CLI caller:
//
//	crewship agent card <agent>                      GET /api/v1/agents/{agentId}/card
//	crewship chat attachments get <chat> <id> --out  GET /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}
//	crewship chat files <chat>                       GET /api/v1/agents/{agentId}/chats/{chatId}/files
//	crewship routine cost-estimate <slug>            GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/cost-estimate
//	crewship chat artifacts-audience <chat> [--page] GET /api/v1/chats/{chatId}/artifacts-audience

type agentCardOut struct {
	AgentID          string  `json:"agent_id" yaml:"agent_id"`
	Adapter          string  `json:"adapter" yaml:"adapter"`
	Model            string  `json:"model" yaml:"model"`
	Provider         string  `json:"provider" yaml:"provider"`
	RuntimeVersion   *string `json:"runtime_version" yaml:"runtime_version"`
	RuntimeVersionAt *string `json:"runtime_version_at" yaml:"runtime_version_at"`
	ToolProfile      *string `json:"tool_profile" yaml:"tool_profile"`
	Tools            []struct {
		Name        string `json:"name" yaml:"name"`
		DisplayName string `json:"display_name" yaml:"display_name"`
		Scope       string `json:"scope" yaml:"scope"`
	} `json:"tools" yaml:"tools"`
	Memory struct {
		State         string  `json:"state" yaml:"state"`
		Count         int     `json:"count" yaml:"count"`
		LastUpdatedAt *string `json:"last_updated_at" yaml:"last_updated_at"`
	} `json:"memory" yaml:"memory"`
	Skills []struct {
		Name        string `json:"name" yaml:"name"`
		DisplayName string `json:"display_name" yaml:"display_name"`
		Slug        string `json:"slug" yaml:"slug"`
		Enabled     bool   `json:"enabled" yaml:"enabled"`
	} `json:"skills" yaml:"skills"`
}

var agentCardCmd = &cobra.Command{
	Use:   "card <agent>",
	Short: "Show the agent card: runtime and version, tools, memory summary, skills",
	Long: `Show what the chat's agent card shows, in one read: the runtime (adapter,
model, provider), the CLI version that last answered, the tools the agent
can use, a memory summary (count and last update, no contents) and its
skills.

Examples:
  crewship agent card atlas
  crewship agent card atlas --format json | jq '.tools[].name'`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		agentID, err := resolveAgentID(client, args[0])
		if err != nil {
			return err
		}
		resp, err := client.Get("/api/v1/agents/" + url.PathEscape(agentID) + "/card")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var card agentCardOut
		if err := cli.ReadJSON(resp, &card); err != nil {
			return err
		}
		return resolvedFormatter(cmd).AutoHuman(card, func() {
			fmt.Printf("Runtime:  %s · %s · %s\n", sanitizeTerminal(orDash(card.Adapter)), sanitizeTerminal(orDash(card.Model)), sanitizeTerminal(orDash(card.Provider)))
			version := "not reported yet"
			if card.RuntimeVersion != nil && *card.RuntimeVersion != "" {
				version = *card.RuntimeVersion
				if card.RuntimeVersionAt != nil && *card.RuntimeVersionAt != "" {
					version += " (" + *card.RuntimeVersionAt + ")"
				}
			}
			fmt.Printf("Version:  %s\n", sanitizeTerminal(version))
			if card.ToolProfile != nil && *card.ToolProfile != "" {
				fmt.Printf("Profile:  %s\n", sanitizeTerminal(*card.ToolProfile))
			}
			tools := make([]string, 0, len(card.Tools))
			for _, t := range card.Tools {
				tools = append(tools, t.Name)
			}
			fmt.Printf("Tools:    %s\n", sanitizeTerminal(orDash(strings.Join(tools, ", "))))
			memory := card.Memory.State
			if card.Memory.State == "available" {
				memory = fmt.Sprintf("%d entries", card.Memory.Count)
				if card.Memory.LastUpdatedAt != nil {
					memory += ", last updated " + *card.Memory.LastUpdatedAt
				}
			}
			fmt.Printf("Memory:   %s\n", sanitizeTerminal(orDash(memory)))
			skills := make([]string, 0, len(card.Skills))
			for _, s := range card.Skills {
				name := s.Name
				if !s.Enabled {
					name += " (off)"
				}
				skills = append(skills, name)
			}
			fmt.Printf("Skills:   %s\n", sanitizeTerminal(orDash(strings.Join(skills, ", "))))
		})
	},
}

var chatAttachmentsGetCmd = &cobra.Command{
	Use:     "get <chat-id> <attachment-id>",
	Aliases: []string{"download"},
	Short:   "Download one file attached to a chat session",
	Long: `Download a chat attachment's stored bytes.

The file is written to --out; without it, to the attachment's own file
name in the current directory. --out - writes to standard output. An
existing file is not replaced unless --force is given. Get the attachment
id from 'crewship chat attachments list'.

Examples:
  crewship chat attachments get c_abc123 att_xyz789
  crewship chat attachments get c_abc123 att_xyz789 --out report.pdf
  crewship chat attachments get c_abc123 att_xyz789 --out - | head`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		// With --out - standard output is the file itself in every format;
		// otherwise it carries only the report rendered by f.
		f := resolvedFormatter(cmd)
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID, attachmentID := args[0], args[1]
		agentID, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return err
		}
		resp, err := client.Get("/api/v1/agents/" + url.PathEscape(agentID) +
			"/chats/" + url.PathEscape(chatID) + "/attachments/" + url.PathEscape(attachmentID))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		out, _ := cmd.Flags().GetString("out")
		if out == "-" {
			_, err := io.Copy(cmd.OutOrStdout(), resp.Body)
			return err
		}
		if out == "" {
			out = attachmentFileName(resp.Header.Get("Content-Disposition"), attachmentID)
		}
		force, _ := cmd.Flags().GetBool("force")
		flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
		if force {
			flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
		}
		file, err := os.OpenFile(out, flags, 0o644)
		if err != nil {
			if os.IsExist(err) {
				return fmt.Errorf("%s already exists; pass --force to replace it or --out to choose another path", out)
			}
			return err
		}
		n, copyErr := io.Copy(file, resp.Body)
		closeErr := file.Close()
		if copyErr != nil {
			_ = os.Remove(out)
			return fmt.Errorf("download attachment: %w", copyErr)
		}
		if closeErr != nil {
			return closeErr
		}
		saved := chatAttachmentSaved{
			AttachmentID: attachmentID,
			Path:         out,
			Bytes:        n,
			ContentType:  resp.Header.Get("Content-Type"),
		}
		return f.AutoHuman(saved, func() {
			cli.PrintSuccess(fmt.Sprintf("Saved %s (%d bytes).", out, n))
		})
	},
}

// chatAttachmentSaved is the machine form of a download written to a file;
// `--out -` streams the raw bytes instead and prints nothing else.
type chatAttachmentSaved struct {
	AttachmentID string `json:"attachment_id" yaml:"attachment_id"`
	Path         string `json:"path" yaml:"path"`
	Bytes        int64  `json:"bytes" yaml:"bytes"`
	ContentType  string `json:"content_type,omitempty" yaml:"content_type,omitempty"`
}

// attachmentFileName is the server's file name, reduced to a base name so a
// crafted name cannot write outside the current directory.
func attachmentFileName(disposition, fallback string) string {
	if _, params, err := mime.ParseMediaType(disposition); err == nil {
		name := filepath.Base(strings.ReplaceAll(params["filename"], "\\", "/"))
		if name != "" && name != "." && name != ".." && name != "/" {
			return name
		}
	}
	return fallback
}

type routineCostEstimateOut struct {
	EstimateUSD  *float64 `json:"estimate_usd" yaml:"estimate_usd"`
	Method       string   `json:"method" yaml:"method"`
	SampleRuns   int      `json:"sample_runs" yaml:"sample_runs"`
	Basis        string   `json:"basis" yaml:"basis"`
	UnknownSteps []string `json:"unknown_steps,omitempty" yaml:"unknown_steps,omitempty"`
}

var routineCostEstimateCmd = &cobra.Command{
	Use:   "cost-estimate <slug>",
	Short: "Estimate what one run of a routine costs, from recorded runs",
	Long: `Estimate the cost of one run of a routine. The estimate is the average of
the routine's last finished runs; without any, the sum of each agent step's
average run cost. When some step has no recorded runs the estimate is
unknown and the steps are listed. Nothing is run.

Examples:
  crewship routine cost-estimate monthly-accounting-pack
  crewship routine cost-estimate monthly-accounting-pack --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		resp, err := client.Get(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/cost-estimate",
			url.PathEscape(client.GetWorkspaceID()), url.PathEscape(args[0])))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var est routineCostEstimateOut
		if err := cli.ReadJSON(resp, &est); err != nil {
			return err
		}
		return resolvedFormatter(cmd).AutoHuman(est, func() {
			if est.EstimateUSD == nil {
				fmt.Printf("Estimate: unknown\n")
			} else {
				fmt.Printf("Estimate: $%.4f per run\n", *est.EstimateUSD)
			}
			fmt.Printf("Basis:    %s\n", sanitizeTerminal(orDash(est.Basis)))
			if len(est.UnknownSteps) > 0 {
				fmt.Printf("No data:  %s\n", sanitizeTerminal(strings.Join(est.UnknownSteps, ", ")))
			}
		})
	},
}

type chatArtifactsAudienceOut struct {
	AudienceConfirmed bool     `json:"audience_confirmed" yaml:"audience_confirmed"`
	CrewName          string   `json:"crew_name" yaml:"crew_name"`
	OutsideReaders    *int     `json:"outside_readers" yaml:"outside_readers"`
	Reasons           []string `json:"reasons" yaml:"reasons"`
}

var chatArtifactsAudienceReason = map[string]string{
	"no_crew":                        "the agent has no crew",
	"too_many_members":               "too many workspace members to count",
	"agent_files_workspace_readable": "workspace members outside the chat can open the agent's files",
	"page_unknown":                   "a page was not found",
	"page_shared_beyond_chat":        "a page is shared beyond this chat",
}

var chatArtifactsAudienceCmd = &cobra.Command{
	Use:   "artifacts-audience <chat-id>",
	Short: "Who besides the chat can read what the agent makes in it",
	Long: `Check whether what the agent makes in this chat stays with the people in
the chat. Confirmed means nobody outside the chat can read it; otherwise the
reasons say why (the agent's files are readable to other workspace members,
a page is shared beyond the chat, ...). Pass --page for each page the agent
made here (up to 10).

Examples:
  crewship chat artifacts-audience c_abc123
  crewship chat artifacts-audience c_abc123 --page pg_1 --page pg_2 --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		pages, _ := cmd.Flags().GetStringArray("page")
		if len(pages) > 10 {
			return fmt.Errorf("at most 10 --page values")
		}
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		query := url.Values{}
		for _, page := range pages {
			query.Add("page_id", page)
		}
		path := "/api/v1/chats/" + url.PathEscape(args[0]) + "/artifacts-audience"
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var audience chatArtifactsAudienceOut
		if err := cli.ReadJSON(resp, &audience); err != nil {
			return err
		}
		return resolvedFormatter(cmd).AutoHuman(audience, func() {
			if audience.AudienceConfirmed {
				fmt.Println("Confirmed: only the people in this chat can read what the agent makes here.")
			} else {
				fmt.Println("Not confirmed: people outside this chat may read what the agent makes here.")
			}
			if audience.CrewName != "" {
				fmt.Printf("Crew:     %s\n", sanitizeTerminal(audience.CrewName))
			}
			if audience.OutsideReaders != nil {
				fmt.Printf("Outside readers: %d\n", *audience.OutsideReaders)
			}
			for _, reason := range audience.Reasons {
				text := chatArtifactsAudienceReason[reason]
				if text == "" {
					text = reason
				}
				fmt.Printf("  - %s\n", sanitizeTerminal(text))
			}
		})
	},
}

type chatFileOut struct {
	ID       string        `json:"id" yaml:"id"`
	Path     string        `json:"path" yaml:"path"`
	RelPath  string        `json:"rel_path" yaml:"rel_path"`
	Name     string        `json:"name" yaml:"name"`
	Size     int64         `json:"size" yaml:"size"`
	ModTime  string        `json:"mod_time" yaml:"mod_time"`
	Actions  []string      `json:"actions" yaml:"actions"`
	Versions []chatFileOut `json:"versions,omitempty" yaml:"versions,omitempty"`
}

var chatFilesCmd = &cobra.Command{
	Use:   "files <chat-id>",
	Short: "List the files the agent made in a chat session",
	Long: `Show the files the agent made in a chat as one folder. A file the agent
wrote again under the same path is one row: the newest version, with the
number of versions beside it. The older ones are in --format json.

Files people attached are listed by 'crewship chat attachments list'.

Examples:
  crewship chat files c_abc123
  crewship chat files c_abc123 --hidden
  crewship chat files c_abc123 --format json | jq '.files[].versions'`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		chatID := args[0]
		agentID, err := resolveChatAgent(cmd, client, chatID)
		if err != nil {
			return err
		}
		query := ""
		if hidden, _ := cmd.Flags().GetBool("hidden"); hidden {
			query = "?hidden=true"
		}
		resp, err := client.Get("/api/v1/agents/" + url.PathEscape(agentID) +
			"/chats/" + url.PathEscape(chatID) + "/files" + query)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out struct {
			Files     []chatFileOut `json:"files" yaml:"files"`
			Truncated bool          `json:"truncated" yaml:"truncated"`
		}
		if err := cli.ReadJSON(resp, &out); err != nil {
			return err
		}
		rows := make([][]string, 0, len(out.Files))
		for _, file := range out.Files {
			rows = append(rows, []string{file.RelPath, fmt.Sprintf("%d", file.Size), fmt.Sprintf("%d", len(file.Versions)+1), file.ModTime, file.Path})
		}
		if out.Truncated {
			fmt.Fprintln(cmd.ErrOrStderr(), "Only the newest files are listed; this chat has more.")
		}
		return newFormatter().Auto(out, []string{"FILE", "SIZE", "VERSIONS", "MODIFIED", "PATH"}, rows)
	},
}

func init() {
	chatFilesCmd.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")
	chatFilesCmd.Flags().Bool("hidden", false, "Include dot-files and the instruction files the platform writes")
	chatCmd.AddCommand(chatFilesCmd)
	chatArtifactsAudienceCmd.Flags().StringArray("page", nil, "A page the agent made in this chat (repeatable, up to 10)")
	chatCmd.AddCommand(chatArtifactsAudienceCmd)
	agentCmd.AddCommand(agentCardCmd)
	chatAttachmentsGetCmd.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")
	chatAttachmentsGetCmd.Flags().StringP("out", "o", "", "Write to this path (- for standard output); default: the attachment's file name")
	chatAttachmentsGetCmd.Flags().Bool("force", false, "Replace an existing file at --out")
	chatAttachmentsCmd.AddCommand(chatAttachmentsGetCmd)
	pipelineCmd.AddCommand(routineCostEstimateCmd)
}
