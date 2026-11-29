package server

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-api/ids"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/proxy"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// epPrefix is where the inference proxy serves endpoints (spec 09 §7.4).
const epPrefix = proxy.EndpointPrefix

// listRuntimes handles GET /api/v1/runtimes: the runtimes users may deploy,
// without "mock" unless HUB_ENABLE_MOCK_RUNTIME is true (spec 09 §7.1, §8.1).
func (s *Server) listRuntimes(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.catalog.Runtimes(s.cfg.EnableMockRuntime))
}

// listInference handles GET /api/v1/inference?clusterId=: the endpoints of
// one cluster, or of every cluster, including those being deleted. An unknown
// cluster ID gives an empty list, like the events filter.
func (s *Server) listInference(w http.ResponseWriter, r *http.Request) {
	eps, err := s.store.ListEndpoints(r.Context(), r.URL.Query().Get("clusterId"))
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := make([]api.InferenceEndpoint, len(eps))
	for i, e := range eps {
		out[i] = s.endpointView(e)
	}
	writeJSON(w, http.StatusOK, out)
}

// listInferenceSummary handles GET /api/v1/inference for users (doc 10 §2):
// every endpoint as its api.InferenceEndpointSummary. Users know no cluster
// IDs, so clusterId isn't a filter here.
func (s *Server) listInferenceSummary(w http.ResponseWriter, r *http.Request) {
	eps, err := s.store.ListEndpoints(r.Context(), "")
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := make([]api.InferenceEndpointSummary, len(eps))
	for i, e := range eps {
		out[i] = s.endpointView(e).Summary()
	}
	writeJSON(w, http.StatusOK, out)
}

// getInferenceSummary handles GET /api/v1/inference/{id} for users: the
// endpoint's api.InferenceEndpointSummary.
func (s *Server) getInferenceSummary(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	e, err := s.store.GetEndpoint(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("inference endpoint %q not found", id))
	case err != nil:
		s.internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, s.endpointView(e).Summary())
	}
}

// getInference handles GET /api/v1/inference/{id}, deleting endpoints included.
func (s *Server) getInference(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	e, err := s.store.GetEndpoint(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("inference endpoint %q not found", id))
	case err != nil:
		s.internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, s.endpointView(e))
	}
}

// createInference handles POST /api/v1/inference (spec 09 §5.1, §7.2): it
// validates the request (every field error at once), applies the runtime's
// defaults, stores the endpoint in phase Pending and bumps the cluster's
// desired revision, which wakes the agent's long-poll after commit.
func (s *Server) createInference(w http.ResponseWriter, r *http.Request) {
	var req api.CreateInferenceRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := req.Validate(s.catalog.Runtimes(s.cfg.EnableMockRuntime)); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	rt, _ := s.catalog.Lookup(req.Runtime) // Validate checked it is in the catalog

	ne := store.NewEndpoint{
		ID:        ids.NewEndpointID(),
		ClusterID: req.ClusterID,
		Name:      req.Name,
		Runtime:   rt.ID,
		Model:     req.Model,
		GPUs:      req.EffectiveGPUs(rt),
		Replicas:  req.EffectiveReplicas(),
		CPU:       req.CPU,
		Memory:    req.Memory,
		ExtraArgs: req.ExtraArgs,
		Env:       req.Env,
	}
	// Render before storing: one endpoint that can't render would fail its
	// cluster's whole desired state (desired.Catalog.State).
	if _, err := s.catalog.Render(api.InferenceEndpoint{
		ID: ne.ID, ClusterID: ne.ClusterID, Name: ne.Name, Runtime: ne.Runtime, Model: ne.Model,
		GPUs: ne.GPUs, Replicas: ne.Replicas, CPU: ne.CPU, Memory: ne.Memory,
		ExtraArgs: ne.ExtraArgs, Env: ne.Env,
	}); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}

	var e store.Endpoint
	err := s.store.InTx(r.Context(), func(tx *store.Tx) error {
		var err error
		if e, err = tx.CreateEndpoint(r.Context(), ne); err != nil {
			return err
		}
		_, err = tx.AddEvent(r.Context(), api.Event{
			ClusterID: e.ClusterID, EndpointID: e.ID, Type: store.EventEndpointCreated,
			Message: fmt.Sprintf("endpoint %q created (runtime %s, model %s)", e.Name, e.Runtime, e.Model),
			Actor:   auth.PrincipalFrom(r.Context()).Actor(), IP: s.clientIP(r),
		})
		return err
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("cluster %q not found", req.ClusterID))
		return
	case errors.Is(err, store.ErrStillDeleting):
		writeError(w, http.StatusConflict, api.CodeConflict,
			fmt.Sprintf("an endpoint named %q is still being deleted in this cluster; try again when it is gone", req.Name))
		return
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, api.CodeConflict,
			fmt.Sprintf("an endpoint named %q already exists in this cluster", req.Name))
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}
	w.Header().Set("Location", apiPrefix+"/inference/"+e.ID)
	writeJSON(w, http.StatusCreated, s.endpointView(e))
}

// deleteInference handles DELETE /api/v1/inference/{id} (spec 09 §6.5):
// 202 with the endpoint in phase Deleting. The endpoint leaves the desired
// state at once and its row goes when the agent reports the objects pruned
// (or right away, if the cluster never connected). Deleting an endpoint that
// is already being deleted answers the same and records nothing new.
func (s *Server) deleteInference(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var e store.Endpoint
	err := s.store.InTx(r.Context(), func(tx *store.Tx) error {
		before, err := tx.GetEndpoint(r.Context(), id)
		if err != nil {
			return err
		}
		var hardDeleted bool
		if e, hardDeleted, err = tx.MarkEndpointDeleting(r.Context(), id); err != nil {
			return err
		}
		if before.Deleting {
			return nil
		}
		ev := api.Event{
			ClusterID: e.ClusterID, EndpointID: e.ID, Type: store.EventEndpointDeleteRequested,
			Message: fmt.Sprintf("deletion of endpoint %q requested", e.Name),
			Actor:   auth.PrincipalFrom(r.Context()).Actor(), IP: s.clientIP(r),
		}
		if _, err := tx.AddEvent(r.Context(), ev); err != nil {
			return err
		}
		if !hardDeleted {
			return nil
		}
		ev.Type = store.EventEndpointDeleted
		ev.Message = fmt.Sprintf("endpoint %q deleted (the cluster never connected, so nothing was deployed)", e.Name)
		_, err = tx.AddEvent(r.Context(), ev)
		return err
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("inference endpoint %q not found", id))
	case err != nil:
		s.internalError(w, r, err)
	default:
		writeJSON(w, http.StatusAccepted, s.endpointView(e))
	}
}

// endpointView is the API form of a stored endpoint, with its URL
// ({public}/ep/{id}/v1, spec 09 §5).
func (s *Server) endpointView(e store.Endpoint) api.InferenceEndpoint {
	out := e.InferenceEndpoint
	out.URL = s.cfg.PublicURL + epPrefix + e.ID + "/v1"
	return out
}
