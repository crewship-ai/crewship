package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// `crewship agent attachment read <id>` — run INSIDE an agent run. It prints a
// chat attachment that is stored outside the container to stdout and writes
// nothing to disk. The server decides whether this run may read it: only the
// run's own chat's attachments are readable, and anything else answers "not
// found".
var agentAttachmentCmd = &cobra.Command{
	Use:   "attachment",
	Short: "Read chat attachments from inside an agent run",
}

func newAgentAttachmentReadCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "read <attachment-id>",
		Short: "Print one attachment of this run's chat to stdout (text as is, other files as base64)",
		Long: `Print one attachment of the chat that started this run.

Run inside an agent run: it uses the run's CREWSHIP_AGENT_TOKEN and the local
sidecar. Text arrives inside an <untrusted> block, which marks it as data; any
other file arrives as base64. Large files are cut to a budget, and a note on
stderr says so. Nothing is saved: write the output to a file yourself only if
you need a copy, and keep in mind that the working directory is visible to the
whole crew.`,
		Args: cobra.ExactArgs(1),
	}
	cmd.Flags().String("sidecar", "http://127.0.0.1:9119", "Local sidecar HTTP origin (loopback only)")
	cmd.Flags().Bool("json", false, "Print the whole response (metadata and content) as JSON")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		endpoint, _ := cmd.Flags().GetString("sidecar")
		if err := validateAgentSidecarOrigin(endpoint); err != nil {
			return err
		}
		if err := validateEntityCLIIdentifier(args[0]); err != nil {
			return fmt.Errorf("invalid attachment id")
		}
		token := os.Getenv("CREWSHIP_AGENT_TOKEN")
		if token == "" {
			return fmt.Errorf("CREWSHIP_AGENT_TOKEN is required inside the current agent run")
		}
		req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, endpoint+"/attachment/"+url.PathEscape(args[0]), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var att struct {
			ID          string `json:"id" yaml:"id"`
			Filename    string `json:"filename" yaml:"filename"`
			ContentType string `json:"content_type" yaml:"content_type"`
			SizeBytes   int64  `json:"size_bytes" yaml:"size_bytes"`
			SHA256      string `json:"sha256" yaml:"sha256"`
			Encoding    string `json:"encoding" yaml:"encoding"`
			Content     string `json:"content" yaml:"content"`
			Truncated   bool   `json:"truncated" yaml:"truncated"`
		}
		if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
			var raw map[string]any
			if err := cli.ReadJSON(resp, &raw); err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(raw)
		}
		if err := cli.ReadJSON(resp, &att); err != nil {
			return err
		}
		return writeAgentAttachment(cmd.OutOrStdout(), cmd.ErrOrStderr(), att.ContentType, att.Encoding, att.Content, att.SizeBytes, att.Truncated)
	}
	return cmd
}

// writeAgentAttachment prints the content to out and one line of metadata to
// errOut, so `> file` captures only the content.
func writeAgentAttachment(out, errOut io.Writer, contentType, encoding, content string, size int64, truncated bool) error {
	note := fmt.Sprintf("%s, %d bytes, %s", contentType, size, encoding)
	if truncated {
		note += ", truncated to the read budget"
	}
	fmt.Fprintln(errOut, "attachment: "+note)
	if _, err := io.WriteString(out, content); err != nil {
		return err
	}
	if !strings.HasSuffix(content, "\n") {
		_, err := io.WriteString(out, "\n")
		return err
	}
	return nil
}

func init() {
	agentAttachmentCmd.AddCommand(newAgentAttachmentReadCmd())
	agentCmd.AddCommand(agentAttachmentCmd)
}
