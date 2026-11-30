package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Kube proxy (spec 09 §7.3, doc 10 §9.1): /k8s/{clusterId}/* goes through
// the cluster's tunnel to the agent's /k8s/*, which impersonates the caller.
const (
	k8sPrefix = "/k8s"
)

// k8sMethods are the methods the Kubernetes API uses. exec, attach and
// port-forward are GET or POST upgrades.
var k8sMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// kubeUser is the Kubernetes user name of a principal: hub:<providerId>:<username>.
func kubeUser(p *auth.Principal) string { return "hub:" + p.ProviderID + ":" + p.Username }

// k8sStatus is a Kubernetes metav1.Status, the error body kubectl prints well.
type k8sStatus struct {
	Kind       string   `json:"kind"`
	APIVersion string   `json:"apiVersion"`
	Metadata   struct{} `json:"metadata"`
	Status     string   `json:"status"`
	Message    string   `json:"message"`
	Reason     string   `json:"reason"`
	Code       int      `json:"code"`
}

func writeK8sStatus(w http.ResponseWriter, code int, reason, msg string) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(k8sStatus{
		Kind: "Status", APIVersion: "v1", Status: "Failure", Message: msg, Reason: reason, Code: code,
	})
}

// k8sAuthenticate accepts only a bearer API token (doc 10 §8): kubectl has
// no session cookie, and a cookie must not reach the clusters. Failures are
// 401 in Kubernetes Status format.
func (s *Server) k8sAuthenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const msg = "authentication required: use an API token (hubctl login, then hubctl kubeconfig)"
		if len(r.Header.Values("Authorization")) == 0 {
			writeK8sStatus(w, http.StatusUnauthorized, "Unauthorized", msg)
			return
		}
		p, err := s.auth.AuthenticateRequest(r) // with Authorization set, never the cookie
		if errors.Is(err, auth.ErrUnauthenticated) {
			writeK8sStatus(w, http.StatusUnauthorized, "Unauthorized", msg)
			return
		}
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
	})
}

// k8sProxy handles /k8s/{clusterId}/*: 404 for an unknown cluster, 503
// cluster_not_connected without a tunnel, otherwise a streaming reverse
// proxy through the session's transport. Mutating calls and upgrades
// (exec, attach, port-forward) are recorded as k8s.request events.
func (s *Server) k8sProxy(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "clusterId")
	p := auth.PrincipalFrom(r.Context())

	if _, err := s.store.GetCluster(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("cluster %q not found", id))
		return
	} else if err != nil {
		s.internalError(w, r, err)
		return
	}
	tr, ok := s.tunnels.Transport(id)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, api.CodeClusterNotConnected,
			fmt.Sprintf("cluster %q is not connected: its agent has no tunnel to the hub", id))
		return
	}

	if auditK8s(r) {
		// Fail closed: a mutating call that can't be recorded doesn't run.
		if _, err := s.store.AddEvent(r.Context(), api.Event{
			ClusterID: id, Type: store.EventK8sRequest, Actor: p.Actor(), IP: s.clientIP(r),
			Message: r.Method + " " + k8sPath(r.URL.Path, id),
		}); err != nil {
			s.internalError(w, r, err)
			return
		}
	}

	proxy := &httputil.ReverseProxy{
		Rewrite:       func(pr *httputil.ProxyRequest) { rewriteK8s(pr, id, kubeUser(p), api.KubeGroupForRole(p.Role)) },
		Transport:     tr,
		FlushInterval: -1, // watch and logs -f must stream (spec 09 §14)
		ErrorLog:      slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// Log the cause only: a *url.Error would carry the query string.
			var uerr *url.Error
			if errors.As(err, &uerr) {
				err = uerr.Err
			}
			s.log.WarnContext(r.Context(), "kube proxy failed",
				slog.String("request_id", RequestID(r.Context())), slog.String("cluster_id", id), slog.Any("error", err))
			writeError(w, http.StatusBadGateway, codeBadGateway, fmt.Sprintf("cluster %q did not answer: %v", id, err))
		},
	}
	proxy.ServeHTTP(w, r)
}

// auditK8s reports whether a request gets a k8s.request event (doc 10
// §9.1): mutating methods and upgrades. Plain reads are left to the
// cluster's own audit log.
func auditK8s(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return r.Header.Get("Upgrade") != ""
}

// k8sPath is the Kubernetes API path of a /k8s/{clusterId}/... path.
func k8sPath(p, clusterID string) string {
	rest := strings.TrimPrefix(p, k8sPrefix+"/"+clusterID)
	if rest == "" {
		return "/"
	}
	return rest
}

// rewriteK8s maps /k8s/{clusterId}/<rest>?<query> to http://agent/k8s/<rest>?<query>
// and replaces the caller's credentials with the hub's identity headers
// (doc 10 §9.1): Authorization, Cookie, every Impersonate-* and every
// X-Hub-Identity-* header are removed first, so a client can never choose
// whom the agent impersonates.
func rewriteK8s(pr *httputil.ProxyRequest, clusterID, user, group string) {
	pr.Out.URL.Scheme = "http"
	pr.Out.URL.Host = "agent"
	pr.Out.URL.Path = k8sPrefix + k8sPath(pr.In.URL.Path, clusterID)
	if pr.In.URL.RawPath != "" {
		pr.Out.URL.RawPath = k8sPrefix + k8sPath(pr.In.URL.RawPath, clusterID)
	}
	pr.Out.Host = ""
	setHubIdentity(pr.Out.Header, user, group)
}

// setHubIdentity removes the caller's credentials from h (Authorization,
// Cookie, every Impersonate-* and every X-Hub-Identity-* header), then sets
// the hub's identity headers: a client can never choose whom the agent
// impersonates.
func setHubIdentity(h http.Header, user, group string) {
	for k := range h {
		ck := http.CanonicalHeaderKey(k)
		if ck == "Authorization" || ck == "Cookie" || strings.HasPrefix(ck, "Impersonate-") || strings.HasPrefix(ck, api.HeaderIdentityPrefix) {
			h.Del(k)
		}
	}
	h.Set(api.HeaderIdentityUser, user)
	h.Set(api.HeaderIdentityGroup, group)
}
