package litellm

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Reconciler timing (spec 12 §3.2).
const (
	ReconcileInterval = 60 * time.Second
	reconcileTimeout  = 30 * time.Second
	syncTimeout       = 10 * time.Second // one lazy user, key or model sync on the request path
)

// KeyPrefix starts every derived virtual key.
const KeyPrefix = "sk-hub-"

// PortalAliasPrefix starts the key alias of a user's portal (session) key;
// an API token's key alias is the token ID.
const PortalAliasPrefix = "portal:"

// Options configure an Addon.
type Options struct {
	Client      *Client
	KeySecret   []byte // HUB_LITELLM_KEY_SECRET
	UpstreamURL string // HUB_UPSTREAM_URL, no trailing slash
	UpstreamKey string // HUB_UPSTREAM_KEY
	Log         *slog.Logger

	// TokenName returns an API token's name for its key's metadata, or "".
	// Optional; called only when a key is created.
	TokenName func(ctx context.Context, tokenID string) string
}

// Addon keeps LiteLLM in sync with the hub (spec 12 §3): models by a
// reconciler, users and keys lazily on first use. What it knows to exist
// lives in memory only; after a restart the first call per user and key
// recreates them, and "already exists" counts as success.
type Addon struct {
	c           *Client
	keySecret   []byte
	upstreamURL string
	upstreamKey string
	log         *slog.Logger
	tokenName   func(context.Context, string) string
	kick        chan struct{}

	mu       sync.Mutex
	users    map[string]bool   // LiteLLM users known to exist
	keys     map[string]bool   // key aliases known to exist with the derived value
	models   map[string]string // endpoint ID -> fingerprint of its model known to exist
	inflight map[string]*flight

	modelMu sync.Mutex // serializes model changes: reconcile and EnsureModel
}

type flight struct {
	done chan struct{}
	err  error
}

// New returns an Addon. Call Run to start the model reconciler.
func New(o Options) *Addon {
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Addon{
		c: o.Client, keySecret: o.KeySecret, upstreamURL: o.UpstreamURL, upstreamKey: o.UpstreamKey,
		log: log, tokenName: o.TokenName, kick: make(chan struct{}, 1),
		users: map[string]bool{}, keys: map[string]bool{}, models: map[string]string{},
		inflight: map[string]*flight{},
	}
}

// Client returns the admin API client.
func (a *Addon) Client() *Client { return a.c }

// Ready checks that LiteLLM answers and has its database.
func (a *Addon) Ready(ctx context.Context) error { return a.c.Ready(ctx) }

// once runs fn for key unless a call for key is already running, in which
// case it waits for that one and returns its result.
func (a *Addon) once(ctx context.Context, key string, fn func() error) error {
	a.mu.Lock()
	if f, ok := a.inflight[key]; ok {
		a.mu.Unlock()
		select {
		case <-f.done:
			return f.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f := &flight{done: make(chan struct{})}
	a.inflight[key] = f
	a.mu.Unlock()

	f.err = fn()
	a.mu.Lock()
	delete(a.inflight, key)
	a.mu.Unlock()
	close(f.done)
	return f.err
}

// ---------- Keys ----------

// Caller is who makes a metered call.
type Caller struct {
	UserID    string
	UserAlias string // "<provider>:<username>"
	TokenID   string // empty for a portal (session) call
	TokenName string // for the key's metadata; may be empty
}

// Alias is the caller's key alias: the token ID, or portal:<userId>.
func (c Caller) Alias() string {
	if c.TokenID != "" {
		return c.TokenID
	}
	return PortalAliasPrefix + c.UserID
}

// DeriveKey returns the virtual key of an API token (tokenID set) or of a
// user's portal sessions: sk-hub- + base64url(HMAC-SHA256(secret,
// "token:"+tokenID or "session:"+userID)). The hub can recompute it at any
// time, so it is never stored (spec 12 §3.3).
func DeriveKey(secret []byte, userID, tokenID string) string {
	msg := "session:" + userID
	if tokenID != "" {
		msg = "token:" + tokenID
	}
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(msg))
	return KeyPrefix + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// KeyHash is how LiteLLM identifies a key in its spend tables: sha256 hex.
func KeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// Key returns the caller's derived virtual key.
func (a *Addon) Key(c Caller) string { return DeriveKey(a.keySecret, c.UserID, c.TokenID) }

// EnsureKey makes sure the caller's LiteLLM user and virtual key exist and
// returns the key. Known keys cost nothing.
func (a *Addon) EnsureKey(ctx context.Context, c Caller) (string, error) {
	key := a.Key(c)
	alias := c.Alias()
	a.mu.Lock()
	known := a.keys[alias]
	a.mu.Unlock()
	if known {
		return key, nil
	}
	err := a.once(ctx, "key:"+alias, func() error { return a.createKey(ctx, c, key, false) })
	return key, err
}

// RenewKey is for a key LiteLLM refused (401): it forgets the key, deletes
// whatever LiteLLM has under the caller's alias (left by another
// HUB_LITELLM_KEY_SECRET, or a reset database) and creates the key again.
func (a *Addon) RenewKey(ctx context.Context, c Caller) (string, error) {
	key := a.Key(c)
	alias := c.Alias()
	a.forgetKey(alias)
	err := a.once(ctx, "key:"+alias, func() error { return a.createKey(ctx, c, key, true) })
	return key, err
}

func (a *Addon) createKey(ctx context.Context, c Caller, key string, replace bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncTimeout)
	defer cancel()
	if err := a.ensureUser(ctx, c); err != nil {
		return err
	}
	alias := c.Alias()
	if replace {
		if err := a.c.DeleteKeysByAlias(ctx, alias); err != nil {
			return err
		}
	}
	meta := map[string]string{"hub_user_id": c.UserID}
	if c.TokenID != "" {
		meta["hub_token_id"] = c.TokenID
		if c.TokenName == "" && a.tokenName != nil {
			c.TokenName = a.tokenName(ctx, c.TokenID)
		}
		if c.TokenName != "" {
			meta["hub_token_name"] = c.TokenName
		}
	}
	err := a.c.GenerateKey(ctx, Key{Key: key, UserID: c.UserID, Alias: alias, Metadata: meta})
	if err != nil && !errors.Is(err, ErrKeyExists) {
		return err
	}
	a.mu.Lock()
	a.keys[alias] = true
	a.mu.Unlock()
	if err == nil {
		a.log.Info("created LiteLLM key", slog.String("key_alias", alias), slog.String("user_id", c.UserID))
	}
	return nil
}

func (a *Addon) ensureUser(ctx context.Context, c Caller) error {
	a.mu.Lock()
	known := a.users[c.UserID]
	a.mu.Unlock()
	if known {
		return nil
	}
	if err := a.c.CreateUser(ctx, c.UserID, c.UserAlias); err != nil {
		return err
	}
	a.mu.Lock()
	a.users[c.UserID] = true
	a.mu.Unlock()
	return nil
}

func (a *Addon) forgetKey(alias string) {
	a.mu.Lock()
	delete(a.keys, alias)
	a.mu.Unlock()
}

// DeleteTokenKey deletes the virtual key of a revoked API token,
// best-effort (spec 12 §3.3): the hub authenticates every call before it
// reaches LiteLLM, so correctness doesn't depend on it. Usage history stays.
func (a *Addon) DeleteTokenKey(ctx context.Context, tokenID string) {
	a.forgetKey(tokenID)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncTimeout)
	defer cancel()
	if err := a.c.DeleteKeysByAlias(ctx, tokenID); err != nil {
		a.log.Warn("could not delete the LiteLLM key of a revoked token; LiteLLM keeps an unused key",
			slog.String("token_id", tokenID), slog.Any("error", err))
	}
}

// ---------- Models ----------

// Endpoint is what the reconciler needs to know about a hub endpoint.
type Endpoint struct {
	ID        string
	ClusterID string
	Name      string // the served model name (every runtime serves the endpoint's name)
	Ready     bool
	Deleting  bool

	// An external endpoint (spec 12 §8) sets APIBase: LiteLLM then calls it
	// directly, with APIKey (or ExternalNoKey), instead of the hub's upstream
	// listener. Label is its hub name, for model_info; Name is the upstream
	// model ID.
	APIBase string
	APIKey  string
	Label   string
}

// ExternalNoKey is the api_key of an external endpoint without one:
// LiteLLM's OpenAI client refuses an empty key, and servers without
// authentication ignore it.
const ExternalNoKey = "none"

// ModelName is the LiteLLM model of an endpoint's served model name:
// "openai/<name>", LiteLLM's OpenAI-compatible provider.
func ModelName(servedName string) string { return "openai/" + servedName }

// model returns the LiteLLM model deployment the hub wants for e.
func (a *Addon) model(e Endpoint) Model {
	zero := 0.0
	m := Model{
		Name: e.ID,
		Params: ModelParams{
			Model:        ModelName(e.Name),
			APIBase:      a.upstreamURL + "/upstream/" + e.ID + "/v1",
			APIKey:       a.upstreamKey,
			CooldownTime: &zero,
		},
		Info: ModelInfo{EndpointID: e.ID, ClusterID: e.ClusterID, EndpointName: e.Name},
	}
	if e.APIBase != "" {
		m.Params.APIBase = e.APIBase
		m.Params.APIKey = cmp.Or(e.APIKey, ExternalNoKey)
		m.Info.EndpointName = cmp.Or(e.Label, e.Name)
	}
	m.Info.Sync = fingerprint(m)
	return m
}

// fingerprint is a short hash of everything the hub sets on a deployment,
// the api_key included (LiteLLM never returns it), so any change shows as
// drift. 64 bits of a SHA-256 over a 32+ byte secret reveal nothing useful.
func fingerprint(m Model) string {
	h := sha256.New()
	cd := ""
	if m.Params.CooldownTime != nil {
		cd = fmt.Sprint(*m.Params.CooldownTime)
	}
	for _, s := range []string{"v1", m.Name, m.Params.Model, m.Params.APIBase, m.Params.APIKey, cd,
		m.Info.EndpointID, m.Info.ClusterID, m.Info.EndpointName} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// EnsureModel makes sure the LiteLLM model of a Ready endpoint exists, so
// the first call after the endpoint becomes Ready doesn't wait for the
// reconciler. Known models cost nothing.
func (a *Addon) EnsureModel(ctx context.Context, e Endpoint) error {
	want := a.model(e)
	a.mu.Lock()
	known := a.models[e.ID] == want.Info.Sync
	a.mu.Unlock()
	if known {
		return nil
	}
	return a.once(ctx, "model:"+e.ID, func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncTimeout)
		defer cancel()
		a.modelMu.Lock()
		defer a.modelMu.Unlock()
		a.mu.Lock()
		known := a.models[e.ID] == want.Info.Sync // the reconciler may have added it meanwhile
		a.mu.Unlock()
		if known {
			return nil
		}
		// Drop a stale deployment of this endpoint first, so LiteLLM never
		// balances calls between an old and a new one.
		models, err := a.c.ListModels(ctx)
		if err != nil {
			return err
		}
		have := false
		for _, m := range models {
			if m.Info.EndpointID != e.ID && m.Name != e.ID {
				continue
			}
			if !have && m.Name == e.ID && m.Info.Sync == want.Info.Sync {
				have = true
				continue
			}
			if err := a.c.DeleteModel(ctx, m.Info.ID); err != nil {
				return err
			}
		}
		if !have {
			if err := a.c.AddModel(ctx, want); err != nil {
				return err
			}
			a.log.Info("added LiteLLM model", slog.String("endpoint_id", e.ID), slog.String("model", want.Params.Model))
		}
		a.mu.Lock()
		a.models[e.ID] = want.Info.Sync
		a.mu.Unlock()
		return nil
	})
}

// ReconcileResult counts what a reconcile changed.
type ReconcileResult struct{ Added, Deleted int }

// Reconcile makes LiteLLM's hub models match the endpoints (spec 12 §3.2):
// it adds the model of every Ready endpoint, deletes models whose endpoint
// is gone or being deleted, and replaces models that drifted (or
// duplicates). Models of endpoints that exist but aren't Ready stay, so a
// restarting model server doesn't churn them. Models without
// hub_endpoint_id (added by an admin) are left alone.
func (a *Addon) Reconcile(ctx context.Context, endpoints []Endpoint) (ReconcileResult, error) {
	a.modelMu.Lock()
	defer a.modelMu.Unlock()
	var res ReconcileResult

	byID := make(map[string]Endpoint, len(endpoints))
	for _, e := range endpoints {
		byID[e.ID] = e
	}
	models, err := a.c.ListModels(ctx)
	if err != nil {
		return res, err
	}

	good := map[string]string{} // endpoint ID -> fingerprint
	var errs []error
	for _, m := range models {
		epID := m.Info.EndpointID
		if epID == "" {
			continue
		}
		e, ok := byID[epID]
		keep := ok && !e.Deleting && m.Name == epID && m.Info.Sync == a.model(e).Info.Sync && good[epID] == ""
		if keep {
			good[epID] = m.Info.Sync
			continue
		}
		if err := a.c.DeleteModel(ctx, m.Info.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		res.Deleted++
		a.log.Info("deleted LiteLLM model", slog.String("endpoint_id", epID), slog.String("model", m.Params.Model),
			slog.Bool("endpoint_exists", ok && !e.Deleting))
	}
	for _, e := range endpoints {
		if !e.Ready || e.Deleting || good[e.ID] != "" {
			continue
		}
		want := a.model(e)
		if err := a.c.AddModel(ctx, want); err != nil {
			errs = append(errs, err)
			continue
		}
		good[e.ID] = want.Info.Sync
		res.Added++
		a.log.Info("added LiteLLM model", slog.String("endpoint_id", e.ID), slog.String("model", want.Params.Model))
	}

	a.mu.Lock()
	a.models = good
	a.mu.Unlock()
	return res, errors.Join(errs...)
}

// Kick asks the reconciler to run soon. It never blocks; a nil Addon
// ignores it, so the store's change notifier can call it unconditionally.
func (a *Addon) Kick() {
	if a == nil {
		return
	}
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// Run reconciles at start, after each Kick and every ReconcileInterval,
// until ctx ends. list returns the hub's endpoints.
func (a *Addon) Run(ctx context.Context, list func(context.Context) ([]Endpoint, error)) {
	t := time.NewTicker(ReconcileInterval)
	defer t.Stop()
	failing := false
	for {
		rctx, cancel := context.WithTimeout(ctx, reconcileTimeout)
		eps, err := list(rctx)
		if err == nil {
			_, err = a.Reconcile(rctx, eps)
		}
		cancel()
		switch {
		case err != nil && ctx.Err() == nil:
			a.log.Warn("LiteLLM model sync failed; retrying", slog.Any("error", err))
			failing = true
		case err == nil && failing:
			a.log.Info("LiteLLM model sync works again")
			failing = false
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.kick:
		}
	}
}
