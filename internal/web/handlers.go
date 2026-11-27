package web

import (
	"errors"
	"net/http"

	"logsense/internal/auth"
	"logsense/internal/logstore"
)

type authForm struct {
	Email  string
	Next   string
	Errors []string
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	next := safeRedirectTarget(r.URL.Query().Get("next"))
	if userFrom(r.Context()) != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusOK, "login.html", "Log in", authForm{Next: next})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	email := r.PostFormValue("email")
	next := safeRedirectTarget(r.PostFormValue("next"))

	user, err := s.auth.Authenticate(r.Context(), email, r.PostFormValue("password"))
	if err != nil {
		if !errors.Is(err, auth.ErrInvalidCredentials) {
			s.logger.Error("login failed", "err", err)
			s.renderError(w, r, http.StatusInternalServerError)
			return
		}
		s.logger.Info("failed login attempt")
		form := authForm{Email: email, Next: next, Errors: []string{err.Error()}}
		s.render(w, r, http.StatusUnauthorized, "login.html", "Log in", form)
		return
	}
	if !s.startSession(w, r, user) {
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) handleRegisterPage(w http.ResponseWriter, r *http.Request) {
	if userFrom(r.Context()) != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusOK, "register.html", "Create account", authForm{})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	email := r.PostFormValue("email")
	password := r.PostFormValue("password")

	var problems []string
	if password != r.PostFormValue("confirm_password") {
		problems = append(problems, "passwords do not match")
	}
	var user auth.User
	if len(problems) == 0 {
		var err error
		user, err = s.auth.Register(r.Context(), email, password)
		switch {
		case err == nil:
		case errors.Is(err, auth.ErrInvalidEmail), errors.Is(err, auth.ErrEmailTaken),
			errors.Is(err, auth.ErrPasswordTooShort), errors.Is(err, auth.ErrPasswordTooLong):
			problems = append(problems, err.Error())
		default:
			s.logger.Error("registration failed", "err", err)
			s.renderError(w, r, http.StatusInternalServerError)
			return
		}
	}
	if len(problems) > 0 {
		s.render(w, r, http.StatusBadRequest, "register.html", "Create account", authForm{Email: email, Errors: problems})
		return
	}

	s.logger.Info("user registered", "user_id", user.ID)
	if !s.startSession(w, r, user) {
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// startSession creates a fresh session (never reusing one supplied by the
// client, which prevents session fixation) and sets the cookie.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, user auth.User) bool {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = s.auth.DeleteSession(r.Context(), c.Value)
	}
	token, expires, err := s.auth.CreateSession(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("create session", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return false
	}
	s.setSessionCookie(w, token, expires)
	return true
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := s.auth.DeleteSession(r.Context(), c.Value); err != nil {
			s.logger.Error("delete session", "err", err)
		}
	}
	s.clearSessionCookie(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

type dashboardData struct {
	Counts        logstore.Counts
	RecentUploads []logstore.Upload
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	userID := userFrom(r.Context()).ID
	counts, err := s.logs.UserCounts(r.Context(), userID)
	if err != nil {
		s.logger.Error("dashboard counts", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	recent, err := s.logs.ListUploads(r.Context(), userID, 5)
	if err != nil {
		s.logger.Error("dashboard uploads", "err", err)
		s.renderError(w, r, http.StatusInternalServerError)
		return
	}
	s.render(w, r, http.StatusOK, "dashboard.html", "Dashboard", dashboardData{Counts: counts, RecentUploads: recent})
}
