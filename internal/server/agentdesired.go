package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// defaultLongPollTimeout is how long GET /agent/v1/desired waits for a change
// (spec 09 §9.2). The agent's HTTP client gives up after 40 s.
const defaultLongPollTimeout = 25 * time.Second

// agentDesired handles GET /agent/v1/desired?revision=N (spec 09 §9.2), where
// N is the revision the agent last applied (0 or absent before the first).
//
// If the cluster's desired revision differs from N it answers 200 with the
// desired state at once. Otherwise it waits for a change, up to
// longPollTimeout, and answers 200 with the new state or 204 on timeout. A
// revision ahead of the hub's (the hub's database was restored from an older
// copy) also gets the state at once, so the agent converges on what the hub
// has instead of waiting for the hub to catch up.
//
// While waiting it holds no database connection, only a notifier channel,
// and it stops as soon as the agent disconnects (the request context). When
// the hub shuts down it answers 204 at once, so the agent polls again (and
// reaches the next hub) instead of holding up the shutdown's grace period.
func (s *Server) agentDesired(w http.ResponseWriter, r *http.Request) {
	clusterID := agentCluster(r.Context())
	have, ok := parseRevision(r.URL.Query().Get("revision"))
	if !ok {
		verr := &api.ValidationError{Fields: []api.FieldError{{Field: "revision", Message: "must be a whole number, 0 or more"}}}
		writeError(w, http.StatusBadRequest, api.CodeValidation, verr.Error())
		return
	}

	timer := time.NewTimer(s.longPollTimeout)
	defer timer.Stop()
	for {
		// Take the channel before reading, so a change committed between the
		// read and the wait still wakes us.
		changed := s.notifier.Wait(clusterID)
		state, err := s.desiredState(r.Context(), clusterID, have)
		switch {
		case errors.Is(err, store.ErrNotFound): // deleted while connected: the token is gone with it
			writeError(w, http.StatusUnauthorized, api.CodeUnauthenticated, agentAuthFailedMsg)
			return
		case errors.Is(err, context.Canceled) && r.Context().Err() != nil:
			return // the agent went away
		case err != nil:
			s.internalError(w, r, err)
			return
		case state != nil:
			writeJSON(w, http.StatusOK, state)
			return
		}

		select {
		case <-changed: // read again: the change may be for another revision of ours
		case <-timer.C:
			noChange(w)
			return
		case <-s.stopping:
			noChange(w)
			return
		case <-r.Context().Done():
			return
		}
	}
}

// noChange answers a long-poll that ends without a new desired state.
func noChange(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// stopLongPolls ends every open and future long-poll with 204. Serve
// registers it to run when the HTTP server starts shutting down.
func (s *Server) stopLongPolls() {
	s.stopOnce.Do(func() { close(s.stopping) })
}

// desiredState returns the cluster's desired state, or nil if its revision is
// still have. The revision, endpoints, pods, pod settings and pod ops are
// read in one transaction so they match; the transaction ends before the
// caller waits.
func (s *Server) desiredState(ctx context.Context, clusterID string, have int64) (*api.DesiredState, error) {
	var (
		rev      int64
		eps      []store.Endpoint
		pods     []store.Pod
		settings api.ClusterPodSettings
		ops      []store.PodOp
	)
	err := s.store.InTx(ctx, func(tx *store.Tx) error {
		var err error
		if rev, err = tx.DesiredRevision(ctx, clusterID); err != nil || rev == have {
			return err
		}
		if eps, err = tx.ListEndpoints(ctx, clusterID); err != nil {
			return err
		}
		if pods, err = tx.ListPods(ctx, store.PodFilter{ClusterID: clusterID}); err != nil {
			return err
		}
		if settings, err = tx.GetPodSettings(ctx, clusterID); err != nil {
			return err
		}
		ops, err = tx.ListPodOps(ctx, clusterID)
		return err
	})
	if err != nil || rev == have {
		return nil, err
	}
	in := make([]desired.Endpoint, len(eps))
	for i, e := range eps {
		in[i] = desired.Endpoint(e)
	}
	state, err := s.catalog.State(rev, in, desiredPods(pods, settings, ops)) // skips deleting endpoints and pods
	if err != nil {
		return nil, fmt.Errorf("desired state of cluster %s: %w", clusterID, err)
	}
	return &state, nil
}

// desiredPods converts a cluster's stored pods, settings and ops for desired.State.
func desiredPods(pods []store.Pod, settings api.ClusterPodSettings, ops []store.PodOp) desired.Pods {
	out := desired.Pods{Pods: make([]desired.Pod, len(pods)), Settings: settings}
	for i, p := range pods {
		out.Pods[i] = desired.Pod(p)
	}
	for _, op := range ops {
		switch op.Kind {
		case store.PodOpPVC:
			out.DeletePVCs = append(out.DeletePVCs, api.ObjectRef{Namespace: op.Namespace, Name: op.Name})
		case store.PodOpNamespace:
			out.DeleteNamespaces = append(out.DeleteNamespaces, op.Namespace)
		case store.PodOpRestart:
			out.RestartPods = append(out.RestartPods, api.RestartRef{Namespace: op.Namespace, PodID: op.Name, UID: op.UID})
		}
	}
	return out
}

// parseRevision parses the revision query parameter; empty means 0.
func parseRevision(v string) (int64, bool) {
	if v == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
