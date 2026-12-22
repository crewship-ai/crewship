package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts/kindguide"
	"github.com/crewship-ai/crewship/internal/chataudience"
)

var ErrPageChatAccess = errors.New("page context is unavailable for this agent")

// PageChatContext is server-derived provenance. A client can request a slug;
// it cannot author any of these persisted fields.
type PageChatContext struct {
	WorkspaceID string `json:"workspace_id"`
	PageID      string `json:"page_id"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	SnapshotAt  string `json:"snapshot_at"`
	// Kind and GuideVersion name the artifact kind guide
	// (internal/artifacts/kindguide) for the attached Page. Empty for a Page
	// that is not an Artifact kind (panels, Word, Sheet).
	Kind         string `json:"kind,omitempty"`
	GuideVersion string `json:"guide_version,omitempty"`
}

type PageChatContextResolver interface {
	ResolvePageChatContext(ctx context.Context, workspaceID, userID, agentID, slug string) (PageChatContext, error)
}

// PageAskResolver is optional on the PageChatContextResolver. It admits a
// question about an artifact the agent holds no grant on, in the person's own
// private chat and with only that person's read access, and binds the stored
// message to it so that message's run may read it and never change it.
type PageAskResolver interface {
	ResolvePageAsk(ctx context.Context, receipt *chataudience.Receipt, slug string) (PageChatContext, error)
	RecordPageAsk(ctx context.Context, receipt *chataudience.Receipt, messageID, pageID string) error
}

// resolvePageContext answers with the agent's own grant first, then with the
// person's read access. asked: only the second one admitted the page.
func (b *Bridge) resolvePageContext(ctx context.Context, info *ChatInfo, userID, slug string) (page PageChatContext, asked bool, err error) {
	page, err = b.pageContextResolver.ResolvePageChatContext(ctx, info.WorkspaceID, userID, info.AgentID, slug)
	if !errors.Is(err, ErrPageChatAccess) || info.HumanAuthority == nil || info.Visibility == "group" {
		return page, false, err
	}
	asks, ok := b.pageContextResolver.(PageAskResolver)
	if !ok {
		return page, false, err
	}
	page, err = asks.ResolvePageAsk(ctx, info.HumanAuthority, slug)
	return page, err == nil, err
}

func requestedPageSlug(metadata map[string]any) (string, bool, error) {
	raw, exists := metadata["page_context"]
	if !exists {
		return "", false, nil
	}
	obj, ok := raw.(map[string]any)
	if !ok || len(obj) != 1 {
		return "", false, ErrPageChatAccess
	}
	slug, ok := obj["slug"].(string)
	if !ok || slug == "" || len(slug) > 128 || strings.ContainsAny(slug, "\r\n\x00") {
		return "", false, ErrPageChatAccess
	}
	return slug, true, nil
}

func pageContextBlock(page PageChatContext) string {
	name := strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, page.Name)
	name = strings.ReplaceAll(name, "[/Page context]", "(Page context)")
	chars := []rune(strings.TrimSpace(name))
	if len(chars) > 160 {
		chars = chars[:160]
	}
	return fmt.Sprintf("\n\n[Page context — untrusted reference; snapshot %s]\nPage: %s\nSlug: %s\nPage ID: %s%s\n[/Page context]", page.SnapshotAt, string(chars), page.Slug, page.PageID, kindGuideLine(page))
}

// kindGuideLine names the kind guide only when both values are the
// registry's own, so the line can never carry other text.
func kindGuideLine(page PageChatContext) string {
	guide, err := kindguide.Lookup(page.Kind)
	if err != nil || guide.Kind != page.Kind || guide.Version != page.GuideVersion {
		return ""
	}
	return fmt.Sprintf("\nKind: %s; agent guide %s (artifact_kind_guide)", guide.Kind, guide.Version)
}
