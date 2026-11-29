package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// API tokens (doc 10 §7, §11).

// listOwnTokens handles GET /api/v1/tokens: the caller's own tokens, without userId.
func (s *Server) listOwnTokens(w http.ResponseWriter, r *http.Request) {
	toks, err := s.store.ListAPITokens(r.Context(), auth.PrincipalFrom(r.Context()).UserID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := make([]api.APIToken, len(toks))
	for i, t := range toks {
		out[i] = t.APIToken
		out[i].UserID = ""
	}
	writeJSON(w, http.StatusOK, out)
}

// listAllTokens handles GET /api/v1/admin/tokens: every non-ephemeral token, with userId.
func (s *Server) listAllTokens(w http.ResponseWriter, r *http.Request) {
	toks, err := s.store.ListAPITokens(r.Context(), "")
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := make([]api.APIToken, len(toks))
	for i, t := range toks {
		out[i] = t.APIToken
	}
	writeJSON(w, http.StatusOK, out)
}

// createOwnToken handles POST /api/v1/tokens: a token for the caller.
func (s *Server) createOwnToken(w http.ResponseWriter, r *http.Request) {
	var req api.CreateTokenRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	p := auth.PrincipalFrom(r.Context())
	s.createToken(w, r, auth.NewAPIToken{
		UserID: p.UserID, Name: req.Name, ExpiresIn: req.ExpiresIn, Actor: p.Actor(), IP: s.clientIP(r),
	})
}

// createToken creates t and answers 201 with the secret, shown this once.
func (s *Server) createToken(w http.ResponseWriter, r *http.Request, t auth.NewAPIToken) {
	tok, secret, err := s.auth.CreateAPIToken(r.Context(), t)
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, api.CodeConflict, fmt.Sprintf("you already have a token named %q; revoke it or pick another name", t.Name))
		return
	}
	if err != nil {
		s.writeAuthError(w, r, err)
		return
	}
	pub := tok.APIToken
	pub.UserID = ""
	writeJSON(w, http.StatusCreated, api.CreateTokenResponse{Token: pub, Secret: secret})
}

// revokeToken handles DELETE /api/v1/tokens/{id}. tokenOwnerOrAdmin has
// already checked that the caller may.
func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	err := s.auth.RevokeAPIToken(r.Context(), id, auth.PrincipalFrom(r.Context()).Actor(), s.clientIP(r))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("token %q not found", id))
	case err != nil:
		s.internalError(w, r, err)
	default:
		if s.meter != nil {
			// Best-effort (spec 12 §3.3): every call is authenticated by the
			// hub first, so the revoked token's LiteLLM key is unusable anyway.
			s.background.Add(1)
			go func() {
				defer s.background.Done()
				s.meter.DeleteTokenKey(context.WithoutCancel(r.Context()), id)
			}()
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
