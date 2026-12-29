package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
)

// A chat's file opened as the chat's own Craft document, each route with a
// CLI caller:
//
//	crewship chat attachments open-document <chat> <id> --yes   POST /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document
//	crewship chat attachments share-document <chat> <id> --yes  POST /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document/share

// chatAttachmentDocumentOut is the document a chat file opens as. The first
// open answers with the editor's initialize receipt, whose session token is
// never printed: only the document's identity is.
type chatAttachmentDocumentOut struct {
	PageID      string `json:"page_id" yaml:"page_id"`
	Slug        string `json:"slug,omitempty" yaml:"slug,omitempty"`
	Application string `json:"application,omitempty" yaml:"application,omitempty"`
	State       string `json:"state,omitempty" yaml:"state,omitempty"`
	Shared      bool   `json:"shared" yaml:"shared"`
}

// chatAttachmentDocumentWire reads both answers: the document (200) and the
// initialize receipt of a document this request made (201).
type chatAttachmentDocumentWire struct {
	PageID        string `json:"page_id" yaml:"page_id"`
	Slug          string `json:"slug" yaml:"slug"`
	Application   string `json:"application" yaml:"application"`
	ApplicationID string `json:"application_id" yaml:"application_id"`
	State         string `json:"state" yaml:"state"`
	Shared        bool   `json:"shared" yaml:"shared"`
}

func chatAttachmentDocumentPath(agentID, chatID, attachmentID string) string {
	return "/api/v1/agents/" + url.PathEscape(agentID) + "/chats/" + url.PathEscape(chatID) +
		"/attachments/" + url.PathEscape(attachmentID) + "/document"
}

func chatAttachmentDocumentRequest(cmd *cobra.Command, args []string, share bool) (chatAttachmentDocumentOut, error) {
	var out chatAttachmentDocumentOut
	for _, id := range args {
		if err := validateEntityCLIIdentifier(id); err != nil {
			return out, err
		}
	}
	client, err := requireAuthAndWorkspace()
	if err != nil {
		return out, err
	}
	chatID, attachmentID := args[0], args[1]
	agentID, err := resolveChatAgent(cmd, client, chatID)
	if err != nil {
		return out, err
	}
	path := chatAttachmentDocumentPath(agentID, chatID, attachmentID)
	if share {
		path += "/share"
	} else {
		// A cold engine can take 90 seconds before initialization even starts.
		// Wait for this open rather than replaying a POST that can create a page.
		client = client.WithContext(cmd.Context()).WithSinglePost()
		if os.Getenv("CREWSHIP_HTTP_TIMEOUT") == "" {
			client = client.WithTimeout(2 * time.Minute)
		}
	}
	var body any
	if share {
		if version, _ := cmd.Flags().GetString("share-anyway"); version != "" {
			body = map[string]string{"share_anyway": version}
		}
	}
	resp, err := client.Post(path, body)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		var refused *cli.APIError
		if share && errors.As(err, &refused) && refused.Status == http.StatusConflict && refused.Extensions["code"] == "share_unconfirmed" {
			return out, fmt.Errorf("%w Repeat with --share-anyway %v to share this version all the same", err, refused.Extensions["version"])
		}
		return out, err
	}
	var wire chatAttachmentDocumentWire
	if err := cli.ReadJSON(resp, &wire); err != nil {
		return out, err
	}
	out = chatAttachmentDocumentOut{PageID: wire.PageID, Slug: wire.Slug, Application: wire.Application, State: wire.State, Shared: wire.Shared}
	if out.Application == "" {
		out.Application = wire.ApplicationID
	}
	if out.State == "" {
		// The initialize receipt: version 1 is stored, so the document is ready.
		out.State = "ready"
	}
	return out, nil
}

func printChatAttachmentDocument(cmd *cobra.Command, doc chatAttachmentDocumentOut, verb string) error {
	return resolvedFormatter(cmd).AutoHuman(doc, func() {
		name := doc.Slug
		if name == "" {
			name = "@" + doc.PageID
		}
		cli.PrintSuccess(fmt.Sprintf("%s %s (%s, %s).", verb, sanitizeTerminal(name), sanitizeTerminal(orDash(doc.Application)), sanitizeTerminal(doc.State)))
	})
}

var chatAttachmentsOpenDocumentCmd = &cobra.Command{
	Use:   "open-document <chat-id> <attachment-id>",
	Short: "Open a chat file as the chat's own Craft document",
	Long: `Open a file attached to a chat in its Craft application: a workbook
(.xlsx, .xlsm) in Sheet, a drawing (.dxf) in CAD, a .figcraft file in
FigCraft, a PowerPoint file (.pptx) in Presentation. The first open makes one document per attachment, owned by the
person who started the chat and kept with the chat; later opens return the
same document. It stays out of the Artifacts library until
'share-document'.

The first open creates a document, so it needs --yes.

Examples:
  crewship chat attachments open-document c_abc123 att_xyz789 --yes
  crewship chat attachments open-document c_abc123 att_xyz789 --yes --format json`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if yes, _ := cmd.Flags().GetBool("yes"); !yes {
			return apiValidation("opening a chat file can create a document; confirm with --yes")
		}
		doc, err := chatAttachmentDocumentRequest(cmd, args, false)
		if err != nil {
			return err
		}
		return printChatAttachmentDocument(cmd, doc, "Opened")
	},
}

var chatAttachmentsShareDocumentCmd = &cobra.Command{
	Use:   "share-document <chat-id> <attachment-id>",
	Short: "Put a chat file's document into the Artifacts library",
	Long: `Share the document a chat file was opened as ('open-document') into the
Artifacts library, the same as the chat's "Share as artifact" button. Only
the person who opened the file may share it; from then on it follows the
library's own sharing like any Page. Sharing again changes nothing.

A Sheet has to be calculated first. When Crewship does not know a formula, the
refusal names it and the version; --share-anyway with that version shares it.

Examples:
  crewship chat attachments share-document c_abc123 att_xyz789 --yes`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if yes, _ := cmd.Flags().GetBool("yes"); !yes {
			return apiValidation("sharing puts the document into the Artifacts library; confirm with --yes")
		}
		doc, err := chatAttachmentDocumentRequest(cmd, args, true)
		if err != nil {
			return err
		}
		return printChatAttachmentDocument(cmd, doc, "Shared")
	},
}

func init() {
	for _, c := range []*cobra.Command{chatAttachmentsOpenDocumentCmd, chatAttachmentsShareDocumentCmd} {
		c.Flags().String("agent", "", "Override the auto-resolved agent slug or ID")
		c.Flags().Bool("yes", false, "Confirm the change")
		chatAttachmentsCmd.AddCommand(c)
	}
	chatAttachmentsShareDocumentCmd.Flags().String("share-anyway", "", "Share this version of a Sheet although Crewship cannot calculate some of its formulas")
}
