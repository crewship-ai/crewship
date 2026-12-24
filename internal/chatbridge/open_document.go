package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/crewship-ai/crewship/internal/chatqueue"
)

// OpenDocumentMetadataKey is the send metadata key a client uses to say which
// chat document the person has open beside the chat (P1b). The saved message
// carries the server-verified document under the same key.
const OpenDocumentMetadataKey = "open_document"

// requestedOpenDocument parses a client's open_document claim:
//
//	{"attachment_id": "…", "page_id": "…", "version": 7, "format": "xlsx", "view": "editing"}
//
// attachment_id or page_id is required; version, format and view are
// optional. format is ignored (the server derives it). ok=false: no claim or
// a malformed one, which is dropped like any other invalid claim.
func requestedOpenDocument(metadata map[string]any) (chatqueue.OpenDocumentRequest, bool, error) {
	raw, present := metadata[OpenDocumentMetadataKey]
	if !present || raw == nil {
		return chatqueue.OpenDocumentRequest{}, false, nil
	}
	bad := func(why string) (chatqueue.OpenDocumentRequest, bool, error) {
		return chatqueue.OpenDocumentRequest{}, false, errors.New(why)
	}
	obj, ok := raw.(map[string]any)
	if !ok || len(obj) > 8 {
		return bad("not an object")
	}
	var req chatqueue.OpenDocumentRequest
	for key, dst := range map[string]*string{"attachment_id": &req.AttachmentID, "page_id": &req.PageID} {
		v, present := obj[key]
		if !present || v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok || (s != "" && !artifactRefID.MatchString(s)) {
			return bad(key + " is malformed")
		}
		*dst = s
	}
	if req.AttachmentID == "" && req.PageID == "" {
		return bad("no attachment_id or page_id")
	}
	if v, present := obj["version"]; present && v != nil {
		n, ok := v.(float64)
		if !ok || n < 1 || n > 1e15 || n != math.Trunc(n) {
			return bad("version is malformed")
		}
		req.Version = int64(n)
	}
	switch obj["view"] {
	case nil, chatqueue.OpenDocumentViewing:
	case chatqueue.OpenDocumentEditing:
		req.Editing = true
	default:
		return bad("view is malformed")
	}
	return req, true, nil
}

// openDocumentFor verifies the open_document claim of a send and returns the
// document to pin to the message and its run, or nil. An absent, malformed
// or unverifiable claim never fails the send: it is dropped and logged
// (without the file's name).
func (b *Bridge) openDocumentFor(ctx context.Context, info *ChatInfo, userID, chatID string, metadata map[string]any) *chatqueue.OpenDocument {
	req, ok, err := requestedOpenDocument(metadata)
	if err != nil {
		b.logger.Info("open_document dropped", "chat_id", chatID, "reason", err.Error())
		return nil
	}
	if !ok {
		return nil
	}
	pages, _ := b.artifactRefRecorder.(CraftOpenPages)
	if info == nil || (b.attachmentLookup == nil && pages == nil) {
		b.logger.Info("open_document dropped", "chat_id", chatID, "reason", "no document lookup")
		return nil
	}
	if info.Visibility == "group" {
		b.logger.Info("open_document dropped", "chat_id", chatID, "reason", "group chat")
		return nil
	}
	doc, err := chatqueue.OpenDocument{}, chatqueue.ErrOpenDocumentUnavailable
	if b.attachmentLookup != nil {
		doc, err = b.attachmentLookup.ResolveOpenDocument(ctx, info.WorkspaceID, chatID, info.AgentID, userID, req)
	}
	// A Craft document opened beside the chat need not be a file of it.
	if a := info.HumanAuthority; errors.Is(err, chatqueue.ErrOpenDocumentUnavailable) && pages != nil && req.AttachmentID == "" &&
		a != nil && a.ChatID == chatID && a.UserID == userID && a.AgentID == info.AgentID && a.WorkspaceID == info.WorkspaceID {
		doc, err = pages.OpenCraftPage(ctx, a, req)
	}
	if err != nil {
		if errors.Is(err, chatqueue.ErrOpenDocumentUnavailable) {
			b.logger.Info("open_document dropped", "chat_id", chatID, "attachment_id", req.AttachmentID, "page_id", req.PageID, "reason", "not verified")
		} else {
			b.logger.Warn("open_document dropped", "chat_id", chatID, "attachment_id", req.AttachmentID, "page_id", req.PageID, "error", err)
		}
		return nil
	}
	return &doc
}

// savedOpenDocumentClaim turns the open_document a saved message carries back
// into a claim, so a rerun of that message is pinned to the same document
// and version, verified again.
func savedOpenDocumentClaim(saved any) (map[string]any, bool) {
	m, ok := saved.(map[string]any)
	if !ok {
		return nil, false
	}
	claim := map[string]any{}
	for _, key := range []string{"attachment_id", "page_id"} {
		if id, _ := m[key].(string); id != "" {
			claim[key] = id
		}
	}
	if len(claim) == 0 {
		return nil, false
	}
	switch v := m["version"].(type) {
	case float64:
		claim["version"] = v
	case int64:
		claim["version"] = float64(v)
	}
	if view, _ := m["view"].(string); view != "" {
		claim["view"] = view
	}
	return claim, true
}

// openDocumentFocus keeps the open document a pointer for words like "this":
// an agent asked for a new App or PDF went on reporting about the open Sheet.
const openDocumentFocus = "It only shows what words like 'this' or 'the table' may refer to. " +
	"When the request is about another file or a new one, do not mention this document, not even to say that you left it unchanged. "

// openDocumentLine is the one line a run is told about the document open
// beside the chat. The name is untrusted: control characters, quotes and
// backticks are removed and it is cut short. The line states that it is no
// permission to change the document.
func openDocumentLine(doc *chatqueue.OpenDocument) string {
	if doc == nil || (doc.AttachmentID == "" && doc.PageID == "") {
		return ""
	}
	name := strings.Map(func(r rune) rune {
		switch {
		case r < ' ' || r == 0x7f || r == ' ' || r == ' ':
			return ' '
		case r == '"' || r == '`':
			return '\''
		}
		return r
	}, doc.Name)
	chars := []rune(strings.Join(strings.Fields(name), " "))
	if len(chars) > 80 {
		chars = append(chars[:79], '…')
	}
	if len(chars) == 0 {
		chars = []rune("a file")
	}
	version := fmt.Sprintf("version %d", doc.Version)
	if doc.LatestVersion > doc.Version {
		version += fmt.Sprintf(", latest saved %d", doc.LatestVersion)
	}
	view := chatqueue.OpenDocumentViewing
	if doc.View == chatqueue.OpenDocumentEditing {
		view = chatqueue.OpenDocumentEditing
	}
	if doc.PageID != "" {
		// A Craft document: its own tools, never a copy (QA run 2: an agent
		// whose Craft tools refused read a copy with unzip and sed).
		return fmt.Sprintf("The person has \"%s\" (%s, %s) open beside the chat as a Craft document. "+openDocumentFocus+
			"Prefer MCP tools craft_documents, craft_tools, craft_call and craft_undo for interactive editing. For automation use their CLI equivalents (crewship agent craft documents|tools|call|undo). Follow next_offset to see more tools. If refused, do what the refusal's hint says; if still refused, tell the person what they said and stop, "+
			"never read or change a copy of the file with another tool. "+
			"Having it open does not let you change it; that still needs Allow agent edits for that document.",
			string(chars), version, view)
	}
	return fmt.Sprintf("The person has \"%s\" (%s, %s) open beside the chat. "+openDocumentFocus+"Read it with: crewship agent attachment read %s. "+
		"Having it open does not let you change it; that still needs Allow agent edits for that document.",
		string(chars), version, view, doc.AttachmentID)
}
