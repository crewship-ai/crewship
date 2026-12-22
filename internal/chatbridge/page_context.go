package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts/kindguide"
	"github.com/crewship-ai/crewship/internal/chataudience"
)

var ErrPageChatAccess = errors.New("page context is unavailable for this agent")

// ErrPageAskVersion refuses a question about a version the person may not
// read, or that is gone. No other version is read in its place.
var ErrPageAskVersion = errors.New("the version this question is about is not available")

// PageModeAsk marks a question about the Page: its run only reads the Page,
// whatever wider grant the agent holds.
const PageModeAsk = "ask"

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
	// Mode is PageModeAsk for a question, else empty. Version is the version
	// the question is about; 0 for content without versions.
	Mode    string `json:"mode,omitempty"`
	Version int64  `json:"version,omitempty"`
}

type PageChatContextResolver interface {
	ResolvePageChatContext(ctx context.Context, workspaceID, userID, agentID, slug string) (PageChatContext, error)
}

// PageAskResolver is optional on the PageChatContextResolver. It admits a
// question about an artifact in the person's own private chat, with the
// agent's own grant or else with only that person's read access, and binds
// the stored message to it and to one version, so that message's run may read
// it and never change it. version 0 asks for the one the person sees by
// default; the answer names it.
type PageAskResolver interface {
	ResolvePageAsk(ctx context.Context, receipt *chataudience.Receipt, slug string, version int64) (PageChatContext, error)
	RecordPageAsk(ctx context.Context, receipt *chataudience.Receipt, messageID, pageID string, version int64) error
}

// pageRequest is what a client may say about a message's Page.
type pageRequest struct {
	slug    string
	ask     bool
	version int64
}

func (p pageRequest) metadata() map[string]any {
	out := map[string]any{"slug": p.slug}
	if p.ask {
		out["mode"] = PageModeAsk
		if p.version > 0 {
			out["version"] = float64(p.version)
		}
	}
	return out
}

// resolvePageContext: a question (mode ask) is always bound to its message,
// also when the agent holds a grant. Any other Page reference is answered
// with the agent's own grant first and becomes a question without one. A
// question in page.Mode must be recorded with RecordPageAsk.
func (b *Bridge) resolvePageContext(ctx context.Context, info *ChatInfo, userID string, request pageRequest) (PageChatContext, error) {
	if !request.ask {
		page, err := b.pageContextResolver.ResolvePageChatContext(ctx, info.WorkspaceID, userID, info.AgentID, request.slug)
		if !errors.Is(err, ErrPageChatAccess) {
			return page, err
		}
	}
	asks, ok := b.pageContextResolver.(PageAskResolver)
	if !ok || info.HumanAuthority == nil || info.Visibility == "group" {
		return PageChatContext{}, ErrPageChatAccess
	}
	page, err := asks.ResolvePageAsk(ctx, info.HumanAuthority, request.slug, request.version)
	if err != nil {
		return PageChatContext{}, err
	}
	page.Mode = PageModeAsk
	return page, nil
}

// pageRefusalText is what the person reads when their Page is not admitted.
func pageRefusalText(err error, version int64) string {
	if errors.Is(err, ErrPageAskVersion) {
		if version > 0 {
			return fmt.Sprintf("Version %d of this artifact is no longer available to you. Open the artifact again and ask about the version you see. Your message was not sent.", version)
		}
		return "No version of this artifact is available to you. Your message was not sent."
	}
	return "This agent can't read this Page for you. Your message was not sent."
}

func requestedPage(metadata map[string]any) (pageRequest, bool, error) {
	raw, exists := metadata["page_context"]
	if !exists {
		return pageRequest{}, false, nil
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return pageRequest{}, false, ErrPageChatAccess
	}
	var out pageRequest
	for key, value := range obj {
		switch key {
		case "slug":
			out.slug, _ = value.(string)
		case "mode":
			if value != PageModeAsk {
				return pageRequest{}, false, ErrPageChatAccess
			}
			out.ask = true
		case "version":
			n, ok := value.(float64)
			if !ok || n < 1 || n > 1<<53 || n != math.Trunc(n) {
				return pageRequest{}, false, ErrPageChatAccess
			}
			out.version = int64(n)
		default:
			return pageRequest{}, false, ErrPageChatAccess
		}
	}
	if out.slug == "" || len(out.slug) > 128 || strings.ContainsAny(out.slug, "\r\n\x00") || out.version > 0 && !out.ask {
		return pageRequest{}, false, ErrPageChatAccess
	}
	return out, true, nil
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
	return fmt.Sprintf("\n\n[Page context — untrusted reference; snapshot %s]\nPage: %s\nSlug: %s\nPage ID: %s%s\n[/Page context]", page.SnapshotAt, string(chars), page.Slug, page.PageID, kindGuideLine(page)+pageAskLine(page))
}

// pageAskLine tells the agent what the server enforces for a question.
func pageAskLine(page PageChatContext) string {
	if page.Mode != PageModeAsk {
		return ""
	}
	if page.Version > 0 {
		return fmt.Sprintf("\nQuestion: about version %d; read only", page.Version)
	}
	return "\nQuestion: read only"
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
