package server

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/install"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// caFileName is the name the install command expects the downloaded CA under
// (doc 11 §2.5). GET /ca.pem suggests the same name.
const caFileName = "gpucloud-ca.pem"

// listClusters handles GET /api/v1/clusters: every cluster, sorted by name.
func (s *Server) listClusters(w http.ResponseWriter, r *http.Request) {
	cs, err := s.store.ListClusters(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := make([]api.Cluster, len(cs))
	for i, c := range cs {
		out[i] = c.Cluster
	}
	writeJSON(w, http.StatusOK, out)
}

// createCluster handles POST /api/v1/clusters. The agent token is returned
// here once and never again; only its hash is stored.
func (s *Server) createCluster(w http.ResponseWriter, r *http.Request) {
	var req api.CreateClusterRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}

	token := ids.NewToken()
	var c store.Cluster
	err := s.store.InTx(r.Context(), func(tx *store.Tx) error {
		var err error
		c, err = tx.CreateCluster(r.Context(), store.NewCluster{
			ID: ids.NewClusterID(), Name: req.Name, TokenHash: ids.HashToken(token),
		})
		if err != nil {
			return err
		}
		_, err = tx.AddEvent(r.Context(), api.Event{
			ClusterID: c.ID, Type: store.EventClusterCreated,
			Message: fmt.Sprintf("cluster %q created", c.Name),
			Actor:   auth.PrincipalFrom(r.Context()).Actor(), IP: s.clientIP(r),
		})
		return err
	})
	switch {
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, api.CodeConflict, fmt.Sprintf("a cluster named %q already exists", req.Name))
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}

	installURL := s.cfg.PublicURL + "/api/v1/clusters/" + c.ID + "/install.yaml?token=" + url.QueryEscape(token)
	w.Header().Set("Location", "/api/v1/clusters/"+c.ID)
	writeJSON(w, http.StatusCreated, api.CreateClusterResponse{
		Cluster:        c.Cluster,
		Token:          token,
		InstallURL:     installURL,
		InstallCommand: installCommand(installURL, s.caRequired()),
		CARequired:     s.caRequired(),
	})
}

// installCommand is the one-liner shown to the user (doc 11 §2.5). kubectl
// apply -f <url> can't take a custom CA, so curl fetches the manifest.
// installURL holds only a validated host (config allows DNS names and IPs),
// the ID and the hex token, so single quotes are enough for the shell.
func installCommand(installURL string, caRequired bool) string {
	if caRequired {
		return "curl -fsSL --cacert " + caFileName + " '" + installURL + "' | kubectl apply -f -"
	}
	return "curl -fsSL '" + installURL + "' | kubectl apply -f -"
}

// caRequired reports whether agents and clients need HUB_AGENT_CA_FILE to trust the gateway.
func (s *Server) caRequired() bool { return len(s.cfg.AgentCAPEM) > 0 }

// getCluster handles GET /api/v1/clusters/{id}.
func (s *Server) getCluster(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	c, err := s.store.GetCluster(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("cluster %q not found", id))
	case err != nil:
		s.internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, c.Cluster)
	}
}

// deleteCluster handles DELETE /api/v1/clusters/{id}. The row and its
// endpoints go (cascade); events stay, including the cluster.deleted event,
// which keeps the old cluster ID so the history can still be filtered by it.
// Nothing is uninstalled from the cluster itself (spec 09 §6.5), but its
// tunnel session is closed: the agent's token no longer works, so it can't
// reconnect.
func (s *Server) deleteCluster(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	err := s.store.InTx(r.Context(), func(tx *store.Tx) error {
		c, err := tx.GetCluster(r.Context(), id)
		if err != nil {
			return err
		}
		if err := tx.DeleteCluster(r.Context(), id); err != nil {
			return err
		}
		_, err = tx.AddEvent(r.Context(), api.Event{
			ClusterID: id, Type: store.EventClusterDeleted,
			Message: fmt.Sprintf("cluster %q deleted", c.Name),
			Actor:   auth.PrincipalFrom(r.Context()).Actor(), IP: s.clientIP(r),
		})
		return err
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("cluster %q not found", id))
	case err != nil:
		s.internalError(w, r, err)
	default:
		s.tunnels.Close(id)
		s.notifier.Notify(id) // a waiting long-poll re-reads, finds no cluster and answers 401
		w.WriteHeader(http.StatusNoContent)
	}
}

// installManifest handles GET /api/v1/clusters/{id}/install.yaml?token=.
// The token in the query is the only credential. A missing or wrong token and
// an unknown cluster all get the same 403, so the route doesn't reveal which
// cluster IDs exist. Never log the token or the query string.
func (s *Server) installManifest(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	token := r.URL.Query().Get("token")

	c, err := s.store.GetCluster(r.Context(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.internalError(w, r, err)
		return
	}
	// Hash even when the cluster is unknown, so both cases take similar time.
	got := ids.HashToken(token)
	if token == "" || err != nil || subtle.ConstantTimeCompare([]byte(got), []byte(c.TokenHash)) != 1 {
		writeError(w, http.StatusForbidden, api.CodeForbidden, "install token is missing or does not match")
		return
	}

	body, err := install.Render(install.Params{
		HubURL:    s.cfg.AgentURL,
		ClusterID: c.ID,
		Token:     token,
		Image:     s.cfg.AgentImage,
		CAPEM:     s.cfg.AgentCAPEM,
	})
	if err != nil {
		s.internalError(w, r, err) // Render errors never include the token
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/yaml; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
