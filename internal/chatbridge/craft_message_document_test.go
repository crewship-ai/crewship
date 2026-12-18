package chatbridge

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

type craftDocRecorder struct {
	off []string
}

func (craftDocRecorder) ArtifactRefsEnabled(context.Context, string) (bool, error) { return true, nil }
func (craftDocRecorder) CheckArtifactRefVersions(context.Context, *chataudience.Receipt, []string, map[string]int64) error {
	return nil
}
func (craftDocRecorder) RecordArtifactRefVersions(context.Context, *chataudience.Receipt, string, []string, map[string]int64) error {
	return nil
}
func (craftDocRecorder) NamedCraftDocument(context.Context, *chataudience.Receipt, string) (string, int64, error) {
	return "", 0, nil
}
func (craftDocRecorder) RecordCraftMessageDocument(context.Context, *chataudience.Receipt, string, string, string, int64) error {
	return nil
}
func (r *craftDocRecorder) RecordCraftConsentOff(_ context.Context, _ *chataudience.Receipt, ref, page, attachment string) error {
	r.off = append(r.off, ref+"|"+page+"|"+attachment)
	return nil
}

// Review H2: a send queued with a document open, and one whose open_document
// claim did not verify, still record "sent with the switch off".
func TestCraftConsentOffForQueuedAndUnverifiedSends(t *testing.T) {
	rec := &craftDocRecorder{}
	b := &Bridge{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	b.artifactRefRecorder = rec
	info := &ChatInfo{WorkspaceID: "ws", HumanAuthority: &chataudience.Receipt{ChatID: "chat"}}
	meta := map[string]any{OpenDocumentMetadataKey: map[string]any{"page_id": "page-1", "attachment_id": "att-1", "view": "editing"}}
	b.recordQueuedConsentOff(context.Background(), info, "user", "chat", "item-1", meta)
	b.recordQueuedConsentOff(context.Background(), info, "user", "chat", "item-2", map[string]any{})
	b.recordCraftMessageDocument(context.Background(), info, "msg-1", nil, openDocumentClaim(meta), nil)
	if len(rec.off) != 2 || rec.off[0] != "queue:item-1|page-1|att-1" || rec.off[1] != "msg-1|page-1|att-1" {
		t.Fatalf("off markers %v", rec.off)
	}
}
