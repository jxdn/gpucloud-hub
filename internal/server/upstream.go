package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/proxy"
)

// The internal upstream listener (spec 12 §3.5): LiteLLM reaches the model
// servers through it, at /upstream/{endpointId}/*, with the bearer
// HUB_UPSTREAM_KEY. It does the same endpoint checks and tunnel proxying as
// /ep, without user auth. It is a separate http.Server on
// HUB_UPSTREAM_ADDR, on only with the add-on; the gateway never routes to
// it and compose doesn't publish it.

// newUpstreamHandler builds the upstream listener's router.
func (s *Server) newUpstreamHandler(log *slog.Logger) http.Handler {
	r := chi.NewRouter()
	r.Use(requestID, accessLog(log), recoverer(log))
	r.NotFound(notFound)
	r.MethodNotAllowed(methodNotAllowed)
	r.Route(proxy.UpstreamPrefix+"{endpointId}", func(r chi.Router) {
		r.Use(s.upstreamAuth)
		for _, m := range epMethods {
			r.Method(m, "/*", http.HandlerFunc(s.upstreamProxy))
		}
	})
	return r
}

// UpstreamHandler returns the upstream listener's handler, or nil when the
// LiteLLM add-on is off.
func (s *Server) UpstreamHandler() http.Handler { return s.upstream }

// upstreamAuthHint starts the upstream listener's 401 message; LiteLLM keeps
// it when it passes the 401 on (and masks what follows).
const upstreamAuthHint = "the upstream listener needs Authorization"

// upstreamAuth requires Authorization: Bearer HUB_UPSTREAM_KEY, compared in
// constant time (over hashes, so the length doesn't leak either).
func (s *Server) upstreamAuth(next http.Handler) http.Handler {
	want := sha256.Sum256([]byte("Bearer " + s.cfg.UpstreamKey.Reveal()))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			writeOpenAIError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key",
				upstreamAuthHint+": Bearer HUB_UPSTREAM_KEY")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// upstreamProxy handles /upstream/{endpointId}/*: the /ep checks, then the
// tunnel to the model server.
func (s *Server) upstreamProxy(w http.ResponseWriter, r *http.Request) {
	e, tr, ok := s.readyEndpoint(w, r)
	if !ok {
		return
	}
	s.tunnelProxy(w, r, e, endpointTarget(e, proxy.UpstreamPrefix), tr)
}

// ServeUpstream serves the upstream listener on ln until ctx is cancelled,
// then shuts down like Serve. It fails when the add-on is off.
func (s *Server) ServeUpstream(ctx context.Context, ln net.Listener) error {
	if s.upstream == nil {
		return errors.New("the upstream listener needs HUB_LITELLM_URL")
	}
	return s.serveAux(ctx, ln, s.upstream)
}

// serveAux serves an internal listener (upstream, pods) until ctx ends,
// then shuts it down within shutdownTimeout. No WriteTimeout: proxied
// streams and WebSockets may run long.
func (s *Server) serveAux(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)
	if errors.Is(err, context.DeadlineExceeded) {
		err = srv.Close()
	}
	if serveErr := <-errc; serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return err
}

// systemStatus handles GET /api/v1/system/status (viewer): which add-ons
// are on and whether they work (spec 12 §2, §5). The portal shows "Usage
// metering is not enabled" from it, and hides pod Open/SSH buttons the hub
// does not offer (spec 13 §10.5).
func (s *Server) systemStatus(w http.ResponseWriter, r *http.Request) {
	st := api.SystemStatus{Pods: api.PodsStatus{
		LinksEnabled: s.cfg.PodsPublicURL != "",
		LinksBaseURL: s.cfg.PodsPublicURL,
		SSHEnabled:   s.cfg.PodToolsImage != "",
	}}
	if s.meter != nil {
		st.LiteLLM.Enabled = true
		ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
		defer cancel()
		if err := s.meter.Ready(ctx); err != nil {
			s.log.WarnContext(r.Context(), "LiteLLM readiness check failed", slog.Any("error", err))
			st.LiteLLM.Message = "LiteLLM does not answer its readiness check: metered calls get 503 " +
				api.CodeMeteringUnavailable + " and usage can't be read"
		} else {
			st.LiteLLM.Healthy = true
		}
	}
	writeJSON(w, http.StatusOK, st)
}
