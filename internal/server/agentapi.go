package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"
	"github.com/jxdn/gpucloud-api/tunnel"

	"github.com/jxdn/gpucloud-hub/internal/status"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Agent API (spec 09 §7.1, §9): authenticated by the cluster's agent token,
// never by a user (doc 10 §8).
const (
	agentPrefix          = "/agent/v1"
	headerAgentClusterID = tunnel.HeaderClusterID
)

// agentAuthFailedMsg is the error of every failed agent authentication. What
// an agent may report is limited by api.AgentStatus.Validate and
// status.Ingest; the request body as a whole by decodeJSON (maxBodyBytes).
const agentAuthFailedMsg = "agent authentication failed: the token or cluster ID was rejected; re-install the agent from the portal"

// agentCluster returns the cluster ID that agentAuth authenticated.
func agentCluster(ctx context.Context) string {
	id, _ := ctx.Value(agentClusterKey).(string)
	return id
}

// agentAuth authenticates an agent (spec 09 §7.1): Authorization: Bearer
// <token> and X-Hub-Cluster-ID, with sha256(token) compared to the cluster's
// token_hash in constant time. Any failure, including an unknown cluster, is
// the same 401, so the route doesn't reveal which cluster IDs exist. The
// token is never logged.
func (s *Server) agentAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clusterID := r.Header.Get(headerAgentClusterID)
		token, ok := agentBearer(r)

		var c store.Cluster
		err := store.ErrNotFound
		if ids.IsClusterID(clusterID) {
			c, err = s.store.GetCluster(r.Context(), clusterID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				s.internalError(w, r, err)
				return
			}
		}
		// Hash even when the cluster is unknown, so both cases take similar time.
		got := ids.HashToken(token)
		if !ok || err != nil || subtle.ConstantTimeCompare([]byte(got), []byte(c.TokenHash)) != 1 {
			writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, agentAuthFailedMsg)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), agentClusterKey, c.ID)))
	})
}

// agentBearer returns the token of the single "Authorization: Bearer <token>"
// header. ok is false when the header is missing, repeated or malformed.
func agentBearer(r *http.Request) (token string, ok bool) {
	vals := r.Header.Values("Authorization")
	if len(vals) != 1 {
		return "", false
	}
	scheme, cred, found := strings.Cut(vals[0], " ")
	cred = strings.TrimSpace(cred)
	if !found || !strings.EqualFold(scheme, "Bearer") || cred == "" {
		return "", false
	}
	return cred, true
}

// agentStatus handles POST /agent/v1/status (spec 09 §9.3): it validates the
// report and ingests it in one transaction (status.Ingest, §9.4): cluster
// facts, endpoint phases and their events, and finished deletions. It does
// not change the cluster's status: Connected and Disconnected follow the
// tunnel (§9.1, T07).
func (s *Server) agentStatus(w http.ResponseWriter, r *http.Request) {
	clusterID := agentCluster(r.Context())
	var st api.AgentStatus
	if !decodeJSON(w, r, &st) {
		return
	}
	if err := st.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	res, err := status.Ingest(r.Context(), s.store, status.Report{ClusterID: clusterID, IP: s.clientIP(r), Status: st})
	switch {
	case errors.Is(err, store.ErrNotFound): // deleted since agentAuth: the token is gone with it
		writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, agentAuthFailedMsg)
	case err != nil:
		s.internalError(w, r, err)
	default:
		s.checkVersionSkew(r.Context(), s.log.With(slog.String("cluster_id", clusterID)), clusterID, s.clientIP(r),
			cleanVersion(r.Header.Get(tunnel.HeaderAPIVersion)))
		if res.PhaseChanges > 0 || len(res.Deleted) > 0 {
			s.log.Info("agent status ingested", slog.String("cluster_id", clusterID),
				slog.Int("phase_changes", res.PhaseChanges), slog.Any("deleted_endpoints", res.Deleted))
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
