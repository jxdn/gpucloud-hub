// Package auth verifies who users are (doc 10): the identity-provider
// framework, the local provider with argon2id passwords, and the bootstrap admin.
//
// MVP-1 registers only the local provider. The interfaces below are the ones
// from doc 10 §3.1, so a directory provider (LDAP, AUTH-07) or a redirect
// provider (OIDC, later) slots in without changing callers.
package auth

import (
	"context"
	"errors"

	"github.com/jxdn/gpucloud-api/api"
)

// Errors returned by providers and Service.LoginPassword. Map them to HTTP
// with the api codes noted (doc 10 §3.2).
var (
	ErrInvalidCredentials = errors.New("invalid username or password")                                 // 401 invalid_credentials; never reveal which part was wrong
	ErrNoAccess           = errors.New("your account has no access to this hub; ask an administrator") // 403 no_access: authenticated but not mapped to a role
	ErrAccountDisabled    = errors.New("account disabled")                                             // 403 account_disabled
	ErrProviderDown       = errors.New("identity provider unavailable")                                // 503 provider_unavailable
	ErrUserNotFound       = errors.New("user not found in provider")                                   // SyncProvider.Lookup only
)

// Identity is what a provider returns after a successful login.
type Identity struct {
	ProviderID  string
	ExternalID  string // stable ID: objectGUID (AD), entryUUID (OpenLDAP), user ID (local)
	Username    string // normalised lowercase
	Email       string
	DisplayName string
	Groups      []string // group DNs as returned by the directory (empty for local)
}

// Provider is every identity provider.
type Provider interface {
	ID() string          // "local", "corp-ad"
	Type() string        // "local", "ldap" (later "oidc", "saml")
	DisplayName() string // shown on the login page
}

// PasswordProvider checks a username and password (local, ldap).
type PasswordProvider interface {
	Provider
	Authenticate(ctx context.Context, username, password string) (*Identity, error)
}

// SyncProvider can re-check a user without their password (ldap, via a
// service account). Used by the background sync (AUTH-09).
type SyncProvider interface {
	Provider
	Lookup(ctx context.Context, externalID string) (*Identity, error) // ErrUserNotFound if gone or disabled
}

// RedirectProvider is a browser-redirect provider (OIDC, SAML). Designed now,
// not implemented in MVP-1 (doc 10 §3.3).
type RedirectProvider interface {
	Provider
	BeginLogin(ctx context.Context, state string) (redirectURL string, err error)
	CompleteLogin(ctx context.Context, callbackQuery map[string][]string) (*Identity, error)
}

// RoleMapper turns an Identity into a role. Local users keep the role stored
// on their user row and need no mapper; LDAP users get it from group mappings.
type RoleMapper interface {
	RoleFor(id *Identity) (api.Role, error) // ErrNoAccess if no mapping matches and there is no default role
}
