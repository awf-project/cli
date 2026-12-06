package application

import "context"

// packDirContextKey carries the directory of the pack installation a run was
// loaded from. Two installations can share a pack name but export different
// workflows, so a bare call_workflow inside a run must resolve in the same
// installation as its parent, not the first copy on the search path.
type packDirContextKey struct{}

// WithPackDir returns a context pinned to the given pack installation directory.
// An empty dir leaves the context unchanged.
func WithPackDir(ctx context.Context, dir string) context.Context {
	if dir == "" {
		return ctx
	}
	return context.WithValue(ctx, packDirContextKey{}, dir)
}

// PackDirFromContext returns the pinned pack installation directory, or "".
func PackDirFromContext(ctx context.Context) string {
	dir, ok := ctx.Value(packDirContextKey{}).(string)
	if !ok {
		return ""
	}
	return dir
}
