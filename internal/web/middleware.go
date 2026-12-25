package web

import (
	"context"
	"crypto/subtle"
	"errors"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"norisk/internal/domain"
	"norisk/internal/storage"
)

type sessionContextKey struct{}

const (
	maxMultipartMemoryBytes = 41 << 20 // 41 MiB: keeps two <=20 MiB dual-CSV uploads in memory without disk temp files (152-FZ).
	maxFormBodyBytes        = 64 << 10 // 64 KiB cap for all non-multipart POST endpoints.
)

var errMultipartUnsupported = errors.New("multipart/form-data is not supported on this endpoint")

// SessionFromContext returns the authenticated session stored in the request context.
func SessionFromContext(ctx context.Context) (Session, bool) {
	sess, ok := ctx.Value(sessionContextKey{}).(Session)
	return sess, ok
}

func withSessionContext(ctx context.Context, sess Session) context.Context {
	return context.WithValue(ctx, sessionContextKey{}, sess)
}

// securityHeadersMiddleware applies baseline security headers (and Cache-Control: no-store by default)
// to all responses; static assets override Cache-Control in newStaticHandler.
func (s *Server) securityHeadersMiddleware(next http.Handler) http.Handler {
	const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; form-action 'self'; frame-ancestors 'none'; base-uri 'self'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", csp)
		h.Set("Cache-Control", "no-store")
		if s.isSecureRequest(r) {
			h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		if !s.cfg.PublicLanding {
			h.Set("X-Robots-Tag", "noindex, nofollow")
		}
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && s.cfg.PublicLanding {
			if origin := s.publicOrigin(); origin != "" {
				if u, err := url.Parse(origin); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
					originHost := strings.ToLower(u.Hostname())
					if originHost != "" && !strings.HasPrefix(originHost, "www.") && strings.EqualFold(extractHostname(r.Host), "www."+originHost) {
						target := origin + "/" + strings.TrimLeft(r.URL.Path, "/")
						if r.URL.RawQuery != "" {
							target += "?" + r.URL.RawQuery
						}
						http.Redirect(w, r, target, http.StatusMovedPermanently)
						return
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// requireAuth verifies that the request carries a valid authenticated session cookie.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		sess, ok := s.sessionFromRequest(r)
		if !ok || !sess.Authenticated {
			if isUnauthenticatedAPIOrMutating(r) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		if !s.cfg.DemoMode && sess.UserID > 0 && s.db != nil {
			user, err := storage.GetUserByID(r.Context(), s.db, sess.UserID)
			if err != nil {
				if errors.Is(err, storage.ErrUserNotFound) {
					s.sessions.Delete(sess.ID)
					s.clearSessionCookie(w, r)
					if isUnauthenticatedAPIOrMutating(r) {
						http.Error(w, "Unauthorized", http.StatusUnauthorized)
						return
					}
					http.Redirect(w, r, "/login", http.StatusSeeOther)
					return
				}
				s.logger.Error("verify active user session failed", "user_id", sess.UserID, "err", err)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
			if !user.IsActive || user.SessionVersion != sess.SessionVersion {
				s.sessions.Delete(sess.ID)
				s.clearSessionCookie(w, r)
				if isUnauthenticatedAPIOrMutating(r) {
					http.Error(w, "Unauthorized", http.StatusUnauthorized)
					return
				}
				http.Redirect(w, r, "/login", http.StatusSeeOther)
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(withSessionContext(r.Context(), sess)))
	})
}

// requireRoles enforces server-side RBAC role authorization and logs role_denied to audit_log.
func (s *Server) requireRoles(allowedRoles ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sess, ok := SessionFromContext(r.Context())
			if !ok || !sess.Authenticated {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
			if s.cfg.DemoMode {
				next.ServeHTTP(w, r)
				return
			}
			role := effectiveSessionRole(sess)
			if slices.Contains(allowedRoles, role) {
				next.ServeHTTP(w, r)
				return
			}
			s.denyRole(w, r, sess, strings.Join(allowedRoles, ","))
		})
	}
}

// requireAdminOwner restricts /admin/* strictly to authenticated non-demo owners.
func (s *Server) requireAdminOwner(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess, ok := SessionFromContext(r.Context())
		if !ok || !sess.Authenticated {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if s.cfg.DemoMode {
			s.renderForbidden(w, r, "Раздел администрирования недоступен в демо-режиме.")
			return
		}
		if effectiveSessionRole(sess) != storage.RoleOwner {
			s.denyRole(w, r, sess, storage.RoleOwner)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func effectiveSessionRole(sess Session) string {
	if sess.Role == "" {
		return storage.RoleOwner
	}
	return sess.Role
}

func (s *Server) denyRole(w http.ResponseWriter, r *http.Request, sess Session, required string) {
	s.recordAudit(r.Context(), sess, "role_denied", nil, map[string]any{
		"path":     r.URL.Path,
		"method":   r.Method,
		"required": required,
	})
	s.renderForbidden(w, r, "Недостаточно прав для выполнения этого действия.")
}

func (s *Server) renderForbidden(w http.ResponseWriter, r *http.Request, msg string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead || isHTMX(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	s.renderErrorPage(w, r, http.StatusForbidden, "Доступ запрещён", msg)
}

// requireCSRF enforces Origin/Referer, per-route body limits/media-type guards,
// and constant-time session CSRF token validation on all state-changing requests.
func (s *Server) requireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isSafeMethod(r.Method) {
			next.ServeHTTP(w, r)
			return
		}

		sess, ok := SessionFromContext(r.Context())
		if !ok {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		if !s.validateOriginOrReferer(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		// Demo-mode guards run BEFORE any body/multipart parsing to prevent buffering uploads in RAM.
		if r.URL.Path == "/import" && s.cfg.DemoMode {
			if hdr := strings.TrimSpace(r.Header.Get("X-CSRF-Token")); hdr != "" && tokensMatch(sess.CSRFToken, hdr) {
				next.ServeHTTP(w, r)
				return
			}
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if (r.URL.Path == "/demo/load" || r.URL.Path == "/demo/advance" || r.URL.Path == "/demo/reset") && !s.cfg.DemoMode {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		mediaType := requestMediaType(r)
		allowMultipart := !s.cfg.DemoMode && r.URL.Path == "/import"
		if mediaType == "multipart/form-data" && !allowMultipart {
			http.Error(w, "Unsupported Media Type", http.StatusUnsupportedMediaType)
			return
		}

		if allowMultipart && mediaType == "multipart/form-data" {
			release, ok := s.tryAcquireImportSem(w, r, sess)
			if !ok {
				return
			}
			defer release()

			r.Body = http.MaxBytesReader(w, r.Body, maxMultipartMemoryBytes)
			defer func() {
				if r.MultipartForm != nil {
					_ = r.MultipartForm.RemoveAll()
				}
			}()
		} else {
			r.Body = http.MaxBytesReader(w, r.Body, maxFormBodyBytes)
		}

		provided, err := extractCSRFToken(r, allowMultipart)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				if allowMultipart && r.URL.Path == "/import" {
					s.renderImportOutcome(w, r, sess, http.StatusUnprocessableEntity, importResultView{
						Kind: "validation_error",
						Errors: []domain.FieldError{{
							Row:     0,
							Field:   "file",
							Code:    "file_too_large",
							Message: "Файл превышает максимально допустимый размер 20 МБ",
						}},
					})
					return
				}
				http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
				return
			}
			if errors.Is(err, errMultipartUnsupported) {
				http.Error(w, "Unsupported Media Type", http.StatusUnsupportedMediaType)
				return
			}
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if !tokensMatch(sess.CSRFToken, provided) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// protected chains requireAuth followed by requireCSRF.
func (s *Server) protected(h http.Handler) http.Handler {
	return s.requireAuth(s.requireCSRF(h))
}

// protectedWithRoles checks auth, Origin/Referer, and RBAC roles BEFORE requireCSRF
// so unauthorized roles on multipart routes (e.g. POST /import) are rejected before reading body or acquiring importSem.
func (s *Server) protectedWithRoles(h http.Handler, allowedRoles ...string) http.Handler {
	return s.requireAuth(s.requireOriginCheck(s.requireRoles(allowedRoles...)(s.requireCSRF(h))))
}

func (s *Server) requireOriginCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isSafeMethod(r.Method) && !s.validateOriginOrReferer(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) sessionFromRequest(r *http.Request) (Session, bool) {
	c, err := r.Cookie(SessionCookieName)
	if err != nil || c.Value == "" {
		return Session{}, false
	}
	return s.sessions.Get(c.Value)
}

func (s *Server) isSecureRequest(r *http.Request) bool {
	if s.cfg.CookieSecure || r.TLS != nil {
		return true
	}
	remoteStr := clientIPFromRemoteAddr(r)
	remoteAddr, err := netip.ParseAddr(remoteStr)
	if err != nil {
		return false
	}
	remoteAddr = remoteAddr.Unmap()
	if len(s.cfg.TrustedProxies) == 0 || !isTrustedProxy(remoteAddr, s.cfg.TrustedProxies) {
		return false
	}
	vals := r.Header.Values("X-Forwarded-Proto")
	var proto string
	for i := len(vals) - 1; i >= 0; i-- {
		if trimmed := strings.TrimSpace(vals[i]); trimmed != "" {
			proto = trimmed
			break
		}
	}
	if idx := strings.LastIndexByte(proto, ','); idx >= 0 {
		proto = strings.TrimSpace(proto[idx+1:])
	}
	return strings.EqualFold(proto, "https")
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, sess Session) {
	maxAge := int(timeUntilExpiry(sess))
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    sess.ID,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isSecureRequest(r),
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isSecureRequest(r),
	})
}

func timeUntilExpiry(sess Session) int64 {
	secs := int64(sess.ExpiresAt.Sub(sess.CreatedAt).Seconds())
	if secs < 0 {
		return 0
	}
	return secs
}

func isSafeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

func isUnauthenticatedAPIOrMutating(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("HX-Request")), "true") {
		return true
	}
	return r.Method != http.MethodGet && r.Method != http.MethodHead
}

func (s *Server) validateOriginOrReferer(r *http.Request) bool {
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		return s.isAllowedOrigin(r, origin)
	}
	if referer := strings.TrimSpace(r.Header.Get("Referer")); referer != "" {
		return s.isAllowedOrigin(r, referer)
	}
	return true
}

func (s *Server) isAllowedOrigin(r *http.Request, raw string) bool {
	if strings.EqualFold(raw, "null") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}

	normalized := scheme + "://" + strings.ToLower(u.Host)
	if slices.Contains(s.cfg.TrustedOrigins, normalized) {
		return true
	}

	if !strings.EqualFold(u.Host, r.Host) {
		return false
	}
	if s.isSecureRequest(r) && scheme != "https" {
		return false
	}
	return true
}

func requestMediaType(r *http.Request) string {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return ""
	}
	mediaType, _, _ := mime.ParseMediaType(ct)
	return strings.ToLower(mediaType)
}

func extractCSRFToken(r *http.Request, allowMultipart bool) (string, error) {
	if hdr := strings.TrimSpace(r.Header.Get("X-CSRF-Token")); hdr != "" {
		return hdr, nil
	}

	mediaType := requestMediaType(r)
	switch mediaType {
	case "multipart/form-data":
		if !allowMultipart {
			return "", errMultipartUnsupported
		}
		if err := r.ParseMultipartForm(maxMultipartMemoryBytes); err != nil {
			return "", err
		}
	default:
		if err := r.ParseForm(); err != nil {
			return "", err
		}
	}

	if v := strings.TrimSpace(r.PostFormValue("csrf_token")); v != "" {
		return v, nil
	}
	return strings.TrimSpace(r.PostFormValue("_csrf")), nil
}

func tokensMatch(expected, provided string) bool {
	if expected == "" || provided == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) == 1
}
