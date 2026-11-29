package server

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Route patterns under apiPrefix that middleware needs to know: the public
// auth routes and the ones a user who must change their password may still
// call (doc 10 §4.3).
const (
	apiPrefix          = "/api/v1"
	routeAuthProviders = "/auth/providers"
	routeAuthLogin     = "/auth/login"
	routeAuthToken     = "/auth/token"
	routeAuthMe        = "/auth/me"
	routeAuthPassword  = "/auth/password"
	routeAuthLogout    = "/auth/logout"
)

// passwordChangeAllowed is keyed by method and full route pattern.
var passwordChangeAllowed = map[string]bool{
	http.MethodGet + " " + apiPrefix + routeAuthMe:        true,
	http.MethodPost + " " + apiPrefix + routeAuthPassword: true,
	http.MethodPost + " " + apiPrefix + routeAuthLogout:   true,
}

// authenticate resolves the session cookie or bearer token to an
// auth.Principal in the request context, or answers 401 unauthenticated
// (doc 10 §8). A stale session cookie is cleared.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := s.auth.AuthenticateRequest(r)
		if errors.Is(err, auth.ErrUnauthenticated) {
			// Clear the cookie only when it was the credential that failed. Any
			// Authorization header, even an empty one, means the header was
			// judged instead, so a valid cookie must survive it.
			if _, cerr := r.Cookie(auth.SessionCookieName); cerr == nil && len(r.Header.Values("Authorization")) == 0 {
				http.SetCookie(w, auth.ClearSessionCookie())
			}
			writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated,
				"authentication required: sign in, or send an API token as Authorization: Bearer hub_pat_...")
			return
		}
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
	})
}

// csrf protects cookie-authenticated requests (doc 10 §6): unsafe methods and
// WebSocket upgrades need an Origin equal to HUB_PUBLIC_URL's origin, or, with
// no Origin header, Sec-Fetch-Site: same-origin. Bearer-token requests are
// exempt: browsers never attach them on their own. Runs after authenticate.
func (s *Server) csrf(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		if p == nil || p.AuthMethod != auth.MethodSession || (safeMethod(r.Method) && !isWebSocketUpgrade(r)) {
			next.ServeHTTP(w, r)
			return
		}
		if !s.sameOrigin(r) {
			writeError(w, http.StatusForbidden, api.CodeCSRF,
				"cross-site request refused: the Origin header must match the hub's public URL")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// loginCSRF protects the public credential routes (POST /auth/login and
// /auth/token) from cross-site forms, e.g. a page logging the victim's browser
// into the attacker's account. A browser request must pass the same Origin
// rule as cookie requests (csrf). A request with neither Origin nor
// Sec-Fetch-Site is not from a browser (hubctl, curl) and carries no ambient
// cookies, so it is allowed.
func (s *Server) loginCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fromBrowser := r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != ""
		if fromBrowser && !s.sameOrigin(r) {
			writeError(w, http.StatusForbidden, api.CodeCSRF,
				"cross-site request refused: the Origin header must match the hub's public URL")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// apiNotFound answers unknown paths under /api/v1: 401 for anonymous callers
// (so the API can't be enumerated without credentials), 404 otherwise.
func (s *Server) apiNotFound(w http.ResponseWriter, r *http.Request) {
	s.authenticate(http.HandlerFunc(notFound)).ServeHTTP(w, r)
}

// apiMethodNotAllowed answers a known path with an unsupported method: 405
// for the public routes, otherwise like apiNotFound (401 for anonymous callers).
func (s *Server) apiMethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	if isPublicAPIPath(chi.RouteContext(r.Context()).RoutePath) {
		methodNotAllowed(w, r)
		return
	}
	s.authenticate(http.HandlerFunc(methodNotAllowed)).ServeHTTP(w, r)
}

// isPublicAPIPath reports whether p, a path relative to apiPrefix as chi
// routes it, is one of the routes that need no user credentials.
func isPublicAPIPath(p string) bool {
	switch p {
	case routeAuthProviders, routeAuthLogin, routeAuthToken:
		return true
	}
	parts := strings.Split(p, "/") // "", "clusters", "{id}", "install.yaml"
	return len(parts) == 4 && parts[1] == "clusters" && parts[2] != "" && parts[3] == "install.yaml"
}

// passwordChangeGate lets a user flagged must_change_password reach only
// GET /auth/me, POST /auth/password and POST /auth/logout (doc 10 §4.3).
// It applies to tokens as well as sessions: a token can't be used to dodge
// the forced change. Runs after authenticate, inside the router.
//
// It matches the chi route pattern of the handler that will run, not the
// request path: chi routes on the escaped path (RawPath) when there is one,
// so a path-based allowlist could approve one URL while another handler runs.
// Without a route pattern (not inside the router) it refuses.
func (s *Server) passwordChangeGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		if p != nil && p.MustChangePassword && !passwordChangeAllowed[r.Method+" "+chi.RouteContext(r.Context()).RoutePattern()] {
			writeError(w, http.StatusForbidden, api.CodePasswordChangeRequired,
				"you must change your password before doing anything else")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireAction allows the route only for principals whose role may do a
// (doc 10 §2, auth.Can). This, not the handlers, is where authorization
// happens.
func requireAction(a auth.Action) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return byAction(a, next, "", nil)
	}
}

// byAction serves full to principals whose role may do a, and limited to
// those who may only do b (a reduced view of the same resource); everyone
// else gets 403. With limited nil, only full is served.
func byAction(a auth.Action, full http.Handler, b auth.Action, limited http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		switch {
		case p == nil:
			writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "authentication required")
		case auth.Can(p.Role, a):
			full.ServeHTTP(w, r)
		case limited != nil && auth.Can(p.Role, b):
			limited.ServeHTTP(w, r)
		default:
			writeError(w, http.StatusForbidden, api.CodeForbidden, fmt.Sprintf("your role (%s) may not %s", p.Role, a))
		}
	})
}

// requireKubectl allows /k8s/* only for roles with kubectl access (doc 10
// §2): a user gets 403 no_kube_access before anything reaches the cluster.
// Runs after k8sAuthenticate.
func requireKubectl(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		if p == nil || !auth.Can(p.Role, auth.ActionKubectl) || api.KubeGroupForRole(p.Role) == "" {
			writeError(w, http.StatusForbidden, api.CodeNoKubeAccess, "your role has no kubectl access")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireSession allows the route only for session (browser) principals:
// logout and password change (doc 10 §11). Runs after authenticate.
func requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		if p == nil {
			writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "authentication required")
			return
		}
		if p.AuthMethod != auth.MethodSession {
			writeError(w, http.StatusForbidden, api.CodeForbidden,
				"this needs a browser session, not an API token (to revoke a token, DELETE /api/v1/tokens/{id})")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireLocalUser allows the route only for users of the local provider,
// whose passwords the hub holds (doc 10 §11). Runs after authenticate.
func requireLocalUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		if p == nil {
			writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "authentication required")
			return
		}
		if p.ProviderID != api.ProviderLocal {
			writeError(w, http.StatusForbidden, api.CodeForbidden,
				"your password is managed by your directory, not by this hub")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// tokenOwnerOrAdmin allows DELETE /tokens/{id} for the token's owner and for
// admins (doc 10 §7). Anyone else gets the same 404 as for a missing token,
// so token IDs can't be probed. Runs after authenticate.
func (s *Server) tokenOwnerOrAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		if p == nil {
			writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, "authentication required")
			return
		}
		id := chi.URLParam(r, "id")
		tok, err := s.store.GetAPIToken(r.Context(), id)
		switch {
		case errors.Is(err, store.ErrNotFound), err == nil && tok.UserID != p.UserID && !auth.Can(p.Role, auth.ActionAdmin):
			writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("token %q not found", id))
		case err != nil:
			s.internalError(w, r, err)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// writeAuthError answers an auth.Service error with the status and code from
// doc 10 §3.2, §4.4 and §8, plus the validation errors auth.Service returns
// (password policy, token lifetime). Other errors are internal.
func (s *Server) writeAuthError(w http.ResponseWriter, r *http.Request, err error) {
	var rl *auth.RateLimitError
	var verr *api.ValidationError
	switch {
	case errors.As(err, &verr):
		writeError(w, http.StatusBadRequest, api.CodeValidation, verr.Error())
	case errors.Is(err, auth.ErrNotLocalUser):
		writeError(w, http.StatusConflict, api.CodeConflict, auth.ErrNotLocalUser.Error())
	case errors.As(err, &rl):
		secs := int((rl.RetryAfter + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
		writeError(w, http.StatusTooManyRequests, api.CodeRateLimited, rl.Error())
	case errors.Is(err, auth.ErrInvalidCredentials):
		writeError(w, http.StatusUnauthorized, api.CodeInvalidCredentials, auth.ErrInvalidCredentials.Error())
	case errors.Is(err, auth.ErrUnauthenticated):
		writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, auth.ErrUnauthenticated.Error())
	case errors.Is(err, auth.ErrAccountDisabled):
		writeError(w, http.StatusForbidden, api.CodeAccountDisabled, "your account is disabled; ask an administrator")
	case errors.Is(err, auth.ErrNoAccess):
		writeError(w, http.StatusForbidden, api.CodeNoAccess, auth.ErrNoAccess.Error())
	case errors.Is(err, auth.ErrTokenLimit):
		writeError(w, http.StatusConflict, api.CodeConflict, auth.ErrTokenLimit.Error())
	case errors.Is(err, auth.ErrLastAdmin):
		writeError(w, http.StatusConflict, api.CodeLastAdmin, auth.ErrLastAdmin.Error())
	case errors.Is(err, auth.ErrProviderDown):
		writeError(w, http.StatusServiceUnavailable, api.CodeProviderUnavailable, "the identity provider is unavailable; try again later")
	default:
		s.internalError(w, r, err)
	}
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// isWebSocketUpgrade reports whether any Upgrade header token is "websocket",
// matching how WebSocket servers parse the header (a comma list, possibly repeated).
func isWebSocketUpgrade(r *http.Request) bool {
	for _, v := range r.Header.Values("Upgrade") {
		for tok := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "websocket") {
				return true
			}
		}
	}
	return false
}

// sameOrigin implements the check in csrf.
func (s *Server) sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		return normaliseOrigin(o) == s.publicOrigin && s.publicOrigin != ""
	}
	return r.Header.Get("Sec-Fetch-Site") == "same-origin"
}

// normaliseOrigin returns scheme://host[:port] in lowercase, without a default
// port, or "" if s is not an http(s) origin (e.g. "null").
func normaliseOrigin(s string) string {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return u.Scheme + "://" + host
}

// clientIP is the address of the client that sent the request: the TCP peer,
// or, when the peer is a trusted proxy (HUB_TRUSTED_PROXIES, i.e. the
// gateway), the right-most X-Forwarded-For entry that is not a trusted proxy.
// Used for events and login rate limits.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	peer = peer.Unmap()
	if !s.trusted(peer) {
		return peer.String()
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	client := peer
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break // garbage: stop at the last address we could trust
		}
		client = a.Unmap()
		if !s.trusted(client) {
			break
		}
	}
	return client.String()
}

func (s *Server) trusted(a netip.Addr) bool {
	for _, p := range s.cfg.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
