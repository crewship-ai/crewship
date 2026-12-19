package kinds

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"

	"gopkg.in/yaml.v3"

	"github.com/crewship-ai/crewship/internal/manifest/internalapi"
)

// CodexOuterConsent is never populated by export. Only an explicit boolean
// in the target manifest may change this workspace administrator decision.
type CodexOuterConsent bool

func (v *CodexOuterConsent) UnmarshalYAML(n *yaml.Node) error {
	if n.ShortTag() != "!!bool" || (n.Value != "true" && n.Value != "false") {
		return fmt.Errorf("allow_codex_outer_sandbox requires true or false")
	}
	*v = n.Value == "true"
	return nil
}

func (v *CodexOuterConsent) Differs(current *bool) bool {
	return v != nil && (current == nil || *current != bool(*v))
}

// ApplyCreated uses the same audited, workspace-admin-only PATCH as crew
// update. POST does not support consent. Never resolve a new crew by slug.
func (v *CodexOuterConsent) ApplyCreated(ctx context.Context, c internalapi.Client, id string) error {
	if v == nil {
		return nil
	}
	if id == "" {
		return fmt.Errorf("crew created without an ID, cannot set Codex outer-isolation consent")
	}
	if err := patchCrew(ctx, c, id, map[string]any{"allow_codex_outer_sandbox": bool(*v)}); err != nil {
		return fmt.Errorf("crew created but Codex outer-isolation consent was not confirmed: %w", err)
	}
	return nil
}

func patchCrew(ctx context.Context, c internalapi.Client, id string, patch map[string]any) error {
	path := "/api/v1/crews/" + url.PathEscape(id)
	resp, err := c.Patch(ctx, path, patch)
	if err != nil {
		return fmt.Errorf("PATCH %s: %w", path, err)
	}
	if err := checkStatus(resp, "update crew "+id); err != nil {
		return err
	}
	if want, ok := patch["allow_codex_outer_sandbox"].(bool); ok {
		var updated CrewRemote
		if resp.Body == nil || json.NewDecoder(resp.Body).Decode(&updated) != nil || updated.AllowCodexOuterSandbox == nil || *updated.AllowCodexOuterSandbox != want {
			return fmt.Errorf("server did not acknowledge Codex outer-isolation consent for crew %s", id)
		}
	}
	return nil
}
