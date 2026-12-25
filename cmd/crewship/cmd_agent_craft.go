package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// `crewship agent craft …` — run INSIDE an agent run. The native tools of a
// Craft document of the run's chat (Sheet, Word, CAD, FigCraft, PDF), through
// the same host route as the craft_documents / craft_create / craft_tools / craft_call / craft_undo MCP
// tools (docs/specs/craft-native.md). The server binds the document, the
// person's consent and the application's catalog; the CLI only sends.
var agentCraftCmd = &cobra.Command{
	Use:   "craft",
	Short: "Use the native tools of a Craft document of this run's chat",
	Long: `Find and call the native tools of the Craft application a chat document
belongs to: GridCraft (.xlsx), WordCraft (.docx), CadCraft (.dxf), FigCraft
(.figcraft) and PdfCraft (.pdf).

  crewship agent craft documents
  crewship agent craft create word "Offer for the garden" --request-id c-1
  crewship agent craft create pdf "Offer for the garden" --from-doc <page_id> --request-id c-3
  crewship agent craft create sheet "Costs" --source /output/anna/costs.xlsx --request-id c-2
  crewship agent craft tools [<doc>] --search "insert table"
  crewship agent craft tools [<doc>] --offset 12 --withheld
  crewship agent craft tools [<doc>] --tool set_cell
  crewship agent craft call [<doc>] set_cell --params '{"cell":"B2","input":5}' --base 6 --request-id r-1
  crewship agent craft undo [<doc>] --version 7 --request-id r-2

<doc> is a page_id from "documents"; leave it out when the run has one
document. Only tools this document can save without loss are listed. A change
needs --base (the version you last read) and a new --request-id. On a refusal
the command fails and prints the reason and what to do: version_moved means
read again; outcome_uncertain means repeat the exact command with the same
--request-id. Never ask for approval first. When a call answers
needs_confirmation, the chat asks the person, and Crewship makes the change
itself once they confirm; "documents" lists the answers.
Undo restores your last edit as a new version. Use Sheet undo for cell edits.
Never change a copy of the file with another tool.

"create" makes a new document that belongs to the person whose message started
the run, private to them, empty or from a file in your own output folder or
/crew/shared. You may change it in this chat until they turn your edits off.`,
}

func agentCraftSend(cmd *cobra.Command, body map[string]any) error {
	endpoint, _ := cmd.Flags().GetString("sidecar")
	if err := validateAgentSidecarOrigin(endpoint); err != nil {
		return err
	}
	token := os.Getenv("CREWSHIP_AGENT_TOKEN")
	if token == "" {
		return fmt.Errorf("CREWSHIP_AGENT_TOKEN is required inside the current agent run")
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, endpoint+"/craft/agent-tools", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 200 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	transportError := func(err error) error {
		// Reads need no replay key. A change or undo may have committed even
		// when the sidecar response was interrupted.
		if body["op"] == "documents" || body["op"] == "tools" || (body["op"] == "call" && body["request_id"] == nil) {
			return fmt.Errorf("Craft read failed: %w. Retry once", err)
		}
		return fmt.Errorf("outcome uncertain (%w): repeat the exact command with the same --request-id", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return transportError(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil {
		return transportError(err)
	}
	var pretty bytes.Buffer
	if len(out) > 4<<20 || json.Indent(&pretty, out, "", "  ") != nil {
		return transportError(fmt.Errorf("unexpected answer (HTTP %d)", resp.StatusCode))
	}
	fmt.Fprintln(cmd.OutOrStdout(), pretty.String())
	var refused struct {
		Status  string `json:"status" yaml:"status"`
		Refusal *struct {
			Reason  string `json:"reason" yaml:"reason"`
			Message string `json:"message" yaml:"message"`
			Hint    string `json:"hint" yaml:"hint"`
		} `json:"refusal" yaml:"refusal"`
	}
	if err := json.Unmarshal(out, &refused); err != nil || bytes.Equal(bytes.TrimSpace(out), []byte("null")) {
		return transportError(fmt.Errorf("unexpected answer (HTTP %d)", resp.StatusCode))
	}
	if r := refused.Refusal; r != nil {
		return fmt.Errorf("refused: %s. %s", r.Reason, strings.TrimSpace(r.Message+" "+r.Hint))
	}
	if refused.Status == "refused" || resp.StatusCode >= 300 {
		return fmt.Errorf("refused (HTTP %d)", resp.StatusCode)
	}
	return nil
}

func agentCraftDoc(args []string) string {
	if len(args) > 0 {
		return strings.TrimSpace(args[0])
	}
	return ""
}

func newAgentCraftDocumentsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "documents",
		Short: "List the Craft documents this run may use",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return agentCraftSend(cmd, map[string]any{"op": "documents"})
		},
	}
	return cmd
}

func newAgentCraftCreateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create <app> <name> --request-id <id>",
		Short: "Create a new document for the person in this chat",
		Args:  cobra.ExactArgs(2),
	}
	cmd.Flags().String("source", "", "Start from this file (/output/<agent>/… or /crew/shared/…) instead of an empty document")
	cmd.Flags().String("from-doc", "", "With pdf: make it from this Word document of the chat (page id), from its last saved version")
	cmd.Flags().String("request-id", "", "A new id for this document, reused only to retry the same one")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		source, _ := cmd.Flags().GetString("source")
		id, _ := cmd.Flags().GetString("request-id")
		if strings.TrimSpace(args[1]) == "" {
			return fmt.Errorf("the name must not be empty")
		}
		if strings.TrimSpace(id) == "" || len(id) > 128 {
			return fmt.Errorf("--request-id must be non-empty and at most 128 bytes")
		}
		body := map[string]any{"op": "create", "app": args[0], "name": args[1], "request_id": id}
		if source != "" {
			body["source"] = source
		}
		if doc, _ := cmd.Flags().GetString("from-doc"); doc != "" {
			body["from_doc"] = doc
		}
		return agentCraftSend(cmd, body)
	}
	return cmd
}

func newAgentCraftToolsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tools [<doc>]",
		Short: "Search a document's native tools (compact), or show one tool's schema",
		Args:  cobra.MaximumNArgs(1),
	}
	cmd.Flags().String("search", "", "Words to look for in tool names and descriptions")
	cmd.Flags().String("tool", "", "Show this one tool with its full input schema")
	cmd.Flags().Int("limit", 12, "Most tools to list (1-50)")
	cmd.Flags().Int("offset", 0, "Skip this many matching tools")
	cmd.Flags().Bool("withheld", false, "Also count declared tools this document does not offer, by reason")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		search, _ := cmd.Flags().GetString("search")
		tool, _ := cmd.Flags().GetString("tool")
		limit, _ := cmd.Flags().GetInt("limit")
		withheld, _ := cmd.Flags().GetBool("withheld")
		offset, _ := cmd.Flags().GetInt("offset")
		if offset < 0 {
			return fmt.Errorf("--offset must be non-negative")
		}
		if limit < 1 || limit > 50 {
			return fmt.Errorf("--limit must be 1-50")
		}
		body := map[string]any{"op": "tools", "limit": limit}
		if offset > 0 {
			body["offset"] = offset
		}
		if d := agentCraftDoc(args); d != "" {
			body["doc"] = d
		}
		if s := strings.TrimSpace(search); s != "" {
			body["query"] = s
		}
		if tool != "" {
			body["tool"] = tool
		}
		if withheld {
			body["withheld"] = true
		}
		return agentCraftSend(cmd, body)
	}
	return cmd
}

func newAgentCraftCallCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "call [<doc>] <tool>",
		Short: "Call one native tool of a document",
		Args:  cobra.RangeArgs(1, 2),
	}
	cmd.Flags().String("params", "{}", "The tool's parameters as a JSON object")
	cmd.Flags().Int64("base", 0, "For a change: the version you last read")
	cmd.Flags().String("request-id", "", "For a change: a new id; repeat it only to retry the same change")
	cmd.Flags().String("confirmation", "", "Repeat a needs_confirmation call with its confirmation id; not needed, Crewship makes a confirmed change itself")
	cmd.Flags().String("copy-as", "", "Presentations: put the result into a new document of this name and leave this one as it is")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		params, _ := cmd.Flags().GetString("params")
		copyAs, _ := cmd.Flags().GetString("copy-as")
		confirmation, _ := cmd.Flags().GetString("confirmation")
		base, _ := cmd.Flags().GetInt64("base")
		requestID, _ := cmd.Flags().GetString("request-id")
		if !json.Valid([]byte(params)) || !strings.HasPrefix(strings.TrimSpace(params), "{") {
			return fmt.Errorf("--params must be a JSON object")
		}
		body := map[string]any{"op": "call", "tool": args[len(args)-1], "params": json.RawMessage(params)}
		if len(args) == 2 {
			body["doc"] = agentCraftDoc(args)
		}
		if base > 0 {
			body["base_version"] = base
		}
		if requestID != "" {
			body["request_id"] = requestID
		}
		if confirmation != "" {
			body["confirmation_id"] = confirmation
		}
		if copyAs != "" {
			body["copy_as"] = copyAs
		}
		return agentCraftSend(cmd, body)
	}
	return cmd
}

func newAgentCraftUndoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "undo [<doc>] --version <version> --request-id <id>",
		Short: "Undo your latest Craft edit in this chat as a new version",
		Args:  cobra.MaximumNArgs(1),
	}
	cmd.Flags().Int64("version", 0, "Saved version to undo (at least 2)")
	cmd.Flags().String("request-id", "", "A new id for this undo, reused only to retry it")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		version, _ := cmd.Flags().GetInt64("version")
		id, _ := cmd.Flags().GetString("request-id")
		if version < 2 {
			return fmt.Errorf("--version must be at least 2")
		}
		if strings.TrimSpace(id) == "" || len(id) > 128 {
			return fmt.Errorf("--request-id must be non-empty and at most 128 bytes")
		}
		body := map[string]any{"op": "undo", "version": version, "request_id": id}
		if d := agentCraftDoc(args); d != "" {
			body["doc"] = d
		}
		return agentCraftSend(cmd, body)
	}
	return cmd
}

func registerAgentCraftCommands(parent *cobra.Command) {
	for _, sub := range []*cobra.Command{newAgentCraftDocumentsCmd(), newAgentCraftCreateCmd(), newAgentCraftToolsCmd(), newAgentCraftCallCmd(), newAgentCraftUndoCmd()} {
		sub.Flags().String("sidecar", "http://127.0.0.1:9119", "Local sidecar HTTP origin (loopback only)")
		parent.AddCommand(sub)
	}
}

func init() {
	registerAgentCraftCommands(agentCraftCmd)
	agentCmd.AddCommand(agentCraftCmd)
}
