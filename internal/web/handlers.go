package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"logsense/internal/auth"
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
	ip := clientIP(r)

	// Throttled attempts are refused before the password is checked, with
	// the same answer whether or not the account exists.
	if blocked, wait := s.throttle.loginBlocked(email, ip); blocked {
		s.logger.Warn("login throttled")
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		form := authForm{Email: email, Next: next, Errors: []string{
			fmt.Sprintf("Too many failed login attempts. Try again in %d minute%s.", retryMinutes(wait), plural(retryMinutes(wait)))}}
		s.render(w, r, http.StatusTooManyRequests, "login.html", "Log in", form)
		return
	}

	user, err := s.auth.Authenticate(r.Context(), email, r.PostFormValue("password"))
	if err != nil {
		if !errors.Is(err, auth.ErrInvalidCredentials) {
			s.logger.Error("login failed", "err", err)
			s.renderError(w, r, http.StatusInternalServerError)
			return
		}
		s.throttle.loginFailed(email, ip)
		s.logger.Info("failed login attempt")
		form := authForm{Email: email, Next: next, Errors: []string{err.Error()}}
		s.render(w, r, http.StatusUnauthorized, "login.html", "Log in", form)
		return
	}
	s.throttle.loginSucceeded(email, ip)
	if !s.startSession(w, r, user) {
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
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
	ip := clientIP(r)
	if blocked, wait := s.throttle.register.blocked(ip); blocked {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.render(w, r, http.StatusTooManyRequests, "register.html", "Create account", authForm{Email: email,
			Errors: []string{fmt.Sprintf("Too many accounts were created from your network. Try again in %d minutes.", retryMinutes(wait))}})
		return
	}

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

	s.throttle.register.add(ip)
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
	// A new CSRF token for the new session, so a token planted before login
	// (for example by a sibling subdomain) is useless afterwards.
	http.SetCookie(w, &http.Cookie{
		Name: csrfCookie, Value: newToken(), Path: "/",
		HttpOnly: true, Secure: s.cookieSecure, SameSite: http.SameSiteLaxMode,
	})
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
