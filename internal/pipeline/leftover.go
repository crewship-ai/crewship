package pipeline

import "context"

type leftoverKey struct{}

// WithLeftoverNotice returns a context whose run calls note when a step ended
// while its script or agent could not be, and may work on with its effects.
func WithLeftoverNotice(ctx context.Context, note func()) context.Context {
	return context.WithValue(ctx, leftoverKey{}, note)
}

// NoteLeftover reports such a step to whoever follows the run.
func NoteLeftover(ctx context.Context) {
	if note, ok := ctx.Value(leftoverKey{}).(func()); ok {
		note()
	}
}
