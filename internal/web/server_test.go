package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jcucci/openlede/internal/store"
)

func TestWebSecurityCSRFAndForms(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv, err := NewServer("OpenLede Test", st, nil, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Security headers + flash allowlist (arbitrary ?msg= must NOT render).
	req := httptest.NewRequest(http.MethodGet, "/?msg=SPOOFED_PHISHING", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "SPOOFED_PHISHING") {
		t.Error("arbitrary ?msg= query param must not render in HTML")
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing expected security headers: %v", rec.Header())
	}

	// Cross-origin POST must be blocked by CSRF protection.
	form := url.Values{"name": {"Evil"}, "url": {"https://example.org/rss.xml"}}
	req = httptest.NewRequest(http.MethodPost, "/sources", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("expected 403 Forbidden for cross-origin POST, got %d", rec.Code)
	}

	// Same-origin POST with non-HTTP URL rejected with 400.
	badForm := url.Values{"name": {"Bad"}, "url": {"javascript:alert(1)"}}
	req = httptest.NewRequest(http.MethodPost, "/sources", strings.NewReader(badForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for javascript: source URL, got %d", rec.Code)
	}

	// Valid same-origin POST adds source and redirects.
	req = httptest.NewRequest(http.MethodPost, "/sources", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Errorf("expected 303 redirect on valid POST /sources, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Invalid parent_id on POST /interests rejected with 400 (must not silently create root topic).
	badInt := url.Values{"parent_id": {"not-a-number"}, "name": {"Rugby"}, "keywords": {"rugby"}}
	req = httptest.NewRequest(http.MethodPost, "/interests", strings.NewReader(badInt.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid parent_id, got %d", rec.Code)
	}
}
