package main

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// memoryDeleteCmd is the CLI half of the chat Memory panel's delete: one
// entry removed from an agent's AGENT.md (or its crew's CREW.md) through
// DELETE /api/v1/agents/{agentId}/memory/entries, the same versioned write
// `memory add` goes through.
var memoryDeleteCmd = &cobra.Command{
	Use:   "delete <entry>",
	Short: "Remove one entry from an agent's memory (server API)",
	Long: `Remove one entry from what an agent remembers. The entry is the text of one
bullet of the agent's AGENT.md, or of its crew's CREW.md with --scope crew,
with or without its leading "- ". The newest matching bullet is removed
through the server's versioned memory write: 'memory versions' keeps the
earlier version, the ledger records you as the author of the removal and the
workspace audit log records it.

Requires MANAGER or above, or the memory.write capability; crew memory also
needs membership of that crew or an OWNER/ADMIN role.

--expected-sha256 refuses the removal when the file changed since you read
it. --operation-id makes a retry safe: the same id answers with the first
removal.

Examples:
  crewship memory delete --agent martin "Loan book lives in Finance / Lending"
  crewship memory delete --agent martin --scope crew "Report amounts in CZK"`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		agentRef, _ := cmd.Flags().GetString("agent")
		scope, _ := cmd.Flags().GetString("scope")
		opID, _ := cmd.Flags().GetString("operation-id")
		expected, _ := cmd.Flags().GetString("expected-sha256")
		if agentRef == "" {
			return fmt.Errorf("--agent is required")
		}
		if scope != "agent" && scope != "crew" {
			return fmt.Errorf("--scope must be agent or crew")
		}
		entry := strings.TrimSpace(args[0])
		if entry == "" {
			return fmt.Errorf("entry is empty")
		}
		if opID == "" {
			opID = "cli-" + uuid.NewString()
		}
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		agentID, err := resolveAgentID(client, agentRef)
		if err != nil {
			return err
		}
		body := map[string]string{"operation_id": opID, "entry": entry, "scope": scope}
		if expected != "" {
			body["expected_sha256"] = expected
		}
		resp, err := client.Do(http.MethodDelete, "/api/v1/agents/"+agentID+"/memory/entries", body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out memoryEntryResult
		if err := cli.ReadJSON(resp, &out); err != nil {
			return err
		}
		return newFormatter().Auto(out, []string{"SCOPE", "FILE", "REVISION", "REMOVED"},
			[][]string{{out.Scope, out.File, strconv.FormatInt(out.Revision, 10), out.Entry}})
	},
}

func init() {
	memoryDeleteCmd.Flags().String("agent", "", "agent slug or id whose memory loses the entry")
	memoryDeleteCmd.Flags().String("scope", "agent", "agent (AGENT.md) or crew (the crew's CREW.md)")
	memoryDeleteCmd.Flags().String("operation-id", "", "idempotency key; a retry with the same id removes the entry once")
	memoryDeleteCmd.Flags().String("expected-sha256", "", "refuse the removal when the file no longer has this revision")
	memoryCmd.AddCommand(memoryDeleteCmd)
}
