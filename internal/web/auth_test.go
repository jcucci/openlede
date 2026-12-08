package web

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/auth"
	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/store"
)

func fastTestPasswordHasher(pw string) (string, error) {
	return auth.HashPasswordWithParams(pw, auth.Argon2Params{
		Memory:      8 * 1024,
		Iterations:  1,
		Parallelism: 1,
		SaltLength:  16,
		KeyLength:   32,
	})
}

func newAuthTestServer(t *testing.T, st store.Repository, authCfg config.AuthConfig, nowPtr *time.Time) (*Server, http.Handler) {
	t.Helper()
	srv, err := NewServer("Family OpenLede", st, nil, context.Background(), nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if nowPtr != nil {
		srv.nowFunc = func() time.Time { return *nowPtr }
	}
	srv.passwordHasher = fastTestPasswordHasher
	srv.dummyVerifier = func(string) {}
	if err := srv.ConfigureAuth(authCfg); err != nil {
		t.Fatalf("ConfigureAuth: %v", err)
	}
	return srv, srv.Handler()
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestAuthModeNoneOptOutAndDefaultLocal(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Empty AuthConfig defaults to local auth (redirecting to /setup when 0 password users exist).
	_, hDefault := newAuthTestServer(t, st, config.AuthConfig{}, nil)
	defRec := httptest.NewRecorder()
	hDefault.ServeHTTP(defRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if defRec.Code != http.StatusSeeOther || defRec.Header().Get("Location") != "/setup" {
		t.Fatalf("empty AuthConfig expected default local auth redirect -> /setup, got %d -> %q", defRec.Code, defRec.Header().Get("Location"))
	}

	// Explicit auth.mode: none disables auth completely.
	_, h := newAuthTestServer(t, st, config.AuthConfig{Mode: config.AuthModeNone}, nil)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / in none mode expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "Sign out") || strings.Contains(body, `href="/admin/users"`) {
		t.Errorf("auth.mode=none must not render Sign out or Admin nav links")
	}

	for _, path := range []string{"/login", "/setup", "/admin/users"} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
		if r.Code != http.StatusNotFound {
			t.Errorf("GET %s in none mode expected 404, got %d", path, r.Code)
		}
	}
}

func TestLocalAuthBootstrapLoginLogoutExpiryAndCSRF(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Pre-seed a source on sentinel user 1 to verify single-user data survives bootstrap.
	if _, err := st.AddSource(ctx, store.Source{
		Name:    "Existing Local Feed",
		URL:     "https://existing.example/rss.xml",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)
	_, h := newAuthTestServer(t, st, config.AuthConfig{
		Mode:           config.AuthModeLocal,
		SessionTTL:     "2h",
		TrustedProxies: config.StringList{"127.0.0.1/32"},
	}, &now)

	// 1. /healthz and /static/* remain accessible without authentication.
	healthRec := httptest.NewRecorder()
	h.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if healthRec.Code != http.StatusOK {
		t.Fatalf("GET /healthz expected 200, got %d", healthRec.Code)
	}
	var healthPayload map[string]any
	if err := json.Unmarshal(healthRec.Body.Bytes(), &healthPayload); err != nil || healthPayload["status"] != "ok" {
		t.Fatalf("unexpected /healthz payload: %q (%v)", healthRec.Body.String(), err)
	}
	staticRec := httptest.NewRecorder()
	h.ServeHTTP(staticRec, httptest.NewRequest(http.MethodGet, "/static/style.css", nil))
	if staticRec.Code != http.StatusOK {
		t.Fatalf("GET /static/style.css expected 200, got %d", staticRec.Code)
	}

	// 2. With 0 password users, GET / and GET /login redirect to /setup.
	homeRec := httptest.NewRecorder()
	h.ServeHTTP(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if homeRec.Code != http.StatusSeeOther || homeRec.Header().Get("Location") != "/setup" {
		t.Fatalf("GET / before setup expected 303 -> /setup, got %d -> %q", homeRec.Code, homeRec.Header().Get("Location"))
	}
	loginRec := httptest.NewRecorder()
	h.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if loginRec.Code != http.StatusSeeOther || loginRec.Header().Get("Location") != "/setup" {
		t.Fatalf("GET /login before setup expected 303 -> /setup, got %d -> %q", loginRec.Code, loginRec.Header().Get("Location"))
	}

	// 3. POST /setup validation rejects mismatched/short passwords and cross-origin CSRF.
	csrfReq := httptest.NewRequest(http.MethodPost, "http://192.168.1.50:8080/setup", strings.NewReader(url.Values{
		"username": {"alice"}, "password": {"family-pass-123"}, "password_confirm": {"family-pass-123"},
	}.Encode()))
	csrfReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	csrfReq.Header.Set("Origin", "https://evil.example")
	csrfRec := httptest.NewRecorder()
	h.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST /setup expected 403 CSRF rejection, got %d", csrfRec.Code)
	}

	badSetup := httptest.NewRequest(http.MethodPost, "http://192.168.1.50:8080/setup", strings.NewReader(url.Values{
		"username": {"alice"}, "password": {"short"}, "password_confirm": {"short"},
	}.Encode()))
	badSetup.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badSetup.Header.Set("Origin", "http://192.168.1.50:8080")
	badSetupRec := httptest.NewRecorder()
	h.ServeHTTP(badSetupRec, badSetup)
	if badSetupRec.Code != http.StatusBadRequest {
		t.Fatalf("short password POST /setup expected 400, got %d", badSetupRec.Code)
	}

	// 4. Valid first-run POST /setup on LAN HTTP creates admin, hashes password with Argon2id,
	// stores SHA-256 session hash (not raw token), and sets HttpOnly SameSite=Lax Secure=false cookie.
	setupForm := url.Values{
		"username":         {"Alice"},
		"display_name":     {"Alice Family"},
		"email":            {"alice@home.arpa"},
		"timezone":         {"America/New_York"},
		"password":         {"super-secret-pass"},
		"password_confirm": {"super-secret-pass"},
	}
	setupReq := httptest.NewRequest(http.MethodPost, "http://192.168.1.50:8080/setup", strings.NewReader(setupForm.Encode()))
	setupReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	setupReq.Header.Set("Origin", "http://192.168.1.50:8080")
	setupRec := httptest.NewRecorder()
	h.ServeHTTP(setupRec, setupReq)
	if setupRec.Code != http.StatusSeeOther || setupRec.Header().Get("Location") != "/" {
		t.Fatalf("POST /setup expected 303 -> /, got %d -> %q (%s)", setupRec.Code, setupRec.Header().Get("Location"), setupRec.Body.String())
	}
	sessCookie := findCookie(setupRec.Result().Cookies(), sessionCookieName)
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatalf("expected %s cookie after /setup", sessionCookieName)
	}
	if !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteLaxMode || sessCookie.Secure {
		t.Errorf("unexpected LAN HTTP session cookie attributes: %+v", sessCookie)
	}

	// Verify password stored as Argon2id PHC and raw session token is NOT stored in DB.
	aliceUser, pwHash, err := st.GetUserAuthBySubject(ctx, "alice")
	if err != nil || aliceUser == nil || !strings.HasPrefix(pwHash, "$argon2id$v=19$") || strings.Contains(pwHash, "super-secret-pass") {
		t.Fatalf("expected Argon2id PHC hash for alice, got user=%+v hash=%q err=%v", aliceUser, pwHash, err)
	}
	if rawLookup, _ := st.GetSessionByTokenHash(ctx, sessCookie.Value); rawLookup != nil {
		t.Fatalf("raw session token must never be stored in sessions table")
	}
	if hashLookup, _ := st.GetSessionByTokenHash(ctx, auth.HashSessionToken(sessCookie.Value)); hashLookup == nil || hashLookup.UserID != aliceUser.ID {
		t.Fatalf("expected SHA-256 hashed session token stored for alice, got %+v", hashLookup)
	}

	// Verify second /setup attempt is blocked.
	secondSetup := httptest.NewRequest(http.MethodPost, "http://192.168.1.50:8080/setup", strings.NewReader(setupForm.Encode()))
	secondSetup.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	secondSetup.Header.Set("Origin", "http://192.168.1.50:8080")
	secondSetupRec := httptest.NewRecorder()
	h.ServeHTTP(secondSetupRec, secondSetup)
	if secondSetupRec.Code != http.StatusForbidden {
		t.Fatalf("second POST /setup expected 403, got %d", secondSetupRec.Code)
	}

	// 5. Authenticated GET /sources shows Alice's preserved feed, display name, Admin link, and Sign out.
	srcReq := httptest.NewRequest(http.MethodGet, "/sources", nil)
	srcReq.AddCookie(sessCookie)
	srcRec := httptest.NewRecorder()
	h.ServeHTTP(srcRec, srcReq)
	if srcRec.Code != http.StatusOK {
		t.Fatalf("authenticated GET /sources expected 200, got %d", srcRec.Code)
	}
	srcBody := srcRec.Body.String()
	for _, want := range []string{"Existing Local Feed", "Alice Family", `href="/admin/users"`, "Sign out"} {
		if !strings.Contains(srcBody, want) {
			t.Errorf("authenticated /sources missing %q", want)
		}
	}

	// 6. Cross-origin POST /logout is blocked by CSRF; same-origin POST /logout revokes session.
	badLogout := httptest.NewRequest(http.MethodPost, "http://192.168.1.50:8080/logout", nil)
	badLogout.Header.Set("Origin", "https://evil.example")
	badLogout.AddCookie(sessCookie)
	badLogoutRec := httptest.NewRecorder()
	h.ServeHTTP(badLogoutRec, badLogout)
	if badLogoutRec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST /logout expected 403, got %d", badLogoutRec.Code)
	}

	logoutReq := httptest.NewRequest(http.MethodPost, "http://192.168.1.50:8080/logout", nil)
	logoutReq.Header.Set("Origin", "http://192.168.1.50:8080")
	logoutReq.AddCookie(sessCookie)
	logoutRec := httptest.NewRecorder()
	h.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusSeeOther || logoutRec.Header().Get("Location") != "/login?logged_out=1" {
		t.Fatalf("POST /logout expected 303 -> /login?logged_out=1, got %d -> %q", logoutRec.Code, logoutRec.Header().Get("Location"))
	}
	if oldSess, _ := st.GetSessionByTokenHash(ctx, auth.HashSessionToken(sessCookie.Value)); oldSess != nil {
		t.Fatalf("expected session deleted from DB on logout")
	}

	// Reusing logged-out cookie redirects to /login?next=/sources.
	staleReq := httptest.NewRequest(http.MethodGet, "/sources", nil)
	staleReq.AddCookie(sessCookie)
	staleRec := httptest.NewRecorder()
	h.ServeHTTP(staleRec, staleReq)
	if staleRec.Code != http.StatusSeeOther || staleRec.Header().Get("Location") != "/login?next=%2Fsources" {
		t.Fatalf("stale cookie GET /sources expected 303 -> /login?next=%%2Fsources, got %d -> %q", staleRec.Code, staleRec.Header().Get("Location"))
	}

	// 7. POST /login behind trusted HTTPS proxy sets Secure=true; untrusted X-Forwarded-Proto leaves Secure=false; direct TLS sets Secure=true.
	postLogin := func(remoteAddr, fwdProto string, useTLS bool, password string) *httptest.ResponseRecorder {
		form := url.Values{"username": {"alice"}, "password": {password}, "next": {"/sources"}}
		req := httptest.NewRequest(http.MethodPost, "http://news.home.arpa/login", strings.NewReader(form.Encode()))
		req.RemoteAddr = remoteAddr
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if fwdProto != "" {
			req.Header.Set("X-Forwarded-Proto", fwdProto)
		}
		if useTLS {
			req.TLS = &tls.ConnectionState{}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Wrong password returns 401.
	if rec := postLogin("10.0.0.5:1234", "", false, "wrong-pass"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password expected 401, got %d", rec.Code)
	}

	// Untrusted X-Forwarded-Proto: https must NOT set Secure=true.
	recUntrusted := postLogin("10.0.0.5:1234", "https", false, "super-secret-pass")
	if recUntrusted.Code != http.StatusSeeOther || recUntrusted.Header().Get("Location") != "/sources" {
		t.Fatalf("login from untrusted IP expected 303 -> /sources, got %d -> %q", recUntrusted.Code, recUntrusted.Header().Get("Location"))
	}
	if c := findCookie(recUntrusted.Result().Cookies(), sessionCookieName); c == nil || c.Secure {
		t.Errorf("untrusted X-Forwarded-Proto must not enable Secure cookie: %+v", c)
	}

	// Trusted proxy (127.0.0.1/32) with X-Forwarded-Proto: https sets Secure=true.
	recTrusted := postLogin("127.0.0.1:4321", "https", false, "super-secret-pass")
	if recTrusted.Code != http.StatusSeeOther {
		t.Fatalf("login via trusted proxy expected 303, got %d", recTrusted.Code)
	}
	trustedCookie := findCookie(recTrusted.Result().Cookies(), sessionCookieName)
	if trustedCookie == nil || !trustedCookie.Secure || !trustedCookie.HttpOnly || trustedCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected Secure+HttpOnly+SameSite=Lax cookie via trusted HTTPS proxy, got %+v", trustedCookie)
	}

	// Direct TLS sets Secure=true.
	recTLS := postLogin("10.0.0.5:1234", "", true, "super-secret-pass")
	if c := findCookie(recTLS.Result().Cookies(), sessionCookieName); c == nil || !c.Secure {
		t.Errorf("expected Secure cookie on direct TLS, got %+v", c)
	}

	// 8. Session expires after SessionTTL (2h).
	now = now.Add(2*time.Hour + time.Minute)
	expReq := httptest.NewRequest(http.MethodGet, "/sources", nil)
	expReq.AddCookie(trustedCookie)
	expRec := httptest.NewRecorder()
	h.ServeHTTP(expRec, expReq)
	if expRec.Code != http.StatusSeeOther || !strings.HasPrefix(expRec.Header().Get("Location"), "/login") {
		t.Fatalf("expired session expected redirect to /login, got %d -> %q", expRec.Code, expRec.Header().Get("Location"))
	}
}

func TestLocalAuthLoginRateLimiting(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	pwHash, err := fastTestPasswordHasher("good-password-123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapLocalAdmin(ctx, store.User{
		ExternalSubject: "alice",
		DisplayName:     "Alice",
	}, pwHash); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	srv, h := newAuthTestServer(t, st, config.AuthConfig{Mode: config.AuthModeLocal}, &now)
	srv.loginLimiter = &auth.LoginRateLimiter{
		Window:         10 * time.Minute,
		MaxPerIP:       5,
		MaxPerUsername: 3,
		NowFunc:        func() time.Time { return now },
	}

	attempt := func(ip, username, password string) *httptest.ResponseRecorder {
		form := url.Values{"username": {username}, "password": {password}}
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.RemoteAddr = ip + ":5555"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for i := 0; i < 3; i++ {
		if rec := attempt("192.168.1.10", "alice", "wrong-pass"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i+1, rec.Code)
		}
	}
	// 4th attempt for alice hits per-username limit -> 429 Too Many Requests with Retry-After.
	blocked := attempt("192.168.1.11", "alice", "good-password-123")
	if blocked.Code != http.StatusTooManyRequests || blocked.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After, got %d Retry-After=%q", blocked.Code, blocked.Header().Get("Retry-After"))
	}

	// Two more failures from 192.168.1.10 for another user hit per-IP limit (5 total).
	attempt("192.168.1.10", "bob", "wrong-pass")
	attempt("192.168.1.10", "carol", "wrong-pass")
	ipBlocked := attempt("192.168.1.10", "dave", "wrong-pass")
	if ipBlocked.Code != http.StatusTooManyRequests {
		t.Fatalf("expected per-IP 429, got %d", ipBlocked.Code)
	}

	// Advancing past window allows login again.
	now = now.Add(11 * time.Minute)
	okRec := attempt("192.168.1.10", "alice", "good-password-123")
	if okRec.Code != http.StatusSeeOther {
		t.Fatalf("expected login allowed after rate window expiry, got %d", okRec.Code)
	}
	firstCookie := findCookie(okRec.Result().Cookies(), sessionCookieName)
	if firstCookie == nil {
		t.Fatalf("expected session cookie after login")
	}

	// Re-login carrying an existing session cookie must revoke the previous session in SQLite.
	reloginForm := url.Values{"username": {"alice"}, "password": {"good-password-123"}}
	reloginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(reloginForm.Encode()))
	reloginReq.RemoteAddr = "192.168.1.10:5556"
	reloginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reloginReq.Header.Set("Sec-Fetch-Site", "same-origin")
	reloginReq.AddCookie(firstCookie)
	reloginRec := httptest.NewRecorder()
	h.ServeHTTP(reloginRec, reloginReq)
	if reloginRec.Code != http.StatusSeeOther {
		t.Fatalf("re-login expected 303, got %d", reloginRec.Code)
	}
	if oldSess, _ := st.GetSessionByTokenHash(ctx, auth.HashSessionToken(firstCookie.Value)); oldSess != nil {
		t.Fatalf("expected previous session revoked on re-login")
	}

	// Mixed-case subject created with password can sign in cleanly.
	mixedHash, err := fastTestPasswordHasher("mixed-case-pass-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUserWithPassword(ctx, store.User{
		ExternalSubject: "MixedUser",
		DisplayName:     "Mixed User",
		Role:            store.UserRoleMember,
		Enabled:         true,
	}, mixedHash); err != nil {
		t.Fatal(err)
	}
	if mixedRec := attempt("192.168.1.25", "MixedUser", "mixed-case-pass-1"); mixedRec.Code != http.StatusSeeOther {
		t.Fatalf("expected mixed-case subject login to succeed, got %d", mixedRec.Code)
	}

	// Saturated Argon2id concurrency semaphore rejects bursts with 429 + Retry-After.
	srv.hashSem = make(chan struct{}, 1)
	srv.hashSem <- struct{}{}
	busyRec := attempt("192.168.1.30", "alice", "good-password-123")
	<-srv.hashSem
	if busyRec.Code != http.StatusTooManyRequests || busyRec.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 + Retry-After when hash concurrency semaphore is full, got %d Retry-After=%q",
			busyRec.Code, busyRec.Header().Get("Retry-After"))
	}
}

func TestAdminUsersManagementAndAuthorization(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	adminHash, err := fastTestPasswordHasher("admin-pass-123")
	if err != nil {
		t.Fatal(err)
	}
	adminID, err := st.BootstrapLocalAdmin(ctx, store.User{
		ExternalSubject: "alice",
		DisplayName:     "Alice Admin",
	}, adminHash)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 15, 11, 0, 0, 0, time.UTC)
	_, h := newAuthTestServer(t, st, config.AuthConfig{Mode: config.AuthModeLocal}, &now)

	loginAs := func(username, password string) (*http.Cookie, int) {
		form := url.Values{"username": {username}, "password": {password}}
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return findCookie(rec.Result().Cookies(), sessionCookieName), rec.Code
	}

	doReq := func(cookie *http.Cookie, method, path string, form url.Values) *httptest.ResponseRecorder {
		var body string
		if form != nil {
			body = form.Encode()
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Sec-Fetch-Site", "same-origin")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	adminCookie, code := loginAs("alice", "admin-pass-123")
	if code != http.StatusSeeOther || adminCookie == nil {
		t.Fatalf("admin login failed: code=%d", code)
	}

	// Admin cannot disable or demote the last enabled admin.
	if rec := doReq(adminCookie, http.MethodPost, fmt.Sprintf("/admin/users/%d/toggle", adminID), url.Values{"enabled": {"0"}}); rec.Code != http.StatusConflict {
		t.Fatalf("disabling last admin expected 409, got %d", rec.Code)
	}
	if rec := doReq(adminCookie, http.MethodPost, fmt.Sprintf("/admin/users/%d/update", adminID), url.Values{
		"display_name": {"Alice"}, "role": {"member"},
	}); rec.Code != http.StatusConflict {
		t.Fatalf("demoting last admin expected 409, got %d", rec.Code)
	}

	// Admin creates a family member (Bob).
	createRec := doReq(adminCookie, http.MethodPost, "/admin/users", url.Values{
		"username":     {"bob"},
		"display_name": {"Bob Family"},
		"email":        {"bob@home.arpa"},
		"timezone":     {"Europe/London"},
		"role":         {"member"},
		"password":     {"bob-initial-pass"},
	})
	if createRec.Code != http.StatusSeeOther {
		t.Fatalf("create family member expected 303, got %d (%s)", createRec.Code, createRec.Body.String())
	}
	bob, err := st.GetUserBySubject(ctx, "bob")
	if err != nil || bob == nil || bob.Role != store.UserRoleMember || bob.Timezone != "Europe/London" {
		t.Fatalf("unexpected created bob user: (%+v, %v)", bob, err)
	}

	// Bob logs in and sees his display name + Sign out, NO Admin link, and gets 403 on /admin/users.
	bobCookie, bobCode := loginAs("bob", "bob-initial-pass")
	if bobCode != http.StatusSeeOther || bobCookie == nil {
		t.Fatalf("bob login failed: code=%d", bobCode)
	}
	bobHome := doReq(bobCookie, http.MethodGet, "/", nil)
	if bobHome.Code != http.StatusOK || !strings.Contains(bobHome.Body.String(), "Bob Family") || strings.Contains(bobHome.Body.String(), `href="/admin/users"`) {
		t.Fatalf("unexpected bob home header: status=%d", bobHome.Code)
	}
	if rec := doReq(bobCookie, http.MethodGet, "/admin/users", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("member GET /admin/users expected 403, got %d", rec.Code)
	}
	if rec := doReq(bobCookie, http.MethodPost, "/admin/users", url.Values{"username": {"eve"}, "password": {"12345678"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("member POST /admin/users expected 403, got %d", rec.Code)
	}

	// Admin resets Bob's password -> Bob's old session is immediately revoked, new password works.
	resetRec := doReq(adminCookie, http.MethodPost, fmt.Sprintf("/admin/users/%d/password", bob.ID), url.Values{
		"password": {"bob-reset-pass-99"},
	})
	if resetRec.Code != http.StatusSeeOther {
		t.Fatalf("reset bob password expected 303, got %d", resetRec.Code)
	}
	if rec := doReq(bobCookie, http.MethodGet, "/", nil); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Fatalf("bob's old session must be revoked after password reset, got %d -> %q", rec.Code, rec.Header().Get("Location"))
	}
	if _, oldCode := loginAs("bob", "bob-initial-pass"); oldCode != http.StatusUnauthorized {
		t.Fatalf("bob old password must fail after reset, got %d", oldCode)
	}
	bobCookie2, newCode := loginAs("bob", "bob-reset-pass-99")
	if newCode != http.StatusSeeOther || bobCookie2 == nil {
		t.Fatalf("bob login with new password failed: %d", newCode)
	}

	// Admin disables Bob -> Bob's active session is revoked and login fails with 403.
	disableRec := doReq(adminCookie, http.MethodPost, fmt.Sprintf("/admin/users/%d/toggle", bob.ID), url.Values{"enabled": {"0"}})
	if disableRec.Code != http.StatusSeeOther {
		t.Fatalf("disable bob expected 303, got %d", disableRec.Code)
	}
	if rec := doReq(bobCookie2, http.MethodGet, "/", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("disabled bob session must be rejected, got %d", rec.Code)
	}
	if _, disCode := loginAs("bob", "bob-reset-pass-99"); disCode != http.StatusForbidden {
		t.Fatalf("disabled bob login expected 403, got %d", disCode)
	}
}

func TestProxyHeaderAuthAndSpoofingRejection(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Fail closed when trusted_proxies is missing in proxy mode.
	srvBad, err := NewServer("Bad Proxy", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := srvBad.ConfigureAuth(config.AuthConfig{Mode: config.AuthModeProxy}); err == nil {
		t.Fatalf("expected ConfigureAuth error when proxy mode has no trusted_proxies")
	}

	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC)
	_, h := newAuthTestServer(t, st, config.AuthConfig{
		Mode:           config.AuthModeProxy,
		TrustedProxies: config.StringList{"127.0.0.1/32", "172.16.0.0/12"},
	}, &now)

	// 1. /healthz and /static/* remain accessible without proxy headers.
	healthRec := httptest.NewRecorder()
	h.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if healthRec.Code != http.StatusOK {
		t.Fatalf("GET /healthz in proxy mode expected 200, got %d", healthRec.Code)
	}

	// 2. Spoofed Remote-User / Tailscale-User-Login from UNTRUSTED IP must be rejected (403) and never provision user.
	spoofReq := httptest.NewRequest(http.MethodGet, "/", nil)
	spoofReq.RemoteAddr = "198.51.100.77:54321"
	spoofReq.Header.Set("Remote-User", "spoofed-admin")
	spoofReq.Header.Set("Tailscale-User-Login", "spoofed@tailnet.example")
	spoofRec := httptest.NewRecorder()
	h.ServeHTTP(spoofRec, spoofReq)
	if spoofRec.Code != http.StatusForbidden {
		t.Fatalf("spoofed proxy headers from untrusted IP expected 403, got %d", spoofRec.Code)
	}
	if u, _ := st.GetUserBySubject(ctx, "spoofed-admin"); u != nil {
		t.Fatalf("untrusted spoofed header must not provision user")
	}

	// 3. Trusted proxy WITHOUT identity header returns 401 Unauthorized.
	noHdrReq := httptest.NewRequest(http.MethodGet, "/", nil)
	noHdrReq.RemoteAddr = "172.18.0.2:44444"
	noHdrRec := httptest.NewRecorder()
	h.ServeHTTP(noHdrRec, noHdrReq)
	if noHdrRec.Code != http.StatusUnauthorized {
		t.Fatalf("trusted proxy without user header expected 401, got %d", noHdrRec.Code)
	}

	// 4. Trusted proxy with Remote-User auto-provisions member and scopes storage via ForUser.
	aliceReq := httptest.NewRequest(http.MethodGet, "/sources", nil)
	aliceReq.RemoteAddr = "172.18.0.2:44444"
	aliceReq.Header.Set("Remote-User", "alice")
	aliceReq.Header.Set("Remote-Email", "alice@home.arpa")
	aliceReq.Header.Set("Remote-Name", "Alice Proxy")
	aliceRec := httptest.NewRecorder()
	h.ServeHTTP(aliceRec, aliceReq)
	if aliceRec.Code != http.StatusOK {
		t.Fatalf("trusted proxy Remote-User expected 200, got %d", aliceRec.Code)
	}
	if !strings.Contains(aliceRec.Body.String(), "Alice Proxy") || strings.Contains(aliceRec.Body.String(), "Sign out") {
		t.Errorf("proxy mode header should show display name without Sign out button")
	}
	alice, err := st.GetUserBySubject(ctx, "alice")
	if err != nil || alice == nil || alice.Email != "alice@home.arpa" || alice.Role != store.UserRoleMember {
		t.Fatalf("unexpected auto-provisioned alice user: (%+v, %v)", alice, err)
	}

	// Seed a feed for alice.
	if _, err := st.ForUser(alice.ID).AddSource(ctx, store.Source{
		Name: "Alice Proxy Feed", URL: "https://alice-proxy.example/rss.xml", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Default proxy headers (Remote-User) MUST NOT silently fall back to Tailscale-User-Login
	// (prevents cross-family header confusion / impersonation).
	tsOnDefaultReq := httptest.NewRequest(http.MethodGet, "/sources", nil)
	tsOnDefaultReq.RemoteAddr = "127.0.0.1:50000"
	tsOnDefaultReq.Header.Set("Tailscale-User-Login", "bob@tailnet.example")
	tsOnDefaultRec := httptest.NewRecorder()
	h.ServeHTTP(tsOnDefaultRec, tsOnDefaultReq)
	if tsOnDefaultRec.Code != http.StatusUnauthorized {
		t.Fatalf("default proxy mode must reject Tailscale-User-Login without Remote-User, got %d", tsOnDefaultRec.Code)
	}

	// Explicit Tailscale proxy_headers config reads Tailscale-User-Login and IGNORES a spoofed Remote-User header.
	_, hTS := newAuthTestServer(t, st, config.AuthConfig{
		Mode:           config.AuthModeProxy,
		TrustedProxies: config.StringList{"127.0.0.1/32"},
		ProxyHeaders: config.ProxyHeadersConfig{
			User: "Tailscale-User-Login",
			Name: "Tailscale-User-Name",
		},
	}, &now)

	bobReq := httptest.NewRequest(http.MethodGet, "/sources", nil)
	bobReq.RemoteAddr = "127.0.0.1:50000"
	bobReq.Header.Set("Tailscale-User-Login", "bob@tailnet.example")
	bobReq.Header.Set("Tailscale-User-Name", "Bob Tailscale")
	bobReq.Header.Set("Remote-User", "alice") // forged client header must be ignored
	bobRec := httptest.NewRecorder()
	hTS.ServeHTTP(bobRec, bobReq)
	if bobRec.Code != http.StatusOK {
		t.Fatalf("trusted Tailscale proxy expected 200, got %d", bobRec.Code)
	}
	if strings.Contains(bobRec.Body.String(), "Alice Proxy Feed") || !strings.Contains(bobRec.Body.String(), "Bob Tailscale") {
		t.Fatalf("forged Remote-User must not impersonate Alice under Tailscale proxy config")
	}

	// 5. Disabled proxy user receives 403 Forbidden.
	bob, _ := st.GetUserBySubject(ctx, "bob@tailnet.example")
	if _, err := st.SetUserEnabled(ctx, bob.ID, false); err != nil {
		t.Fatal(err)
	}
	bobDisRec := httptest.NewRecorder()
	hTS.ServeHTTP(bobDisRec, bobReq)
	if bobDisRec.Code != http.StatusForbidden {
		t.Fatalf("disabled proxy user expected 403, got %d", bobDisRec.Code)
	}

	// 6. /login and /setup return 404 in proxy mode.
	for _, path := range []string{"/login", "/setup"} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
		if r.Code != http.StatusNotFound {
			t.Errorf("GET %s in proxy mode expected 404, got %d", path, r.Code)
		}
	}
}
