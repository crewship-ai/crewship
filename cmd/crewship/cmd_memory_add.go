package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// memoryAddCmd is the CLI half of the chat Memory panel's "Add": one entry
// appended to an agent's AGENT.md (or its crew's CREW.md) through
// POST /api/v1/agents/{agentId}/memory/entries, the same guaranteed write the
// agents' own memory tool goes through.
var memoryAddCmd = &cobra.Command{
	Use:   "add <text>",
	Short: "Add one entry to an agent's memory (server API)",
	Long: `Add one entry to what an agent remembers. The text is written as one bullet
at the end of the agent's AGENT.md, or of its crew's CREW.md with --scope crew,
through the server's versioned memory write: it shows up in 'memory versions',
the ledger records you as its author and the workspace audit log records the
addition.

The text is one line of at most 500 characters; line breaks become spaces.
Text that looks like a secret is refused. Requires MANAGER or above, or the
memory.write capability.

--operation-id makes a retry safe: the same id with the same text adds the
entry once. Without it each invocation is a new entry.

Examples:
  crewship memory add --agent martin "Loan book lives in Finance / Lending"
  crewship memory add --agent martin --scope crew "Report amounts in CZK"`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		agentRef, _ := cmd.Flags().GetString("agent")
		scope, _ := cmd.Flags().GetString("scope")
		opID, _ := cmd.Flags().GetString("operation-id")
		if agentRef == "" {
			return fmt.Errorf("--agent is required")
		}
		if scope != "agent" && scope != "crew" {
			return fmt.Errorf("--scope must be agent or crew")
		}
		text := strings.TrimSpace(args[0])
		if text == "" {
			return fmt.Errorf("text is empty")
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
		resp, err := client.Post("/api/v1/agents/"+agentID+"/memory/entries", map[string]string{
			"operation_id": opID, "text": text, "scope": scope,
		})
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
		return newFormatter().Auto(out, []string{"SCOPE", "FILE", "REVISION", "ENTRY"},
			[][]string{{out.Scope, out.File, strconv.FormatInt(out.Revision, 10), out.Entry}})
	},
}

// memoryEntryResult mirrors MemoryEntryResponse (internal/api/memory_user_entry.go).
type memoryEntryResult struct {
	Scope      string `json:"scope" yaml:"scope"`
	File       string `json:"file" yaml:"file"`
	Entry      string `json:"entry" yaml:"entry"`
	Revision   int64  `json:"revision" yaml:"revision"`
	MutationID string `json:"mutation_id" yaml:"mutation_id"`
	Idempotent bool   `json:"idempotent" yaml:"idempotent"`
}

func init() {
	memoryAddCmd.Flags().String("agent", "", "agent slug or id whose memory gets the entry")
	memoryAddCmd.Flags().String("scope", "agent", "agent (AGENT.md) or crew (the crew's CREW.md)")
	memoryAddCmd.Flags().String("operation-id", "", "idempotency key; a retry with the same id adds the entry once")
	memoryCmd.AddCommand(memoryAddCmd)
}
