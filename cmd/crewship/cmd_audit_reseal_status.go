package main

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

type auditChainStatus struct {
	NeedsReseal bool   `json:"needs_reseal" yaml:"needs_reseal"`
	Reason      string `json:"reason,omitempty" yaml:"reason,omitempty"`
	TailSeq     int64  `json:"tail_seq" yaml:"tail_seq"`
	TailAt      string `json:"tail_at,omitempty" yaml:"tail_at,omitempty"`
	CanReseal   bool   `json:"can_reseal" yaml:"can_reseal"`
}

type auditResealStatusResult struct {
	WorkspaceID   string            `json:"workspace_id" yaml:"workspace_id"`
	WorkspaceName string            `json:"workspace_name" yaml:"workspace_name"`
	Workspace     auditChainStatus  `json:"workspace" yaml:"workspace"`
	Instance      *auditChainStatus `json:"instance,omitempty" yaml:"instance,omitempty"`
}

func newAuditResealStatusCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reseal-status",
		Short: "Show whether the workspace (and, for the instance authority, the instance) audit chain needs a new segment",
		Args:  cobra.NoArgs,
	}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		if _, err := client.ResolveWorkspaceIDStrict(cmd.Context()); err != nil {
			return err
		}
		response, err := client.Get("/api/v1/audit/reseal-status")
		if err != nil {
			return err
		}
		if err := cli.CheckError(response); err != nil {
			return err
		}
		var result auditResealStatusResult
		if err := cli.ReadJSON(response, &result); err != nil {
			return err
		}
		return newFormatter().AutoHuman(result, func() {
			out := cmd.OutOrStdout()
			name := result.WorkspaceName
			if name == "" {
				name = result.WorkspaceID
			}
			printAuditChainStatus(out, "Workspace "+name, result.Workspace)
			if result.Instance != nil {
				printAuditChainStatus(out, "Instance", *result.Instance)
			}
		})
	}
	return cmd
}

func printAuditChainStatus(out io.Writer, label string, chain auditChainStatus) {
	state := "admits new entries"
	if chain.NeedsReseal {
		state = "needs a new segment"
		if chain.Reason != "" {
			state += " (" + chain.Reason + ")"
		}
	}
	fmt.Fprintf(out, "%s audit chain: %s; tail sequence %d", label, state, chain.TailSeq)
	if chain.TailAt != "" {
		fmt.Fprintf(out, " at %s", chain.TailAt)
	}
	fmt.Fprintln(out)
	if chain.NeedsReseal && chain.CanReseal {
		fmt.Fprintln(out, "  You can start a new segment: crewship audit head, then crewship audit reseal.")
	} else if chain.NeedsReseal {
		fmt.Fprintln(out, "  Ask the OWNER to start a new segment.")
	}
}

func init() { auditCmd.AddCommand(newAuditResealStatusCommand()) }
