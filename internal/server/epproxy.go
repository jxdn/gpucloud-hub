package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/proxy"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Inference proxy (spec 09 §7.4, doc 10 §8): /ep/{endpointId}/* goes
// through the endpoint's cluster tunnel to the agent's /svc/ proxy and on to
// the model server's Service, which speaks the OpenAI API.

// epMethods are the methods the inference proxy forwards. OpenAI-compatible
// servers use GET and POST; the rest are passed through for completeness.
var epMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// openAIError is the OpenAI error body, which OpenAI SDKs print well.
type openAIError struct {
	Error openAIErrorDetail `json:"error"`
}

type openAIErrorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

// writeOpenAIError answers in OpenAI's error format, which OpenAI SDKs print well.
func writeOpenAIError(w http.ResponseWriter, status int, typ, code, msg string) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(openAIError{Error: openAIErrorDetail{Message: msg, Type: typ, Code: code}})
}

// writeOpenAIUnauthorized answers 401 in OpenAI format (doc 10 §8).
func writeOpenAIUnauthorized(w http.ResponseWriter) {
	writeOpenAIError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key",
		"authentication required: send an API token as Authorization: Bearer hub_pat_... (the OpenAI SDK's api_key)")
}

// epAuthenticate accepts a bearer API token or the session cookie (the
// portal's "Try it"), like authenticate, but answers failures in OpenAI
// format (doc 10 §8). A stale session cookie is cleared.
func (s *Server) epAuthenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := s.auth.AuthenticateRequest(r)
		if errors.Is(err, auth.ErrUnauthenticated) {
			if _, cerr := r.Cookie(auth.SessionCookieName); cerr == nil && len(r.Header.Values("Authorization")) == 0 {
				http.SetCookie(w, auth.ClearSessionCookie())
			}
			writeOpenAIUnauthorized(w)
			return
		}
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
	})
}

// inferenceProxy handles /ep/{endpointId}/*: 404 for an unknown or deleting
// endpoint, 503 endpoint_not_ready unless it is Ready, 503
// cluster_not_connected without a tunnel. Then, with the LiteLLM add-on on,
// the metered OpenAI calls go through LiteLLM (spec 12 §3.4); everything
// else is a streaming reverse proxy to the agent's
// /svc/hub-workloads/inf-{name}/8000/*. An ext- ID is an external
// endpoint (spec 12 §8, external.go).
func (s *Server) inferenceProxy(w http.ResponseWriter, r *http.Request) {
	if id := chi.URLParam(r, "endpointId"); ids.IsExternalEndpointID(id) {
		s.externalProxy(w, r, id)
		return
	}
	e, tr, ok := s.readyEndpoint(w, r)
	if !ok {
		return
	}
	target := endpointTarget(e, proxy.EndpointPrefix)
	if s.meter != nil {
		if path, metered := meteredPath(r.Method, target.Rest(r.URL.Path)); metered {
			s.meteredProxy(w, r, meterEndpoint(e), path)
			return
		}
	}
	s.tunnelProxy(w, r, e, target, tr)
}

// readyEndpoint looks up the {endpointId} of the request and checks that it
// can serve: it exists and isn't being deleted (404), is Ready (503), the
// path has no dot segments (400) and its cluster's tunnel is up (503). It
// writes the error itself and returns ok false.
func (s *Server) readyEndpoint(w http.ResponseWriter, r *http.Request) (store.Endpoint, http.RoundTripper, bool) {
	id := chi.URLParam(r, "endpointId")
	e, err := s.store.GetEndpoint(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && e.Deleting) {
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("inference endpoint %q not found", id))
		return e, nil, false
	}
	if err != nil {
		s.internalError(w, r, err)
		return e, nil, false
	}
	if e.Phase != api.PhaseReady {
		writeError(w, http.StatusServiceUnavailable, api.CodeEndpointNotReady,
			fmt.Sprintf("inference endpoint %q is not ready: phase %s", id, e.Phase))
		return e, nil, false
	}
	if proxy.HasDotSegment(r.URL.Path) {
		writeError(w, http.StatusBadRequest, codeBadRequest, "the path must not contain . or .. segments")
		return e, nil, false
	}
	tr, ok := s.tunnels.Transport(e.ClusterID)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, api.CodeClusterNotConnected,
			fmt.Sprintf("cluster %q of inference endpoint %q is not connected: its agent has no tunnel to the hub", e.ClusterID, id))
		return e, nil, false
	}
	return e, tr, true
}

// endpointTarget is the in-cluster Service of e, for requests under prefix.
func endpointTarget(e store.Endpoint, prefix string) proxy.Target {
	return proxy.Target{
		Prefix: prefix, EndpointID: e.ID,
		Namespace: desired.Namespace, Service: desired.ObjectName(e.Name), Port: desired.ServicePort,
	}
}

// tunnelProxy streams the request through the cluster tunnel to the model server.
func (s *Server) tunnelProxy(w http.ResponseWriter, r *http.Request, e store.Endpoint, target proxy.Target, tr http.RoundTripper) {
	proxy.New(target, tr, slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		func(w http.ResponseWriter, r *http.Request, err error) {
			// Log the cause only: a *url.Error would carry the query string.
			var uerr *url.Error
			if errors.As(err, &uerr) {
				err = uerr.Err
			}
			s.log.WarnContext(r.Context(), "inference proxy failed",
				slog.String("request_id", RequestID(r.Context())), slog.String("endpoint_id", e.ID),
				slog.String("cluster_id", e.ClusterID), slog.Any("error", err))
			writeError(w, http.StatusBadGateway, codeBadGateway,
				fmt.Sprintf("inference endpoint %q did not answer: %v", e.ID, err))
		}).ServeHTTP(w, r)
}
