package server

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/proxy"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Browser links to pods (spec 13 §10.2). The main origin issues one-time
// tickets (POST /api/v1/pods/{id}/links, owner only); the pods listener, a
// separate origin (HUB_PODS_PUBLIC_URL, :8444), trades a ticket for a
// signed per-pod, per-port cookie and proxies /p/<podId>/<port>/... through
// the cluster tunnel to the agent's /svc/hub-u-<owner>/<podId>/<port>/....
// The pods listener serves nothing else and never accepts hub sessions or
// tokens; the main origin never serves /p/.

const (
	podLinkPrefix     = "/p/"
	podLinkAuthPath   = "/_hub/auth"
	podLinkCookieTTL  = 12 * time.Hour
	podLinkCookiePfx  = "hubpod_"
	podLinkKeyLabel   = "hub-pod-links"
	podLinkSecretName = "pod-links"
	jupyterPort       = 8888
)

// podLinks holds the outstanding tickets and the cookie key. A field of the
// Server, created only when links are on.
type podLinks struct {
	publicURL string // HUB_PODS_PUBLIC_URL
	host      string // its host[:port], for X-Forwarded-Host

	mu      sync.Mutex
	tickets map[[sha256.Size]byte]podTicket // by SHA-256 of the ticket
	key     []byte                          // HMAC key, loaded on first use
}

type podTicket struct {
	userID, podID string
	port          int
	exp           time.Time
}

func newPodLinks(publicURL string) *podLinks {
	u, _ := url.Parse(publicURL) // checked by config
	return &podLinks{publicURL: publicURL, host: u.Host, tickets: map[[sha256.Size]byte]podTicket{}}
}

// cookieKey derives the cookie HMAC key from the hub secret with HKDF.
func (s *Server) podLinkKey(ctx context.Context) ([]byte, error) {
	l := s.links
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.key != nil {
		return l.key, nil
	}
	secret, err := s.store.Secret(ctx, podLinkSecretName)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, secret, nil, podLinkKeyLabel, 32)
	if err != nil {
		return nil, err
	}
	l.key = key
	return key, nil
}

// issue stores a new ticket and returns it. Expired tickets are swept.
func (l *podLinks) issue(t podTicket, now time.Time) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (Go 1.24+)
	tok := base64.RawURLEncoding.EncodeToString(b)
	l.mu.Lock()
	defer l.mu.Unlock()
	for h, old := range l.tickets {
		if !now.Before(old.exp) {
			delete(l.tickets, h)
		}
	}
	l.tickets[sha256.Sum256([]byte(tok))] = t
	return tok
}

// consume removes the ticket and returns it if it is for podID and port and
// unexpired. A ticket is used at most once, even when it doesn't match.
func (l *podLinks) consume(tok, podID string, port int, now time.Time) (podTicket, bool) {
	h := sha256.Sum256([]byte(tok))
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.tickets[h]
	if !ok {
		return podTicket{}, false
	}
	delete(l.tickets, h)
	return t, t.podID == podID && t.port == port && now.Before(t.exp)
}

func podLinkCookieName(podID string, port int) string {
	return podLinkCookiePfx + podID + "_" + strconv.Itoa(port)
}

// signCookie is base64url("userId|podId|port|expUnix") + "." + base64url(HMAC).
func signCookie(key []byte, userID, podID string, port int, exp time.Time) string {
	payload := userID + "|" + podID + "|" + strconv.Itoa(port) + "|" + strconv.FormatInt(exp.Unix(), 10)
	m := hmac.New(sha256.New, key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// verifyCookie returns the cookie's user if it is genuine, unexpired and
// for podID and port.
func verifyCookie(key []byte, value, podID string, port int, now time.Time) (string, bool) {
	p64, s64, ok := strings.Cut(value, ".")
	if !ok {
		return "", false
	}
	payload, err1 := base64.RawURLEncoding.DecodeString(p64)
	sig, err2 := base64.RawURLEncoding.DecodeString(s64)
	if err1 != nil || err2 != nil {
		return "", false
	}
	m := hmac.New(sha256.New, key)
	m.Write(payload)
	if !hmac.Equal(sig, m.Sum(nil)) {
		return "", false
	}
	parts := strings.Split(string(payload), "|")
	if len(parts) != 4 || parts[1] != podID || parts[2] != strconv.Itoa(port) {
		return "", false
	}
	exp, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil || !now.Before(time.Unix(exp, 0)) {
		return "", false
	}
	return parts[0], true
}

// podLinkOwnerOnly lets only the pod's owner through: an admin who isn't
// the owner gets 403 (spec 13 §10.2 item 3: all pods share the pods origin,
// so one browser must only hold one user's pod cookies). Runs after
// podOwnerOrAdmin, which answers 404 to everyone else.
func (s *Server) podLinkOwnerOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if podFrom(r.Context()).pod.OwnerID != auth.PrincipalFrom(r.Context()).UserID {
			writeError(w, http.StatusForbidden, api.CodeForbidden, "browser links are owner-only; use port-forward")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// createPodLink handles POST /api/v1/pods/{id}/links {port}: a one-time
// ticket URL on the pods origin, valid for api.PodLinkTicketTTL.
func (s *Server) createPodLink(w http.ResponseWriter, r *http.Request) {
	if s.links == nil {
		writeError(w, http.StatusNotFound, api.CodeLinksDisabled,
			"browser links are not enabled on this hub (HUB_PODS_PUBLIC_URL); use hubctl port-forward")
		return
	}
	var req api.CreatePodLinkRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	pod := podFrom(r.Context()).pod
	if _, ok := declaredPort(pod.Ports, req.Port); !ok {
		writeError(w, http.StatusBadRequest, api.CodeValidation, fmt.Sprintf("port: %d is not declared by pod %q", req.Port, pod.Name))
		return
	}
	if pod.Phase != api.PodRunning {
		writeError(w, http.StatusConflict, api.CodePodNotRunning, fmt.Sprintf("pod %q is %s, not Running", pod.Name, pod.Phase))
		return
	}
	p := auth.PrincipalFrom(r.Context())
	now := time.Now()
	exp := now.Add(api.PodLinkTicketTTL)
	tok := s.links.issue(podTicket{userID: p.UserID, podID: pod.ID, port: req.Port, exp: exp}, now)
	if _, err := s.store.AddPodEvent(r.Context(), pod.ID, api.Event{
		ClusterID: pod.ClusterID, Type: store.EventPodLinkOpened, Actor: p.Actor(), IP: s.clientIP(r),
		Message: fmt.Sprintf("browser link to pod %q port %d opened", pod.Name, req.Port),
	}); err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, api.PodLink{
		URL:       s.links.publicURL + podLinkBase(pod.ID, req.Port) + podLinkAuthPath + "?ticket=" + tok,
		ExpiresAt: exp,
	})
}

func podLinkBase(podID string, port int) string {
	return podLinkPrefix + podID + "/" + strconv.Itoa(port)
}

func declaredPort(ports []api.PodPort, port int) (api.PodPort, bool) {
	for _, p := range ports {
		if p.Port == port {
			return p, true
		}
	}
	return api.PodPort{}, false
}

// newPodsHandler is the pods listener's router: /p/... and /healthz only.
func (s *Server) newPodsHandler() http.Handler {
	r := chi.NewRouter()
	r.Use(requestID, accessLog(s.log), recoverer(s.log))
	r.NotFound(podLinkNotFound)
	r.MethodNotAllowed(podLinkNotFound)
	r.Get("/healthz", s.healthz)
	r.HandleFunc("/p/{podId}/{port}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.EscapedPath()+"/", http.StatusPermanentRedirect)
	})
	r.HandleFunc("/p/{podId}/{port}/*", s.podLinkProxy)
	return r
}

// PodsHandler is the pods listener's handler, nil when links are off.
func (s *Server) PodsHandler() http.Handler { return s.podsHandler }

// ServePods serves the pods listener until ctx ends (spec 13 §10.2).
func (s *Server) ServePods(ctx context.Context, ln net.Listener) error {
	if s.podsHandler == nil {
		return errors.New("the pods listener needs HUB_PODS_PUBLIC_URL")
	}
	return s.serveAux(ctx, ln, s.podsHandler)
}

// podLinkPage writes a small HTML error page; links are opened by people.
func podLinkPage(w http.ResponseWriter, status int, msg string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<!doctype html><meta charset=utf-8><title>%d</title><p>%s</p>\n", status, html.EscapeString(msg))
}

func podLinkNotFound(w http.ResponseWriter, _ *http.Request) {
	podLinkPage(w, http.StatusNotFound, "Not found. Open the pod's link again from the portal or hubctl.")
}

// podLinkProxy handles /p/<podId>/<port>/... on the pods listener.
func (s *Server) podLinkProxy(w http.ResponseWriter, r *http.Request) {
	podID := chi.URLParam(r, "podId")
	port, err := strconv.Atoi(chi.URLParam(r, "port"))
	if err != nil || port < 1 || port > 65535 || !strings.HasPrefix(podID, "pod-") {
		podLinkNotFound(w, r)
		return
	}
	base := podLinkBase(podID, port)
	rest := strings.TrimPrefix(r.URL.Path, base)
	if rest == podLinkAuthPath {
		s.podLinkAuth(w, r, podID, port)
		return
	}
	key, err := s.podLinkKey(r.Context())
	if err != nil {
		s.log.ErrorContext(r.Context(), "pod link key unavailable", "request_id", RequestID(r.Context()), "error", err)
		podLinkPage(w, http.StatusInternalServerError, "Internal error.")
		return
	}
	c, err := r.Cookie(podLinkCookieName(podID, port))
	if err != nil {
		podLinkNotFound(w, r)
		return
	}
	userID, ok := verifyCookie(key, c.Value, podID, port, time.Now())
	if !ok {
		podLinkNotFound(w, r)
		return
	}
	pod, pp, ok := s.podLinkTarget(r.Context(), podID, port, userID)
	if !ok {
		podLinkNotFound(w, r)
		return
	}
	if pod.Phase != api.PodRunning {
		podLinkPage(w, http.StatusConflict, fmt.Sprintf("Pod %s is %s, not Running. Start it, then reload.", pod.Name, pod.Phase))
		return
	}
	if proxy.HasDotSegment(r.URL.Path) {
		podLinkPage(w, http.StatusBadRequest, "The path must not contain . or .. segments.")
		return
	}
	tr, ok := s.tunnels.Transport(pod.ClusterID)
	if !ok {
		podLinkPage(w, http.StatusServiceUnavailable, "The pod's cluster is not connected to the hub. Try again shortly.")
		return
	}
	keep := pp.PathMode == api.PathKeep
	if tpl, ok := s.catalog.PodTemplate(pod.Template); ok && tpl.Jupyter && port == jupyterPort {
		keep = true // rendered with --ServerApp.base_url, whatever the stored port says
	}
	s.podLinkReverseProxy(pod, port, keep, tr).ServeHTTP(w, r)
}

// podLinkTarget loads the pod and checks the cookie's user may still use the
// link: the owner, enabled, the pod live and the port declared.
func (s *Server) podLinkTarget(ctx context.Context, podID string, port int, userID string) (store.Pod, api.PodPort, bool) {
	pod, err := s.store.GetPod(ctx, podID)
	if err != nil || pod.Deleting || pod.Orphaned || pod.OwnerID != userID {
		return pod, api.PodPort{}, false
	}
	u, err := s.store.GetUser(ctx, userID)
	if err != nil || u.Disabled {
		return pod, api.PodPort{}, false
	}
	pp, ok := declaredPort(pod.Ports, port)
	return pod, pp, ok
}

// podLinkAuth handles /p/<podId>/<port>/_hub/auth?ticket=: it trades a
// ticket for the pod cookie and redirects to the app (Jupyter: to its lab
// with the token, so the user isn't asked for it).
func (s *Server) podLinkAuth(w http.ResponseWriter, r *http.Request, podID string, port int) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	t, ok := s.links.consume(r.URL.Query().Get("ticket"), podID, port, time.Now())
	if !ok {
		podLinkNotFound(w, r)
		return
	}
	pod, _, ok := s.podLinkTarget(r.Context(), podID, port, t.userID)
	if !ok {
		podLinkNotFound(w, r)
		return
	}
	key, err := s.podLinkKey(r.Context())
	if err != nil {
		s.log.ErrorContext(r.Context(), "pod link key unavailable", "request_id", RequestID(r.Context()), "error", err)
		podLinkPage(w, http.StatusInternalServerError, "Internal error.")
		return
	}
	base := podLinkBase(podID, port)
	exp := time.Now().Add(podLinkCookieTTL)
	http.SetCookie(w, &http.Cookie{
		Name: podLinkCookieName(podID, port), Value: signCookie(key, t.userID, podID, port, exp),
		Path: base + "/", Expires: exp, MaxAge: int(podLinkCookieTTL / time.Second),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	target := base + "/"
	if tpl, ok := s.catalog.PodTemplate(pod.Template); ok && tpl.Jupyter && port == jupyterPort && pod.JupyterToken != "" {
		target = base + "/lab?token=" + url.QueryEscape(pod.JupyterToken)
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// podLinkReverseProxy streams one request to the pod's Service through the
// tunnel. keep sends the whole p/<podId>/<port>/<rest> path, strip only
// <rest>; the escaped path and raw query pass through as they came.
func (s *Server) podLinkReverseProxy(pod store.Pod, port int, keep bool, tr http.RoundTripper) *httputil.ReverseProxy {
	base := podLinkBase(pod.ID, port)
	agentBase := "/svc/" + ids.PodNamespace(pod.OwnerID) + "/" + pod.ID + "/" + strconv.Itoa(port)
	upstream := func(p string) string {
		if keep {
			return agentBase + p
		}
		return agentBase + strings.TrimPrefix(p, base)
	}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "http", "agent", ""
			pr.Out.URL.Path = upstream(pr.In.URL.Path)
			pr.Out.URL.RawPath = ""
			if pr.In.URL.RawPath != "" {
				pr.Out.URL.RawPath = upstream(pr.In.URL.RawPath)
			}
			stripHubCredentials(pr.Out.Header)
			pr.Out.Header.Set("X-Forwarded-Host", s.links.host)
			pr.Out.Header.Set("X-Forwarded-Proto", "https")
			pr.Out.Header.Set("X-Forwarded-Prefix", base)
		},
		Transport:     tr,
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			var uerr *url.Error
			if errors.As(err, &uerr) {
				err = uerr.Err // without the URL and its query
			}
			s.log.WarnContext(r.Context(), "pod link proxy failed", "request_id", RequestID(r.Context()),
				"pod_id", pod.ID, "port", port, "error", err)
			podLinkPage(w, http.StatusBadGateway, fmt.Sprintf("The app on port %d of pod %s did not answer.", port, pod.Name))
		},
		ModifyResponse: func(resp *http.Response) error {
			dropHubSetCookies(resp.Header)
			if !keep {
				if loc := resp.Header.Get("Location"); strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, "//") && !strings.HasPrefix(loc, "/\\") {
					resp.Header.Set("Location", base+loc)
				}
			}
			return nil
		},
	}
}

// stripHubCredentials removes the hub's own credentials from a request to a
// pod and keeps the app's: the hub session and pod link cookies (other
// cookies stay), a hub API token in Authorization (other schemes stay),
// every X-Hub-* header and Impersonate-* header.
func stripHubCredentials(h http.Header) {
	for k, vs := range h {
		ck := http.CanonicalHeaderKey(k)
		switch {
		case strings.HasPrefix(ck, "X-Hub-"), strings.HasPrefix(ck, "Impersonate-"):
			delete(h, k)
		case ck == "Authorization":
			var keepVals []string
			for _, v := range vs {
				scheme, cred, _ := strings.Cut(strings.TrimSpace(v), " ")
				if !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(strings.TrimSpace(cred), auth.APITokenPrefix) {
					keepVals = append(keepVals, v)
				}
			}
			setOrDelete(h, k, keepVals)
		case ck == "Cookie":
			var kept []string
			for _, v := range vs {
				for c := range strings.SplitSeq(v, ";") {
					c = strings.TrimSpace(c)
					name, _, _ := strings.Cut(c, "=")
					if c == "" || isHubCookie(strings.TrimSpace(name)) {
						continue
					}
					kept = append(kept, c)
				}
			}
			if len(kept) > 0 {
				h[k] = []string{strings.Join(kept, "; ")}
			} else {
				delete(h, k)
			}
		}
	}
}

func setOrDelete(h http.Header, k string, vs []string) {
	if len(vs) == 0 {
		delete(h, k)
		return
	}
	h[k] = vs
}

func isHubCookie(name string) bool {
	return name == auth.SessionCookieName || strings.HasPrefix(name, podLinkCookiePfx)
}

// dropHubSetCookies removes Set-Cookie lines that would set the hub's
// session or a pod link cookie.
func dropHubSetCookies(h http.Header) {
	var kept []string
	for _, v := range h.Values("Set-Cookie") {
		name, _, _ := strings.Cut(v, "=")
		if !isHubCookie(strings.TrimSpace(name)) {
			kept = append(kept, v)
		}
	}
	setOrDelete(h, "Set-Cookie", kept)
}
