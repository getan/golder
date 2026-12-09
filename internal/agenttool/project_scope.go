package agenttool

import "context"

type projectOnlyKey struct{}

// WithProjectOnly prevents file tools from falling back to ambient path grants.
// The caller supplies project-rooted tools without additional roots.
func WithProjectOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, projectOnlyKey{}, true)
}

func ProjectOnly(ctx context.Context) bool {
	v, _ := ctx.Value(projectOnlyKey{}).(bool)
	return v
}
