package craftagent

import (
	"context"
	"encoding/json"
	"slices"
	"sync"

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
	// Files reads a file a call names, with the run's rights. Nil: none.
	Files FileReader
	// Author is the agent's name, for what a document records with its author.
	Author string
}

// noting is ctx whose pictures are also noted on the candidate of a write.
func (s EngineScoped) noting(ctx context.Context) (context.Context, func(*Candidate)) {
	read := s.Files
	var used []string
	if read != nil {
		var mu sync.Mutex
		s.Files = func(ctx context.Context, path string, limit int64) ([]byte, error) {
			b, err := read(ctx, path, limit)
			mu.Lock()
			defer mu.Unlock()
			if err == nil && !slices.Contains(used, path) {
				used = append(used, path)
			}
			return b, err
		}
	}
	return s.ctx(ctx), func(c *Candidate) { c.Files = used }
}

func (s EngineScoped) ctx(ctx context.Context) context.Context {
	return context.WithValue(context.WithValue(WithEngine(ctx, s.Engine), filesKey{}, s.Files), authorKey{}, s.Author)
}

type authorKey struct{}

// Author is the name of the agent whose call it is, or "".
func Author(ctx context.Context) string {
	name, _ := ctx.Value(authorKey{}).(string)
	return name
}

// FileReader reads a file a call names, by one of the forms PictureSource
// describes, of at most limit bytes. It refuses with a *Refusal.
type FileReader func(ctx context.Context, path string, limit int64) ([]byte, error)

type filesKey struct{}

// ReadFile reads a file a call names through the host. An adapter never opens
// a path itself.
func ReadFile(ctx context.Context, path string, limit int64) ([]byte, error) {
	read, _ := ctx.Value(filesKey{}).(FileReader)
	if read == nil {
		return nil, Refuse(ReasonSource, map[string]string{"message": "Files can't be read here."})
	}
	return read(ctx, path, limit)
}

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
	ctx, note := s.noting(ctx)
	c, err := s.Adapter.Write(ctx, doc, call, base)
	note(&c)
	return c, err
}
func (s EngineScoped) Verify(ctx context.Context, doc Document, t Tool, call Call, base, candidate []byte) error {
	return s.Adapter.Verify(s.ctx(ctx), doc, t, call, base, candidate)
}

// copierOf is the adapter's Copier, with the bound engine where it has one.
func copierOf(a Adapter) (Copier, bool) {
	if s, ok := a.(EngineScoped); ok {
		c, ok := copierOf(s.Adapter)
		return scopedCopier{c, s}, ok
	}
	c, ok := a.(Copier)
	return c, ok
}

type scopedCopier struct {
	copier Copier
	scope  EngineScoped
}

func (c scopedCopier) WriteCopy(ctx context.Context, doc Document, call Call, base []byte) (Candidate, error) {
	ctx, note := c.scope.noting(ctx)
	out, err := c.copier.WriteCopy(ctx, doc, call, base)
	note(&out)
	return out, err
}
