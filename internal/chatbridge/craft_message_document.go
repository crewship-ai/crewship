package chatbridge

import (
	"context"
	"slices"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
)

// CraftMessageDocumentRecorder is optional on the ArtifactRefRecorder. It
// records the Craft document a human message is about without consent (the
// one open beside the chat, or one the message names with no editor open), so
// that message's run may read it through the Craft agent tools, and finds the
// named one (craft-native KONTRAKT 6b).
type CraftMessageDocumentRecorder interface {
	// NamedCraftDocument returns the one Craft document of the chat the text
	// names and its head version for reading.
	NamedCraftDocument(ctx context.Context, receipt *chataudience.Receipt, content string) (page string, version int64, err error)
	RecordCraftMessageDocument(ctx context.Context, receipt *chataudience.Receipt, message, page, source string, version int64) error
	// RecordCraftConsentOff records a send with a document open and the
	// switch off that leaves no message document: a queued send, or a claim
	// that could not be verified. ref names the send.
	RecordCraftConsentOff(ctx context.Context, receipt *chataudience.Receipt, ref, page, attachment string) error
}

// CraftOpenPages is optional on the ArtifactRefRecorder: it verifies an open
// Craft document that is no file of the chat, known only by its page.
type CraftOpenPages interface {
	// OpenCraftPage returns the document when the receipt's person has it as
	// their own personal document, otherwise ErrOpenDocumentUnavailable.
	OpenCraftPage(ctx context.Context, receipt *chataudience.Receipt, req chatqueue.OpenDocumentRequest) (chatqueue.OpenDocument, error)
}

// CraftDocumentApplications is optional on the ArtifactRefRecorder: it names
// the Craft application of an attached native document ("" for none).
type CraftDocumentApplications interface {
	CraftApplicationOf(ctx context.Context, receipt *chataudience.Receipt, page string) string
	// CraftAgentTools reports whether agents have tools for documents of app
	// in the receipt's workspace.
	CraftAgentTools(ctx context.Context, receipt *chataudience.Receipt, app string) (bool, error)
}

// craftAttachedApps returns the Craft application of each attached page
// ("" when unknown or not a native Craft document), and which of them agents
// have no tools for in this workspace.
func (b *Bridge) craftAttachedApps(ctx context.Context, info *ChatInfo, pages []string) (apps, toolless []string) {
	apps = make([]string, len(pages))
	r, ok := b.artifactRefRecorder.(CraftDocumentApplications)
	if !ok || info == nil || info.HumanAuthority == nil {
		return apps, nil
	}
	for i, p := range pages {
		apps[i] = r.CraftApplicationOf(ctx, info.HumanAuthority, p)
		if apps[i] == "" || slices.Contains(toolless, apps[i]) {
			continue
		}
		on, err := r.CraftAgentTools(ctx, info.HumanAuthority, apps[i])
		if err != nil {
			// Not known is not "off": the run gets the usual text, and the tools say themselves if they are.
			b.logger.Warn("agent tools of an attached document", "application", apps[i], "chat_id", info.HumanAuthority.ChatID, "error", err)
		} else if !on {
			toolless = append(toolless, apps[i])
		}
	}
	return apps, toolless
}

type craftNamedDocument struct {
	page    string
	version int64
}

// namedCraftDocument finds the document a message without an open document
// or references names. skip is set when the message already carries
// something for the agent (references, a page, a resend).
func (b *Bridge) namedCraftDocument(ctx context.Context, info *ChatInfo, content string, metadata map[string]any, skip bool) *craftNamedDocument {
	if skip || info == nil || info.HumanAuthority == nil || info.Visibility == "group" || b.artifactRefRecorder == nil {
		return nil
	}
	if _, open := metadata[OpenDocumentMetadataKey]; open {
		return nil
	}
	r, ok := b.artifactRefRecorder.(CraftMessageDocumentRecorder)
	if !ok {
		return nil
	}
	page, version, err := r.NamedCraftDocument(ctx, info.HumanAuthority, content)
	if err != nil {
		b.logger.Warn("named craft document", "chat_id", info.HumanAuthority.ChatID, "error", err)
		return nil
	}
	if page == "" {
		return nil
	}
	return &craftNamedDocument{page: page, version: version}
}

// recordCraftMessageDocument records what the stored message is about, read
// only: the verified open document, else the named one. A failure only means
// the run cannot read it through the Craft tools; the message stands.
func (b *Bridge) recordCraftMessageDocument(ctx context.Context, info *ChatInfo, message string, open *chatqueue.OpenDocument, claimed *chatqueue.OpenDocumentRequest, named *craftNamedDocument) {
	if info == nil || info.HumanAuthority == nil || message == "" {
		return
	}
	r, ok := b.artifactRefRecorder.(CraftMessageDocumentRecorder)
	if !ok {
		return
	}
	var err error
	switch {
	case open != nil && open.PageID != "":
		err = r.RecordCraftMessageDocument(ctx, info.HumanAuthority, message, open.PageID, "open_document", open.Version)
	case open == nil && claimed != nil:
		// A document was open but the claim did not verify: it still ends a
		// carried consent (review H2), and binds nothing.
		err = r.RecordCraftConsentOff(ctx, info.HumanAuthority, message, claimed.PageID, claimed.AttachmentID)
	case named != nil:
		err = r.RecordCraftMessageDocument(ctx, info.HumanAuthority, message, named.page, "named", named.version)
	}
	if err != nil {
		b.logger.Warn("craft message document", "chat_id", info.HumanAuthority.ChatID, "error", err)
	}
}

// recordQueuedConsentOff: a queued item keeps no metadata, so a send queued
// with a document open records at once that it was sent with the switch off
// (a queued send never carries artifact_refs), before its run (review H2).
func (b *Bridge) recordQueuedConsentOff(ctx context.Context, info *ChatInfo, userID, chatID, itemID string, metadata map[string]any) {
	req, ok, err := requestedOpenDocument(metadata)
	if err != nil || !ok || info == nil || info.HumanAuthority == nil || itemID == "" {
		return
	}
	r, ok := b.artifactRefRecorder.(CraftMessageDocumentRecorder)
	if !ok {
		return
	}
	page := req.PageID
	if doc := b.openDocumentFor(ctx, info, userID, chatID, metadata); doc != nil && doc.PageID != "" {
		page = doc.PageID
	}
	if err := r.RecordCraftConsentOff(ctx, info.HumanAuthority, "queue:"+itemID, page, req.AttachmentID); err != nil {
		b.logger.Warn("craft consent off", "chat_id", chatID, "error", err)
	}
}

// openDocumentClaim is the client's well-formed open_document claim, or nil.
func openDocumentClaim(metadata map[string]any) *chatqueue.OpenDocumentRequest {
	req, ok, err := requestedOpenDocument(metadata)
	if err != nil || !ok {
		return nil
	}
	return &req
}
