// Package server is the hub's HTTP API (spec 09 §7).
package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/tunnel"
	"github.com/jxdn/gpucloud-api/version"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/config"
	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/litellm"
	"github.com/jxdn/gpucloud-hub/internal/podexec"
	"github.com/jxdn/gpucloud-hub/internal/shell"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Timeouts (spec 09 §7.1). There is deliberately no WriteTimeout: it would cut
// off long-polls, watches, SSE token streams, terminals and logs -f.
const (
	readHeaderTimeout  = 10 * time.Second
	idleTimeout        = 120 * time.Second
	shutdownTimeout    = 10 * time.Second
	readyTimeout       = 2 * time.Second
	tunnelCloseTimeout = 5 * time.Second
)

// Server holds the hub's HTTP handlers and their dependencies.
type Server struct {
	cfg          config.Config
	log          *slog.Logger
	store        *store.Store
	auth         *auth.Service
	tunnels      *tunnel.Registry  // one session per connected cluster
	catalog      desired.Catalog   // inference runtimes (spec 09 §8.1)
	notifier     *desired.Notifier // wakes desired-state long-polls (spec 09 §9.2)
	publicOrigin string            // origin of HUB_PUBLIC_URL, for the CSRF check
	handler      http.Handler

	// longPollTimeout is how long GET /agent/v1/desired waits for a change
	// before answering 204 (spec 09 §9.2). Tests shorten it.
	longPollTimeout time.Duration
	stopping        chan struct{} // closed when shutdown starts: long-polls answer 204
	stopOnce        sync.Once

	shells   *shell.Manager   // web terminal sessions (spec 09 §10); tests replace it
	podExecs *podexec.Manager // pod terminal sessions (spec 13 §5.5)

	// The LiteLLM metering add-on (spec 12); all nil when it is off.
	meter          *litellm.Addon
	meterTransport http.RoundTripper // to LiteLLM; tests replace it
	upstream       http.Handler      // the internal upstream listener (upstream.go)
	background     sync.WaitGroup    // best-effort LiteLLM work started by requests

	// External endpoints (spec 12 §8): their health checks, and the
	// resolver of the SSRF guard (tests replace both).
	extHealth *externalHealth
	lookupIP  lookupIPFunc

	// Browser links (spec 13 §10.2); both nil when HUB_PODS_PUBLIC_URL is unset.
	links       *podLinks
	podsHandler http.Handler // the pods listener's router

	// apiVersion is the gpucloud-api version the hub was built with
	// (version.APIVersion; "" when unknown), compared with each agent's for
	// the version skew warning (doc 11 §5). Tests set it.
	apiVersion string
}

// New builds the router. Routes are registered in the order of spec 09 §7.1;
// later tasks add the proxy and shell routes. tunnels holds the agents'
// sessions and notifier wakes their long-polls; the hub creates both once and
// injects them. The store must send its change notifications to the same
// notifier (store.WithChangeNotifier(notifier.Notify)). meter is the
// LiteLLM add-on, nil when HUB_LITELLM_URL is unset; the store's change
// notifier should Kick it too.
func New(cfg config.Config, log *slog.Logger, st *store.Store, authSvc *auth.Service,
	tunnels *tunnel.Registry, catalog desired.Catalog, notifier *desired.Notifier, meter *litellm.Addon) *Server {
	s := &Server{
		cfg: cfg, log: log, store: st, auth: authSvc, tunnels: tunnels,
		catalog: catalog, notifier: notifier, meter: meter,
		publicOrigin:    normaliseOrigin(cfg.PublicURL),
		longPollTimeout: defaultLongPollTimeout,
		stopping:        make(chan struct{}),
		apiVersion:      version.APIVersion(),
	}
	s.extHealth = newExternalHealth(api.BlockedUpstreamIP)
	s.lookupIP = defaultLookupIP
	s.shells = s.newShellManager()
	s.podExecs = s.newPodExecManager()
	if cfg.PodsPublicURL != "" {
		s.links = newPodLinks(cfg.PodsPublicURL)
		s.podsHandler = s.newPodsHandler()
	}
	if meter != nil {
		s.meterTransport = newLiteLLMTransport()
		s.upstream = s.newUpstreamHandler(log)
	}

	r := chi.NewRouter()
	r.Use(requestID, accessLog(log), recoverer(log))
	r.NotFound(notFound)
	r.MethodNotAllowed(methodNotAllowed)

	r.Get("/healthz", s.healthz)
	r.Get("/readyz", s.readyz)
	r.Get("/ca.pem", s.caPEM) // public: needed before anyone can trust the gateway (doc 11 §2.5)

	r.Route(apiPrefix, func(r chi.Router) {
		// Anonymous callers get 401 for unknown paths and methods here, so
		// the user API can't be enumerated without credentials (doc 10 §8).
		r.NotFound(s.apiNotFound)
		r.MethodNotAllowed(s.apiMethodNotAllowed)

		// Authenticated by the cluster's agent token in the query, not by a user (doc 10 §8).
		r.Get("/clusters/{id}/install.yaml", s.installManifest)

		// Public auth routes; login and token creation are rate limited
		// inside auth.Service, and browsers must send our Origin (doc 10 §6, §8).
		r.Get(routeAuthProviders, s.listProviders)
		r.With(s.loginCSRF).Post(routeAuthLogin, s.login)
		r.With(s.loginCSRF).Post(routeAuthToken, s.createTokenWithPassword)

		// User API: session cookie or bearer token, then CSRF, then the forced
		// password change gate (doc 10 §4.3, §6, §8), then the route's action
		// (doc 10 §2, auth.Can). Every route below names its action; handlers
		// never check roles.
		r.Group(func(r chi.Router) {
			r.Use(s.authenticate, s.csrf, s.passwordChangeGate)

			// self: every signed-in user, user role included.
			r.Group(func(r chi.Router) {
				r.Use(requireAction(auth.ActionSelf))

				r.Get(routeAuthMe, s.me)
				r.With(requireSession).Post(routeAuthLogout, s.logout)
				r.With(requireSession, requireLocalUser).Post(routeAuthPassword, s.changePassword)

				r.Get("/tokens", s.listOwnTokens)
				r.Post("/tokens", s.createOwnToken)
				r.With(s.tokenOwnerOrAdmin).Delete("/tokens/{id}", s.revokeToken)

				r.Get("/system/ca", s.systemCAInfo)
				r.Get("/system/status", s.systemStatus)
				// Token usage: everyone but admins sees only their own (spec 12 §4).
				r.With(s.usageScope).Get("/usage", s.listUsage)
				r.With(s.usageScope).Get("/usage/export.csv", s.exportUsage)

				// GPU pods: what can be created (spec 13 §5.5); viewers too.
				r.Get("/pods/offers", s.listPodOffers)
				r.With(s.podImagePolicy).Get("/pods/templates", s.listPodTemplates)
			})

			// GPU pods: user, operator and admin, each their own; admins any
			// (spec 13 §1.1, D2, D7). /pods/{id} answers 404 to anyone else.
			r.Group(func(r chi.Router) {
				r.Use(requireAction(auth.ActionPods))

				r.With(s.podImagePolicy).Post("/pods", s.createPod)
				r.With(s.podListScope).Get("/pods", s.listPods) // ?all=true: admins only
				r.Group(func(r chi.Router) {
					r.Use(s.podOwnerOrAdmin)
					r.Get("/pods/{id}", s.getPod)
					r.Delete("/pods/{id}", s.deletePod)
					r.Post("/pods/{id}/stop", s.stopPod)
					r.Post("/pods/{id}/start", s.startPod)
					r.Post("/pods/{id}/restart", s.restartPod)
					// Streams (spec 13 §5.5): the csrf middleware above checks
					// the Origin of a cookie upgrade; pod.admin_access for D7.
					r.Get("/pods/{id}/logs", s.podLogs)
					r.Get("/pods/{id}/exec", s.podExec)
					r.Get("/pods/{id}/portforward", s.podPortForward)
					r.Post("/pods/{id}/portforward", s.podPortForward)
					r.Get("/pods/{id}/events", s.podEvents)
					// Browser links (spec 13 §10.2): the owner only, admins included.
					r.With(s.podLinkOwnerOnly).Post("/pods/{id}/links", s.createPodLink)
				})

				// Billing (spec 13 §10.1): their own; admins everyone's or ?user=.
				r.With(s.billingScope).Get("/billing/usage", s.listBillingUsage)
				r.With(s.billingScope).Get("/billing/usage/export.csv", s.exportBillingUsage)
				r.With(s.billingScope).Get("/billing/statements", s.getStatement)
			})

			// Prices: everyone sees those in effect and announced (offers show
			// them); admins also the history.
			r.Method(http.MethodGet, "/billing/prices",
				byAction(auth.ActionAdmin, http.HandlerFunc(s.listPricesAdmin), auth.ActionSelf, http.HandlerFunc(s.listPrices)))

			// Endpoints in full to those who may see the infrastructure; to
			// users, who may only call them, the summary (doc 10 §2).
			r.Method(http.MethodGet, "/inference",
				byAction(auth.ActionView, http.HandlerFunc(s.listInference), auth.ActionCallInference, http.HandlerFunc(s.listInferenceSummary)))
			r.Method(http.MethodGet, "/inference/{id}",
				byAction(auth.ActionView, http.HandlerFunc(s.getInference), auth.ActionCallInference, http.HandlerFunc(s.getInferenceSummary)))

			// External endpoints (spec 12 §8): admins in full, everyone who
			// may call inference the summary; admins add and delete them.
			r.Method(http.MethodGet, "/external-endpoints",
				byAction(auth.ActionAdmin, http.HandlerFunc(s.listExternal), auth.ActionCallInference, http.HandlerFunc(s.listExternalSummary)))
			r.Method(http.MethodGet, "/external-endpoints/{id}",
				byAction(auth.ActionAdmin, http.HandlerFunc(s.getExternal), auth.ActionCallInference, http.HandlerFunc(s.getExternalSummary)))

			// view: clusters, endpoints, events, runtimes. Not users.
			r.Group(func(r chi.Router) {
				r.Use(requireAction(auth.ActionView))

				r.Get("/clusters", s.listClusters)
				r.Get("/clusters/{id}", s.getCluster)
				r.Get("/events", s.listEvents) // below admin: cluster and endpoint events only, no IPs (doc 10 §14)
				r.Get("/runtimes", s.listRuntimes)
			})

			// cluster view (CV-1): operator and admin, read as the caller.
			r.Group(func(r chi.Router) {
				r.Use(requireAction(auth.ActionClusterView))

				r.Get("/clusters/{id}/resources", s.clusterResources)
				r.Get("/clusters/{id}/workloads", s.clusterWorkloads)
			})

			// deploy: operator and admin.
			r.Group(func(r chi.Router) {
				r.Use(requireAction(auth.ActionDeploy))

				r.Post("/inference", s.createInference)
				r.Delete("/inference/{id}", s.deleteInference)
			})

			// admin
			r.Group(func(r chi.Router) {
				r.Use(requireAction(auth.ActionAdmin))

				r.Post("/clusters", s.createCluster)
				r.Delete("/clusters/{id}", s.deleteCluster)
				r.Get("/clusters/{id}/pod-settings", s.getPodSettings)
				r.Put("/clusters/{id}/pod-settings", s.putPodSettings)
				r.Post("/billing/prices", s.setPrice)
				r.Post("/external-endpoints", s.createExternal)
				r.Delete("/external-endpoints/{id}", s.deleteExternal)

				r.Get("/admin/tokens", s.listAllTokens)
				r.Get("/users", s.listUsers)
				r.Post("/users", s.createUser)
				r.Patch("/users/{id}", s.updateUser)
				r.Post("/users/{id}/reset-password", s.resetPassword)
				r.Delete("/users/{id}", s.deleteUser)

				// AUTH-09: GET /auth/providers/status: admin.
				// Web shell (WebSocket): the csrf middleware above checks the
				// Origin of a cookie-authenticated upgrade (doc 10 §6, §9.4).
				r.Get("/clusters/{id}/shell", s.webShell)
			})
		})
	})

	// Agent API: the cluster's agent token and X-Hub-Cluster-ID, never a user
	// (spec 09 §7.1, doc 10 §8). agentAuth also guards unknown paths here.
	r.Route(agentPrefix, func(r chi.Router) {
		r.Use(s.agentAuth)
		r.Get("/tunnel", s.agentTunnel)   // WebSocket
		r.Get("/desired", s.agentDesired) // long-poll
		r.Post("/status", s.agentStatus)
	})

	// Kube proxy: a bearer API token only (no cookie, so no CSRF), the
	// forced password change gate, a role with kubectl (not user: 403
	// no_kube_access); Kubernetes RBAC then limits the caller through
	// impersonation (doc 10 §2, §8, §9).
	r.Route(k8sPrefix+"/{clusterId}", func(r chi.Router) {
		r.Use(s.k8sAuthenticate, s.passwordChangeGate, requireKubectl)
		for _, m := range k8sMethods {
			r.Method(m, "/*", http.HandlerFunc(s.k8sProxy))
		}
	})

	// Inference proxy: a bearer API token or the session cookie (the portal's
	// "Try it", so CSRF applies to unsafe methods), any role, the forced
	// password change gate (spec 09 §7.4, doc 10 §6, §8).
	r.Route(epPrefix+"{endpointId}", func(r chi.Router) {
		r.Use(s.epAuthenticate, s.csrf, s.passwordChangeGate, requireAction(auth.ActionCallInference))
		for _, m := range epMethods {
			r.Method(m, "/*", http.HandlerFunc(s.inferenceProxy))
		}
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
	// Request contexts outlive ctx so open requests can finish; long-polls
	// would then wait out the grace period, so end them as Shutdown starts.
	srv.RegisterOnShutdown(s.stopLongPolls)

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
	// Tunnels are hijacked connections, which Shutdown neither tracks nor
	// closes: end them here so agents reconnect to the next hub.
	s.closeTunnels(tunnelCloseTimeout)
	s.shells.Shutdown(shellCloseTimeout) // hijacked too: kill the shells, delete their tokens
	s.podExecs.Shutdown(podExecCloseTimeout)
	err := srv.Shutdown(shutdownCtx)
	s.background.Wait()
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
