package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jcucci/openlede/internal/auth"
	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/store"
)

const (
	sessionCookieName          = "openlede_session"
	sessionTouchMinSpacing     = 5 * time.Minute
	maxAuthFormBytes           = 64 << 10
	defaultMaxConcurrentHashes = 4
)

// ConfigureAuth enables and validates authentication on Server.
// When cfg.Mode is empty, it defaults to "local". Set Mode to "none" to opt out explicitly.
func (s *Server) ConfigureAuth(cfg config.AuthConfig) error {
	if strings.TrimSpace(cfg.Mode) == "" {
		cfg.Mode = config.AuthModeLocal
	} else {
		cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	}
	if strings.TrimSpace(cfg.SessionTTL) == "" {
		cfg.SessionTTL = config.DefaultSessionTTL
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	tp, err := auth.ParseTrustedProxies(cfg.TrustedProxies)
	if err != nil {
		return err
	}
	s.Auth = cfg
	s.trustedProxies = tp
	if s.loginLimiter == nil {
		lim := auth.NewLoginRateLimiter()
		lim.NowFunc = s.now
		s.loginLimiter = lim
	}
	if s.hashSem == nil {
		s.hashSem = make(chan struct{}, defaultMaxConcurrentHashes)
	}
	return nil
}

func (s *Server) acquireHashSlot() (func(), bool) {
	if s == nil || s.hashSem == nil {
		return func() {}, true
	}
	select {
	case s.hashSem <- struct{}{}:
		return func() { <-s.hashSem }, true
	default:
		return nil, false
	}
}

func (s *Server) authMode() string {
	if s == nil {
		return config.AuthModeNone
	}
	mode := strings.ToLower(strings.TrimSpace(s.Auth.Mode))
	if mode == "" {
		return config.AuthModeNone
	}
	return mode
}

func (s *Server) authActive() bool {
	m := s.authMode()
	return m == config.AuthModeLocal || m == config.AuthModeProxy
}

func (s *Server) hashPassword(password string) (string, error) {
	if s != nil && s.passwordHasher != nil {
		return s.passwordHasher(password)
	}
	return auth.HashPassword(password)
}

func (s *Server) verifyDummyPassword(password string) {
	if s != nil && s.dummyVerifier != nil {
		s.dummyVerifier(password)
		return
	}
	auth.VerifyDummyPassword(password)
}

func (s *Server) isSecureSessionCookie(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	return s.trustedProxies != nil && s.trustedProxies.IsForwardedHTTPS(r)
}

func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode := s.authMode()
		if mode == config.AuthModeNone {
			next.ServeHTTP(w, r)
			return
		}

		// Always keep healthchecks and static assets accessible without authentication.
		if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}

		switch mode {
		case config.AuthModeLocal:
			s.serveLocalAuth(w, r, next)
		case config.AuthModeProxy:
			s.serveProxyAuth(w, r, next)
		default:
			http.Error(w, "invalid authentication configuration", http.StatusInternalServerError)
		}
	})
}

func (s *Server) serveLocalAuth(w http.ResponseWriter, r *http.Request, next http.Handler) {
	if s.Store == nil {
		http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}

	// Public local auth endpoints handle their own session state.
	switch r.URL.Path {
	case "/login", "/setup", "/logout":
		if user, _, err := s.authenticateSession(r); err == nil && user != nil {
			r = r.WithContext(WithUser(r.Context(), *user))
		}
		next.ServeHTTP(w, r)
		return
	}

	user, hadCookie, err := s.authenticateSession(r)
	if err != nil {
		s.internalError(w, "authenticate session", err)
		return
	}
	if user != nil {
		r = r.WithContext(WithUser(r.Context(), *user))
		next.ServeHTTP(w, r)
		return
	}
	if hadCookie {
		s.clearSessionCookie(w, r)
	}

	pwCount, err := s.Store.CountPasswordUsers(r.Context())
	if err != nil {
		s.internalError(w, "check local auth setup", err)
		return
	}
	if pwCount == 0 {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}

	target := "/login"
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if nextPath := safeRedirectTarget(r.URL.RequestURI(), ""); nextPath != "" && nextPath != "/" {
			target = "/login?next=" + url.QueryEscape(nextPath)
		}
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) authenticateSession(r *http.Request) (*store.User, bool, error) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return nil, false, nil
	}
	tokenHash := auth.HashSessionToken(c.Value)
	ctx := r.Context()
	sess, err := s.Store.GetSessionByTokenHash(ctx, tokenHash)
	if err != nil {
		return nil, true, err
	}
	if sess == nil {
		return nil, true, nil
	}
	now := s.now().UTC()
	if !sess.ExpiresAt.After(now) {
		_ = s.Store.DeleteSession(ctx, tokenHash)
		return nil, true, nil
	}
	user, err := s.Store.GetUser(ctx, sess.UserID)
	if err != nil {
		return nil, true, err
	}
	if user == nil || !user.Enabled {
		_ = s.Store.DeleteSession(ctx, tokenHash)
		return nil, true, nil
	}
	if now.Sub(sess.LastSeenAt) >= sessionTouchMinSpacing {
		_ = s.Store.TouchSession(ctx, tokenHash, now)
		_ = s.Store.TouchUserLastSeen(ctx, user.ID, now)
	}
	return user, true, nil
}

func (s *Server) issueSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	rawToken, tokenHash, err := auth.GenerateSessionToken()
	if err != nil {
		return err
	}
	now := s.now().UTC()
	ttl := s.Auth.SessionDuration()
	expiresAt := now.Add(ttl)

	if _, err := s.Store.CreateSession(r.Context(), store.Session{
		UserID:     userID,
		TokenHash:  tokenHash,
		CreatedAt:  now,
		ExpiresAt:  expiresAt,
		LastSeenAt: now,
	}); err != nil {
		return err
	}

	maxAge := int(ttl.Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    rawToken,
		Path:     "/",
		Expires:  expiresAt,
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isSecureSessionCookie(r),
	})
	return nil
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(0, 0).UTC(),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isSecureSessionCookie(r),
	})
}

func (s *Server) serveProxyAuth(w http.ResponseWriter, r *http.Request, next http.Handler) {
	if s.Store == nil {
		http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case "/login", "/setup", "/logout":
		http.NotFound(w, r)
		return
	}

	// Fail closed: reject any request whose TCP remote IP is not in auth.trusted_proxies.
	if s.trustedProxies == nil || !s.trustedProxies.ContainsRemoteAddr(r.RemoteAddr) {
		http.Error(w, "forbidden: request must originate from a trusted proxy", http.StatusForbidden)
		return
	}

	subject, email, displayName := readProxyIdentityHeaders(r, s.Auth.ProxyHeaders)
	if subject == "" || containsControlChars(subject) {
		http.Error(w, "unauthorized: missing proxy user identity header", http.StatusUnauthorized)
		return
	}
	if containsControlChars(email) {
		email = ""
	}
	if containsControlChars(displayName) {
		displayName = ""
	}

	user, err := s.resolveOrProvisionProxyUser(r.Context(), subject, email, displayName)
	if err != nil {
		s.internalError(w, "resolve proxy user", err)
		return
	}
	if user == nil || !user.Enabled {
		http.Error(w, "forbidden: user account is disabled", http.StatusForbidden)
		return
	}

	now := s.now().UTC()
	if user.LastSeenAt == nil || now.Sub(*user.LastSeenAt) >= sessionTouchMinSpacing {
		_ = s.Store.TouchUserLastSeen(r.Context(), user.ID, now)
	}

	r = r.WithContext(WithUser(r.Context(), *user))
	next.ServeHTTP(w, r)
}

func readProxyIdentityHeaders(r *http.Request, cfg config.ProxyHeadersConfig) (subject, email, displayName string) {
	userHdr := strings.TrimSpace(cfg.User)
	if userHdr == "" {
		userHdr = "Remote-User"
	}
	emailHdr := strings.TrimSpace(cfg.Email)
	if emailHdr == "" {
		emailHdr = "Remote-Email"
	}
	nameHdr := strings.TrimSpace(cfg.Name)
	if nameHdr == "" {
		nameHdr = "Remote-Name"
	}
	subject = strings.TrimSpace(r.Header.Get(userHdr))
	email = strings.TrimSpace(r.Header.Get(emailHdr))
	displayName = strings.TrimSpace(r.Header.Get(nameHdr))
	return subject, email, displayName
}

func containsControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func (s *Server) resolveOrProvisionProxyUser(ctx context.Context, subject, email, displayName string) (*store.User, error) {
	user, err := s.Store.GetUserBySubject(ctx, subject)
	if err != nil {
		return nil, err
	}
	if user != nil {
		return user, nil
	}

	if displayName == "" {
		displayName = subject
	}
	id, err := s.Store.CreateUser(ctx, store.User{
		ExternalSubject: subject,
		Email:           email,
		DisplayName:     displayName,
		Role:            store.UserRoleMember,
		Enabled:         true,
		CreatedAt:       s.now().UTC(),
	})
	if err != nil {
		if errors.Is(err, store.ErrUserConflict) {
			return s.Store.GetUserBySubject(ctx, subject)
		}
		return nil, err
	}
	return s.Store.GetUser(ctx, id)
}

func (s *Server) buildAuthPageBaseView(r *http.Request, pageTitle, returnTo string) baseView {
	return baseView{
		SiteTitle:  s.SiteTitle,
		PageTitle:  pageTitle,
		Theme:      readThemePreference(r),
		ReturnTo:   safeRedirectTarget(returnTo, "/"),
		AuthActive: s.authActive(),
		AuthMode:   s.authMode(),
		HideNav:    true,
	}
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.authMode() != config.AuthModeLocal {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	pwCount, err := s.Store.CountPasswordUsers(r.Context())
	if err != nil {
		s.internalError(w, "check setup status", err)
		return
	}
	if pwCount == 0 {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}

	nextTarget := safeRedirectTarget(r.URL.Query().Get("next"), "/")
	if _, ok := UserFromContext(r.Context()); ok {
		http.Redirect(w, r, nextTarget, http.StatusSeeOther)
		return
	}

	flash := ""
	if r.URL.Query().Get("logged_out") == "1" {
		flash = "You have been signed out."
	}
	s.renderLogin(w, r, http.StatusOK, "", nextTarget, "", flash)
}

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	if s.authMode() != config.AuthModeLocal {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	pwCount, err := s.Store.CountPasswordUsers(r.Context())
	if err != nil {
		s.internalError(w, "check setup status", err)
		return
	}
	if pwCount == 0 {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAuthFormBytes)
	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, r, http.StatusBadRequest, "", "/", "Invalid form submission.", "")
		return
	}

	rawUsername := strings.TrimSpace(r.FormValue("username"))
	rateUser := strings.ToLower(rawUsername)
	password := r.FormValue("password")
	nextTarget := safeRedirectTarget(r.FormValue("next"), "/")
	if nextTarget == "/login" || nextTarget == "/setup" || nextTarget == "/logout" {
		nextTarget = "/"
	}

	clientIP := s.trustedProxies.ClientIP(r)
	if s.loginLimiter != nil {
		if allowed, retryAfter := s.loginLimiter.Check(clientIP, rateUser); !allowed {
			secs := int(math.Ceil(retryAfter.Seconds()))
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			s.renderLogin(w, r, http.StatusTooManyRequests, rawUsername, nextTarget,
				"Too many failed sign-in attempts. Please wait a few minutes and try again.", "")
			return
		}
	}

	if rawUsername == "" || password == "" {
		if s.loginLimiter != nil {
			s.loginLimiter.RecordFailure(clientIP, rateUser)
		}
		s.renderLogin(w, r, http.StatusUnauthorized, rawUsername, nextTarget, "Invalid username or password.", "")
		return
	}

	releaseHash, acquired := s.acquireHashSlot()
	if !acquired {
		w.Header().Set("Retry-After", "2")
		s.renderLogin(w, r, http.StatusTooManyRequests, rawUsername, nextTarget,
			"Too many concurrent sign-in requests. Please try again in a moment.", "")
		return
	}

	// Re-check rate limit inside the bounded concurrency slot so bursts cannot slip past together.
	if s.loginLimiter != nil {
		if allowed, retryAfter := s.loginLimiter.Check(clientIP, rateUser); !allowed {
			releaseHash()
			secs := int(math.Ceil(retryAfter.Seconds()))
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			s.renderLogin(w, r, http.StatusTooManyRequests, rawUsername, nextTarget,
				"Too many failed sign-in attempts. Please wait a few minutes and try again.", "")
			return
		}
	}

	user, pwHash, err := s.Store.GetUserAuthBySubject(r.Context(), rawUsername)
	if err == nil && user == nil && rateUser != rawUsername {
		user, pwHash, err = s.Store.GetUserAuthBySubject(r.Context(), rateUser)
	}
	if err != nil {
		releaseHash()
		s.internalError(w, "lookup user for login", err)
		return
	}
	if user == nil || pwHash == "" {
		s.verifyDummyPassword(password)
		releaseHash()
		if s.loginLimiter != nil {
			s.loginLimiter.RecordFailure(clientIP, rateUser)
		}
		s.renderLogin(w, r, http.StatusUnauthorized, rawUsername, nextTarget, "Invalid username or password.", "")
		return
	}

	ok, err := auth.VerifyPassword(password, pwHash)
	releaseHash()
	if err != nil {
		log.Printf("warning: invalid stored password hash for user %d: %v", user.ID, err)
	}
	if err != nil || !ok {
		if s.loginLimiter != nil {
			s.loginLimiter.RecordFailure(clientIP, rateUser)
		}
		s.renderLogin(w, r, http.StatusUnauthorized, rawUsername, nextTarget, "Invalid username or password.", "")
		return
	}

	if !user.Enabled {
		if s.loginLimiter != nil {
			s.loginLimiter.RecordFailure(clientIP, rateUser)
		}
		s.renderLogin(w, r, http.StatusForbidden, rawUsername, nextTarget,
			"This account has been disabled. Contact your administrator.", "")
		return
	}

	if s.loginLimiter != nil {
		s.loginLimiter.ResetUsername(rateUser)
	}
	// Revoke any pre-existing session cookie carried on the request to avoid orphaned sessions.
	if prevCookie, err := r.Cookie(sessionCookieName); err == nil && strings.TrimSpace(prevCookie.Value) != "" {
		_ = s.Store.DeleteSession(r.Context(), auth.HashSessionToken(prevCookie.Value))
	}
	_, _ = s.Store.DeleteExpiredSessions(r.Context(), s.now().UTC())
	if err := s.issueSession(w, r, user.ID); err != nil {
		s.internalError(w, "create session", err)
		return
	}
	_ = s.Store.TouchUserLastSeen(r.Context(), user.ID, s.now().UTC())
	http.Redirect(w, r, nextTarget, http.StatusSeeOther)
}

func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, status int, username, nextTarget, errMsg, flash string) {
	data := struct {
		baseView
		Username string
		Next     string
		Error    string
	}{
		baseView: s.buildAuthPageBaseView(r, "Sign In", "/login"),
		Username: username,
		Next:     nextTarget,
		Error:    errMsg,
	}
	data.Flash = flash
	s.renderStatus(w, status, "login.html", data)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if s.authMode() != config.AuthModeLocal {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if c, err := r.Cookie(sessionCookieName); err == nil && strings.TrimSpace(c.Value) != "" {
		_ = s.Store.DeleteSession(r.Context(), auth.HashSessionToken(c.Value))
	}
	s.clearSessionCookie(w, r)
	http.Redirect(w, r, "/login?logged_out=1", http.StatusSeeOther)
}

func (s *Server) handleSetupPage(w http.ResponseWriter, r *http.Request) {
	if s.authMode() != config.AuthModeLocal {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	pwCount, err := s.Store.CountPasswordUsers(r.Context())
	if err != nil {
		s.internalError(w, "check setup status", err)
		return
	}
	if pwCount > 0 {
		if _, ok := UserFromContext(r.Context()); ok {
			http.Redirect(w, r, "/", http.StatusSeeOther)
		} else {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
		}
		return
	}
	s.renderSetup(w, r, http.StatusOK, "", "", "", "", "")
}

func (s *Server) handleSetupSubmit(w http.ResponseWriter, r *http.Request) {
	if s.authMode() != config.AuthModeLocal {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	pwCount, err := s.Store.CountPasswordUsers(r.Context())
	if err != nil {
		s.internalError(w, "check setup status", err)
		return
	}
	if pwCount > 0 {
		http.Error(w, "initial setup is already complete", http.StatusForbidden)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAuthFormBytes)
	if err := r.ParseForm(); err != nil {
		s.renderSetup(w, r, http.StatusBadRequest, "", "", "", "", "Invalid form submission.")
		return
	}

	rawUsername := r.FormValue("username")
	displayName := strings.TrimSpace(r.FormValue("display_name"))
	email := strings.TrimSpace(r.FormValue("email"))
	timezone := strings.TrimSpace(r.FormValue("timezone"))
	password := r.FormValue("password")
	confirm := r.FormValue("password_confirm")

	username, err := auth.NormalizeUsername(rawUsername)
	if err != nil {
		s.renderSetup(w, r, http.StatusBadRequest, rawUsername, displayName, email, timezone, err.Error())
		return
	}
	if err := auth.ValidatePassword(password); err != nil {
		s.renderSetup(w, r, http.StatusBadRequest, username, displayName, email, timezone, err.Error())
		return
	}
	if password != confirm {
		s.renderSetup(w, r, http.StatusBadRequest, username, displayName, email, timezone, "Passwords do not match.")
		return
	}
	if timezone != "" {
		if _, tzErr := time.LoadLocation(strings.TrimPrefix(timezone, ":")); tzErr != nil {
			s.renderSetup(w, r, http.StatusBadRequest, username, displayName, email, timezone,
				fmt.Sprintf("Invalid IANA timezone %q (example: America/New_York).", timezone))
			return
		}
	}
	if displayName == "" {
		displayName = username
	}

	releaseHash, acquired := s.acquireHashSlot()
	if !acquired {
		w.Header().Set("Retry-After", "2")
		s.renderSetup(w, r, http.StatusTooManyRequests, username, displayName, email, timezone,
			"Server is busy processing authentication requests. Please try again in a moment.")
		return
	}
	pwHash, err := s.hashPassword(password)
	releaseHash()
	if err != nil {
		s.internalError(w, "hash setup password", err)
		return
	}

	adminID, err := s.Store.BootstrapLocalAdmin(r.Context(), store.User{
		ExternalSubject: username,
		DisplayName:     displayName,
		Email:           email,
		Role:            store.UserRoleAdmin,
		Timezone:        timezone,
		Enabled:         true,
	}, pwHash)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrSetupAlreadyComplete):
			http.Error(w, "initial setup is already complete", http.StatusForbidden)
		case errors.Is(err, store.ErrUserConflict):
			s.renderSetup(w, r, http.StatusConflict, username, displayName, email, timezone, "That username is already in use.")
		case errors.Is(err, store.ErrInvalidUser):
			s.renderSetup(w, r, http.StatusBadRequest, username, displayName, email, timezone, err.Error())
		default:
			s.internalError(w, "bootstrap local admin", err)
		}
		return
	}

	if err := s.issueSession(w, r, adminID); err != nil {
		s.internalError(w, "create initial admin session", err)
		return
	}
	_ = s.Store.TouchUserLastSeen(r.Context(), adminID, s.now().UTC())
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) renderSetup(w http.ResponseWriter, r *http.Request, status int, username, displayName, email, timezone, errMsg string) {
	data := struct {
		baseView
		Username    string
		DisplayName string
		Email       string
		Timezone    string
		Error       string
		MinPWLen    int
	}{
		baseView:    s.buildAuthPageBaseView(r, "Initial Setup", "/setup"),
		Username:    username,
		DisplayName: displayName,
		Email:       email,
		Timezone:    timezone,
		Error:       errMsg,
		MinPWLen:    auth.MinPasswordLength,
	}
	s.renderStatus(w, status, "setup.html", data)
}
