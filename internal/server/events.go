package server

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/store"
)

// listEvents handles GET /api/v1/events?clusterId=&endpointId=&limit=:
// newest first, limit 1-500 (default 100). Events of deleted clusters and
// endpoints stay listed and can still be filtered by their old IDs.
func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.EventFilter{ClusterID: q.Get("clusterId"), EndpointID: q.Get("endpointId")}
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
	writeJSON(w, http.StatusOK, events)
}
