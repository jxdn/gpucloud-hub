package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// LocalDisplayName is the local provider's name on the login page (doc 10 §15).
const LocalDisplayName = "Local account"

// Local is the built-in provider: users and argon2id password hashes in the
// hub's own store (doc 10 §4). It always exists (break-glass admin, A8).
type Local struct {
	store  *store.Store
	hasher *Hasher
	log    *slog.Logger
}

var _ PasswordProvider = (*Local)(nil)

// NewLocal returns the local provider. Production passes NewHasher(DefaultParams()).
func NewLocal(st *store.Store, h *Hasher, log *slog.Logger) *Local {
	return &Local{store: st, hasher: h, log: log}
}

// ID implements Provider.
func (l *Local) ID() string { return api.ProviderLocal }

// Type implements Provider.
func (l *Local) Type() string { return api.ProviderLocal }

// DisplayName implements Provider.
func (l *Local) DisplayName() string { return LocalDisplayName }

// Authenticate checks a local username and password. Unknown users, users
// without a password and empty passwords all cost one argon2 verification and
// return ErrInvalidCredentials, so neither the answer nor the timing tells
// which usernames exist (doc 10 §4.1). Whether the user is disabled is checked
// by the Service, after this.
//
// A matching password stored with weaker parameters than the current ones is
// re-hashed. Other errors are store failures.
func (l *Local) Authenticate(ctx context.Context, username, password string) (*Identity, error) {
	u, err := l.store.GetUserByUsername(ctx, api.ProviderLocal, api.NormalizeUsername(username))
	if errors.Is(err, store.ErrNotFound) || (err == nil && (u.PasswordHash == "" || password == "")) {
		l.hasher.VerifyDummy(password)
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, fmt.Errorf("auth: local: %w", err)
	}

	ok, rehash, err := l.hasher.Verify(u.PasswordHash, password)
	if err != nil {
		// A corrupt hash must not lock the user out silently: log which user, not the hash.
		l.log.ErrorContext(ctx, "stored password hash is unusable", slog.String("user_id", u.ID), slog.Any("error", err))
		return nil, ErrInvalidCredentials
	}
	if !ok {
		return nil, ErrInvalidCredentials
	}
	if rehash {
		l.upgradeHash(ctx, u, password)
	}
	return &Identity{
		ProviderID:  api.ProviderLocal,
		ExternalID:  u.ExternalID,
		Username:    u.Username,
		Email:       u.Email,
		DisplayName: u.DisplayName,
	}, nil
}

// upgradeHash re-hashes a correct password with the current parameters.
// Failure only costs the upgrade, never the login.
func (l *Local) upgradeHash(ctx context.Context, u store.User, password string) {
	h, err := l.hasher.Hash(password)
	if err == nil {
		err = l.store.SetUserPassword(ctx, u.ID, h, u.MustChangePassword)
	}
	if err != nil {
		l.log.WarnContext(ctx, "could not upgrade password hash", slog.String("user_id", u.ID), slog.Any("error", err))
	}
}
