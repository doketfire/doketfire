// Package authn defines the authenticated principal shared by the v1 auth and
// HTTP layers. Keeping it separate avoids a dependency cycle between them.
package authn

import "context"

// Principal is the caller resolved from an access token or API key.
type Principal struct {
	ID     string
	KeyID  string
	Role   string
	Email  string
	Scopes []string
	Claims map[string]any
}

type contextKey struct{}

// WithPrincipal attaches a principal to ctx.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, contextKey{}, p)
}

// FromContext returns the principal attached to ctx.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(contextKey{}).(Principal)
	return p, ok
}
