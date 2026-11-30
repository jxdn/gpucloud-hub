package server

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// nonAdminEventPrefixes are the event types callers below admin may see.
// pod.* is not among them: below admin, pod events are only for their owner
// (podId=, or GET /pods/{id}/events).
var nonAdminEventPrefixes = []string{"cluster.", "endpoint."}

// listEvents handles GET /api/v1/events?clusterId=&endpointId=&podId=&actor=&type=&limit=:
// newest first, limit 1-500 (default 100). Events of deleted clusters and
// endpoints stay listed and can still be filtered by their old IDs.
//
// Doc 10 §14: callers below admin see only cluster and endpoint events (an
// allowlist in the query, so limit counts only what they see; auth.*,
// shell.*, k8s.request and any future type are admin-only) and no client IPs.
// With podId (spec 13 §5.5) they see the events of a pod they own, and
// nothing for anyone else's: pod events never join their cluster events.
func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p := auth.PrincipalFrom(r.Context())
	admin := auth.SeesAllEvents(p.Role)
	f := store.EventFilter{
		ClusterID: q.Get("clusterId"), EndpointID: q.Get("endpointId"), PodID: q.Get("podId"),
		Actor: q.Get("actor"), Type: q.Get("type"),
	}
	if !admin {
		f.TypePrefixes = nonAdminEventPrefixes
		if f.PodID != "" {
			pod, err := s.store.GetPod(r.Context(), f.PodID)
			switch {
			case errors.Is(err, store.ErrNotFound) || (err == nil && pod.OwnerID != p.UserID):
				writeJSON(w, http.StatusOK, []api.Event{}) // like any filter that matches nothing
				return
			case err != nil:
				s.internalError(w, r, err)
				return
			}
			f.TypePrefixes = []string{"pod."}
		}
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
