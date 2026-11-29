// Package litellm is the hub's integration with the LiteLLM metering add-on
// (spec 12, ADR 0004). LiteLLM counts the tokens of the metered /ep calls;
// the hub keeps it in sync: one LiteLLM model per Ready endpoint, one
// LiteLLM user per hub user and one virtual key per API token (plus one per
// user for portal sessions), and reads usage back from it.
//
// LiteLLM is internal only (on the compose network, never routed by the
// gateway), so its URL may be plain http. The master key and the derived
// keys are never logged.
package litellm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Timeouts for LiteLLM's admin API.
const (
	clientTimeout  = 30 * time.Second
	maxErrorBody   = 64 << 10
	maxAdminBody   = 64 << 20 // model lists and daily activity can be large
	modelPageSize  = 200
	activityPageSz = 1000 // the largest page_size LiteLLM accepts
)

// Client calls LiteLLM's admin API with the master key.
type Client struct {
	base   string // no trailing slash
	master string
	hc     *http.Client
}

// NewClient returns a client for LiteLLM at baseURL (such as
// http://litellm:4000). hc may be nil for a default client.
func NewClient(baseURL, masterKey string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: clientTimeout}
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), master: masterKey, hc: hc}
}

// BaseURL is LiteLLM's URL, without a trailing slash.
func (c *Client) BaseURL() string { return c.base }

// Error is a non-2xx answer from LiteLLM.
type Error struct {
	Op      string // what the hub asked, such as "POST /model/new"
	Status  int
	Message string // LiteLLM's message, with anything that looks like a key masked
}

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("litellm %s: HTTP %d", e.Op, e.Status)
	}
	return fmt.Sprintf("litellm %s: HTTP %d: %s", e.Op, e.Status, e.Message)
}

// keyLike matches LiteLLM keys (sk-...) in error messages, which are logged.
var keyLike = regexp.MustCompile(`sk-[A-Za-z0-9_\-]{4,}`)

// errorMessage extracts the message of a LiteLLM error body: OpenAI style
// {"error":{"message":...}} or FastAPI style {"detail":...}.
func errorMessage(body []byte) string {
	var e struct {
		Error  json.RawMessage `json:"error"`
		Detail json.RawMessage `json:"detail"`
	}
	msg := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &e) == nil {
		for _, raw := range []json.RawMessage{e.Error, e.Detail} {
			if len(raw) == 0 {
				continue
			}
			var inner struct {
				Message json.RawMessage `json:"message"`
				Error   string          `json:"error"`
			}
			var s string
			switch {
			case json.Unmarshal(raw, &s) == nil:
				msg = s
			case json.Unmarshal(raw, &inner) == nil && len(inner.Message) > 0:
				if json.Unmarshal(inner.Message, &s) == nil {
					msg = s
				} else {
					msg = string(inner.Message)
				}
			case json.Unmarshal(raw, &inner) == nil && inner.Error != "":
				msg = inner.Error
			default:
				msg = string(raw)
			}
			break
		}
	}
	msg = keyLike.ReplaceAllString(msg, "sk-***")
	if len(msg) > 300 {
		msg = msg[:300] + "..."
	}
	return msg
}

// do sends one admin request; in (when not nil) is the JSON body and out
// (when not nil) receives the JSON answer.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	op := method + " " + path
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("litellm %s: %w", op, err)
		}
		body = bytes.NewReader(b)
	}
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return fmt.Errorf("litellm %s: %w", op, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.master)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // the URL may carry query values; the op says enough
		}
		return fmt.Errorf("litellm %s: %w", op, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return &Error{Op: op, Status: resp.StatusCode, Message: errorMessage(b)}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAdminBody)).Decode(out); err != nil {
		return fmt.Errorf("litellm %s: decode the answer: %w", op, err)
	}
	return nil
}

// Ready checks LiteLLM's readiness endpoint, which also checks its database.
func (c *Client) Ready(ctx context.Context) error {
	var r struct {
		Status string `json:"status"`
		DB     string `json:"db"`
	}
	if err := c.do(ctx, http.MethodGet, "/health/readiness", nil, nil, &r); err != nil {
		return err
	}
	if r.Status != "healthy" {
		return fmt.Errorf("litellm is not ready: status %q, database %q", r.Status, r.DB)
	}
	if r.DB != "" && r.DB != "connected" {
		return fmt.Errorf("litellm's database is not connected: %q", r.DB)
	}
	return nil
}

// ---------- Models ----------

// Model is one LiteLLM model deployment.
type Model struct {
	Name   string      `json:"model_name"` // what clients put in "model": the endpoint ID
	Params ModelParams `json:"litellm_params"`
	Info   ModelInfo   `json:"model_info"`
}

// ModelParams are a deployment's litellm_params. LiteLLM never returns the
// api_key, so drift in it is caught through ModelInfo.Sync.
type ModelParams struct {
	Model   string `json:"model"`             // "openai/<served model name>"
	APIBase string `json:"api_base"`          // the hub's upstream listener for the endpoint
	APIKey  string `json:"api_key,omitempty"` // HUB_UPSTREAM_KEY; sent, never returned
	// CooldownTime 0 turns off LiteLLM's per-deployment cooldown: with one
	// deployment per model, a single upstream 4xx would otherwise answer
	// every caller 429 for 5 s (seen on the pinned 1.108.9).
	CooldownTime *float64 `json:"cooldown_time,omitempty"`
}

// ModelInfo is a deployment's model_info: LiteLLM's ID and the hub's fields.
type ModelInfo struct {
	ID           string `json:"id,omitempty"` // LiteLLM's deployment ID, set by LiteLLM
	EndpointID   string `json:"hub_endpoint_id,omitempty"`
	ClusterID    string `json:"hub_cluster_id,omitempty"`
	EndpointName string `json:"hub_endpoint_name,omitempty"`
	Sync         string `json:"hub_sync,omitempty"` // fingerprint of what the hub sent, api_key included
}

// ListModels returns every model deployment, all pages.
func (c *Client) ListModels(ctx context.Context) ([]Model, error) {
	var all []Model
	for page := 1; ; page++ {
		var r struct {
			Data       []Model `json:"data"`
			TotalPages int     `json:"total_pages"`
		}
		q := url.Values{"page": {strconv.Itoa(page)}, "size": {strconv.Itoa(modelPageSize)}}
		if err := c.do(ctx, http.MethodGet, "/v2/model/info", q, nil, &r); err != nil {
			if noModelsYet(err) {
				return nil, nil
			}
			return nil, err
		}
		all = append(all, r.Data...)
		if page >= r.TotalPages || len(r.Data) == 0 {
			return all, nil
		}
	}
}

// modelListNotLoaded is LiteLLM's 500 message when it has never had a
// model (a fresh install): that means an empty list, not a failure.
const modelListNotLoaded = "LLM Model List not loaded"

func noModelsYet(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusInternalServerError &&
		strings.Contains(e.Message, modelListNotLoaded)
}

// AddModel creates a model deployment (POST /model/new; LiteLLM must run
// with STORE_MODEL_IN_DB=True).
func (c *Client) AddModel(ctx context.Context, m Model) error {
	return c.do(ctx, http.MethodPost, "/model/new", nil, m, nil)
}

// DeleteModel deletes a model deployment by LiteLLM's deployment ID. Its
// usage history stays in LiteLLM's spend tables.
func (c *Client) DeleteModel(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodPost, "/model/delete", nil, map[string]string{"id": id}, nil)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusNotFound {
		return nil // already gone
	}
	return err
}

// ---------- Users and keys ----------

// CreateUser creates a LiteLLM user. A user that already exists is success.
func (c *Client) CreateUser(ctx context.Context, userID, alias string) error {
	err := c.do(ctx, http.MethodPost, "/user/new", nil,
		map[string]any{"user_id": userID, "user_alias": alias, "auto_create_key": false}, nil)
	if alreadyExists(err) {
		return nil
	}
	return err
}

// Key is a virtual key to create.
type Key struct {
	Key      string            `json:"key"` // the caller-chosen value (sk-hub-...)
	UserID   string            `json:"user_id"`
	Alias    string            `json:"key_alias"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// ErrKeyExists is returned by GenerateKey when a key with the same value or
// alias already exists.
var ErrKeyExists = errors.New("litellm: the key already exists")

// GenerateKey creates a virtual key with a caller-chosen value.
func (c *Client) GenerateKey(ctx context.Context, k Key) error {
	err := c.do(ctx, http.MethodPost, "/key/generate", nil, k, nil)
	if alreadyExists(err) {
		return ErrKeyExists
	}
	return err
}

// DeleteKeysByAlias deletes the keys with these aliases. Keys that don't
// exist are not an error. Their usage history stays.
func (c *Client) DeleteKeysByAlias(ctx context.Context, aliases ...string) error {
	err := c.do(ctx, http.MethodPost, "/key/delete", nil, map[string][]string{"key_aliases": aliases}, nil)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// alreadyExists reports whether err is LiteLLM's answer to creating
// something that exists: 409 (users), or 400 "already exists" (keys).
func alreadyExists(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Status == http.StatusConflict ||
		(e.Status == http.StatusBadRequest && strings.Contains(strings.ToLower(e.Message), "already exist"))
}
