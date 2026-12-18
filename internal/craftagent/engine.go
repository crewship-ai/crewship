package craftagent

import (
	"context"
	"encoding/json"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

type engineKey struct{}

// WithEngine is what the host does before every adapter call of a bound
// document: it puts the engine that document's pin names (its qualified
// profile, never anything the agent chose) on the context.
func WithEngine(ctx context.Context, e craftengine.Engine) context.Context {
	return context.WithValue(ctx, engineKey{}, e)
}

// ContextEngine returns the engine the host bound to this call. An adapter
// uses it as its engine source (wordcraft.Adapter{Engine: craftagent.ContextEngine}).
func ContextEngine(ctx context.Context, _ Document) (craftengine.Engine, error) {
	e, _ := ctx.Value(engineKey{}).(craftengine.Engine)
	if e == nil {
		return nil, Refuse(ReasonFeatureOff, nil)
	}
	return e, nil
}

// EngineScoped wraps an adapter so every call carries one bound engine.
type EngineScoped struct {
	Adapter
	Engine craftengine.Engine
}

func (s EngineScoped) ctx(ctx context.Context) context.Context { return WithEngine(ctx, s.Engine) }

func (s EngineScoped) EngineTools(ctx context.Context, doc Document) ([]EngineTool, error) {
	return s.Adapter.EngineTools(s.ctx(ctx), doc)
}
func (s EngineScoped) Savable(ctx context.Context, doc Document, t PolicyTool) (bool, string) {
	return s.Adapter.Savable(s.ctx(ctx), doc, t)
}
func (s EngineScoped) Read(ctx context.Context, doc Document, call Call, current []byte) (json.RawMessage, error) {
	return s.Adapter.Read(s.ctx(ctx), doc, call, current)
}
func (s EngineScoped) Write(ctx context.Context, doc Document, call Call, base []byte) (Candidate, error) {
	return s.Adapter.Write(s.ctx(ctx), doc, call, base)
}
func (s EngineScoped) Verify(ctx context.Context, doc Document, t Tool, call Call, base, candidate []byte) error {
	return s.Adapter.Verify(s.ctx(ctx), doc, t, call, base, candidate)
}
