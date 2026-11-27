package auth

import (
	"context"
	"net/http"
	"time"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// How a request was authenticated.
const (
	MethodSession = "session"
	MethodToken   = "token"
)

// Principal is the authenticated caller, placed in the request context by the
// authenticate middleware (doc 10 §8).
type Principal struct {
	UserID             string
	Username           string
	ProviderID         string
	Role               api.Role // the user's current role, read on every request
	MustChangePassword bool
	AuthMethod         string // MethodSession or MethodToken
	TokenID            string // set for MethodToken
	SessionIDHash      string // set for MethodSession; lets a password change keep the current session
}

// Actor is the principal as an event actor: "<providerId>:<username>".
func (p *Principal) Actor() string { return store.UserActor(p.ProviderID, p.Username) }

type principalKey struct{}

// WithPrincipal returns ctx carrying p.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the principal in ctx, or nil for an unauthenticated request.
func PrincipalFrom(ctx context.Context) *Principal {
	p, _ := ctx.Value(principalKey{}).(*Principal)
	return p
}

// SessionCookieName is the browser session cookie (doc 10 §6).
const SessionCookieName = "hub_session"

// SessionCookie returns the cookie that carries a new session ID. It is always
// Secure: every environment is HTTPS (doc 11 §2.5). It lasts until the
// session's absolute expiry; the server enforces both timeouts regardless.
func SessionCookie(sessionID string, maxAge time.Duration) *http.Cookie {
	return &http.Cookie{
		Name:     SessionCookieName,
		Value:    sessionID,
		Path:     "/",
		MaxAge:   int(maxAge / time.Second),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}
}

// ClearSessionCookie returns a cookie that deletes the session cookie (logout,
// or a request with a session that no longer exists).
func ClearSessionCookie() *http.Cookie {
	return &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}
}
