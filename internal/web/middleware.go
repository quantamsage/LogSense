package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"logsense/internal/auth"
)

const (
	sessionCookie = "logsense_session"
	csrfCookie    = "logsense_csrf"
	csrfField     = "csrf_token"
	csrfHeader    = "X-CSRF-Token"
	maxFormBytes  = 1 << 20 // ordinary (non-upload) forms
)

type ctxKey int

const (
	userKey ctxKey = iota
	csrfKey
	csrfDeferredKey
)

// csrfDeferred reports whether the CSRF middleware left the token check to the
// handler (streaming multipart uploads, see csrfProtect).
func csrfDeferred(ctx context.Context) bool {
	d, _ := ctx.Value(csrfDeferredKey).(bool)
	return d
}

func userFrom(ctx context.Context) *auth.User {
	u, _ := ctx.Value(userKey).(*auth.User)
	return u
}

func csrfTokenFrom(ctx context.Context) string {
	t, _ := ctx.Value(csrfKey).(string)
	return t
}

// statusRecorder captures the response status for request logging.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		// Only the path is logged: query strings may carry user input.
		s.logger.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"bytes", rec.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

func (s *Server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.logger.Error("panic serving request", "path", r.URL.Path, "panic", v, "stack", string(debug.Stack()))
				s.renderError(w, r, http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// securityHeaders sets the headers every response carries: pages, errors,
// redirects, JSON, downloads and static files alike.
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; "+
				"object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
		if s.cookieSecure {
			// Cookies are Secure only behind HTTPS, so the site is HTTPS-only.
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// loadUser resolves the session cookie (if any) to a user and stores it in the
// request context. It never rejects a request; requireUser does that.
func (s *Server) loadUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(sessionCookie)
		if err == nil && c.Value != "" {
			user, err := s.auth.UserForSession(r.Context(), c.Value)
			switch {
			case err == nil:
				r = r.WithContext(context.WithValue(r.Context(), userKey, &user))
			case errors.Is(err, auth.ErrNoSession):
				s.clearSessionCookie(w) // expired or revoked
			default:
				s.logger.Error("session lookup failed", "err", err)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// requireUser redirects anonymous visitors to the login page.
func (s *Server) requireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if userFrom(r.Context()) == nil {
			target := "/login"
			if r.Method == http.MethodGet && r.URL.Path != "/" {
				target += "?next=" + url.QueryEscape(r.URL.RequestURI())
			}
			http.Redirect(w, r, target, http.StatusSeeOther)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// csrfProtect implements double-submit CSRF protection: every page gets a
// random token in a cookie, and state-changing requests must echo it in a form
// field or header. Cross-origin requests are also rejected by Origin header.
func (s *Server) csrfProtect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := ""
		if c, err := r.Cookie(csrfCookie); err == nil && validTokenFormat(c.Value) {
			token = c.Value
		}

		if !isSafeMethod(r.Method) {
			if !sameOrigin(r) {
				s.renderError(w, r, http.StatusForbidden)
				return
			}
			provided := r.Header.Get(csrfHeader)
			if !isMultipartUpload(r) {
				// Only the upload route takes large or multipart bodies. Every
				// other state-changing request is a small form: cap its body
				// whatever its content type, and refuse multipart, which
				// net/http would otherwise parse with a 32 MB memory budget.
				if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
					s.renderError(w, r, http.StatusUnsupportedMediaType)
					return
				}
				r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
			}
			if provided == "" && isMultipartUpload(r) {
				// Parsing the body here would buffer the whole file. The upload
				// handler instead requires csrf_token as the first multipart
				// part and checks it before reading the file.
				ctx := context.WithValue(r.Context(), csrfKey, token)
				ctx = context.WithValue(ctx, csrfDeferredKey, true)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
			if provided == "" && isURLEncodedForm(r) {
				if err := r.ParseForm(); err != nil {
					s.renderError(w, r, http.StatusBadRequest)
					return
				}
				provided = r.PostForm.Get(csrfField)
			}
			if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(provided)) != 1 {
				s.renderError(w, r, http.StatusForbidden)
				return
			}
		}

		if token == "" {
			token = newToken()
			http.SetCookie(w, &http.Cookie{
				Name: csrfCookie, Value: token, Path: "/",
				HttpOnly: true, Secure: s.cookieSecure, SameSite: http.SameSiteLaxMode,
			})
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), csrfKey, token)))
	})
}

func isSafeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// isMultipartUpload matches only the log upload endpoint: no other route
// accepts multipart bodies at all.
func isMultipartUpload(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/uploads" &&
		strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data")
}

func isURLEncodedForm(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded")
}

// sameOrigin rejects requests whose Origin (or, failing that, Referer) header
// names a different host. Requests without either header are allowed through
// to the token check (older clients, some privacy settings).
func sameOrigin(r *http.Request) bool {
	source := r.Header.Get("Origin")
	if source == "" {
		source = r.Header.Get("Referer")
	}
	if source == "" {
		return true
	}
	if source == "null" {
		return false
	}
	u, err := url.Parse(source)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

func newToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand failing is unrecoverable
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func validTokenFormat(t string) bool {
	if len(t) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(t)
	return err == nil
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", Expires: expires,
		HttpOnly: true, Secure: s.cookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.cookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

// safeRedirectTarget allows only local absolute paths, preventing open
// redirects such as ?next=//evil.example or ?next=https://evil.example.
func safeRedirectTarget(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return next
}
