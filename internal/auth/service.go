package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// LoginMeta is what the hub knows about the client attempting a login.
type LoginMeta struct {
	IP        string
	UserAgent string
}

// Service holds the configured providers and runs logins (doc 10 §3.2).
// Sessions, request authentication and rate limiting come with AUTH-03.
type Service struct {
	store     *store.Store
	providers []Provider
	byID      map[string]Provider
}

// NewService returns a Service with these providers, in login-page order.
// Provider IDs must be unique.
func NewService(st *store.Store, providers ...Provider) (*Service, error) {
	s := &Service{store: st, byID: make(map[string]Provider)}
	for _, p := range providers {
		if _, dup := s.byID[p.ID()]; dup {
			return nil, fmt.Errorf("auth: duplicate provider id %q", p.ID())
		}
		s.byID[p.ID()] = p
		s.providers = append(s.providers, p)
	}
	return s, nil
}

// Providers lists the providers for GET /api/v1/auth/providers.
func (s *Service) Providers() []api.ProviderInfo {
	out := make([]api.ProviderInfo, len(s.providers))
	for i, p := range s.providers {
		out[i] = api.ProviderInfo{ID: p.ID(), Type: p.Type(), DisplayName: p.DisplayName()}
	}
	return out
}

// LoginPassword checks a username and password with a password provider and
// returns the user, with last_login_at updated. An empty providerID means the
// local provider.
//
// Errors (doc 10 §3.2): ErrInvalidCredentials for every credential problem,
// including an unknown provider, unknown user, wrong or empty password;
// ErrAccountDisabled when the password is right but the user is disabled
// (so a wrong password never reveals that an account is disabled);
// ErrProviderDown when the provider can't be reached. Anything else is an
// internal error. Every outcome is recorded as an event, with the attempted
// username but never the password.
//
// Directory providers (AUTH-07) add two steps here: upsert the user from the
// Identity and map their role with a RoleMapper (ErrNoAccess).
func (s *Service) LoginPassword(ctx context.Context, providerID, username, password string, meta LoginMeta) (*store.User, error) {
	if providerID == "" {
		providerID = api.ProviderLocal
	}
	attempt := eventText(providerID) + ":" + eventText(api.NormalizeUsername(username))

	pp, ok := s.byID[providerID].(PasswordProvider)
	if !ok {
		return nil, s.loginFailed(ctx, attempt, meta, ErrInvalidCredentials)
	}
	id, err := pp.Authenticate(ctx, username, password)
	if err != nil {
		return nil, s.loginFailed(ctx, attempt, meta, err)
	}

	u, err := s.store.GetUserByExternalID(ctx, id.ProviderID, id.ExternalID)
	if errors.Is(err, store.ErrNotFound) { // deleted between the two reads
		return nil, s.loginFailed(ctx, attempt, meta, ErrInvalidCredentials)
	}
	if err != nil {
		return nil, fmt.Errorf("auth: login: %w", err)
	}
	actor := store.UserActor(u.ProviderID, u.Username)

	if u.Disabled {
		if _, err := s.store.AddEvent(ctx, api.Event{
			Type: store.EventAuthLoginDenied, Message: "login denied: account disabled", Actor: actor, IP: meta.IP,
		}); err != nil {
			return nil, fmt.Errorf("auth: login: %w", err)
		}
		return nil, ErrAccountDisabled
	}

	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		if err := tx.RecordUserLogin(ctx, u.ID); err != nil {
			return err
		}
		_, err := tx.AddEvent(ctx, api.Event{
			Type: store.EventAuthLoginSucceeded, Message: "login succeeded", Actor: actor, IP: meta.IP,
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("auth: login: %w", err)
	}
	u, err = s.store.GetUser(ctx, u.ID)
	if err != nil {
		return nil, fmt.Errorf("auth: login: %w", err)
	}
	return &u, nil
}

// loginFailed records a failed attempt and returns cause. Store failures win
// over cause, so they surface as internal errors rather than being hidden.
func (s *Service) loginFailed(ctx context.Context, attempt string, meta LoginMeta, cause error) error {
	if !errors.Is(cause, ErrInvalidCredentials) && !errors.Is(cause, ErrProviderDown) {
		return fmt.Errorf("auth: login: %w", cause) // internal error; no event for it
	}
	if _, err := s.store.AddEvent(ctx, api.Event{
		Type: store.EventAuthLoginFailed, Message: "login failed for " + attempt, IP: meta.IP,
	}); err != nil {
		return fmt.Errorf("auth: login: %w", err)
	}
	return cause
}

// maxEventText caps user-supplied text copied into event messages.
const maxEventText = 64

// eventText makes client-supplied text safe for an event message: no control
// characters (no forged lines in log viewers) and at most maxEventText runes.
func eventText(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
	if r := []rune(s); len(r) > maxEventText {
		s = string(r[:maxEventText]) + "..."
	}
	return s
}
