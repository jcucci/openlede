package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/store"
)

func TestWebMultiUserDataIsolationEndToEnd(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	alice, err := st.GetUser(ctx, store.DefaultUserID)
	if err != nil || alice == nil {
		t.Fatalf("GetUser(DefaultUserID): (%+v, %v)", alice, err)
	}
	bobID, err := st.CreateUser(ctx, store.User{
		ExternalSubject: "bob",
		DisplayName:     "Bob",
		Role:            store.UserRoleMember,
		Timezone:        "UTC",
		Enabled:         true,
	})
	if err != nil {
		t.Fatalf("CreateUser(bob): %v", err)
	}
	bob, err := st.GetUser(ctx, bobID)
	if err != nil || bob == nil {
		t.Fatalf("GetUser(bob): (%+v, %v)", bob, err)
	}

	// Serve a local article page for Reader View verification.
	artSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Alice Private Reader Article</title></head><body><article><h1>Alice Private Reader Article</h1><p>This is Alice's full readable article body with enough words to pass extraction cleanly and verify Reader View ownership checks.</p><p>Second paragraph of Alice's article for reliable readability extraction.</p></article></body></html>`)
	}))
	defer artSrv.Close()

	// Seed isolated data for Alice (user 1) and Bob (user 2).
	repoA := st.ForUser(alice.ID)
	repoB := st.ForUser(bob.ID)

	srcAID, err := repoA.AddSource(ctx, store.Source{Name: "Alice Exclusive Feed", URL: "https://alice-feed.example/rss.xml", Kind: "rss", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	artAID, err := repoA.UpsertArticle(ctx, store.Article{
		SourceID:       srcAID,
		CanonicalURL:   artSrv.URL + "/alice-post",
		OriginalURL:    artSrv.URL + "/alice-post",
		Title:          "Alice Private Reader Article",
		PublishedAt:    now,
		Excerpt:        "Alice private excerpt",
		PaywallStatus:  "free",
		ContentHash:    "hash-alice-art",
		RelevanceScore: 3.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repoA.SaveEdition(ctx, store.Edition{
		Date: "2026-06-15", GeneratedAt: now, StoryCount: 1, ArticleCount: 1, IntroNote: "Alice Morning Briefing",
		Stories: []store.Story{{
			ClusterKey:      "alice-ck-1",
			PrimaryTopic:    "Science",
			Title:           "AlicePrivateHeadline Quantum News",
			BriefSummary:    "AlicePrivateToken brief summary.",
			DetailedSummary: "AlicePrivateToken detailed summary.",
			Score:           3.0,
			Provider:        "openai:gpt-4o-mini",
			Articles:        []store.Article{{ID: artAID}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	edA, _ := repoA.GetEdition(ctx, "2026-06-15")
	storyAID := edA.Stories[0].ID
	if _, err := repoA.SetStorySaved(ctx, storyAID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := repoA.RecordAIUsage(ctx, store.AIUsage{
		CreatedAt: now, Operation: store.AIUsageOpSummarize, Provider: "openai", Model: "gpt-4o-mini",
		StoryID: &storyAID, PromptTokens: 1200, CompletionTokens: 300, CostUSD: 0.42, CostKnown: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Bob starts with 0 interests (so onboarding banner should show for Bob!), 1 source, 1 story, and $0.05 spend.
	srcBID, err := repoB.AddSource(ctx, store.Source{Name: "Bob Sports Feed", URL: "https://bob-feed.example/rss.xml", Kind: "rss", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	artBID, err := repoB.UpsertArticle(ctx, store.Article{
		SourceID:       srcBID,
		CanonicalURL:   "https://bob-feed.example/bob-post",
		OriginalURL:    "https://bob-feed.example/bob-post",
		Title:          "Bob Public Article",
		PublishedAt:    now,
		PaywallStatus:  "free",
		ContentHash:    "hash-bob-art",
		RelevanceScore: 2.0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repoB.SaveEdition(ctx, store.Edition{
		Date: "2026-06-15", GeneratedAt: now, StoryCount: 1, ArticleCount: 1, IntroNote: "Bob Morning Briefing",
		Stories: []store.Story{{
			ClusterKey:      "bob-ck-1",
			PrimaryTopic:    "Sports",
			Title:           "BobPrivateHeadline Rugby Final",
			BriefSummary:    "BobPrivateToken brief summary.",
			DetailedSummary: "BobPrivateToken detailed summary.",
			Score:           2.0,
			Provider:        "gemini:gemini-2.5-flash",
			Articles:        []store.Article{{ID: artBID}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	edB, _ := repoB.GetEdition(ctx, "2026-06-15")
	storyBID := edB.Stories[0].ID
	if _, err := repoB.RecordAIUsage(ctx, store.AIUsage{
		CreatedAt: now, Operation: store.AIUsageOpSummarize, Provider: "gemini", Model: "gemini-2.5-flash",
		StoryID: &storyBID, PromptTokens: 400, CompletionTokens: 100, CostUSD: 0.05, CostKnown: true,
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("Family OpenLede", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.nowFunc = func() time.Time { return now }
	srv.Fetcher = ingest.NewFetcher("TestMultiUserWeb", 5*time.Second)
	srv.Fetcher.AllowPrivateNetworks = true
	h := srv.Handler()

	doAs := func(u *store.User, method, target string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		var body *strings.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		} else {
			body = strings.NewReader("")
		}
		req := httptest.NewRequest(method, target, body)
		req = req.WithContext(WithUser(req.Context(), *u))
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Sec-Fetch-Site", "same-origin")
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Editions isolation: Alice sees only Alice's briefing; Bob sees only Bob's briefing.
	aliceHome := doAs(alice, http.MethodGet, "/", nil)
	if aliceHome.Code != http.StatusOK || !strings.Contains(aliceHome.Body.String(), "AlicePrivateHeadline") || strings.Contains(aliceHome.Body.String(), "BobPrivateHeadline") {
		t.Fatalf("Alice home leaked or missed content: status=%d", aliceHome.Code)
	}
	bobHome := doAs(bob, http.MethodGet, "/", nil)
	if bobHome.Code != http.StatusOK || !strings.Contains(bobHome.Body.String(), "BobPrivateHeadline") || strings.Contains(bobHome.Body.String(), "AlicePrivateHeadline") {
		t.Fatalf("Bob home leaked or missed content: status=%d", bobHome.Code)
	}

	// 2. Story permalink & Reader View ownership verification + auto-mark-read isolation.
	// Bob attempting GET on Alice's unread story/reader must return 404 and leave Alice's story UNREAD.
	bobCrossStoryRec := doAs(bob, http.MethodGet, fmt.Sprintf("/stories/%d", storyAID), nil)
	if bobCrossStoryRec.Code != http.StatusNotFound {
		t.Fatalf("Bob GET Alice's story must return 404, got %d", bobCrossStoryRec.Code)
	}
	bobCrossReaderRec := doAs(bob, http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", storyAID, artAID), nil)
	if bobCrossReaderRec.Code != http.StatusNotFound {
		t.Fatalf("Bob GET Alice's reader view must return 404, got %d", bobCrossReaderRec.Code)
	}
	if stBefore, _ := repoA.GetStory(ctx, storyAID); stBefore == nil || stBefore.ReadAt != nil {
		t.Fatalf("Bob's cross-user GETs must not auto-mark Alice's story read: %+v", stBefore)
	}

	// Alice opening her own story and reader view succeeds and auto-marks Alice's story read (leaving Bob untouched).
	aliceStoryRec := doAs(alice, http.MethodGet, fmt.Sprintf("/stories/%d", storyAID), nil)
	if aliceStoryRec.Code != http.StatusOK || !strings.Contains(aliceStoryRec.Body.String(), "AlicePrivateHeadline") {
		t.Fatalf("Alice GET own story failed: %d", aliceStoryRec.Code)
	}
	if stAfterStory, _ := repoA.GetStory(ctx, storyAID); stAfterStory == nil || stAfterStory.ReadAt == nil {
		t.Fatalf("expected Alice GET own story to auto-mark read: %+v", stAfterStory)
	}
	if stBobAfterAliceRead, _ := repoB.GetStory(ctx, storyBID); stBobAfterAliceRead == nil || stBobAfterAliceRead.ReadAt != nil {
		t.Fatalf("Alice reading her own story must not mark Bob's story read: %+v", stBobAfterAliceRead)
	}

	aliceReaderRec := doAs(alice, http.MethodGet, fmt.Sprintf("/stories/%d/reader/%d", storyAID, artAID), nil)
	if aliceReaderRec.Code != http.StatusOK || !strings.Contains(aliceReaderRec.Body.String(), "Alice&#39;s full readable article body") {
		t.Fatalf("Alice GET own reader view failed: status=%d", aliceReaderRec.Code)
	}

	// Reset Alice's story unread before verifying Bob's cross-user POSTs cannot mutate Alice's read/saved/block state.
	if _, err := repoA.SetStoryRead(ctx, storyAID, false); err != nil {
		t.Fatal(err)
	}

	// 3. Cross-user story mutations (read/save/block-domain) must return 404 and leave Alice untouched.
	for _, tc := range []struct {
		path string
		form url.Values
	}{
		{fmt.Sprintf("/stories/%d/read", storyAID), url.Values{"read": {"1"}}},
		{fmt.Sprintf("/stories/%d/save", storyAID), url.Values{"saved": {"0"}}},
		{fmt.Sprintf("/stories/%d/block-domain", storyAID), url.Values{"domain": {"alice-feed.example"}}},
	} {
		rec := doAs(bob, http.MethodPost, tc.path, tc.form)
		if rec.Code != http.StatusNotFound {
			t.Errorf("Bob POST %s must return 404, got %d", tc.path, rec.Code)
		}
	}
	aliceStoryAfter, _ := repoA.GetStory(ctx, storyAID)
	if aliceStoryAfter == nil || aliceStoryAfter.ReadAt != nil || !aliceStoryAfter.Saved {
		t.Fatalf("Bob's cross-user POSTs mutated Alice's story: %+v", aliceStoryAfter)
	}
	if hasBlocked, _ := repoA.HasBlockedDomain(ctx, "alice-feed.example"); hasBlocked {
		t.Fatalf("Bob's cross-user block-domain mutated Alice's blocked domains")
	}

	// 3b. Per-user Hide read preference isolation: Alice enabling Hide read must NOT affect Bob.
	if _, err := repoA.SetStoryRead(ctx, storyAID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := repoB.SetStoryRead(ctx, storyBID, true); err != nil {
		t.Fatal(err)
	}
	aliceHideRec := doAs(alice, http.MethodPost, "/preferences/hide-read", url.Values{"hide_read": {"1"}, "return_to": {"/"}})
	if aliceHideRec.Code != http.StatusSeeOther {
		t.Fatalf("Alice POST /preferences/hide-read failed: %d", aliceHideRec.Code)
	}
	aliceHomeHidden := doAs(alice, http.MethodGet, "/", nil)
	if strings.Contains(aliceHomeHidden.Body.String(), "AlicePrivateHeadline") {
		t.Error("expected Alice GET / to hide Alice's read story after enabling Hide read")
	}
	bobHomeStillShowsRead := doAs(bob, http.MethodGet, "/", nil)
	if !strings.Contains(bobHomeStillShowsRead.Body.String(), "BobPrivateHeadline") {
		t.Error("Alice enabling Hide read must NOT hide Bob's read stories")
	}
	if _, err := repoA.SetStoryRead(ctx, storyAID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := repoB.SetStoryRead(ctx, storyBID, false); err != nil {
		t.Fatal(err)
	}
	if err := repoA.SetHideRead(ctx, false); err != nil {
		t.Fatal(err)
	}

	// 4. Archive FTS search & saved filter isolation.
	bobSearchAlice := doAs(bob, http.MethodGet, "/search?q=AlicePrivateToken", nil)
	if bobSearchAlice.Code != http.StatusOK || strings.Contains(bobSearchAlice.Body.String(), "AlicePrivateHeadline") {
		t.Fatalf("Bob FTS search leaked Alice's story: status=%d", bobSearchAlice.Code)
	}
	bobSaved := doAs(bob, http.MethodGet, "/search?saved=1", nil)
	if bobSaved.Code != http.StatusOK || strings.Contains(bobSaved.Body.String(), "AlicePrivateHeadline") {
		t.Fatalf("Bob saved search leaked Alice's saved story: status=%d", bobSaved.Code)
	}

	// 5. OPML import & export isolation.
	opmlPayload := `<?xml version="1.0" encoding="UTF-8"?><opml version="2.0"><body><outline text="Bob Imported Feed" xmlUrl="https://bob-imported.example/feed.xml"/></body></opml>`
	importReq := httptest.NewRequest(http.MethodPost, "/sources/import", strings.NewReader(opmlPayload))
	importReq = importReq.WithContext(WithUser(importReq.Context(), *bob))
	importReq.Header.Set("Content-Type", "text/xml")
	importReq.Header.Set("Sec-Fetch-Site", "same-origin")
	importRec := httptest.NewRecorder()
	h.ServeHTTP(importRec, importReq)
	if importRec.Code != http.StatusSeeOther {
		t.Fatalf("Bob OPML import failed: %d (%s)", importRec.Code, importRec.Body.String())
	}

	aliceExport := doAs(alice, http.MethodGet, "/sources/export.opml", nil)
	if aliceExport.Code != http.StatusOK || !strings.Contains(aliceExport.Body.String(), "alice-feed.example") || strings.Contains(aliceExport.Body.String(), "bob-feed.example") || strings.Contains(aliceExport.Body.String(), "bob-imported.example") {
		t.Fatalf("Alice OPML export leaked Bob's sources: %s", aliceExport.Body.String())
	}
	bobExport := doAs(bob, http.MethodGet, "/sources/export.opml", nil)
	if bobExport.Code != http.StatusOK || !strings.Contains(bobExport.Body.String(), "bob-imported.example") || strings.Contains(bobExport.Body.String(), "alice-feed.example") {
		t.Fatalf("Bob OPML export leaked Alice's sources: %s", bobExport.Body.String())
	}

	// 6. /usage spend view isolation.
	aliceUsage := doAs(alice, http.MethodGet, "/usage", nil)
	if aliceUsage.Code != http.StatusOK || !strings.Contains(aliceUsage.Body.String(), "$0.42") || strings.Contains(aliceUsage.Body.String(), "$0.05") {
		t.Fatalf("Alice /usage spend leaked Bob's spend or missed Alice's: status=%d", aliceUsage.Code)
	}
	bobUsage := doAs(bob, http.MethodGet, "/usage", nil)
	if bobUsage.Code != http.StatusOK || !strings.Contains(bobUsage.Body.String(), "$0.05") || strings.Contains(bobUsage.Body.String(), "$0.42") {
		t.Fatalf("Bob /usage spend leaked Alice's spend or missed Bob's: status=%d", bobUsage.Code)
	}

	// 7. Onboarding isolation: Alice skipping onboarding (including browser cookie) must NOT hide Bob's banner.
	aliceSkipRec := doAs(alice, http.MethodPost, "/onboarding/skip", url.Values{"return_to": {"/"}})
	if aliceSkipRec.Code != http.StatusSeeOther {
		t.Fatalf("Alice POST /onboarding/skip failed: %d", aliceSkipRec.Code)
	}
	aliceCookies := aliceSkipRec.Result().Cookies()

	aliceHomeAfterSkip := doAs(alice, http.MethodGet, "/", nil, aliceCookies...)
	if strings.Contains(aliceHomeAfterSkip.Body.String(), "Personalize Your Daily Briefing") {
		t.Errorf("Alice onboarding banner should be hidden after Alice skipped")
	}
	// Bob sharing the same browser (with Alice's cookie!) must STILL see Bob's onboarding banner.
	bobHomeWithAliceCookie := doAs(bob, http.MethodGet, "/", nil, aliceCookies...)
	if !strings.Contains(bobHomeWithAliceCookie.Body.String(), "Personalize Your Daily Briefing") {
		t.Errorf("Bob onboarding banner must NOT be suppressed by Alice skipping onboarding")
	}
	// Bob completing onboarding adds interests ONLY for Bob.
	bobOnboardRec := doAs(bob, http.MethodPost, "/onboarding", url.Values{
		"action":   {"save"},
		"interest": {"Sports > Rugby"},
	})
	if bobOnboardRec.Code != http.StatusSeeOther {
		t.Fatalf("Bob POST /onboarding failed: %d", bobOnboardRec.Code)
	}
	if hasAliceInts, _ := repoA.HasInterests(ctx); hasAliceInts {
		t.Errorf("Bob onboarding leaked interests into Alice's account")
	}
	if hasBobInts, _ := repoB.HasInterests(ctx); !hasBobInts {
		t.Errorf("Bob onboarding did not persist Bob's interests")
	}

	// 8. Refresh trigger isolation (split-container mode: Pipeline == nil).
	bobRefreshRec := doAs(bob, http.MethodPost, "/ingest", nil)
	if bobRefreshRec.Code != http.StatusSeeOther {
		t.Fatalf("Bob POST /ingest failed: %d", bobRefreshRec.Code)
	}
	reqA, _ := repoA.GetRefreshRequest(ctx)
	reqB, _ := repoB.GetRefreshRequest(ctx)
	if reqA != nil {
		t.Errorf("Bob's POST /ingest leaked refresh request to Alice: %+v", reqA)
	}
	if reqB == nil || reqB.State != store.RefreshStatePending {
		t.Errorf("expected pending refresh request for Bob, got %+v", reqB)
	}

	// 9. Refresh trigger isolation in `openlede run` mode with PipelineForUser wired.
	cfg := config.Default()
	var bgWG sync.WaitGroup
	var ranMu sync.Mutex
	var resolvedUserIDs []int64
	srvWithPipe, err := NewServer("Family Run", st, pipeline.New(cfg, repoA), ctx, &bgWG)
	if err != nil {
		t.Fatal(err)
	}
	srvWithPipe.PipelineForUser = func(userID int64) *pipeline.Pipeline {
		ranMu.Lock()
		resolvedUserIDs = append(resolvedUserIDs, userID)
		ranMu.Unlock()
		p := pipeline.New(cfg, st.ForUser(userID))
		p.Fetcher.AllowPrivateNetworks = true
		return p
	}
	hRun := srvWithPipe.Handler()
	// GET / must not call PipelineForUser just to render the header CanIngest button.
	getRunBob := httptest.NewRequest(http.MethodGet, "/", nil)
	getRunBob = getRunBob.WithContext(WithUser(getRunBob.Context(), *bob))
	recGetBob := httptest.NewRecorder()
	hRun.ServeHTTP(recGetBob, getRunBob)
	if recGetBob.Code != http.StatusOK {
		t.Fatalf("Bob GET / (run mode) failed: %d", recGetBob.Code)
	}
	ranMu.Lock()
	getCalls := len(resolvedUserIDs)
	ranMu.Unlock()
	if getCalls != 0 {
		t.Fatalf("GET / must not invoke PipelineForUser, got %d calls", getCalls)
	}

	reqRunBob := httptest.NewRequest(http.MethodPost, "/ingest", nil)
	reqRunBob = reqRunBob.WithContext(WithUser(reqRunBob.Context(), *bob))
	reqRunBob.Header.Set("Sec-Fetch-Site", "same-origin")
	recRunBob := httptest.NewRecorder()
	hRun.ServeHTTP(recRunBob, reqRunBob)
	bgWG.Wait()
	if recRunBob.Code != http.StatusSeeOther {
		t.Fatalf("Bob POST /ingest (run mode) failed: %d", recRunBob.Code)
	}
	ranMu.Lock()
	defer ranMu.Unlock()
	if len(resolvedUserIDs) == 0 || resolvedUserIDs[0] != bob.ID {
		t.Fatalf("expected PipelineForUser invoked with Bob's ID (%d), got %v", bob.ID, resolvedUserIDs)
	}
}

func TestWebMultiUserAIFallbackIsolationAndAdminHouseholdUsage(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

	alice, err := st.GetUser(ctx, store.DefaultUserID)
	if err != nil || alice == nil {
		t.Fatalf("GetUser(DefaultUserID): (%+v, %v)", alice, err)
	}
	alice.ExternalSubject = "alice"
	alice.DisplayName = "Alice Admin"
	alice.Role = store.UserRoleAdmin
	if err := st.UpdateUser(ctx, *alice); err != nil {
		t.Fatalf("UpdateUser(alice): %v", err)
	}
	bobID, err := st.CreateUser(ctx, store.User{
		ExternalSubject: "bob",
		DisplayName:     "Bob Member",
		Role:            store.UserRoleMember,
		Timezone:        "UTC",
		Enabled:         true,
	})
	if err != nil {
		t.Fatalf("CreateUser(bob): %v", err)
	}
	bob, err := st.GetUser(ctx, bobID)
	if err != nil || bob == nil {
		t.Fatalf("GetUser(bob): (%+v, %v)", bob, err)
	}

	repoA := st.ForUser(alice.ID)
	repoB := st.ForUser(bob.ID)

	// Record isolated AI usage: Alice $0.42 (openai), Bob $0.05 (gemini).
	if _, err := repoA.RecordAIUsage(ctx, store.AIUsage{
		CreatedAt: now, Operation: store.AIUsageOpSummarize, Provider: "openai", Model: "gpt-4o-mini",
		PromptTokens: 2000, CompletionTokens: 500, CostUSD: 0.42, CostKnown: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repoB.RecordAIUsage(ctx, store.AIUsage{
		CreatedAt: now, Operation: store.AIUsageOpSummarize, Provider: "gemini", Model: "gemini-2.5-flash",
		PromptTokens: 1000, CompletionTokens: 200, CostUSD: 0.05, CostKnown: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Alice's last run had a fallback error; Bob's last run succeeded cleanly.
	if err := repoA.SetLastRunStats(ctx, store.LastRunStats{
		CompletedAt: now, EditionDate: "2026-06-15", StoriesBuilt: 2, SourcesOK: 1,
		AI: &store.AIRunStatus{
			Summarizer:        "openai:gpt-4o-mini",
			FallbackToLocal:   true,
			FallbackCount:     1,
			LastFallbackError: "HTTP 429: Alice rate limited",
			Fallbacks: []store.AIFallbackDiagnostic{
				{Operation: store.AIUsageOpSummarize, Provider: "openai:gpt-4o-mini", Count: 1, LastError: "HTTP 429: Alice rate limited"},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := repoB.SetLastRunStats(ctx, store.LastRunStats{
		CompletedAt: now, EditionDate: "2026-06-15", StoriesBuilt: 1, SourcesOK: 1,
		AI: &store.AIRunStatus{
			Summarizer:      "openai:gpt-4o-mini",
			FallbackToLocal: true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer("Family AI", st, nil, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.nowFunc = func() time.Time { return now }
	if err := srv.ConfigureAuth(config.AuthConfig{
		Mode:           config.AuthModeProxy,
		TrustedProxies: config.StringList{"127.0.0.1/32"},
	}); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	doProxy := func(subject, target string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.RemoteAddr = "127.0.0.1:43210"
		req.Header.Set("Remote-User", subject)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Alice sees her fallback warning banner on /; Bob must NOT see Alice's fallback warning.
	aliceHome := doProxy(alice.ExternalSubject, "/")
	if aliceHome.Code != http.StatusOK || !strings.Contains(aliceHome.Body.String(), "Alice rate limited") {
		t.Fatalf("expected Alice to see her own fallback warning, status=%d", aliceHome.Code)
	}
	bobHome := doProxy(bob.ExternalSubject, "/")
	if bobHome.Code != http.StatusOK {
		t.Fatalf("Bob GET / returned %d", bobHome.Code)
	}
	if strings.Contains(bobHome.Body.String(), "ai-fallback-banner") || strings.Contains(bobHome.Body.String(), "Alice rate limited") {
		t.Errorf("Bob GET / leaked Alice's AI fallback warning")
	}

	// 2. Default /usage for admin Alice shows only Alice's spend ($0.42) plus Household scope link.
	alicePersonal := doProxy(alice.ExternalSubject, "/usage")
	if alicePersonal.Code != http.StatusOK {
		t.Fatalf("Alice GET /usage returned %d", alicePersonal.Code)
	}
	apBody := alicePersonal.Body.String()
	if !strings.Contains(apBody, "$0.42") || strings.Contains(apBody, "$0.05") || strings.Contains(apBody, "$0.47") {
		t.Errorf("Alice personal /usage should show only $0.42, got unexpected totals")
	}
	if !strings.Contains(apBody, `href="/usage?scope=all"`) {
		t.Errorf("expected admin Alice to see Household usage link")
	}

	// 3. Household /usage?scope=all for admin Alice aggregates Alice + Bob ($0.47) with per-member breakdown.
	aliceHousehold := doProxy(alice.ExternalSubject, "/usage?scope=all")
	if aliceHousehold.Code != http.StatusOK {
		t.Fatalf("Alice GET /usage?scope=all returned %d", aliceHousehold.Code)
	}
	if cc := aliceHousehold.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("expected Cache-Control: no-store on admin household /usage, got %q", cc)
	}
	ahBody := aliceHousehold.Body.String()
	for _, want := range []string{
		"Household Total",
		"Household Monthly Summary",
		"Breakdown by Household Member",
		"$0.47",
		"Alice Admin",
		"Bob Member",
		"$0.42",
		"$0.05",
		`href="/usage?month=2026-05&amp;scope=all"`,
	} {
		if !strings.Contains(ahBody, want) {
			t.Errorf("Alice GET /usage?scope=all missing %q", want)
		}
	}

	// 4. Member Bob requesting /usage?scope=all must fail closed to Bob's own usage ($0.05 only).
	bobHouseholdAttempt := doProxy(bob.ExternalSubject, "/usage?scope=all")
	if bobHouseholdAttempt.Code != http.StatusOK {
		t.Fatalf("Bob GET /usage?scope=all returned %d", bobHouseholdAttempt.Code)
	}
	bhBody := bobHouseholdAttempt.Body.String()
	if !strings.Contains(bhBody, "$0.05") {
		t.Errorf("Bob /usage missing Bob's own spend $0.05")
	}
	for _, forbidden := range []string{"$0.42", "$0.47", "Household Total", "Breakdown by Household Member", "Alice Admin", "Alice rate limited"} {
		if strings.Contains(bhBody, forbidden) {
			t.Errorf("Bob GET /usage?scope=all leaked %q", forbidden)
		}
	}
}
