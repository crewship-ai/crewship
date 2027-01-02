package componentcatalog

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ModelRole is the catalog's sizing hint for a model: what the Guide reaches
// for when it has to pick a cheap, an everyday, or a top model for a crew.
type ModelRole string

const (
	ModelRoleCheap   ModelRole = "cheap"
	ModelRoleDefault ModelRole = "default"
	ModelRoleTop     ModelRole = "top"
)

// Model is one curated row of config/models.json.
type Model struct {
	ID       string    `json:"id"`
	Label    string    `json:"label"`
	Category string    `json:"category"`
	Role     ModelRole `json:"role"`
}

// Provider is one provider of config/models.json.
type Provider struct {
	Label    string  `json:"label"`
	Default  string  `json:"default"`
	LiveOnly bool    `json:"live_only"`
	Models   []Model `json:"models"`
}

// Adapter is the model contract of one CLI adapter.
type Adapter struct {
	Provider string `json:"provider"`
	Default  string `json:"default"`
	// Models are the ids the adapter's picker offers.
	Models AdapterModels `json:"models"`
}

// AdapterModels are an adapter's model ids. config/models.json lists them as
// bare ids, or as rows with their own label where the adapter has its own
// vocabulary (Cursor, Factory, OpenCode).
type AdapterModels []string

// UnmarshalJSON accepts both forms.
func (a *AdapterModels) UnmarshalJSON(b []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(AdapterModels, 0, len(raw))
	for _, item := range raw {
		var id string
		if err := json.Unmarshal(item, &id); err != nil {
			var row struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(item, &row); err != nil {
				return fmt.Errorf("adapter model: %w", err)
			}
			id = row.ID
		}
		out = append(out, id)
	}
	*a = out
	return nil
}

// ModelCatalog is config/models.json as the server reads it. Provider keys
// are lowercase, adapter keys uppercase.
type ModelCatalog struct {
	Version   int                 `json:"version"`
	Providers map[string]Provider `json:"providers"`
	Adapters  map[string]Adapter  `json:"adapters"`
}

// requiredRoles are the roles server code looks up by name. A catalog that
// lacks one is refused when it is loaded instead of failing the first
// onboarding chat.
var requiredRoles = map[string][]ModelRole{
	"anthropic": {ModelRoleTop},
}

// ParseModels decodes and validates a model catalog in the config/models.json
// format. The checks are the ones internal/llm applied before this package
// existed, plus one role per provider and the roles server code requires.
func ParseModels(raw []byte) (ModelCatalog, error) {
	var c ModelCatalog
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("decode: %w", err)
	}
	if len(c.Providers) == 0 {
		return c, fmt.Errorf("no providers")
	}
	normalised := make(map[string]Provider, len(c.Providers))
	for key, p := range c.Providers {
		k := strings.ToLower(strings.TrimSpace(key))
		if k == "" {
			return c, fmt.Errorf("provider with empty key")
		}
		if _, dup := normalised[k]; dup {
			return c, fmt.Errorf("provider %q: duplicate key", k)
		}
		seen := map[string]bool{}
		roles := map[ModelRole]string{}
		for _, m := range p.Models {
			if strings.TrimSpace(m.ID) == "" {
				return c, fmt.Errorf("provider %q: model with empty id", k)
			}
			if seen[m.ID] {
				return c, fmt.Errorf("provider %q: duplicate model id %q", k, m.ID)
			}
			seen[m.ID] = true
			if m.Role != "" {
				if other, dup := roles[m.Role]; dup {
					return c, fmt.Errorf("provider %q: role %q is on both %q and %q", k, m.Role, other, m.ID)
				}
				roles[m.Role] = m.ID
			}
		}
		if p.Default != "" && !seen[p.Default] {
			return c, fmt.Errorf("provider %q: default %q is not one of its models", k, p.Default)
		}
		normalised[k] = p
	}
	c.Providers = normalised
	adapters := make(map[string]Adapter, len(c.Adapters))
	for key, a := range c.Adapters {
		k := strings.ToUpper(strings.TrimSpace(key))
		if k == "" {
			return c, fmt.Errorf("adapter with empty key")
		}
		if _, dup := adapters[k]; dup {
			return c, fmt.Errorf("adapter %q: duplicate key", k)
		}
		a.Provider = strings.ToLower(strings.TrimSpace(a.Provider))
		a.Default = strings.TrimSpace(a.Default)
		if a.Provider == "" {
			return c, fmt.Errorf("adapter %q: no provider", k)
		}
		if a.Default == "" {
			return c, fmt.Errorf("adapter %q: no default model", k)
		}
		// When the adapter's provider is one the server curates, the default
		// must be one of that provider's own rows — unless it is a
		// provider-prefixed id ("anthropic/claude-sonnet-5"), which is the
		// adapter's own vocabulary (OpenCode). Adapters on providers the server
		// does not curate (Cursor, Factory) carry their own ids and are not
		// checked here.
		if p, ok := normalised[a.Provider]; ok && !p.LiveOnly && !strings.Contains(a.Default, "/") {
			found := false
			for _, m := range p.Models {
				if m.ID == a.Default {
					found = true
					break
				}
			}
			if !found {
				return c, fmt.Errorf("adapter %q: default %q is not a curated %s model", k, a.Default, a.Provider)
			}
		}
		adapters[k] = a
	}
	c.Adapters = adapters
	return c, nil
}

// validateRequiredRoles reports a role that server code looks up but the
// catalog does not carry. It applies to the shipped catalog only: the
// format itself allows a provider without roles.
func (c ModelCatalog) validateRequiredRoles() error {
	for provider, roles := range requiredRoles {
		for _, role := range roles {
			if _, ok := c.ModelForRole(provider, role); !ok {
				return fmt.Errorf("provider %q has no model with role %q", provider, role)
			}
		}
		if c.DefaultModel(provider) == "" {
			return fmt.Errorf("provider %q has no default model", provider)
		}
	}
	return nil
}

func (c ModelCatalog) provider(provider string) (Provider, bool) {
	p, ok := c.Providers[strings.ToLower(strings.TrimSpace(provider))]
	return p, ok
}

// ModelForRole returns the curated model with the given role for a provider.
// ok is false when the provider has no curated list or no model carries it.
func (c ModelCatalog) ModelForRole(provider string, role ModelRole) (string, bool) {
	p, ok := c.provider(provider)
	if !ok || p.LiveOnly {
		return "", false
	}
	for _, m := range p.Models {
		if m.Role == role {
			return m.ID, true
		}
	}
	return "", false
}

// DefaultModel is the provider's default model id, or "".
func (c ModelCatalog) DefaultModel(provider string) string {
	p, ok := c.provider(provider)
	if !ok {
		return ""
	}
	return p.Default
}

// AdapterDefaultModel is the default model id for a CLI adapter key, or "".
func (c ModelCatalog) AdapterDefaultModel(adapter string) string {
	return c.Adapters[strings.ToUpper(strings.TrimSpace(adapter))].Default
}
