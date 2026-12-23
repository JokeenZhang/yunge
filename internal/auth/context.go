package auth

import "context"

// Role constants enforced across HTTP routes, APIs, and MCP endpoints.
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// Token scope constants for personal API tokens.
const (
	ScopeFull     = "full"
	ScopeReadOnly = "readonly"
)

// Auth method constants recorded on Principal.
const (
	MethodSession = "session"
	MethodPAT     = "pat"
)

// Principal describes the authenticated identity bound to a request context.
type Principal struct {
	UserID      string
	Username    string
	DisplayName string
	Role        string
	TokenScope  string
	AuthMethod  string
}

// EffectiveDisplayName returns DisplayName when set, otherwise Username.
func (p Principal) EffectiveDisplayName() string {
	if p.DisplayName != "" {
		return p.DisplayName
	}
	return p.Username
}

// IsAdmin reports whether the principal has the singleton admin role.
func (p Principal) IsAdmin() bool {
	return p.Role == RoleAdmin
}

// IsReadOnly reports whether the request was authenticated via a readonly API token.
func (p Principal) IsReadOnly() bool {
	return p.AuthMethod == MethodPAT && p.TokenScope == ScopeReadOnly
}

type principalCtxKey struct{}

// WithPrincipal stores p on ctx.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, p)
}

// PrincipalFromContext extracts the authenticated Principal from ctx, if present.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalCtxKey{}).(Principal)
	return p, ok
}
