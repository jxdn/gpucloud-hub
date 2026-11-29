package server

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// User management (doc 10 §4.4, §11). Every route here is admin-only, by
// requireAction(auth.ActionAdmin) on the route group.

// listUsers handles GET /api/v1/users: every user, sorted by provider and username.
func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	us, err := s.store.ListUsers(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := make([]api.User, len(us))
	for i, u := range us {
		out[i] = u.User
	}
	writeJSON(w, http.StatusOK, out)
}

// createUser handles POST /api/v1/users: a local user with a temporary
// password, returned this once.
func (s *Server) createUser(w http.ResponseWriter, r *http.Request) {
	var req api.CreateUserRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Username = api.NormalizeUsername(req.Username)
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	u, password, err := s.auth.CreateLocalUser(r.Context(), req, auth.PrincipalFrom(r.Context()).Actor(), s.clientIP(r))
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, api.CodeConflict, fmt.Sprintf("a local user named %q already exists", req.Username))
		return
	}
	if err != nil {
		s.writeAuthError(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/users/"+u.ID)
	writeJSON(w, http.StatusCreated, api.CreateUserResponse{User: u.User, TemporaryPassword: password})
}

// updateUser handles PATCH /api/v1/users/{id}: role and/or disabled, with the
// last-admin guard.
func (s *Server) updateUser(w http.ResponseWriter, r *http.Request) {
	var req api.UpdateUserRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	id := chi.URLParam(r, "id")
	u, err := s.auth.UpdateUser(r.Context(), id, req, auth.PrincipalFrom(r.Context()).Actor(), s.clientIP(r))
	if s.userError(w, r, id, err) {
		return
	}
	writeJSON(w, http.StatusOK, u.User)
}

// resetPassword handles POST /api/v1/users/{id}/reset-password (local users):
// a new temporary password, returned this once.
func (s *Server) resetPassword(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	password, err := s.auth.ResetPassword(r.Context(), id, auth.PrincipalFrom(r.Context()).Actor(), s.clientIP(r))
	if s.userError(w, r, id, err) {
		return
	}
	writeJSON(w, http.StatusOK, api.ResetPasswordResponse{TemporaryPassword: password})
}

// deleteUser handles DELETE /api/v1/users/{id}, with the last-admin guard.
// Admins may delete their own account; the session cookie is then cleared.
func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	p := auth.PrincipalFrom(r.Context())
	err := s.auth.DeleteUser(r.Context(), id, p.Actor(), s.clientIP(r))
	if s.userError(w, r, id, err) {
		return
	}
	if id == p.UserID && p.AuthMethod == auth.MethodSession {
		http.SetCookie(w, auth.ClearSessionCookie())
	}
	w.WriteHeader(http.StatusNoContent)
}

// userError writes the response for a failed user operation and reports
// whether there was one.
func (s *Server) userError(w http.ResponseWriter, r *http.Request, id string, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("user %q not found", id))
	default:
		s.writeAuthError(w, r, err)
	}
	return true
}
