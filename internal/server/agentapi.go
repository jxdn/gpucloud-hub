package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Agent API (spec 09 §7.1, §9): authenticated by the cluster's agent token,
// never by a user (doc 10 §8).
const (
	agentPrefix          = "/agent/v1"
	headerAgentClusterID = "X-Hub-Cluster-ID"
)

// Limits on what an agent may report. The request body as a whole is capped
// by decodeJSON (maxBodyBytes).
const (
	maxAgentVersionLen = 128  // agentVersion, kubernetesVersion
	maxApplyErrorBytes = 4096 // longer apply errors are cut, not refused: the facts still count
	maxEventApplyError = 1024 // the part of an apply error quoted in a cluster.apply_error event
	maxReportedCount   = 1e6  // nodes or GPUs; anything larger is a bug
	agentAuthFailedMsg = "agent authentication failed: the token or cluster ID was rejected; re-install the agent from the portal"
)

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

// agentStatus handles POST /agent/v1/status (spec 09 §9.3, §9.4 step 1): it
// stores the cluster facts and sets last_seen_at. It does not change the
// cluster's status: Connected and Disconnected follow the tunnel (§9.1, T07).
// Endpoint statuses are ingested from T13 on.
func (s *Server) agentStatus(w http.ResponseWriter, r *http.Request) {
	clusterID := agentCluster(r.Context())
	var st api.AgentStatus
	if !decodeJSON(w, r, &st) {
		return
	}
	if err := checkAgentStatus(st); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	applyError := truncateUTF8(st.ApplyError, maxApplyErrorBytes)

	err := s.store.InTx(r.Context(), func(tx *store.Tx) error {
		prev, err := tx.GetCluster(r.Context(), clusterID)
		if err != nil {
			return err
		}
		if err := tx.UpdateClusterFacts(r.Context(), clusterID, store.ClusterFacts{
			AgentVersion:      st.AgentVersion,
			KubernetesVersion: st.KubernetesVersion,
			NodeCount:         st.NodeCount,
			GPUAllocatable:    st.GPUAllocatable,
			AppliedRevision:   st.AppliedRevision,
			ApplyError:        applyError,
		}); err != nil {
			return err
		}
		if applyError == "" || applyError == prev.ApplyError {
			return nil
		}
		_, err = tx.AddEvent(r.Context(), api.Event{
			ClusterID: clusterID, Type: store.EventClusterApplyError,
			Message: "apply failed: " + truncateUTF8(applyError, maxEventApplyError),
			Actor:   store.AgentActor(clusterID), IP: s.clientIP(r),
		})
		return err
	})
	switch {
	case errors.Is(err, store.ErrNotFound): // deleted since agentAuth: the token is gone with it
		writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, agentAuthFailedMsg)
	case err != nil:
		s.internalError(w, r, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// checkAgentStatus refuses reports no real agent sends.
func checkAgentStatus(st api.AgentStatus) error {
	var problems []string
	if len(st.AgentVersion) > maxAgentVersionLen {
		problems = append(problems, fmt.Sprintf("agentVersion: at most %d characters", maxAgentVersionLen))
	}
	if len(st.KubernetesVersion) > maxAgentVersionLen {
		problems = append(problems, fmt.Sprintf("kubernetesVersion: at most %d characters", maxAgentVersionLen))
	}
	if st.NodeCount < 0 || st.NodeCount > maxReportedCount {
		problems = append(problems, "nodeCount: must be between 0 and 1000000")
	}
	if st.GPUAllocatable < 0 || st.GPUAllocatable > maxReportedCount {
		problems = append(problems, "gpuAllocatable: must be between 0 and 1000000")
	}
	if st.AppliedRevision < 0 {
		problems = append(problems, "appliedRevision: must not be negative")
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// truncateUTF8 cuts s to at most n bytes without splitting a character.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) { // s[n] is the first byte cut off
		n--
	}
	return s[:n]
}
