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

func TestWebOnboardingAndBrowseRenderingAndCSP(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Pre-populate Sports > Rugby so we verify already-added state in the picker.
	sportsID, err := st.AddInterest(ctx, nil, "Sports", []string{"world cup"}, nil, 1.0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddInterest(ctx, &sportsID, "Rugby", []string{"rugby"}, []string{"nrl"}, 1.4, 0); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// GET /onboarding renders wizard steps, curated categories, Skip button, external script, and strict CSP.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/onboarding", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /onboarding returned %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Step 1: Choose Interests",
		`action="/onboarding"`,
		`action="/onboarding/skip"`,
		"Skip for now",
		"World News",
		"Technology",
		"Sports",
		"NZ All Blacks",
		"Already added",
		`<script src="/static/onboarding.js" defer></script>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /onboarding missing %q", want)
		}
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "script-src") {
		t.Errorf("expected strict default-src 'self' CSP without relaxed script-src, got %q", csp)
	}
	if strings.Contains(body, "<script>") || strings.Contains(body, "onclick=") {
		t.Error("GET /onboarding must not contain inline scripts or inline event handlers")
	}

	// Verify static /static/onboarding.js is served.
	jsRec := httptest.NewRecorder()
	h.ServeHTTP(jsRec, httptest.NewRequest(http.MethodGet, "/static/onboarding.js", nil))
	if jsRec.Code != http.StatusOK || !strings.Contains(jsRec.Body.String(), "data-catalog-form") {
		t.Fatalf("GET /static/onboarding.js returned %d (len=%d)", jsRec.Code, jsRec.Body.Len())
	}

	// GET /interests/browse renders Browse Interest Library without Skip button and links back to /interests.
	browseRec := httptest.NewRecorder()
	h.ServeHTTP(browseRec, httptest.NewRequest(http.MethodGet, "/interests/browse", nil))
	if browseRec.Code != http.StatusOK {
		t.Fatalf("GET /interests/browse returned %d", browseRec.Code)
	}
	browseBody := browseRec.Body.String()
	for _, want := range []string{
		"Browse Interest Library",
		`action="/interests/browse"`,
		`href="/interests"`,
		"Already added",
	} {
		if !strings.Contains(browseBody, want) {
			t.Errorf("GET /interests/browse missing %q", want)
		}
	}
	if strings.Contains(browseBody, `action="/onboarding/skip"`) {
		t.Error("GET /interests/browse should not show onboarding Skip form")
	}

	// GET /interests always links to Browse Interest Library.
	intRec := httptest.NewRecorder()
	h.ServeHTTP(intRec, httptest.NewRequest(http.MethodGet, "/interests", nil))
	if intRec.Code != http.StatusOK {
		t.Fatalf("GET /interests returned %d", intRec.Code)
	}
	if !strings.Contains(intRec.Body.String(), `href="/interests/browse"`) {
		t.Error("GET /interests missing link to /interests/browse")
	}
}

func TestWebOnboardingMultiSelectAncestorCreationAndIdempotency(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	postForm := func(path string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Selecting a deep child ("Sports > Rugby > NZ All Blacks") and a mid-level topic ("Technology > AI & ML")
	// automatically creates missing ancestors with proper ParentID links, and applies keyword/exclude tweaks.
	form := url.Values{
		"action":                     {"save"},
		"interest":                   {"Sports > Rugby > NZ All Blacks", "Technology > AI & ML"},
		"keywords:sports/rugby/nz-all-blacks": {"all blacks, eden park, bledisloe cup"},
		"exclude:sports/rugby":       {"rugby league, nrl, super league"},
	}
	rec := postForm("/onboarding", form)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /onboarding returned %d (%s)", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/onboarding/sources?") || !strings.Contains(loc, "interests_added=5") || !strings.Contains(loc, "interests_skipped=0") {
		t.Fatalf("unexpected Step 1 redirect location %q", loc)
	}

	flat, err := st.ListInterestsFlat(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	byPath := make(map[string]store.Interest, len(flat))
	for _, it := range flat {
		byPath[it.Path] = it
	}

	wantPaths := []string{
		"Sports",
		"Sports > Rugby",
		"Sports > Rugby > NZ All Blacks",
		"Technology",
		"Technology > AI & ML",
	}
	if len(flat) != len(wantPaths) {
		t.Fatalf("expected %d interests, got %d: %+v", len(wantPaths), len(flat), flat)
	}
	for _, p := range wantPaths {
		if _, ok := byPath[p]; !ok {
			t.Fatalf("missing expected interest %q", p)
		}
	}

	// Verify parent-child ID wiring.
	if byPath["Sports"].ParentID != nil {
		t.Errorf("Sports should be top-level, got parent %v", byPath["Sports"].ParentID)
	}
	if byPath["Sports > Rugby"].ParentID == nil || *byPath["Sports > Rugby"].ParentID != byPath["Sports"].ID {
		t.Errorf("Sports > Rugby ParentID mismatch: got %v, want %d", byPath["Sports > Rugby"].ParentID, byPath["Sports"].ID)
	}
	if byPath["Sports > Rugby > NZ All Blacks"].ParentID == nil || *byPath["Sports > Rugby > NZ All Blacks"].ParentID != byPath["Sports > Rugby"].ID {
		t.Errorf("NZ All Blacks ParentID mismatch: got %v, want %d", byPath["Sports > Rugby > NZ All Blacks"].ParentID, byPath["Sports > Rugby"].ID)
	}
	// Verify tweaked keywords were saved.
	gotKW := strings.Join(byPath["Sports > Rugby > NZ All Blacks"].Keywords, ", ")
	if gotKW != "all blacks, eden park, bledisloe cup" {
		t.Errorf("tweaked keywords = %q, want %q", gotKW, "all blacks, eden park, bledisloe cup")
	}

	// 2. Re-submitting the exact same selection is completely idempotent (0 added, 2 skipped, no errors).
	rec2 := postForm("/interests/browse", url.Values{
		"action":   {"save"},
		"interest": {"Sports > Rugby > NZ All Blacks", "Technology > AI & ML"},
	})
	if rec2.Code != http.StatusSeeOther {
		t.Fatalf("idempotent POST /interests/browse returned %d (%s)", rec2.Code, rec2.Body.String())
	}
	loc2 := rec2.Header().Get("Location")
	if !strings.Contains(loc2, "status=catalog_added") || !strings.Contains(loc2, "added=0") || !strings.Contains(loc2, "skipped=2") {
		t.Errorf("unexpected idempotent redirect %q", loc2)
	}
	flatAfter, err := st.ListInterestsFlat(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(flatAfter) != len(wantPaths) {
		t.Fatalf("idempotent re-submit changed interest count from %d to %d", len(wantPaths), len(flatAfter))
	}

	// 3. Adding a sibling leaf ("Sports > Rugby > Six Nations") reuses existing Sports & Sports > Rugby without duplicating them.
	rec3 := postForm("/interests/browse", url.Values{
		"action":   {"save"},
		"interest": {"Sports > Rugby > Six Nations"},
	})
	if rec3.Code != http.StatusSeeOther {
		t.Fatalf("POST sibling leaf returned %d", rec3.Code)
	}
	if !strings.Contains(rec3.Header().Get("Location"), "added=1") {
		t.Errorf("expected added=1 for sibling leaf, got %q", rec3.Header().Get("Location"))
	}
	flat3, err := st.ListInterestsFlat(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(flat3) != len(wantPaths)+1 {
		t.Fatalf("expected %d interests after adding sibling, got %d", len(wantPaths)+1, len(flat3))
	}

	// Verify flash banner renders on /interests after redirect.
	flashRec := httptest.NewRecorder()
	h.ServeHTTP(flashRec, httptest.NewRequest(http.MethodGet, rec3.Header().Get("Location"), nil))
	if flashRec.Code != http.StatusOK || !strings.Contains(flashRec.Body.String(), "Added 1 interest from the interest library.") {
		t.Errorf("expected flash banner on /interests, got status=%d body=%s", flashRec.Code, flashRec.Body.String())
	}
}

func TestWebOnboardingReviewStepAndCustomInterest(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	postForm := func(path string, form url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Zero-JS review stage renders resolved hierarchy (including auto-included parent) with editable inputs.
	reviewRec := postForm("/onboarding", url.Values{
		"action":   {"review"},
		"interest": {"Technology > Linux & Self-Hosting > Homelab & Containers"},
	})
	if reviewRec.Code != http.StatusOK {
		t.Fatalf("POST /onboarding review returned %d", reviewRec.Code)
	}
	reviewBody := reviewRec.Body.String()
	for _, want := range []string{
		"Review &amp; Customize Selected Interests (3)",
		"Auto-included parent",
		`name="keywords:technology"`,
		`name="keywords:technology/linux-self-hosting"`,
		`name="keywords:technology/linux-self-hosting/homelab-containers"`,
	} {
		if !strings.Contains(reviewBody, want) {
			t.Errorf("review page missing %q", want)
		}
	}

	// Saving a custom interest under a catalog parent auto-creates the catalog parent chain too.
	saveRec := postForm("/interests/browse", url.Values{
		"action":             {"save"},
		"custom_parent_path": {"Technology > Linux & Self-Hosting"},
		"custom_name":        {"Home Assistant"},
		"custom_keywords":    {"home assistant, zigbee, esphome"},
		"custom_weight":      {"1.9"},
	})
	if saveRec.Code != http.StatusSeeOther {
		t.Fatalf("POST custom interest returned %d (%s)", saveRec.Code, saveRec.Body.String())
	}

	flat, err := st.ListInterestsFlat(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	byPath := make(map[string]store.Interest, len(flat))
	for _, it := range flat {
		byPath[it.Path] = it
	}
	for _, p := range []string{
		"Technology",
		"Technology > Linux & Self-Hosting",
		"Technology > Linux & Self-Hosting > Home Assistant",
	} {
		if _, ok := byPath[p]; !ok {
			t.Errorf("expected interest %q to be created", p)
		}
	}

	// Empty submission returns 400 with helpful error message.
	emptyRec := postForm("/onboarding", url.Values{"action": {"save"}})
	if emptyRec.Code != http.StatusBadRequest || !strings.Contains(emptyRec.Body.String(), "Please select at least one topic") {
		t.Errorf("expected 400 validation error on empty submission, got %d", emptyRec.Code)
	}

	// Unknown catalog path returns 400.
	badRec := postForm("/onboarding", url.Values{"action": {"save"}, "interest": {"Nonexistent > Topic"}})
	if badRec.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for unknown catalog path, got %d", badRec.Code)
	}

	// Custom keywords without custom_name returns 400 instead of silently ignoring.
	missingNameRec := postForm("/onboarding", url.Values{
		"action":          {"save"},
		"interest":        {"Science > Space"},
		"custom_keywords": {"zigbee, esphome"},
	})
	if missingNameRec.Code != http.StatusBadRequest || !strings.Contains(missingNameRec.Body.String(), "Please enter a topic name") {
		t.Errorf("expected 400 when custom_keywords provided without custom_name, got %d", missingNameRec.Code)
	}

	// Validation error from Review Mode stays in Review Mode and preserves keyword/exclude tweaks.
	reviewErrRec := postForm("/onboarding", url.Values{
		"action":                      {"save"},
		"from_review":                 {"1"},
		"interest":                    {"Science > Space"},
		"keywords:science/space":      {"astronomy, james webb, artemis"},
		"exclude:science/space":       {"office space"},
		"custom_name":                 {"My Topic"},
		"custom_keywords":             {""}, // triggers validation error
	})
	if reviewErrRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on review save validation error, got %d", reviewErrRec.Code)
	}
	reviewErrBody := reviewErrRec.Body.String()
	for _, want := range []string{
		`name="from_review" value="1"`,
		"Review &amp; Customize Selected Interests",
		"astronomy, james webb, artemis",
		"Please provide at least one keyword for your custom interest.",
	} {
		if !strings.Contains(reviewErrBody, want) {
			t.Errorf("review validation error response missing %q", want)
		}
	}

	// Validation error from Picker Mode preserves tweaked keywords in data-keywords.
	pickerErrRec := postForm("/onboarding", url.Values{
		"action":                 {"save"},
		"interest":               {"Science > Space"},
		"keywords:science/space": {"astronomy, mars rover"},
		"custom_name":            {"Bad Weight Topic"},
		"custom_keywords":        {"test"},
		"custom_weight":          {"99"},
	})
	if pickerErrRec.Code != http.StatusBadRequest || !strings.Contains(pickerErrRec.Body.String(), `data-keywords="astronomy, mars rover"`) {
		t.Errorf("expected picker validation error to preserve keyword tweak, got status=%d", pickerErrRec.Code)
	}

	// Query params on POST must not override POST body fields (PostFormValue only).
	queryInjectReq := httptest.NewRequest(http.MethodPost, "/onboarding?action=review&custom_name=Injected", strings.NewReader(url.Values{
		"action":   {"save"},
		"interest": {"Science > Space"},
	}.Encode()))
	queryInjectReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	queryInjectReq.Header.Set("Sec-Fetch-Site", "same-origin")
	queryInjectRec := httptest.NewRecorder()
	h.ServeHTTP(queryInjectRec, queryInjectReq)
	if queryInjectRec.Code != http.StatusSeeOther {
		t.Fatalf("expected POST body action=save to win over query ?action=review, got %d", queryInjectRec.Code)
	}
	flatAfterInject, err := st.ListInterestsFlat(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range flatAfterInject {
		if it.Name == "Injected" {
			t.Error("query parameter custom_name must not be read on POST")
		}
	}
}

func TestWebOnboardingBannerSkipCookieAndCSRF(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv, err := NewServer("OpenLede Test", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. With 0 interests and no skip cookie, GET / shows onboarding banner.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `href="/onboarding"`) || !strings.Contains(rec.Body.String(), "Personalize Your Daily Briefing") {
		t.Error("expected onboarding banner on GET / when 0 interests exist")
	}

	// 2. Cross-origin POSTs to /onboarding, /onboarding/skip, and /interests/browse must be blocked with 403.
	for _, endpoint := range []string{"/onboarding", "/onboarding/skip", "/interests/browse"} {
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader("interest=Sports"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Origin", "https://evil.example")
		csrfRec := httptest.NewRecorder()
		h.ServeHTTP(csrfRec, req)
		if csrfRec.Code != http.StatusForbidden {
			t.Errorf("expected 403 CSRF rejection for %s, got %d", endpoint, csrfRec.Code)
		}
	}

	// 3. Same-origin POST /onboarding/skip sets persistent cookie and redirects safely.
	skipReq := httptest.NewRequest(http.MethodPost, "/onboarding/skip", strings.NewReader(url.Values{"return_to": {"https://evil.example/phish"}}.Encode()))
	skipReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	skipReq.Header.Set("Sec-Fetch-Site", "same-origin")
	skipRec := httptest.NewRecorder()
	h.ServeHTTP(skipRec, skipReq)
	if skipRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /onboarding/skip returned %d", skipRec.Code)
	}
	if got := skipRec.Header().Get("Location"); got != "/" {
		t.Errorf("expected safe fallback redirect to '/', got %q", got)
	}
	var skipCookie *http.Cookie
	for _, c := range skipRec.Result().Cookies() {
		if c.Name == onboardingSkipCookieName {
			skipCookie = c
			break
		}
	}
	if skipCookie == nil || skipCookie.Value != "1" || !skipCookie.HttpOnly || skipCookie.MaxAge <= 0 {
		t.Fatalf("expected persistent HttpOnly skip cookie, got %+v", skipCookie)
	}

	// 4. GET / with skip cookie hides the onboarding banner even with 0 interests.
	reqWithCookie := httptest.NewRequest(http.MethodGet, "/", nil)
	reqWithCookie.AddCookie(skipCookie)
	recAfterSkip := httptest.NewRecorder()
	h.ServeHTTP(recAfterSkip, reqWithCookie)
	if recAfterSkip.Code != http.StatusOK {
		t.Fatalf("GET / with skip cookie returned %d", recAfterSkip.Code)
	}
	if strings.Contains(recAfterSkip.Body.String(), "Personalize Your Daily Briefing") {
		t.Error("onboarding banner should be hidden when skip cookie is set")
	}

	// 5. Completing onboarding clears the skip cookie and adds interests so banner stays hidden without cookie.
	doneReq := httptest.NewRequest(http.MethodPost, "/onboarding", strings.NewReader(url.Values{
		"action":   {"save"},
		"interest": {"Science > Space"},
	}.Encode()))
	doneReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	doneReq.Header.Set("Sec-Fetch-Site", "same-origin")
	doneReq.AddCookie(skipCookie)
	doneRec := httptest.NewRecorder()
	h.ServeHTTP(doneRec, doneReq)
	if doneRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /onboarding returned %d", doneRec.Code)
	}
	var clearedCookie *http.Cookie
	for _, c := range doneRec.Result().Cookies() {
		if c.Name == onboardingSkipCookieName {
			clearedCookie = c
			break
		}
	}
	if clearedCookie == nil || clearedCookie.MaxAge >= 0 {
		t.Errorf("expected skip cookie to be cleared after onboarding, got %+v", clearedCookie)
	}

	// Step 1 redirects to Step 2 (/onboarding/sources) with Step 1 summary banner.
	step2Rec := httptest.NewRecorder()
	h.ServeHTTP(step2Rec, httptest.NewRequest(http.MethodGet, doneRec.Header().Get("Location"), nil))
	if step2Rec.Code != http.StatusOK {
		t.Fatalf("GET Step 2 redirect target returned %d", step2Rec.Code)
	}
	step2Body := step2Rec.Body.String()
	if !strings.Contains(step2Body, "Step 2: Pick Paywall-Free Sources") || !strings.Contains(step2Body, "Step 1 saved: 2 interests added.") {
		t.Errorf("expected Step 2 onboarding page with Step 1 summary banner, got body missing it")
	}

	// Completing Step 2 redirects to / with no onboarding banner and combined completion flash.
	step2DoneReq := httptest.NewRequest(http.MethodPost, "/onboarding/sources", strings.NewReader(url.Values{
		"interests_added": {"2"},
		"source_id":       {"nasa-news"},
	}.Encode()))
	step2DoneReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	step2DoneReq.Header.Set("Sec-Fetch-Site", "same-origin")
	step2DoneRec := httptest.NewRecorder()
	h.ServeHTTP(step2DoneRec, step2DoneReq)
	if step2DoneRec.Code != http.StatusSeeOther {
		t.Fatalf("POST /onboarding/sources returned %d", step2DoneRec.Code)
	}

	finalRec := httptest.NewRecorder()
	h.ServeHTTP(finalRec, httptest.NewRequest(http.MethodGet, step2DoneRec.Header().Get("Location"), nil))
	if finalRec.Code != http.StatusOK {
		t.Fatalf("GET final redirect target returned %d", finalRec.Code)
	}
	finalBody := finalRec.Body.String()
	if strings.Contains(finalBody, "Personalize Your Daily Briefing") {
		t.Error("onboarding banner should not appear once interests are configured")
	}
	if !strings.Contains(finalBody, "Onboarding complete: 2 interests and 1 source added.") {
		t.Errorf("expected onboarding complete flash message, got body missing it")
	}
}
