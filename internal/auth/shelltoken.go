package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// ShellTokenTTL is the lifetime of a web-shell token (doc 10 §9.4).
const ShellTokenTTL = time.Hour

// shellTokenPrefix starts the name of every web-shell token.
const shellTokenPrefix = "web-shell-"

// CreateShellToken creates the ephemeral API token for one web-shell session
// (doc 10 §9.4): named web-shell-<shortid>, flagged ephemeral (hidden from
// token listings, no auth.token_created event: the session records
// shell.opened instead), expiring after ttl. The hub's token TTL settings
// don't apply: the lifetime is fixed by the spec. It returns the token and its
// secret, which goes only into the session's kubeconfig.
func (s *Service) CreateShellToken(ctx context.Context, userID string, ttl time.Duration) (store.APIToken, string, error) {
	if ttl <= 0 {
		return store.APIToken{}, "", fmt.Errorf("auth: shell token: lifetime %s must be positive", ttl)
	}
	id := ids.NewAPITokenID()
	secret, prefix := NewAPITokenSecret()
	tok, err := s.store.CreateAPIToken(ctx, store.NewAPIToken{
		ID: id, UserID: userID, Name: shellTokenPrefix + strings.TrimPrefix(id, ids.PrefixAPIToken),
		Prefix: prefix, TokenHash: HashSecret(secret), Ephemeral: true, TTL: ttl,
	})
	if err != nil {
		return store.APIToken{}, "", fmt.Errorf("auth: shell token: %w", err)
	}
	return tok, secret, nil
}

// DeleteShellToken deletes a web-shell token when its session ends. A token
// already gone (revoked, or its owner deleted) is not an error.
func (s *Service) DeleteShellToken(ctx context.Context, id string) error {
	if err := s.store.DeleteAPIToken(ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("auth: delete shell token: %w", err)
	}
	return nil
}
