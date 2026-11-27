package server

import (
	"errors"
	"net/http"

	"github.com/jxdn/gpucloud-api/api"

	"github.com/jxdn/gpucloud-hub/internal/auth"
	"github.com/jxdn/gpucloud-hub/internal/store"
)

// Auth API (doc 10 §11): login, token-with-password, logout, me, password.

// listProviders handles GET /api/v1/auth/providers (public).
func (s *Server) listProviders(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.auth.Providers())
}

// login handles POST /api/v1/auth/login (public): a new session in the
// hub_session cookie and the user in the body.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req api.LoginRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	meta := s.loginMeta(r)
	u, err := s.auth.LoginPassword(r.Context(), req.Provider, req.Username, req.Password, meta)
	if err != nil {
		s.writeAuthError(w, r, err)
		return
	}
	id, err := s.auth.CreateSession(r.Context(), u.ID, meta)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	http.SetCookie(w, s.auth.SessionCookie(id))
	writeJSON(w, http.StatusOK, api.LoginResponse{User: u.User})
}

// createTokenWithPassword handles POST /api/v1/auth/token (public), used by
// hubctl login: an API token for a username and password, no cookie. A user
// who must change their password is refused (doc 10 §4.3).
func (s *Server) createTokenWithPassword(w http.ResponseWriter, r *http.Request) {
	var req api.CreateTokenWithPasswordRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, api.CodeValidation, err.Error())
		return
	}
	expiresIn := req.ExpiresIn
	if expiresIn == "" {
		expiresIn = s.passwordTokenDefault()
	}
	// Check the lifetime before the credentials, so a request that can't
	// succeed costs neither a password check nor a rate-limit token.
	if _, err := s.auth.ResolveTokenTTL(expiresIn); err != nil {
		s.writeAuthError(w, r, err)
		return
	}
	meta := s.loginMeta(r)
	u, err := s.auth.LoginPassword(r.Context(), req.Provider, req.Username, req.Password, meta)
	if err != nil {
		s.writeAuthError(w, r, err)
		return
	}
	if u.MustChangePassword {
		writeError(w, http.StatusForbidden, api.CodePasswordChangeRequired,
			"you must change your password in the portal before creating API tokens")
		return
	}
	s.createToken(w, r, auth.NewAPIToken{
		UserID: u.ID, Name: req.TokenName, ExpiresIn: expiresIn,
		Actor: store.UserActor(u.ProviderID, u.Username), IP: meta.IP,
	})
}

// passwordTokenDefault is the lifetime of a token from POST /auth/token
// without expiresIn: 720h (doc 10 §11), or the hub's default when its
// maximum is shorter than that.
func (s *Server) passwordTokenDefault() string {
	if api.DefaultPasswordTokenExpiresIn > s.cfg.TokenMaxTTL {
		return ""
	}
	return api.DefaultPasswordTokenExpiresIn.String()
}

// logout handles POST /api/v1/auth/logout (sessions only): deletes the
// session and clears the cookie.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if err := s.auth.Logout(r.Context(), auth.PrincipalFrom(r.Context()), s.clientIP(r)); err != nil {
		s.writeAuthError(w, r, err)
		return
	}
	http.SetCookie(w, auth.ClearSessionCookie())
	w.WriteHeader(http.StatusNoContent)
}

// me handles GET /api/v1/auth/me: the signed-in user.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	p := auth.PrincipalFrom(r.Context())
	u, err := s.store.GetUser(r.Context(), p.UserID)
	switch {
	case errors.Is(err, store.ErrNotFound): // deleted since authentication
		s.writeAuthError(w, r, auth.ErrUnauthenticated)
	case err != nil:
		s.internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, u.User)
	}
}

// changePassword handles POST /api/v1/auth/password (sessions of local users):
// wrong current password 401 invalid_credentials, policy failures 400.
func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	var req api.ChangePasswordRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	err := s.auth.ChangePassword(r.Context(), auth.PrincipalFrom(r.Context()), req.CurrentPassword, req.NewPassword, s.clientIP(r))
	if err != nil {
		s.writeAuthError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) loginMeta(r *http.Request) auth.LoginMeta {
	return auth.LoginMeta{IP: s.clientIP(r), UserAgent: r.UserAgent()}
}
