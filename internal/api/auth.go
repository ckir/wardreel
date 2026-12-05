package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/ckir/wardreel/internal/auth"
)

type authStatusResponse struct {
	SetupRequired bool `json:"setup_required"`
	Authenticated bool `json:"authenticated"`
}

type setupRequest struct {
	Code     string `json:"code"`
	Password string `json:"password"`
}

type loginRequest struct {
	Password string `json:"password"`
}

type okResponse struct {
	OK bool `json:"ok"`
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	authenticated, err := s.auth.Authenticate(r)
	if err != nil {
		s.log.ErrorContext(r.Context(), "auth status check failed", "err", err)
		writeError(w, http.StatusInternalServerError, "authentication error")
		return
	}
	writeJSON(w, http.StatusOK, authStatusResponse{
		SetupRequired: s.auth.SetupRequired(),
		Authenticated: authenticated,
	})
}

func (s *Server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	var req setupRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	token, err := s.auth.Setup(r.Context(), r, req.Code, req.Password)
	if err != nil {
		s.writeAuthError(w, r, err)
		return
	}
	s.auth.SetSessionCookie(w, token)
	writeJSON(w, http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	token, err := s.auth.Login(r.Context(), r, req.Password)
	if err != nil {
		s.writeAuthError(w, r, err)
		return
	}
	s.auth.SetSessionCookie(w, token)
	writeJSON(w, http.StatusOK, okResponse{OK: true})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.auth.Logout(r); err != nil {
		s.log.ErrorContext(r.Context(), "logout failed", "err", err)
		writeError(w, http.StatusInternalServerError, "logout failed")
		return
	}
	s.auth.ClearSessionCookie(w)
	writeJSON(w, http.StatusOK, okResponse{OK: true})
}

func (s *Server) writeAuthError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, auth.ErrRateLimited):
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "rate limit exceeded; retry later")
	case errors.Is(err, auth.ErrSetupDisabled):
		writeError(w, http.StatusForbidden, "setup is disabled")
	case errors.Is(err, auth.ErrInvalidSetupCode):
		writeError(w, http.StatusUnauthorized, "invalid setup code")
	case errors.Is(err, auth.ErrInvalidCredentials):
		writeError(w, http.StatusUnauthorized, "invalid credentials")
	case errors.Is(err, auth.ErrPasswordTooShort):
		writeError(w, http.StatusBadRequest, "password is too short")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusRequestTimeout, "request canceled")
	default:
		s.log.ErrorContext(r.Context(), "auth operation failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}
