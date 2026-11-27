package server

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// nonAdminEventPrefixes are the event types callers below admin may see.
var nonAdminEventPrefixes = []string{"cluster.", "endpoint."}

// listEvents handles GET /api/v1/events?clusterId=&endpointId=&actor=&type=&limit=:
// newest first, limit 1-500 (default 100). Events of deleted clusters and
// endpoints stay listed and can still be filtered by their old IDs.
//
// Doc 10 §14: callers below admin see only cluster and endpoint events (an
// allowlist in the query, so limit counts only what they see; auth.*,
// shell.*, k8s.request and any future type are admin-only) and no client IPs.
func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	admin := auth.SeesAllEvents(auth.PrincipalFrom(r.Context()).Role)
	f := store.EventFilter{
		ClusterID: q.Get("clusterId"), EndpointID: q.Get("endpointId"),
		Actor: q.Get("actor"), Type: q.Get("type"),
	}
	if !admin {
		f.TypePrefixes = nonAdminEventPrefixes
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > store.MaxEventLimit {
			verr := &api.ValidationError{Fields: []api.FieldError{{
				Field:   "limit",
				Message: fmt.Sprintf("must be a whole number between 1 and %d", store.MaxEventLimit),
			}}}
			writeError(w, http.StatusBadRequest, api.CodeValidation, verr.Error())
			return
		}
		f.Limit = n
	}
	events, err := s.store.ListEvents(r.Context(), f)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if !admin {
		for i := range events {
			events[i].IP = ""
		}
	}
	writeJSON(w, http.StatusOK, events)
}
