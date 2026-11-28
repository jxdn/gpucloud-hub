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

// writeOpenAIUnauthorized answers 401 in OpenAI format (doc 10 §8).
func writeOpenAIUnauthorized(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(openAIError{Error: openAIErrorDetail{
		Message: "authentication required: send an API token as Authorization: Bearer hub_pat_... (the OpenAI SDK's api_key)",
		Type:    "invalid_request_error",
		Code:    "invalid_api_key",
	}})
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
// cluster_not_connected without a tunnel, otherwise a streaming reverse
// proxy to the agent's /svc/hub-workloads/inf-{name}/8000/*.
func (s *Server) inferenceProxy(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "endpointId")

	e, err := s.store.GetEndpoint(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && e.Deleting) {
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("inference endpoint %q not found", id))
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if e.Phase != api.PhaseReady {
		writeError(w, http.StatusServiceUnavailable, api.CodeEndpointNotReady,
			fmt.Sprintf("inference endpoint %q is not ready: phase %s", id, e.Phase))
		return
	}
	if proxy.HasDotSegment(r.URL.Path) {
		writeError(w, http.StatusBadRequest, codeBadRequest, "the path must not contain . or .. segments")
		return
	}
	tr, ok := s.tunnels.Transport(e.ClusterID)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, api.CodeClusterNotConnected,
			fmt.Sprintf("cluster %q of inference endpoint %q is not connected: its agent has no tunnel to the hub", e.ClusterID, id))
		return
	}

	target := proxy.Target{
		EndpointID: id, Namespace: desired.Namespace, Service: desired.ObjectName(e.Name), Port: desired.ServicePort,
	}
	proxy.New(target, tr, slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		func(w http.ResponseWriter, r *http.Request, err error) {
			// Log the cause only: a *url.Error would carry the query string.
			var uerr *url.Error
			if errors.As(err, &uerr) {
				err = uerr.Err
			}
			s.log.WarnContext(r.Context(), "inference proxy failed",
				slog.String("request_id", RequestID(r.Context())), slog.String("endpoint_id", id),
				slog.String("cluster_id", e.ClusterID), slog.Any("error", err))
			writeError(w, http.StatusBadGateway, codeBadGateway,
				fmt.Sprintf("inference endpoint %q did not answer: %v", id, err))
		}).ServeHTTP(w, r)
}
