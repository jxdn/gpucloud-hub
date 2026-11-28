package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// More Service errors (see provider.go for the login ones).
var (
	ErrUnauthenticated = errors.New("authentication required")                                                        // 401 unauthenticated
	ErrLastAdmin       = errors.New("this change would leave no enabled local admin; enable or create another first") // 409 last_admin
	// ErrTokenLimit: the user already holds MaxActiveTokensPerUser active tokens (409 conflict).
	ErrTokenLimit = fmt.Errorf("you already have %d active API tokens, the most one user may hold; revoke an old token first",
		MaxActiveTokensPerUser)
)

// MaxActiveTokensPerUser caps the API tokens one user may hold at once:
// non-ephemeral and unexpired (doc 10 §7). Ephemeral web-shell tokens don't
// count and aren't capped; expired tokens don't count.
const MaxActiveTokensPerUser = 50

// RateLimitError means too many login attempts (429 rate_limited, doc 10 §8).
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string { return "too many login attempts; try again later" }

// SessionCleanupInterval is how often expired sessions are deleted (doc 10 §6).
const SessionCleanupInterval = 10 * time.Minute

// Failed-login delay bounds (doc 10 §8).
const (
	minFailDelay = 200 * time.Millisecond
	maxFailDelay = 400 * time.Millisecond
)

// Options configure a Service. Build them with OptionsFromConfig; tests
// override the clock and the failed-login delay.
type Options struct {
	SessionIdleTimeout time.Duration
	SessionMaxAge      time.Duration
	TokenDefaultTTL    time.Duration
	TokenMaxTTL        time.Duration
	TokenAllowNoExpiry bool
	HideLocalLogin     bool // keep local login working but off the login page (doc 10 §15)

	LoginsPerUserIP int                       // per minute; 0 = DefaultLoginsPerUserIP
	LoginsPerIP     int                       // per minute; 0 = DefaultLoginsPerIP
	Now             func() time.Time          // rate-limiter clock; nil = time.Now
	FailDelay       func(ctx context.Context) // after a failed login; nil = random 200-400 ms
	Log             *slog.Logger              // nil = discard
}

// OptionsFromConfig returns the Options the hub's configuration asks for.
func OptionsFromConfig(cfg config.Config, log *slog.Logger) Options {
	return Options{
		SessionIdleTimeout: cfg.SessionIdleTimeout,
		SessionMaxAge:      cfg.SessionMaxAge,
		TokenDefaultTTL:    cfg.TokenDefaultTTL,
		TokenMaxTTL:        cfg.TokenMaxTTL,
		TokenAllowNoExpiry: cfg.TokenAllowNoExpiry,
		HideLocalLogin:     !cfg.LocalLoginEnabled,
		Log:                log,
	}
}

// LoginMeta is what the hub knows about the client attempting a login.
type LoginMeta struct {
	IP        string
	UserAgent string
}

// Service holds the configured providers and runs logins, sessions, API
// tokens and request authentication (doc 10 §3.2, §6, §7, §8).
type Service struct {
	store     *store.Store
	opts      Options
	log       *slog.Logger
	limiter   *Limiter
	providers []Provider
	byID      map[string]Provider
	local     *Local // nil if not registered; needed for password management
}

// NewService returns a Service with these providers, in login-page order.
// Provider IDs must be unique and the timeouts positive.
func NewService(st *store.Store, opts Options, providers ...Provider) (*Service, error) {
	if opts.SessionIdleTimeout <= 0 || opts.SessionMaxAge <= 0 || opts.TokenDefaultTTL <= 0 || opts.TokenMaxTTL <= 0 {
		return nil, errors.New("auth: session timeouts and token TTLs must be positive")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.FailDelay == nil {
		opts.FailDelay = randomFailDelay
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	s := &Service{
		store:   st,
		opts:    opts,
		log:     opts.Log,
		limiter: NewLimiter(orDefault(opts.LoginsPerUserIP, DefaultLoginsPerUserIP), orDefault(opts.LoginsPerIP, DefaultLoginsPerIP), opts.Now),
		byID:    make(map[string]Provider),
	}
	for _, p := range providers {
		if _, dup := s.byID[p.ID()]; dup {
			return nil, fmt.Errorf("auth: duplicate provider id %q", p.ID())
		}
		s.byID[p.ID()] = p
		s.providers = append(s.providers, p)
		if l, ok := p.(*Local); ok {
			s.local = l
		}
	}
	return s, nil
}

func orDefault(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// Providers lists the providers for GET /api/v1/auth/providers.
func (s *Service) Providers() []api.ProviderInfo {
	out := []api.ProviderInfo{}
	for _, p := range s.providers {
		if s.opts.HideLocalLogin && p.ID() == api.ProviderLocal {
			continue
		}
		out = append(out, api.ProviderInfo{ID: p.ID(), Type: p.Type(), DisplayName: p.DisplayName()})
	}
	return out
}

// ---------- login ----------

// LoginPassword checks a username and password with a password provider and
// returns the user, with last_login_at updated. A username longer than
// api.MaxUsernameLen fails as invalid credentials before the per-user limit. An empty providerID means the
// local provider. It creates no session: see CreateSession and CreateAPIToken.
//
// Errors (doc 10 §3.2, §8): *RateLimitError when the (username, IP) or IP
// budget is spent, checked before the credentials; ErrInvalidCredentials for
// every credential problem (unknown provider or user, wrong or empty
// password), returned after a random 200-400 ms delay; ErrAccountDisabled
// when the password is right but the user is disabled; ErrProviderDown.
// Anything else is an internal error. Every outcome except rate limiting and
// internal errors is recorded as an event, never with the password.
//
// Directory providers (AUTH-07) add two steps here: upsert the user from the
// Identity and map their role with a RoleMapper (ErrNoAccess).
func (s *Service) LoginPassword(ctx context.Context, providerID, username, password string, meta LoginMeta) (*store.User, error) {
	if providerID == "" {
		providerID = api.ProviderLocal
	}
	normalised := api.NormalizeUsername(username)
	if len(normalised) > api.MaxUsernameLen {
		// No such user can exist. Charge only the IP's budget, so oversized
		// names never become (username, IP) limiter keys.
		if ok, wait := s.limiter.AllowIP(meta.IP); !ok {
			return nil, &RateLimitError{RetryAfter: wait}
		}
		return nil, s.loginFailed(ctx, eventText(providerID)+":"+eventText(normalised), meta, ErrInvalidCredentials)
	}
	if ok, wait := s.limiter.Allow(normalised, meta.IP); !ok {
		return nil, &RateLimitError{RetryAfter: wait}
	}
	attempt := eventText(providerID) + ":" + eventText(normalised)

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

// loginFailed records a failed attempt and returns cause, after the
// failed-login delay for bad credentials. Store failures win over cause, so
// they surface as internal errors rather than being hidden.
func (s *Service) loginFailed(ctx context.Context, attempt string, meta LoginMeta, cause error) error {
	if !errors.Is(cause, ErrInvalidCredentials) && !errors.Is(cause, ErrProviderDown) {
		return fmt.Errorf("auth: login: %w", cause) // internal error; no event for it
	}
	if _, err := s.store.AddEvent(ctx, api.Event{
		Type: store.EventAuthLoginFailed, Message: "login failed for " + attempt, IP: meta.IP,
	}); err != nil {
		return fmt.Errorf("auth: login: %w", err)
	}
	if errors.Is(cause, ErrInvalidCredentials) {
		s.opts.FailDelay(ctx)
	}
	return cause
}

func randomFailDelay(ctx context.Context) {
	d := minFailDelay + rand.N(maxFailDelay-minFailDelay+1)
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// ---------- sessions ----------

// CreateSession starts a browser session for a user who just logged in, always
// with a new ID (doc 10 §6: no session fixation). It returns the session ID for
// the cookie (SessionCookie); only its hash is stored.
func (s *Service) CreateSession(ctx context.Context, userID string, meta LoginMeta) (string, error) {
	id := NewSessionID()
	_, err := s.store.CreateSession(ctx, store.NewSession{
		IDHash: HashSecret(id), UserID: userID, IP: meta.IP, UserAgent: meta.UserAgent, MaxAge: s.opts.SessionMaxAge,
	})
	if err != nil {
		return "", fmt.Errorf("auth: create session: %w", err)
	}
	return id, nil
}

// SessionCookie returns the cookie for a session ID from CreateSession.
func (s *Service) SessionCookie(sessionID string) *http.Cookie {
	return SessionCookie(sessionID, s.opts.SessionMaxAge)
}

// Logout ends the principal's session and records auth.logout. A token
// principal has no session: ErrUnauthenticated.
func (s *Service) Logout(ctx context.Context, p *Principal, ip string) error {
	if p == nil || p.AuthMethod != MethodSession {
		return ErrUnauthenticated
	}
	err := s.store.InTx(ctx, func(tx *store.Tx) error {
		if err := tx.DeleteSession(ctx, p.SessionIDHash); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		_, err := tx.AddEvent(ctx, api.Event{Type: store.EventAuthLogout, Message: "logout", Actor: p.Actor(), IP: ip})
		return err
	})
	if err != nil {
		return fmt.Errorf("auth: logout: %w", err)
	}
	return nil
}

// RunSessionCleanup deletes expired sessions every interval until ctx ends (doc 10 §6).
func (s *Service) RunSessionCleanup(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := s.store.DeleteExpiredSessions(ctx, s.opts.SessionIdleTimeout)
			switch {
			case err != nil && ctx.Err() == nil:
				s.log.ErrorContext(ctx, "session cleanup failed", slog.Any("error", err))
			case n > 0:
				s.log.DebugContext(ctx, "expired sessions deleted", slog.Int64("count", n))
			}
		}
	}
}

// ---------- API tokens ----------

// ResolveTokenTTL turns a request's expiresIn into a lifetime (0 = never
// expires), applying the hub's default, maximum and no-expiry setting
// (doc 10 §7). Problems are *api.ValidationError on field "expiresIn".
func (s *Service) ResolveTokenTTL(expiresIn string) (time.Duration, error) {
	if expiresIn == "" {
		return s.opts.TokenDefaultTTL, nil
	}
	d, err := time.ParseDuration(expiresIn)
	switch {
	case err != nil:
		return 0, expiresInError("%q is not a valid duration (examples: 720h, 2160h)", expiresIn)
	case d < 0:
		return 0, expiresInError("must not be negative")
	case d == 0 && !s.opts.TokenAllowNoExpiry:
		return 0, expiresInError("tokens without expiry are not allowed on this hub (HUB_TOKEN_ALLOW_NO_EXPIRY)")
	case d > s.opts.TokenMaxTTL:
		return 0, expiresInError("must be at most %s on this hub", s.opts.TokenMaxTTL)
	}
	return d, nil
}

func expiresInError(format string, args ...any) error {
	return &api.ValidationError{Fields: []api.FieldError{{Field: "expiresIn", Message: fmt.Sprintf(format, args...)}}}
}

// NewAPIToken describes a token to create.
type NewAPIToken struct {
	UserID    string
	Name      string
	ExpiresIn string // as in the API: "" = default, "0" = never (if allowed)
	Ephemeral bool   // web-shell token: hidden from listings (doc 10 §9.4)
	Actor, IP string // for the auth.token_created event
}

// CreateAPIToken creates a token and returns it with its secret, which is
// shown once and never stored. A non-ephemeral token is recorded as
// auth.token_created in the same transaction (the event names the token, never
// its secret). A duplicate name for the user is store.ErrConflict. A
// non-ephemeral token beyond MaxActiveTokensPerUser is ErrTokenLimit; the
// count and the insert share the transaction, so concurrent requests can't
// overshoot.
func (s *Service) CreateAPIToken(ctx context.Context, t NewAPIToken) (store.APIToken, string, error) {
	ttl, err := s.ResolveTokenTTL(t.ExpiresIn)
	if err != nil {
		return store.APIToken{}, "", err
	}
	secret, prefix := NewAPITokenSecret()
	var tok store.APIToken
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		if !t.Ephemeral {
			n, err := tx.CountActiveAPITokens(ctx, t.UserID)
			if err != nil {
				return err
			}
			if n >= MaxActiveTokensPerUser {
				return ErrTokenLimit
			}
		}
		var err error
		tok, err = tx.CreateAPIToken(ctx, store.NewAPIToken{
			ID: ids.NewAPITokenID(), UserID: t.UserID, Name: t.Name, Prefix: prefix,
			TokenHash: HashSecret(secret), Ephemeral: t.Ephemeral, TTL: ttl,
		})
		if err != nil || t.Ephemeral {
			return err
		}
		owner, err := tx.GetUser(ctx, t.UserID)
		if err != nil {
			return err
		}
		_, err = tx.AddEvent(ctx, api.Event{
			Type:    store.EventAuthTokenCreated,
			Message: "token " + tokenLabel(tok) + " created for " + store.UserActor(owner.ProviderID, owner.Username),
			Actor:   t.Actor, IP: t.IP,
		})
		return err
	})
	if err != nil {
		return store.APIToken{}, "", fmt.Errorf("auth: create token: %w", err)
	}
	return tok, secret, nil
}

// tokenLabel names a token in event messages: its name and display prefix.
func tokenLabel(t store.APIToken) string {
	return fmt.Sprintf("%q (%s...)", eventText(t.Name), t.Prefix)
}

// ---------- request authentication ----------

// AuthenticateRequest resolves the request's credentials to a principal
// (doc 10 §8): a bearer API token in Authorization, otherwise the session
// cookie. A present but malformed Authorization header never falls back to
// the cookie.
//
// It returns ErrUnauthenticated for missing, unknown, expired (idle or
// absolute) or malformed credentials, and for disabled users. Other errors
// are store failures. On success it slides the session's idle timeout or
// records the token's use, each at most once per minute.
func (s *Service) AuthenticateRequest(r *http.Request) (*Principal, error) {
	ctx := r.Context()
	if vals := r.Header.Values("Authorization"); len(vals) > 0 {
		scheme, cred, found := strings.Cut(vals[0], " ")
		cred = strings.TrimSpace(cred)
		if len(vals) > 1 || !found || !strings.EqualFold(scheme, "Bearer") || !looksLikeAPIToken(cred) {
			return nil, ErrUnauthenticated
		}
		return s.authenticateToken(ctx, cred)
	}
	c, err := r.Cookie(SessionCookieName)
	if err != nil || !looksLikeSessionID(c.Value) {
		return nil, ErrUnauthenticated
	}
	return s.authenticateSession(ctx, c.Value)
}

func (s *Service) authenticateToken(ctx context.Context, secret string) (*Principal, error) {
	tok, err := s.store.GetAPITokenByHash(ctx, HashSecret(secret)) // expired tokens are not found
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrUnauthenticated
	}
	if err != nil {
		return nil, fmt.Errorf("auth: token: %w", err)
	}
	u, err := s.activeUser(ctx, tok.UserID)
	if err != nil {
		return nil, err
	}
	if _, err := s.store.TouchAPIToken(ctx, tok.ID); err != nil {
		return nil, fmt.Errorf("auth: token: %w", err)
	}
	p := principalFor(u, MethodToken)
	p.TokenID = tok.ID
	return p, nil
}

func (s *Service) authenticateSession(ctx context.Context, sessionID string) (*Principal, error) {
	hash := HashSecret(sessionID)
	sess, err := s.store.GetSession(ctx, hash, s.opts.SessionIdleTimeout) // expired sessions are not found
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrUnauthenticated
	}
	if err != nil {
		return nil, fmt.Errorf("auth: session: %w", err)
	}
	u, err := s.activeUser(ctx, sess.UserID)
	if errors.Is(err, ErrUnauthenticated) {
		// Disabled without going through DisableUser: drop the session now.
		if err := s.store.DeleteSession(ctx, hash); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("auth: session: %w", err)
		}
		return nil, ErrUnauthenticated
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.store.TouchSession(ctx, hash); err != nil {
		return nil, fmt.Errorf("auth: session: %w", err)
	}
	p := principalFor(u, MethodSession)
	p.SessionIDHash = hash
	return p, nil
}

// activeUser returns the credential's owner, or ErrUnauthenticated if the
// owner is gone or disabled (doc 10 §7: a disabled owner's tokens are rejected).
func (s *Service) activeUser(ctx context.Context, userID string) (store.User, error) {
	u, err := s.store.GetUser(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		return store.User{}, ErrUnauthenticated
	}
	if err != nil {
		return store.User{}, fmt.Errorf("auth: user: %w", err)
	}
	if u.Disabled {
		return store.User{}, ErrUnauthenticated
	}
	return u, nil
}

func principalFor(u store.User, method string) *Principal {
	return &Principal{
		UserID: u.ID, Username: u.Username, ProviderID: u.ProviderID, Role: u.Role,
		MustChangePassword: u.MustChangePassword, AuthMethod: method,
	}
}

// ---------- helpers ----------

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
