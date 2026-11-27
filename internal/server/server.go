// Package server is the hub's HTTP API (spec 09 §7).
package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Timeouts (spec 09 §7.1). There is deliberately no WriteTimeout: it would cut
// off long-polls, watches, SSE token streams, terminals and logs -f.
const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	shutdownTimeout   = 10 * time.Second
	readyTimeout      = 2 * time.Second
)

// Server holds the hub's HTTP handlers and their dependencies.
type Server struct {
	cfg          config.Config
	log          *slog.Logger
	store        *store.Store
	auth         *auth.Service
	publicOrigin string // origin of HUB_PUBLIC_URL, for the CSRF check
	handler      http.Handler
}

// New builds the router. Routes are registered in the order of spec 09 §7.1;
// later tasks add the inference, agent, proxy and shell routes.
func New(cfg config.Config, log *slog.Logger, st *store.Store, authSvc *auth.Service) *Server {
	s := &Server{cfg: cfg, log: log, store: st, auth: authSvc, publicOrigin: normaliseOrigin(cfg.PublicURL)}

	r := chi.NewRouter()
	r.Use(requestID, accessLog(log), recoverer(log))
	r.NotFound(notFound)
	r.MethodNotAllowed(methodNotAllowed)

	r.Get("/healthz", s.healthz)
	r.Get("/readyz", s.readyz)
	r.Get("/ca.pem", s.caPEM) // public: needed before anyone can trust the gateway (doc 11 §2.5)

	r.Route(apiPrefix, func(r chi.Router) {
		// Authenticated by the cluster's agent token in the query, not by a user (doc 10 §8).
		r.Get("/clusters/{id}/install.yaml", s.installManifest)

		// Public auth routes; login and token creation are rate limited
		// inside auth.Service (doc 10 §8).
		r.Get("/auth/providers", s.listProviders)
		r.Post("/auth/login", s.login)
		r.Post("/auth/token", s.createTokenWithPassword)

		// User API: session cookie or bearer token, then CSRF, then the forced
		// password change gate (doc 10 §4.3, §6, §8).
		r.Group(func(r chi.Router) {
			r.Use(s.authenticate, s.csrf, s.passwordChangeGate)

			r.Get(routeAuthMe, s.me)
			r.With(requireSession).Post(routeAuthLogout, s.logout)
			r.With(requireSession, requireLocalUser).Post(routeAuthPassword, s.changePassword)

			r.Get("/tokens", s.listOwnTokens)
			r.Post("/tokens", s.createOwnToken)
			r.With(s.tokenOwnerOrAdmin).Delete("/tokens/{id}", s.revokeToken)

			r.Group(func(r chi.Router) {
				r.Use(requireRole(api.RoleAdmin))
				r.Get("/admin/tokens", s.listAllTokens)
				r.Get("/users", s.listUsers)
				r.Post("/users", s.createUser)
				r.Patch("/users/{id}", s.updateUser)
				r.Post("/users/{id}/reset-password", s.resetPassword)
				r.Delete("/users/{id}", s.deleteUser)
			})

			// Doc 09 routes, open to every signed-in user until AUTH-05
			// gives them roles.
			r.Get("/clusters", s.listClusters)
			r.Post("/clusters", s.createCluster)
			r.Get("/clusters/{id}", s.getCluster)
			r.Delete("/clusters/{id}", s.deleteCluster)
			r.Get("/events", s.listEvents)
			r.Get("/system/ca", s.systemCAInfo)
		})
	})

	// Everything else, API or not, is a JSON 404: the gateway serves the
	// portal on the same origin (spec 11 §2.2), so the hub has no SPA fallback.
	s.handler = r
	return s
}

// Handler returns the hub's HTTP handler.
func (s *Server) Handler() http.Handler { return s.handler }

// Serve serves HTTP on ln until ctx is cancelled, then shuts down gracefully,
// giving open requests up to 10 s to finish.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case err := <-errc:
		return err // listener failed before shutdown
	case <-ctx.Done():
	}

	s.log.Info("shutting down", slog.Duration("grace", shutdownTimeout))
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)
	if errors.Is(err, context.DeadlineExceeded) {
		s.log.Warn("requests still open after the grace period; closing them")
		err = srv.Close()
	}
	if serveErr := <-errc; serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return err
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		s.log.ErrorContext(r.Context(), "readiness check failed", slog.Any("error", err))
		writeError(w, http.StatusServiceUnavailable, codeUnavailable, "database is not reachable")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}
