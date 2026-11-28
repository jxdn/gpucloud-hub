package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/shell"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

const (
	shellRetryAfter    = 30 * time.Second // Retry-After on 429: shells last minutes
	shellCleanupTime   = 5 * time.Second  // token deletion and shell.closed after a session
	shellCloseTimeout  = 10 * time.Second // hub shutdown: wait for shells to clean up
	codeUpgradeMissing = "upgrade_required"
)

// newShellManager builds the web-shell manager from the configuration.
func (s *Server) newShellManager() *shell.Manager {
	return shell.NewManager(shell.Config{
		BinDir:      s.cfg.ShellBinDir,
		MaxSessions: s.cfg.ShellMaxSessions,
		IdleTimeout: s.cfg.ShellIdleTimeout,
		Log:         s.log,
	})
}

// webShell handles GET (WebSocket) /api/v1/clusters/{id}/shell (spec 09 §10,
// doc 10 §9.4). The route middleware has already required the admin role,
// checked the Origin of a cookie-authenticated upgrade and applied the forced
// password change gate.
//
// Before upgrading: 404 for an unknown cluster, 503 cluster_not_connected
// without a tunnel, 426 for a plain GET, 429 at HUB_SHELL_MAX_SESSIONS. Then
// it creates the session's ephemeral token, runs the shell until it ends,
// deletes the token and records shell.opened and shell.closed. The handler
// blocks for the whole session (spec 09 §14).
func (s *Server) webShell(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	p := auth.PrincipalFrom(r.Context())

	c, err := s.store.GetCluster(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("cluster %q not found", id))
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if _, ok := s.tunnels.Get(id); !ok {
		writeError(w, http.StatusServiceUnavailable, api.CodeClusterNotConnected,
			fmt.Sprintf("cluster %q is not connected: its agent has no tunnel to the hub", id))
		return
	}
	if !isWebSocketUpgrade(r) {
		w.Header().Set("Upgrade", "websocket")
		writeError(w, http.StatusUpgradeRequired, codeUpgradeMissing, "the web shell is a WebSocket: connect with ws:// or wss://")
		return
	}

	ctx, release, ok := s.shells.Acquire(r.Context())
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(shellRetryAfter/time.Second)))
		writeError(w, http.StatusTooManyRequests, api.CodeRateLimited,
			fmt.Sprintf("too many web shells are open (the limit is %d); close one and try again", s.shells.MaxSessions()))
		return
	}
	defer release() // last: hub shutdown waits for the cleanup below

	tok, secret, err := s.auth.CreateShellToken(ctx, p.UserID, auth.ShellTokenTTL)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	log := s.log.With(slog.String("cluster_id", id), slog.String("request_id", RequestID(r.Context())))
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shellCleanupTime)
		defer cancel()
		if err := s.auth.DeleteShellToken(cctx, tok.ID); err != nil {
			log.Error("web shell: deleting the session token failed; it expires on its own", slog.Any("error", err))
		}
	}()

	// websocket.Accept checks the Origin again, against the public origin
	// (behind the gateway, Host is not the public host). csrf has already
	// refused a cross-site upgrade carrying the session cookie.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: s.originPatterns()})
	if err != nil {
		log.Warn("web shell: upgrade failed", slog.Any("error", err)) // Accept already answered
		return
	}

	ip, actor := s.clientIP(r), p.Actor()
	if _, err := s.store.AddEvent(ctx, api.Event{
		ClusterID: id, Type: store.EventShellOpened, Actor: actor, IP: ip,
		Message: "web shell opened by " + actor,
	}); err != nil {
		// Fail closed, like the kube proxy's audit: no shell that isn't recorded.
		log.Error("web shell: recording shell.opened failed", slog.Any("error", err))
		_ = conn.Close(websocket.StatusInternalError, "could not record the session")
		return
	}
	log.Info("web shell opened", slog.String("actor", actor))
	start := time.Now()

	reason := s.shells.Run(ctx, conn, shell.Params{
		ClusterID:   id,
		ClusterName: c.Name,
		ServerURL:   s.cfg.InternalURL + k8sPrefix + "/" + id,
		CAData:      s.shellCAData(),
		Token:       secret,
		Lifetime:    auth.ShellTokenTTL,
	})

	took := time.Since(start).Round(time.Second)
	log.Info("web shell closed", slog.String("actor", actor), slog.String("reason", string(reason)), slog.Duration("duration", took))
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shellCleanupTime)
	defer cancel()
	if _, err := s.store.AddEvent(cctx, api.Event{
		ClusterID: id, Type: store.EventShellClosed, Actor: actor, IP: ip,
		Message: fmt.Sprintf("web shell closed after %s: %s", took, reason),
	}); err != nil {
		log.Error("web shell: recording shell.closed failed", slog.Any("error", err))
	}
}

// shellCAData is the CA the shell's kubectl trusts for HUB_INTERNAL_URL,
// which config requires to be https (doc 11 §2.5): HUB_AGENT_CA_FILE, or none
// when the gateway's certificate is publicly trusted. Only Go tests, with
// HUB_ALLOW_INSECURE_HTTP, run an http:// URL, which needs no CA.
func (s *Server) shellCAData() []byte {
	if strings.HasPrefix(s.cfg.InternalURL, "https://") {
		return s.cfg.AgentCAPEM
	}
	return nil
}

// originPatterns is the public origin as a websocket.AcceptOptions pattern
// (scheme://host[:port]), with path.Match metacharacters escaped.
func (s *Server) originPatterns() []string {
	if s.publicOrigin == "" {
		return nil
	}
	esc := strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `]`, `\]`)
	return []string{esc.Replace(s.publicOrigin)}
}
