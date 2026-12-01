package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/litellm"
	"github.com/jxdn/gpucloud-hub/internal/openai"
	"github.com/jxdn/gpucloud-hub/internal/proxy"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Metered /ep calls (spec 12 §2, §3.4): with the LiteLLM add-on on, the
// OpenAI chat, completion and embedding calls go to LiteLLM, which counts
// their tokens and calls the model server back through the hub's upstream
// listener (upstream.go). Every other path goes straight through the tunnel.

// meteredPaths maps the paths a client may use for a metered call, after
// cleaning, to LiteLLM's path. llama.cpp also serves the OpenAI routes
// without /v1.
var meteredPaths = map[string]string{
	"/v1/chat/completions": "/v1/chat/completions",
	"/chat/completions":    "/v1/chat/completions",
	"/v1/completions":      "/v1/completions",
	"/completions":         "/v1/completions",
	"/v1/embeddings":       "/v1/embeddings",
	"/embeddings":          "/v1/embeddings",
}

// meteredPath reports whether a request to rest (what follows
// /ep/{endpointId}) is metered, and LiteLLM's path for it. Doubled and
// trailing slashes don't avoid metering.
func meteredPath(method, rest string) (string, bool) {
	if method != http.MethodPost {
		return "", false
	}
	p, ok := meteredPaths[path.Clean(rest)]
	return p, ok
}

// LiteLLM's response headers that the hub drops: its own (x-litellm-*,
// which include the internal upstream URL and key spend) and the model
// server's headers it repeats with an llm_provider- prefix.
var droppedLiteLLMHeaders = []string{"X-Litellm-", "Llm_provider-"}

// errMeteringAuth: LiteLLM refused the hub's derived key even after renewing it.
var errMeteringAuth = errors.New("LiteLLM refused the hub's virtual key")

// errUpstreamAuth: the upstream listener refused LiteLLM's call back, as the
// key in LiteLLM's model entry isn't HUB_UPSTREAM_KEY (the reconciler fixes
// that within a minute).
var errUpstreamAuth = errors.New("the upstream listener refused LiteLLM's key: LiteLLM's model entry lacks the current HUB_UPSTREAM_KEY")

// upstreamBodyError wraps a failure reading LiteLLM's response body.
type upstreamBodyError struct{ err error }

func (e upstreamBodyError) Error() string { return e.err.Error() }

// newLiteLLMTransport is the transport to LiteLLM: no proxy from the
// environment (LiteLLM is on the internal network) and certificate
// verification on, should HUB_LITELLM_URL be https.
func newLiteLLMTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     false,
		DisableCompression:    true, // uncompressed answers, so the model can be restored and streams stay unbuffered
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// meteredProxy sends one metered call through LiteLLM: it reads the body
// (8 MiB at most), sets "model" to the endpoint ID, makes sure the caller's
// LiteLLM user and key and the endpoint's LiteLLM model exist, and streams
// LiteLLM's answer back with the served model name restored. Any failure to
// reach LiteLLM is a 503 metering_unavailable: calls never bypass metering.
func (s *Server) meteredProxy(w http.ResponseWriter, r *http.Request, e litellm.Endpoint, litellmPath string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, openai.MaxRequestBody))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", codeTooLarge,
			fmt.Sprintf("the request body is larger than %d MiB", openai.MaxRequestBody>>20))
		return
	case err != nil:
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body",
			"the request body could not be read")
		return
	}
	body, err = openai.SetModel(body, e.ID)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body",
			"the request body must be a JSON object")
		return
	}

	caller := meterCaller(auth.PrincipalFrom(r.Context()))
	key, err := s.meter.EnsureKey(r.Context(), caller)
	if err == nil {
		err = s.meter.EnsureModel(r.Context(), e)
	}
	if err != nil {
		s.meteringUnavailable(w, r, e, err)
		return
	}

	base, err := url.Parse(s.meter.Client().BaseURL())
	if err != nil {
		s.meteringUnavailable(w, r, e, err)
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = base.Scheme
			pr.Out.URL.Host = base.Host
			pr.Out.URL.Path = strings.TrimRight(base.Path, "/") + litellmPath
			pr.Out.URL.RawPath = ""
			pr.Out.Host = ""
			proxy.StripCredentials(pr.Out.Header)
			pr.Out.Header.Set("Authorization", "Bearer "+key)
			// Uncompressed answers, so the model can be restored.
			pr.Out.Header.Del("Accept-Encoding")
			if pr.Out.Header.Get("Content-Type") == "" {
				pr.Out.Header.Set("Content-Type", "application/json")
			}
			pr.Out.Body = io.NopCloser(bytes.NewReader(body))
			pr.Out.ContentLength = int64(len(body))
			pr.Out.TransferEncoding = nil
		},
		Transport: &renewKeyTransport{base: s.meterTransport, body: body, renew: func(ctx context.Context) (string, error) {
			return s.meter.RenewKey(ctx, caller)
		}},
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			var berr upstreamBodyError
			if errors.As(err, &berr) {
				s.log.WarnContext(r.Context(), "metered call: reading LiteLLM's answer failed",
					slog.String("request_id", RequestID(r.Context())), slog.String("endpoint_id", e.ID),
					slog.Any("error", berr.err))
				writeOpenAIError(w, http.StatusBadGateway, "server_error", codeBadGateway,
					fmt.Sprintf("inference endpoint %q: the answer could not be read", e.ID))
				return
			}
			s.meteringUnavailable(w, r, e, err)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode < 200 || resp.StatusCode > 299 {
				if err := cleanErrorResponse(resp, e); err != nil {
					return err
				}
			}
			if err := proxy.HardenResponse(resp); err != nil {
				return err
			}
			for k := range resp.Header {
				for _, p := range droppedLiteLLMHeaders {
					if strings.HasPrefix(http.CanonicalHeaderKey(k), p) {
						delete(resp.Header, k)
					}
				}
			}
			if err := openai.RestoreModel(resp, e.ID, e.Name); err != nil {
				return upstreamBodyError{err}
			}
			return nil
		},
	}
	rp.ServeHTTP(w, r)
}

// meteringUnavailable answers a metered call that LiteLLM can't take: 503
// metering_unavailable in OpenAI format (spec 12 §2).
func (s *Server) meteringUnavailable(w http.ResponseWriter, r *http.Request, e litellm.Endpoint, err error) {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		err = uerr.Err // the URL may carry the query string
	}
	s.log.WarnContext(r.Context(), "metered call refused: LiteLLM is not available",
		slog.String("request_id", RequestID(r.Context())), slog.String("endpoint_id", e.ID), slog.Any("error", err))
	writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", api.CodeMeteringUnavailable,
		"usage metering is unavailable, so the call was not sent; try again shortly or ask an administrator to check the LiteLLM add-on")
}

// cleanErrorResponse handles LiteLLM's error answer to a metered call. A 401
// that is LiteLLM refusing the hub's key (still, after renewKeyTransport
// renewed it) or the upstream listener refusing LiteLLM is errMeteringAuth
// or errUpstreamAuth: a 503 metering_unavailable, as the client's call is
// fine. Any other OpenAI error body gets its message cleaned of LiteLLM's
// wording (litellm.CleanError), keeping the status. Bodies that aren't
// OpenAI errors, or are larger than litellm.MaxErrorBody, pass through.
func cleanErrorResponse(resp *http.Response, e litellm.Endpoint) error {
	body, full, err := peekBody(resp, litellm.MaxErrorBody)
	if err != nil {
		_ = resp.Body.Close()
		return upstreamBodyError{err}
	}
	if !full {
		return nil
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		switch {
		case litellm.IsAuthError(body):
			return errMeteringAuth
		case bytes.Contains(body, []byte(upstreamAuthHint)):
			return errUpstreamAuth
		}
	}
	if out, ok := litellm.CleanError(body, e.ID, e.Name, resp.StatusCode); ok {
		body = out
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	resp.TransferEncoding = nil
	return nil
}

// maxAuthErrorBody is how much of a 401 body renewKeyTransport reads to
// tell LiteLLM's own refusal from the model server's.
const maxAuthErrorBody = 64 << 10

// peekBody reads up to n bytes of resp's body and puts them back in front of
// the rest; full reports that they are the whole body.
func peekBody(resp *http.Response, n int64) (head []byte, full bool, err error) {
	head, err = io.ReadAll(io.LimitReader(resp.Body, n+1))
	if err != nil {
		return nil, false, err
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
	return head, int64(len(head)) <= n, nil
}

// renewKeyTransport retries a call once with a renewed key when LiteLLM
// refuses the key with a 401: its database lost the key (reset, or another
// HUB_LITELLM_KEY_SECRET) while the hub still thought it existed. A 401 the
// model server sent through LiteLLM passes on.
type renewKeyTransport struct {
	base  http.RoundTripper
	body  []byte
	renew func(context.Context) (string, error)
}

func (t *renewKeyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	body, full, err := peekBody(resp, maxAuthErrorBody)
	if err != nil {
		_ = resp.Body.Close()
		return nil, upstreamBodyError{err}
	}
	if !full || !litellm.IsAuthError(body) {
		return resp, nil // the model server's own 401, passed on by LiteLLM
	}
	_ = resp.Body.Close()
	key, err := t.renew(req.Context())
	if err != nil {
		return nil, err
	}
	retry := req.Clone(req.Context())
	retry.Body = io.NopCloser(bytes.NewReader(t.body))
	retry.ContentLength = int64(len(t.body))
	retry.Header.Set("Authorization", "Bearer "+key)
	return t.base.RoundTrip(retry)
}

// meterCaller is the LiteLLM caller of a principal: its API token, or its
// portal session.
func meterCaller(p *auth.Principal) litellm.Caller {
	c := litellm.Caller{UserID: p.UserID, UserAlias: p.Actor()}
	if p.AuthMethod == auth.MethodToken {
		c.TokenID = p.TokenID
	}
	return c
}

// meterEndpoint is what the LiteLLM reconciler needs of an endpoint.
func meterEndpoint(e store.Endpoint) litellm.Endpoint {
	return litellm.Endpoint{
		ID: e.ID, ClusterID: e.ClusterID, Name: e.Name,
		Ready: e.Phase == api.PhaseReady, Deleting: e.Deleting,
	}
}

// meterEndpoints lists every endpoint for the LiteLLM reconciler: the
// hub's and the external ones (spec 12 §8.3).
func (s *Server) meterEndpoints(ctx context.Context) ([]litellm.Endpoint, error) {
	eps, err := s.store.ListEndpoints(ctx, "")
	if err != nil {
		return nil, err
	}
	exts, err := s.store.ListExternalEndpoints(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]litellm.Endpoint, 0, len(eps)+len(exts))
	for _, e := range eps {
		out = append(out, meterEndpoint(e))
	}
	for _, e := range exts {
		out = append(out, externalMeterEndpoint(e))
	}
	return out, nil
}

// RunLiteLLM runs the LiteLLM model reconciler until ctx ends. It returns
// at once when the add-on is off.
func (s *Server) RunLiteLLM(ctx context.Context) {
	if s.meter == nil {
		return
	}
	s.meter.Run(ctx, s.meterEndpoints)
}
