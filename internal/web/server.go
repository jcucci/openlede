package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jcucci/openlede/internal/auth"
	"github.com/jcucci/openlede/internal/catalog"
	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/paywall"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/store"
	"github.com/jcucci/openlede/internal/summarize"
)

//go:embed templates/*.html static/*
var assets embed.FS

// Server serves the OpenLede daily briefing web UI and management endpoints.
type Server struct {
	SiteTitle            string
	Store                store.Repository
	Catalog              *catalog.InterestCatalog                 // embedded curated interest catalog; defaults to catalog.DefaultInterests()
	SourceCatalog        *catalog.SourceCatalog                   // embedded curated paywall-free source catalog; defaults to catalog.DefaultSources()
	Pipeline             *pipeline.Pipeline                       // optional; nil in read-only web container mode
	PipelineForUser      func(userID int64) *pipeline.Pipeline    // optional per-user pipeline resolver for multi-user `openlede run`
	Fetcher              *ingest.Fetcher                          // SSRF-safe fetcher used for feed auto-discovery
	ConfigBlockedDomains []string                                 // configured paywall domains merged with persisted blocklist at runtime
	Auth                 config.AuthConfig                        // optional multi-user authentication settings (default mode "none")

	trustedProxies *auth.TrustedProxies
	loginLimiter   *auth.LoginRateLimiter
	hashSem        chan struct{}
	passwordHasher func(string) (string, error)
	dummyVerifier  func(string)

	baseCtx   context.Context
	bgWG      *sync.WaitGroup
	templates map[string]*template.Template
	nowFunc   func() time.Time
}

// NewServer builds the HTTP server handler. Pass lifecycleCtx and bgWG so manual
// refreshes respect graceful shutdown before storage closes.
func NewServer(siteTitle string, st store.Repository, pipe *pipeline.Pipeline, lifecycleCtx context.Context, bgWG *sync.WaitGroup) (*Server, error) {
	if siteTitle == "" {
		siteTitle = "OpenLede Daily"
	}
	if lifecycleCtx == nil {
		lifecycleCtx = context.Background()
	}
	funcs := template.FuncMap{
		"join": strings.Join,
		"formatWeight": func(w float64) string {
			return strconv.FormatFloat(w, 'f', -1, 64)
		},
		"outboundURL": func(a store.Article) string {
			if u := ingest.SanitizeOutboundURL(a.OriginalURL); u != "" {
				return u
			}
			return ingest.SanitizeOutboundURL(a.CanonicalURL)
		},
	}
	pages := []string{"edition.html", "story.html", "reader.html", "search.html", "sources.html", "interests.html", "onboarding.html", "onboarding_sources.html", "usage.html", "login.html", "setup.html", "admin_users.html"}
	tmpls := make(map[string]*template.Template, len(pages))
	for _, p := range pages {
		t, err := template.New(p).Funcs(funcs).ParseFS(assets, "templates/layout.html", "templates/"+p)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", p, err)
		}
		tmpls[p] = t
	}
	var (
		fetcher       *ingest.Fetcher
		configBlocked []string
	)
	if pipe != nil && pipe.Fetcher != nil {
		fetcher = pipe.Fetcher
	} else {
		defCfg := config.Default()
		fetcher = ingest.NewFetcher(defCfg.Ingest.UserAgent, time.Duration(defCfg.Ingest.TimeoutSeconds)*time.Second)
	}
	if pipe != nil && pipe.Cfg != nil {
		configBlocked = pipe.Cfg.Paywall.EffectiveBlockedDomains()
	} else {
		configBlocked = config.Default().Paywall.EffectiveBlockedDomains()
	}
	return &Server{
		SiteTitle:            siteTitle,
		Store:                normalizeRepository(st),
		Catalog:              catalog.DefaultInterests(),
		SourceCatalog:        catalog.DefaultSources(),
		Pipeline:             pipe,
		Fetcher:              fetcher,
		ConfigBlockedDomains: configBlocked,
		baseCtx:              lifecycleCtx,
		bgWG:                 bgWG,
		templates:            tmpls,
		nowFunc:              time.Now,
	}, nil
}

func normalizeRepository(r store.Repository) store.Repository {
	if r == nil {
		return nil
	}
	if v := reflect.ValueOf(r); v.Kind() == reflect.Ptr && v.IsNil() {
		return nil
	}
	return r
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	staticFS, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLoginSubmit)
	mux.HandleFunc("POST /logout", s.handleLogout)
	mux.HandleFunc("GET /setup", s.handleSetupPage)
	mux.HandleFunc("POST /setup", s.handleSetupSubmit)
	mux.HandleFunc("GET /admin/users", s.handleAdminUsersPage)
	mux.HandleFunc("POST /admin/users", s.handleAdminCreateUser)
	mux.HandleFunc("POST /admin/users/{id}/update", s.handleAdminUpdateUser)
	mux.HandleFunc("POST /admin/users/{id}/password", s.handleAdminResetPassword)
	mux.HandleFunc("POST /admin/users/{id}/toggle", s.handleAdminToggleUser)
	mux.HandleFunc("GET /{$}", s.handleLatestEdition)
	mux.HandleFunc("GET /editions/{date}", s.handleEditionByDate)
	mux.HandleFunc("GET /stories/{id}", s.handleStory)
	mux.HandleFunc("GET /stories/{storyID}/reader/{articleID}", s.handleStoryReader)
	mux.HandleFunc("POST /stories/{id}/read", s.handleSetStoryRead)
	mux.HandleFunc("POST /stories/{id}/save", s.handleSetStorySaved)
	mux.HandleFunc("POST /stories/{id}/block-domain", s.handleBlockStoryDomain)
	mux.HandleFunc("GET /search", s.handleSearch)
	mux.HandleFunc("GET /usage", s.handleUsage)

	mux.HandleFunc("GET /sources", s.handleSourcesPage)
	mux.HandleFunc("POST /sources", s.handleAddSource)
	mux.HandleFunc("POST /sources/catalog", s.handleAddCatalogSource)
	mux.HandleFunc("POST /sources/blocked-domains", s.handleAddBlockedDomain)
	mux.HandleFunc("POST /sources/blocked-domains/delete", s.handleDeleteBlockedDomain)
	mux.HandleFunc("POST /sources/import", s.handleImportOPML)
	mux.HandleFunc("GET /sources/export.opml", s.handleExportOPML)
	mux.HandleFunc("POST /sources/{id}/toggle", s.handleToggleSource)
	mux.HandleFunc("POST /sources/{id}/retry", s.handleRetrySource)
	mux.HandleFunc("POST /sources/{id}/delete", s.handleDeleteSource)

	mux.HandleFunc("GET /onboarding", s.handleOnboardingPage)
	mux.HandleFunc("POST /onboarding", s.handleOnboardingSubmit)
	mux.HandleFunc("GET /onboarding/sources", s.handleOnboardingSourcesPage)
	mux.HandleFunc("POST /onboarding/sources", s.handleOnboardingSourcesSubmit)
	mux.HandleFunc("POST /onboarding/skip", s.handleOnboardingSkip)

	mux.HandleFunc("GET /interests", s.handleInterestsPage)
	mux.HandleFunc("GET /interests/browse", s.handleBrowseInterestsPage)
	mux.HandleFunc("POST /interests/browse", s.handleBrowseInterestsSubmit)
	mux.HandleFunc("POST /interests", s.handleAddInterest)
	mux.HandleFunc("POST /interests/{id}", s.handleUpdateInterest)
	mux.HandleFunc("POST /interests/{id}/toggle", s.handleToggleInterest)
	mux.HandleFunc("POST /interests/{id}/delete", s.handleDeleteInterest)

	mux.HandleFunc("POST /ingest", s.handleRunIngest)
	mux.HandleFunc("POST /preferences/theme", s.handleSetTheme)
	mux.HandleFunc("POST /preferences/hide-read", s.handleSetHideRead)

	// Protect all state-changing endpoints against cross-origin CSRF via Fetch Metadata / Origin checks,
	// then enforce opt-in authentication middleware (pass-through when auth.mode == "none").
	csrf := http.NewCrossOriginProtection()
	return withSecurityHeaders(csrf.Handler(s.withAuth(mux)))
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		// Use "same-origin" rather than "no-referrer": under the Fetch spec,
		// "no-referrer" causes browsers to send "Origin: null" on HTML form POSTs.
		// Over plain HTTP on a LAN (non-secure context), browsers omit Sec-Fetch-Site,
		// so http.CrossOriginProtection falls back to comparing Origin against Host
		// and rejects "Origin: null" with 403. "same-origin" still strips Referer on
		// all cross-origin navigations while preserving Origin on same-origin POSTs.
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'none'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

var statusMessages = map[string]string{
	"refresh_started":        "Edition refresh started in background. Reload in a few seconds.",
	"refresh_queued":         "Edition refresh requested. The aggregator will pick it up shortly — reload in a few seconds.",
	"refresh_queued_offline": "Edition refresh queued, but the aggregator does not appear to be running. It will run once the aggregator starts.",
	"refresh_already_queued": "An edition refresh is already queued for the aggregator.",
	"refresh_busy":           "An edition refresh is already in progress.",
}

type monthlyAISpendDisplay struct {
	Label   string
	Tooltip string
	Warning bool
}

type aiFallbackBanner struct {
	Active  bool
	Summary string
	Detail  string
}

type baseView struct {
	SiteTitle          string
	PageTitle          string
	ActiveNav          string
	LayoutClass        string
	Theme              string
	PageScript         string
	ReturnTo           string
	CanIngest          bool
	Flash              string
	ScheduleStatus     string
	RefreshStatus      string
	LastRunShort       string
	LastRunDetail      string
	NextRunFooter      string
	MonthlyAISpend     monthlyAISpendDisplay
	AIFallbackWarning  aiFallbackBanner
	AuthActive         bool
	AuthMode           string
	CurrentUserName    string
	CurrentUserSubject string
	IsAdmin            bool
	HideNav            bool
}

const (
	scheduleInProgressGrace = 15 * time.Minute
	healthDBTimeout         = 250 * time.Millisecond

	editionPageScriptPath = "/static/edition.js"

	themeCookieName   = "openlede_theme"
	themeCookieMaxAge = 365 * 24 * 60 * 60
	themeLight        = "light"
	themeDark         = "dark"
	themeSystem       = "system"
)

func (s *Server) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

func (s *Server) buildBaseView(r *http.Request, pageTitle, activeNav, returnTo, flash string) baseView {
	state := s.buildBaseViewState(r, pageTitle, activeNav, returnTo, flash)
	return state.view
}

func (s *Server) buildBaseViewWithLoc(r *http.Request, pageTitle, activeNav, returnTo, flash string) (baseView, *time.Location) {
	state := s.buildBaseViewState(r, pageTitle, activeNav, returnTo, flash)
	return state.view, state.displayLoc
}

type baseViewState struct {
	view              baseView
	displayLoc        *time.Location
	now               time.Time
	runtimeStatus     store.RuntimeStatus
	aiStatus          *store.AIRunStatus
	currentMonthUsage store.AIUsageSummary
	currentMonthErr   error
}

func (s *Server) buildBaseViewState(r *http.Request, pageTitle, activeNav, returnTo, flash string) baseViewState {
	ctx := r.Context()
	repo := s.storeForRequest(r)
	now := s.now()
	var runtimeStatus store.RuntimeStatus
	if repo != nil {
		runtimeStatus, _ = repo.GetRuntimeStatus(ctx)
	}
	schedState := runtimeStatus.Scheduler
	refreshReq := runtimeStatus.Refresh
	lastRun := runtimeStatus.LastRun

	displayLoc := now.Location()
	if schedState != nil && !schedState.NextRunAt.IsZero() {
		displayLoc = schedState.NextRunAt.Location()
	} else if u, ok := UserFromContext(ctx); ok && strings.TrimSpace(u.Timezone) != "" {
		if loc, err := time.LoadLocation(strings.TrimPrefix(strings.TrimSpace(u.Timezone), ":")); err == nil {
			displayLoc = loc
		}
	}

	var schedStatus, refreshStatus string
	if refreshReq != nil && refreshReq.IsFresh(now) {
		switch refreshReq.State {
		case store.RefreshStateRunning:
			refreshStatus = store.RefreshStateRunning
			schedStatus = "Edition refresh in progress" + scheduleSpecSuffix(schedState)
		case store.RefreshStatePending:
			refreshStatus = store.RefreshStatePending
			schedStatus = "Edition refresh queued for aggregator"
		}
	}
	if schedStatus == "" {
		schedStatus = formatScheduleStatus(schedState, now)
		if strings.HasPrefix(schedStatus, "Edition refresh in progress") {
			refreshStatus = store.RefreshStateRunning
		}
	}

	lastRunShort := formatLastRunShort(lastRun, displayLoc)
	lastRunDetail := formatLastRunDetail(lastRun, displayLoc)

	var nextRunFooter string
	if (lastRunDetail != "" || refreshStatus != "") &&
		schedState != nil && !schedState.NextRunAt.IsZero() && !now.After(schedState.NextRunAt) {
		nextRunFooter = fmt.Sprintf("Next scheduled run: %s%s",
			schedState.NextRunAt.Format("Mon, Jan 2, 15:04 MST"), scheduleSpecSuffix(schedState))
	}

	aiStatus := s.resolveAIStatus(r, runtimeStatus)
	fallbackBanner := formatAIFallbackBanner(aiStatus)

	var (
		monthlySpend      monthlyAISpendDisplay
		currentMonthUsage store.AIUsageSummary
		currentMonthErr   error
	)
	if repo != nil {
		startUTC, endUTC, monthLabel := calendarMonthBounds(now, displayLoc)
		currentMonthUsage, currentMonthErr = repo.GetAIUsageSummary(ctx, startUTC, endUTC)
		if currentMonthErr == nil {
			monthlySpend = formatAIStatusDisplay(currentMonthUsage, monthLabel, aiStatus)
		}
	} else if aiStatus != nil {
		_, _, monthLabel := calendarMonthBounds(now, displayLoc)
		monthlySpend = formatAIStatusDisplay(store.AIUsageSummary{}, monthLabel, aiStatus)
	}

	authActive := s.authActive()
	authMode := s.authMode()
	var currentUserName, currentUserSubject string
	var isAdmin bool
	if authActive {
		if u, ok := UserFromContext(ctx); ok {
			currentUserSubject = u.ExternalSubject
			currentUserName = strings.TrimSpace(u.DisplayName)
			if currentUserName == "" {
				currentUserName = u.ExternalSubject
			}
			isAdmin = u.Role == store.UserRoleAdmin
		}
	}

	return baseViewState{
		view: baseView{
			SiteTitle:          s.SiteTitle,
			PageTitle:          pageTitle,
			ActiveNav:          activeNav,
			Theme:              readThemePreference(r),
			ReturnTo:           safeRedirectTarget(returnTo, "/"),
			CanIngest:          s.Pipeline != nil || s.PipelineForUser != nil || repo != nil,
			Flash:              flash,
			ScheduleStatus:     schedStatus,
			RefreshStatus:      refreshStatus,
			LastRunShort:       lastRunShort,
			LastRunDetail:      lastRunDetail,
			NextRunFooter:      nextRunFooter,
			MonthlyAISpend:     monthlySpend,
			AIFallbackWarning:  fallbackBanner,
			AuthActive:         authActive,
			AuthMode:           authMode,
			CurrentUserName:    currentUserName,
			CurrentUserSubject: currentUserSubject,
			IsAdmin:            isAdmin,
		},
		displayLoc:        displayLoc,
		now:               now,
		runtimeStatus:     runtimeStatus,
		aiStatus:          aiStatus,
		currentMonthUsage: currentMonthUsage,
		currentMonthErr:   currentMonthErr,
	}
}

func (s *Server) resolveAIStatus(_ *http.Request, rt store.RuntimeStatus) *store.AIRunStatus {
	var base *store.AIRunStatus
	if rt.AIConfig != nil {
		cp := rt.AIConfig.ConfigOnly()
		base = &cp
	} else if s.Pipeline != nil {
		cp := s.Pipeline.ConfiguredAIStatus()
		base = &cp
	}
	if rt.LastRun != nil && rt.LastRun.AI != nil {
		if base == nil {
			cp := *rt.LastRun.AI
			if len(rt.LastRun.AI.Fallbacks) > 0 {
				cp.Fallbacks = append([]store.AIFallbackDiagnostic(nil), rt.LastRun.AI.Fallbacks...)
			}
			return &cp
		}
		// Keep live aggregator provider configuration from AIConfig/Pipeline, and attach the user's
		// most recent run fallback diagnostics while LLM features remain enabled.
		if base.HasLLMConfigured() && rt.LastRun.AI.FallbackCount > 0 {
			base.FallbackCount = rt.LastRun.AI.FallbackCount
			base.LastFallbackError = rt.LastRun.AI.LastFallbackError
			if len(rt.LastRun.AI.Fallbacks) > 0 {
				base.Fallbacks = append([]store.AIFallbackDiagnostic(nil), rt.LastRun.AI.Fallbacks...)
			}
		}
		return base
	}
	return base
}

func formatScheduleStatus(state *store.SchedulerState, now time.Time) string {
	if state == nil || state.NextRunAt.IsZero() {
		return ""
	}
	suffix := scheduleSpecSuffix(state)
	if !now.After(state.NextRunAt) {
		return fmt.Sprintf("Next edition: %s%s", state.NextRunAt.Format("Mon, Jan 2, 15:04 MST"), suffix)
	}
	if now.Sub(state.NextRunAt) <= scheduleInProgressGrace {
		return fmt.Sprintf("Edition refresh in progress%s", suffix)
	}
	// Stale state from a stopped or crashed scheduler; hide rather than display a past run as upcoming.
	return ""
}

func scheduleSpecSuffix(state *store.SchedulerState) string {
	if state == nil {
		return ""
	}
	switch state.Mode {
	case "daily":
		if state.Spec != "" {
			return fmt.Sprintf(" (daily at %s)", state.Spec)
		}
	case "interval":
		if state.Spec != "" {
			return fmt.Sprintf(" (every %s)", state.Spec)
		}
	}
	return ""
}

func formatLastRunShort(stats *store.LastRunStats, loc *time.Location) string {
	if stats == nil || stats.CompletedAt.IsZero() {
		return ""
	}
	ts := stats.CompletedAt.In(loc).Format("Mon, Jan 2, 15:04 MST")
	if stats.Error != "" {
		return fmt.Sprintf("Last run failed (%s)", ts)
	}
	return fmt.Sprintf("Last run: %s (%s, %s)", ts, pluralizeCount(stats.StoriesBuilt, "story", "stories"), formatSourcesSummary(stats.SourcesOK, stats.SourcesFailed))
}

func formatLastRunDetail(stats *store.LastRunStats, loc *time.Location) string {
	if stats == nil || stats.CompletedAt.IsZero() {
		return ""
	}
	ts := stats.CompletedAt.In(loc).Format("Mon, Jan 2, 15:04 MST")
	if stats.Error != "" {
		return fmt.Sprintf("Last ingestion failed (%s) — check aggregator logs", ts)
	}
	return fmt.Sprintf("Last ingestion: %s · %s built · %s",
		ts, pluralizeCount(stats.StoriesBuilt, "story", "stories"), formatSourcesSummary(stats.SourcesOK, stats.SourcesFailed))
}

func pluralizeCount(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func formatSourcesSummary(ok, failed int) string {
	okPart := fmt.Sprintf("%s ok", pluralizeCount(ok, "source", "sources"))
	if failed > 0 {
		return fmt.Sprintf("%s, %d failed", okPart, failed)
	}
	return okPart
}

type readerSourceOption struct {
	ArticleID  int64
	SourceName string
	Domain     string
	ReaderURL  string
	AllowCopy  bool
	License    string
	Active     bool
}

type editionStoryItem struct {
	store.Story
	Index            int
	Active           bool
	ProviderLabel    string
	IsLLMProvider    bool
	SelectURL        string
	PaneURL          string
	PrimaryReaderURL string
	PrimarySource    string
	OtherSourceCount int
	ReadableSources  []readerSourceOption
	HasOpenCopy      bool
	ReadReturnTo     string
	SaveReturnTo     string
}

type topicGroup struct {
	Topic   string
	Stories []editionStoryItem
}

type readingPaneView struct {
	Story              *store.Story
	Topic              string
	TopicURL           string
	Index              int
	Total              int
	Cost               storyCostDisplay
	Paragraphs         []string
	Articles           []storyArticleView
	ReadableSources    []readerSourceOption
	PrimaryReaderURL   string
	PrimaryOutboundURL string
	StoryURL           string
	ReturnTo           string
	ReadReturnTo       string
	SaveReturnTo       string
}

type topicPill struct {
	Path   string
	Label  string
	Count  int
	Active bool
	URL    string
}

type editionDateLink struct {
	Date   string
	Active bool
	URL    string
}

type snippetPart struct {
	Text  string
	Match bool
}

type searchResultView struct {
	Story        store.Story
	SnippetParts []snippetPart
	TopicURL     string
}

type healthLastRun struct {
	OK                      bool      `json:"ok"`
	CompletedAt             time.Time `json:"completed_at"`
	EditionDate             string    `json:"edition_date"`
	StoriesBuilt            int       `json:"stories_built"`
	ArticlesIngest          int       `json:"articles_ingested"`
	RecentArticlesEvaluated int       `json:"recent_articles_evaluated,omitempty"`
	EligibleArticles        int       `json:"eligible_articles,omitempty"`
	PriorArticlesSkipped    int       `json:"prior_articles_skipped,omitempty"`
	PriorStoriesSkipped     int       `json:"prior_stories_skipped,omitempty"`
	ClustersBeforeSelection int       `json:"clusters_before_selection,omitempty"`
	DroppedByCaps           int       `json:"dropped_by_caps,omitempty"`
	SourcesOK               int       `json:"sources_ok"`
	SourcesNotModified      int       `json:"sources_not_modified,omitempty"`
	SourcesBackedOff        int       `json:"sources_backed_off,omitempty"`
	SourcesFailed           int       `json:"sources_failed"`
	PaywalledSkip           int       `json:"paywalled_skipped"`
	FetchErrorSkip          int       `json:"fetch_error_skipped"`
	SummariesReused         int       `json:"summaries_reused"`
	DurationMs              int64     `json:"duration_ms"`
	AISummarizer            string    `json:"ai_summarizer,omitempty"`
	AIFallbackCount         int       `json:"ai_fallback_count,omitempty"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	payload := map[string]any{"status": "ok"}
	if s.authActive() {
		_ = json.NewEncoder(w).Encode(payload)
		return
	}
	healthCtx, cancel := context.WithTimeout(r.Context(), healthDBTimeout)
	defer cancel()
	if repo := s.storeForRequest(r); repo != nil {
		if rt, err := repo.GetRuntimeStatus(healthCtx); err == nil {
			if rt.Scheduler != nil && !rt.Scheduler.NextRunAt.IsZero() {
				payload["next_run_at"] = rt.Scheduler.NextRunAt.Format(time.RFC3339)
				payload["schedule_mode"] = rt.Scheduler.Mode
				payload["schedule_spec"] = rt.Scheduler.Spec
			}
			if rt.Refresh != nil && rt.Refresh.IsFresh(s.now()) {
				payload["refresh_state"] = rt.Refresh.State
			}
			if rt.LastRun != nil {
				hlr := healthLastRun{
					OK:                      rt.LastRun.Error == "",
					CompletedAt:             rt.LastRun.CompletedAt,
					EditionDate:             rt.LastRun.EditionDate,
					StoriesBuilt:            rt.LastRun.StoriesBuilt,
					ArticlesIngest:          rt.LastRun.ArticlesIngest,
					RecentArticlesEvaluated: rt.LastRun.RecentArticlesEvaluated,
					EligibleArticles:        rt.LastRun.EligibleArticles,
					PriorArticlesSkipped:    rt.LastRun.PriorArticlesSkipped,
					PriorStoriesSkipped:     rt.LastRun.PriorStoriesSkipped,
					ClustersBeforeSelection: rt.LastRun.ClustersBeforeSelection,
					DroppedByCaps:           rt.LastRun.DroppedByCaps,
					SourcesOK:               rt.LastRun.SourcesOK,
					SourcesNotModified:      rt.LastRun.SourcesNotModified,
					SourcesBackedOff:        rt.LastRun.SourcesBackedOff,
					SourcesFailed:           rt.LastRun.SourcesFailed,
					PaywalledSkip:           rt.LastRun.PaywalledSkip,
					FetchErrorSkip:          rt.LastRun.FetchErrorSkip,
					SummariesReused:         rt.LastRun.SummariesReused,
					DurationMs:              rt.LastRun.DurationMs,
				}
				if rt.LastRun.AI != nil {
					hlr.AISummarizer = rt.LastRun.AI.Summarizer
					hlr.AIFallbackCount = rt.LastRun.AI.FallbackCount
				}
				payload["last_run"] = hlr
			}
		}
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) handleLatestEdition(w http.ResponseWriter, r *http.Request) {
	ed, err := s.storeForRequest(r).GetLatestEdition(r.Context())
	if err != nil {
		s.internalError(w, "get latest edition", err)
		return
	}
	s.renderEdition(w, r, ed, "/")
}

func (s *Server) handleEditionByDate(w http.ResponseWriter, r *http.Request) {
	date := r.PathValue("date")
	ed, err := s.storeForRequest(r).GetEdition(r.Context(), date)
	if err != nil {
		s.internalError(w, "get edition", err)
		return
	}
	if ed == nil {
		http.NotFound(w, r)
		return
	}
	s.renderEdition(w, r, ed, "/editions/"+ed.Date)
}

func (s *Server) renderEdition(w http.ResponseWriter, r *http.Request, ed *store.Edition, basePath string) {
	repo := s.storeForRequest(r)

	selectedTopic := strings.TrimSpace(r.URL.Query().Get("topic"))
	queryFilter := normalizeEditionFilter(r.URL.Query().Get("filter"))
	hideRead := false
	if repo != nil {
		if hr, err := repo.GetHideRead(r.Context()); err == nil {
			hideRead = hr
		}
	}
	hidingRead := hideRead && queryFilter == ""
	selectedFilter := queryFilter
	if hidingRead {
		selectedFilter = "unread"
	} else if selectedFilter == "all" {
		selectedFilter = ""
	}
	selectedStoryParam, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("story")), 10, 64)
	if selectedStoryParam < 0 {
		selectedStoryParam = 0
	}
	paneOnly := r.URL.Query().Get("pane") == "1"

	var (
		groups          []topicGroup
		topicPills      []topicPill
		dateLinks       []editionDateLink
		topicMatchCount int
		unreadCount     int
		savedCount      int
		totalVisible    int
	)

	if !paneOnly {
		editions, _ := repo.ListEditions(r.Context(), 14)
		for _, item := range editions {
			dateLinks = append(dateLinks, editionDateLink{
				Date:   item.Date,
				Active: ed != nil && item.Date == ed.Date,
				URL:    buildEditionURL("/editions/"+item.Date, selectedTopic, queryFilter),
			})
		}
	}

	var detector *paywall.Detector
	if ed != nil {
		if !paneOnly {
			var err error
			detector, _, _, err = s.effectivePaywallState(r.Context(), repo)
			if err != nil {
				s.internalError(w, "load blocked domains", err)
				return
			}
			topicPills = buildTopicPills(ed.Stories, basePath, selectedTopic, queryFilter)
		}
		idxByTopic := make(map[string]int)
		for _, st := range ed.Stories {
			topic := normalizeTopic(st.PrimaryTopic)
			if !topicMatchesBranch(topic, selectedTopic) {
				continue
			}
			topicMatchCount++
			if st.ReadAt == nil {
				unreadCount++
			}
			if st.Saved {
				savedCount++
			}
			if selectedFilter == "unread" && st.ReadAt != nil {
				if !(paneOnly && selectedStoryParam > 0 && st.ID == selectedStoryParam) {
					continue
				}
			}
			if selectedFilter == "saved" && !st.Saved {
				continue
			}
			idx, ok := idxByTopic[topic]
			if !ok {
				idx = len(groups)
				idxByTopic[topic] = idx
				groups = append(groups, topicGroup{Topic: topic})
			}
			item := editionStoryItem{
				Story: st,
			}
			if !paneOnly {
				provLabel, isLLM := formatStoryProviderLabel(st.Provider)
				storyArticles := buildStoryArticleViews(&st, detector)
				readableSources := buildReadableSourceOptions(storyArticles, 0)
				primarySource := ""
				if len(readableSources) > 0 {
					primarySource = readableSources[0].SourceName
				} else if len(st.Articles) > 0 {
					primarySource = st.Articles[0].SourceName
				}
				otherSources := len(st.Articles) - 1
				if otherSources < 0 {
					otherSources = 0
				}
				hasOpenCopy := false
				for _, art := range st.Articles {
					if art.AllowCopy {
						hasOpenCopy = true
						break
					}
				}
				item.ProviderLabel = provLabel
				item.IsLLMProvider = isLLM
				item.SelectURL = buildEditionURLWithStory(basePath, selectedTopic, queryFilter, st.ID, false)
				item.PaneURL = buildEditionURLWithStory(basePath, selectedTopic, queryFilter, st.ID, true)
				item.PrimaryReaderURL = firstReaderURL(storyArticles)
				item.PrimarySource = primarySource
				item.OtherSourceCount = otherSources
				item.ReadableSources = readableSources
				item.HasOpenCopy = hasOpenCopy
			}
			groups[idx].Stories = append(groups[idx].Stories, item)
		}

		// Assign sequential 1-based story indices in rendered order and determine the active story.
		matchedRequested := false
		for gi := range groups {
			for si := range groups[gi].Stories {
				totalVisible++
				groups[gi].Stories[si].Index = totalVisible
				if selectedStoryParam > 0 && groups[gi].Stories[si].ID == selectedStoryParam {
					matchedRequested = true
				}
			}
		}
		if !matchedRequested {
			selectedStoryParam = 0
		}
	}

	orderedIDs := make([]int64, 0, totalVisible)
	for gi := range groups {
		for si := range groups[gi].Stories {
			orderedIDs = append(orderedIDs, groups[gi].Stories[si].ID)
		}
	}

	currentURL := buildEditionURLWithStory(basePath, selectedTopic, queryFilter, selectedStoryParam, false)

	var (
		activeStory      *store.Story
		activeIndex      int
		activeNeighborID int64
	)
	for gi := range groups {
		for si := range groups[gi].Stories {
			item := &groups[gi].Stories[si]
			pos := item.Index - 1
			var neighborID int64
			if pos+1 < len(orderedIDs) {
				neighborID = orderedIDs[pos+1]
			} else if pos > 0 {
				neighborID = orderedIDs[pos-1]
			}

			readBaseURL := currentURL
			readAnchorID := item.ID
			if selectedFilter == "unread" && item.ReadAt == nil {
				readAnchorID = neighborID
				if selectedStoryParam == item.ID {
					readBaseURL = buildEditionURLWithStory(basePath, selectedTopic, queryFilter, neighborID, false)
				}
			}
			saveBaseURL := currentURL
			saveAnchorID := item.ID
			if selectedFilter == "saved" && item.Saved {
				saveAnchorID = neighborID
				if selectedStoryParam == item.ID {
					saveBaseURL = buildEditionURLWithStory(basePath, selectedTopic, queryFilter, neighborID, false)
				}
			}
			item.ReadReturnTo = storyAnchorReturnURL(readBaseURL, readAnchorID)
			item.SaveReturnTo = storyAnchorReturnURL(saveBaseURL, saveAnchorID)

			isActive := false
			if selectedStoryParam > 0 {
				isActive = item.ID == selectedStoryParam
			} else if activeStory == nil {
				isActive = true
			}
			if isActive {
				item.Active = true
				stCopy := item.Story
				activeStory = &stCopy
				activeIndex = item.Index
				activeNeighborID = neighborID
			}
		}
	}

	var selectedPane *readingPaneView
	if activeStory != nil {
		if detector == nil {
			var err error
			detector, _, _, err = s.effectivePaywallState(r.Context(), repo)
			if err != nil {
				s.internalError(w, "load blocked domains", err)
				return
			}
		}
		articles := buildStoryArticleViews(activeStory, detector)
		paneReturnTo := buildEditionURLWithStory(basePath, selectedTopic, queryFilter, activeStory.ID, false)
		paneReadReturnTo := storyAnchorReturnURL(paneReturnTo, activeStory.ID)
		if selectedFilter == "unread" && activeStory.ReadAt == nil {
			paneReadReturnTo = storyAnchorReturnURL(buildEditionURLWithStory(basePath, selectedTopic, queryFilter, activeNeighborID, false), activeNeighborID)
		}
		paneSaveReturnTo := storyAnchorReturnURL(paneReturnTo, activeStory.ID)
		if selectedFilter == "saved" && activeStory.Saved {
			paneSaveReturnTo = storyAnchorReturnURL(buildEditionURLWithStory(basePath, selectedTopic, queryFilter, activeNeighborID, false), activeNeighborID)
		}
		topic := normalizeTopic(activeStory.PrimaryTopic)
		selectedPane = &readingPaneView{
			Story:              activeStory,
			Topic:              topic,
			TopicURL:           buildEditionURL("/editions/"+activeStory.EditionDate, topic, ""),
			Index:              activeIndex,
			Total:              totalVisible,
			Cost:               formatStoryCost(activeStory),
			Paragraphs:         splitStoryParagraphs(activeStory),
			Articles:           articles,
			ReadableSources:    buildReadableSourceOptions(articles, 0),
			PrimaryReaderURL:   firstReaderURL(articles),
			PrimaryOutboundURL: firstOutboundURL(articles),
			StoryURL:           fmt.Sprintf("/stories/%d", activeStory.ID),
			ReturnTo:           paneReturnTo,
			ReadReturnTo:       paneReadReturnTo,
			SaveReturnTo:       paneSaveReturnTo,
		}
	}

	if paneOnly {
		w.Header().Set("Cache-Control", "no-store")
		s.renderFragment(w, http.StatusOK, "edition.html", "reading_pane", selectedPane)
		return
	}

	title := "Today's Edition"
	if ed != nil {
		title = "Edition " + ed.Date
	}

	base := s.buildBaseView(r, title, "edition", currentURL, formatEditionFlash(r.URL.Query()))
	base.LayoutClass = "wrap-edition"
	if ed != nil {
		base.PageScript = editionPageScriptPath
	}

	allFilterParam := ""
	clearFilterURL := basePath
	if hideRead {
		allFilterParam = "all"
		clearFilterURL = buildEditionURL(basePath, "", "all")
	}
	hideReadToggleFilter := ""
	if queryFilter == "saved" {
		hideReadToggleFilter = "saved"
	}
	hideReadReturnTo := buildEditionURL(basePath, selectedTopic, hideReadToggleFilter)
	readCount := topicMatchCount - unreadCount
	if readCount < 0 {
		readCount = 0
	}

	data := struct {
		baseView
		ShowOnboardingBanner bool
		Edition              *store.Edition
		EditionDates         []editionDateLink
		Groups               []topicGroup
		TopicPills           []topicPill
		SelectedTopic        string
		SelectedFilter       string
		QueryFilter          string
		HideRead             bool
		HidingRead           bool
		ReadCount            int
		HideReadReturnTo     string
		SelectedPane         *readingPaneView
		BasePath             string
		TopicMatchCount      int
		UnreadCount          int
		SavedCount           int
		AllFilterURL         string
		UnreadFilterURL      string
		SavedFilterURL       string
		ClearFilterURL       string
		CurrentURL           string
	}{
		baseView:             base,
		ShowOnboardingBanner: s.shouldShowOnboardingBanner(r),
		Edition:              ed,
		EditionDates:         dateLinks,
		Groups:               groups,
		TopicPills:           topicPills,
		SelectedTopic:        selectedTopic,
		SelectedFilter:       selectedFilter,
		QueryFilter:          queryFilter,
		HideRead:             hideRead,
		HidingRead:           hidingRead,
		ReadCount:            readCount,
		HideReadReturnTo:     hideReadReturnTo,
		SelectedPane:         selectedPane,
		BasePath:             basePath,
		TopicMatchCount:      topicMatchCount,
		UnreadCount:          unreadCount,
		SavedCount:           savedCount,
		AllFilterURL:         buildEditionURL(basePath, selectedTopic, allFilterParam),
		UnreadFilterURL:      buildEditionURL(basePath, selectedTopic, "unread"),
		SavedFilterURL:       buildEditionURL(basePath, selectedTopic, "saved"),
		ClearFilterURL:       clearFilterURL,
		CurrentURL:           currentURL,
	}
	s.render(w, "edition.html", data)
}

type storyCostDisplay struct {
	Label   string
	Tooltip string
}

func formatStoryCost(st *store.Story) storyCostDisplay {
	if st == nil {
		return storyCostDisplay{}
	}
	prov, _ := summarize.SplitProviderModel(st.Provider)
	if prov == "" || prov == "extractive" {
		return storyCostDisplay{}
	}
	hasTokens := st.PromptTokens > 0 || st.CompletionTokens > 0
	costFinite := !math.IsNaN(st.CostUSD) && !math.IsInf(st.CostUSD, 0) && st.CostUSD >= 0
	costKnown := st.CostKnown && costFinite
	if prov == "ollama" && (!costKnown || st.CostUSD <= 0) {
		tooltip := "Local Ollama inference (no API cost)"
		if hasTokens {
			tooltip = formatTokenTooltip(st.PromptTokens, st.CompletionTokens)
		}
		return storyCostDisplay{
			Label:   "Local (free)",
			Tooltip: tooltip,
		}
	}
	if !costKnown {
		tooltip := "Token usage or model pricing unavailable"
		if hasTokens {
			tooltip = formatTokenTooltip(st.PromptTokens, st.CompletionTokens) + " · configure summarizer.pricing to estimate cost"
		}
		return storyCostDisplay{
			Label:   "Cost n/a",
			Tooltip: tooltip,
		}
	}
	var tooltip string
	if hasTokens {
		tooltip = formatTokenTooltip(st.PromptTokens, st.CompletionTokens)
		if st.CostUSD > 0 && st.CostUSD < 0.0001 {
			tooltip += fmt.Sprintf(" · ~$%.6f", st.CostUSD)
		}
	} else if st.CostUSD > 0 && st.CostUSD < 0.0001 {
		tooltip = fmt.Sprintf("~$%.6f", st.CostUSD)
	}
	return storyCostDisplay{
		Label:   formatCostUSD(st.CostUSD),
		Tooltip: tooltip,
	}
}

func formatCostUSD(cost float64) string {
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost <= 0 {
		return "$0.00"
	}
	if cost < 0.0001 {
		return "<$0.0001"
	}
	if cost < 1.0 {
		return fmt.Sprintf("$%.4f", cost)
	}
	return fmt.Sprintf("$%.2f", cost)
}

func formatMonthlyCostUSD(cost float64) string {
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost <= 0 {
		return "$0.00"
	}
	if cost < 0.0001 {
		return "<$0.0001"
	}
	if cost < 0.01 {
		return fmt.Sprintf("$%.4f", cost)
	}
	return fmt.Sprintf("$%.2f", cost)
}

func formatPartialMonthlyCostUSD(cost float64) string {
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost <= 0 {
		return "Cost n/a"
	}
	if cost < 0.0001 {
		return "$0.00+"
	}
	return formatMonthlyCostUSD(cost) + "+"
}

func isFiniteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

// calendarMonthBounds returns the half-open UTC bounds [startUTC, endUTC) and short
// month label (e.g. "Dec") for the calendar month containing now in loc.
func calendarMonthBounds(now time.Time, loc *time.Location) (startUTC, endUTC time.Time, monthLabel string) {
	if loc == nil {
		loc = now.Location()
	}
	if loc == nil {
		loc = time.UTC
	}
	localNow := now.In(loc)
	y, m, _ := localNow.Date()
	startLocal := time.Date(y, m, 1, 0, 0, 0, 0, loc)
	endLocal := time.Date(y, m+1, 1, 0, 0, 0, 0, loc)
	return startLocal.UTC(), endLocal.UTC(), startLocal.Format("Jan")
}

// filterLLMUsageSummary excludes non-LLM "extractive" breakdown rows and recomputes totals so
// status-bar labels, tooltips, and the /usage table remain consistent even if extractive rows exist.
func filterLLMUsageSummary(summary store.AIUsageSummary) store.AIUsageSummary {
	if len(summary.Breakdown) == 0 {
		return summary
	}
	hasExtractive := false
	for _, b := range summary.Breakdown {
		if strings.ToLower(strings.TrimSpace(b.Provider)) == "extractive" {
			hasExtractive = true
			break
		}
	}
	if !hasExtractive {
		return summary
	}
	var out store.AIUsageSummary
	for _, b := range summary.Breakdown {
		if strings.ToLower(strings.TrimSpace(b.Provider)) == "extractive" {
			continue
		}
		out.CallCount += b.CallCount
		out.PromptTokens += b.PromptTokens
		out.CompletionTokens += b.CompletionTokens
		if isFiniteNonNeg(b.CostUSD) {
			out.CostUSD += b.CostUSD
		}
		out.UnknownCostCalls += b.UnknownCostCalls
		out.Breakdown = append(out.Breakdown, b)
	}
	return out
}

func isAllLocalFreeUsage(summary store.AIUsageSummary) bool {
	if len(summary.Breakdown) == 0 || summary.UnknownCostCalls > 0 || !isFiniteNonNeg(summary.CostUSD) || summary.CostUSD > 0 {
		return false
	}
	for _, b := range summary.Breakdown {
		if strings.ToLower(strings.TrimSpace(b.Provider)) != "ollama" {
			return false
		}
	}
	return true
}

func formatMonthlySpendAmount(summary store.AIUsageSummary) string {
	summary = filterLLMUsageSummary(summary)
	if summary.CallCount <= 0 {
		return "$0.00"
	}
	if isAllLocalFreeUsage(summary) {
		return "Free (local)"
	}
	if !isFiniteNonNeg(summary.CostUSD) {
		return "Cost n/a"
	}
	if summary.UnknownCostCalls == 0 {
		return formatMonthlyCostUSD(summary.CostUSD)
	}
	if summary.UnknownCostCalls >= summary.CallCount || summary.CostUSD <= 0 {
		return "Cost n/a"
	}
	return formatPartialMonthlyCostUSD(summary.CostUSD)
}

func formatBreakdownCost(b store.AIUsageBreakdown) string {
	prov := strings.ToLower(strings.TrimSpace(b.Provider))
	if prov == "ollama" && b.UnknownCostCalls == 0 && isFiniteNonNeg(b.CostUSD) && b.CostUSD <= 0 {
		return "Free (local)"
	}
	if !isFiniteNonNeg(b.CostUSD) {
		return "Cost n/a"
	}
	if b.UnknownCostCalls == 0 {
		return formatMonthlyCostUSD(b.CostUSD)
	}
	if b.UnknownCostCalls >= b.CallCount || b.CostUSD <= 0 {
		return "Cost n/a"
	}
	return formatPartialMonthlyCostUSD(b.CostUSD)
}

func formatMonthlyAISpend(summary store.AIUsageSummary, monthLabel string) monthlyAISpendDisplay {
	summary = filterLLMUsageSummary(summary)
	if summary.CallCount <= 0 {
		return monthlyAISpendDisplay{}
	}
	amount := formatMonthlySpendAmount(summary)
	label := fmt.Sprintf("%s AI spend: %s", monthLabel, amount)

	parts := []string{pluralizeCount(summary.CallCount, "call", "calls")}
	if summary.PromptTokens > 0 || summary.CompletionTokens > 0 {
		parts = append(parts, formatTokenTooltip(summary.PromptTokens, summary.CompletionTokens))
	}
	if summary.UnknownCostCalls > 0 {
		parts = append(parts, fmt.Sprintf("%s unpriced (configure summarizer.pricing to estimate cost)",
			pluralizeCount(summary.UnknownCostCalls, "call", "calls")))
	}
	for _, b := range summary.Breakdown {
		parts = append(parts, fmt.Sprintf("%s (%s): %s, %s",
			b.Operation, b.ProviderModel(), pluralizeCount(b.CallCount, "call", "calls"), formatBreakdownCost(b)))
	}
	return monthlyAISpendDisplay{
		Label:   label,
		Tooltip: strings.Join(parts, " · "),
	}
}

func formatStoryProviderLabel(provider string) (string, bool) {
	p := strings.TrimSpace(provider)
	if p == "" {
		return "", false
	}
	prov, _ := summarize.SplitProviderModel(p)
	if prov == "" || prov == "extractive" {
		return "Extractive", false
	}
	return p, true
}

func formatAIStatusDisplay(summary store.AIUsageSummary, monthLabel string, ai *store.AIRunStatus) monthlyAISpendDisplay {
	summary = filterLLMUsageSummary(summary)
	if summary.CallCount > 0 {
		disp := formatMonthlyAISpend(summary, monthLabel)
		if ai != nil && ai.FallbackCount > 0 {
			disp.Warning = true
			notice := fmt.Sprintf("Last run had %s", pluralizeCount(ai.FallbackCount, "AI fallback", "AI fallbacks"))
			if errMsg := summarize.SanitizeErrorString(ai.LastFallbackError); errMsg != "" {
				notice += ": " + errMsg
			}
			if disp.Tooltip != "" {
				disp.Tooltip += " · " + notice
			} else {
				disp.Tooltip = notice
			}
		}
		return disp
	}
	if ai == nil {
		return monthlyAISpendDisplay{}
	}
	if ai.FallbackCount > 0 {
		tooltip := fmt.Sprintf("Last run had %s", pluralizeCount(ai.FallbackCount, "AI fallback", "AI fallbacks"))
		if errMsg := summarize.SanitizeErrorString(ai.LastFallbackError); errMsg != "" {
			tooltip += ": " + errMsg
		}
		return monthlyAISpendDisplay{
			Label:   "AI: Fallback warning",
			Tooltip: tooltip,
			Warning: true,
		}
	}
	if !ai.HasLLMConfigured() {
		return monthlyAISpendDisplay{
			Label:   "AI: Extractive",
			Tooltip: "Offline extractive summarization (no LLM calls) · click to view AI status & usage",
		}
	}
	var parts []string
	if sum := strings.TrimSpace(ai.Summarizer); sum != "" && !strings.EqualFold(sum, "extractive") {
		parts = append(parts, "Summarizer: "+sum)
	}
	if rnk := strings.TrimSpace(ai.Ranker); rnk != "" {
		parts = append(parts, "AI Ranking: "+rnk)
	}
	if emb := strings.TrimSpace(ai.Embedder); emb != "" {
		parts = append(parts, "Embeddings: "+emb)
	}
	parts = append(parts, fmt.Sprintf("0 calls in %s", monthLabel))
	return monthlyAISpendDisplay{
		Label:   "AI: $0.00 (0 calls)",
		Tooltip: strings.Join(parts, " · "),
	}
}

func formatAIFallbackBanner(ai *store.AIRunStatus) aiFallbackBanner {
	if ai == nil || ai.FallbackCount <= 0 {
		return aiFallbackBanner{}
	}
	ops := make(map[string]bool)
	for _, fb := range ai.Fallbacks {
		if op := strings.ToLower(strings.TrimSpace(fb.Operation)); op != "" {
			ops[op] = true
		}
	}
	countText := pluralizeCount(ai.FallbackCount, "fallback", "fallbacks")
	var summary string
	switch {
	case len(ops) == 1 && ops[store.AIUsageOpSummarize]:
		summary = fmt.Sprintf("Configured summarizer fell back to extractive (%s in last run).", countText)
	case len(ops) == 1 && ops[store.AIUsageOpRank]:
		summary = fmt.Sprintf("Configured AI ranker fell back to deterministic ordering (%s in last run).", countText)
	case len(ops) == 1 && ops["embed"]:
		summary = fmt.Sprintf("Configured embeddings provider fell back to keyword matching (%s in last run).", countText)
	default:
		summary = fmt.Sprintf("Configured AI provider fell back during the last run (%s).", countText)
	}

	var detail string
	if len(ai.Fallbacks) > 0 {
		last := ai.Fallbacks[len(ai.Fallbacks)-1]
		errMsg := summarize.SanitizeErrorString(last.LastError)
		if last.Provider != "" && errMsg != "" {
			detail = fmt.Sprintf("%s: %s", last.Provider, errMsg)
		} else if errMsg != "" {
			detail = errMsg
		}
	}
	if detail == "" {
		detail = summarize.SanitizeErrorString(ai.LastFallbackError)
	}
	return aiFallbackBanner{
		Active:  true,
		Summary: summary,
		Detail:  detail,
	}
}

type usageBreakdownView struct {
	Operation        string
	ProviderModel    string
	Calls            string
	PromptTokens     string
	CompletionTokens string
	TotalTokens      string
	CostLabel        string
	UnknownCostCalls int
}

type usageMemberRowView struct {
	DisplayName   string
	Subject       string
	Role          string
	IsCurrentUser bool
	Calls         string
	TotalTokens   string
	CostLabel     string
}

type aiFeatureStatusView struct {
	Label       string
	Value       string
	IsCode      bool
	BadgeText   string
	BadgeClass  string
	Description string
}

type aiFallbackRowView struct {
	Operation string
	Provider  string
	CountText string
	LastError string
}

type aiStatusPanelView struct {
	Known            bool
	Features         []aiFeatureStatusView
	HasFallbacks     bool
	FallbackHeadline string
	Fallbacks        []aiFallbackRowView
	LastRunNote      string
}

func buildAIStatusPanel(ai *store.AIRunStatus, lastRun *store.LastRunStats, loc *time.Location) aiStatusPanelView {
	if ai == nil {
		return aiStatusPanelView{
			Known: false,
			Features: []aiFeatureStatusView{
				{
					Label:       "Summarizer",
					Value:       "Not yet reported",
					BadgeText:   "Pending",
					BadgeClass:  "health-pending",
					Description: "Waiting for aggregator startup or first ingestion pass",
				},
				{
					Label:       "AI Ranking",
					Value:       "Not yet reported",
					BadgeText:   "Pending",
					BadgeClass:  "health-pending",
					Description: "Editorial grading per interest",
				},
				{
					Label:       "Embeddings",
					Value:       "Not yet reported",
					BadgeText:   "Pending",
					BadgeClass:  "health-pending",
					Description: "Semantic deduplication & topic matching",
				},
			},
			LastRunNote: "Active AI provider details appear automatically once the aggregator starts or completes an ingestion run.",
		}
	}

	fbByOp := make(map[string]store.AIFallbackDiagnostic, len(ai.Fallbacks))
	for _, fb := range ai.Fallbacks {
		op := strings.ToLower(strings.TrimSpace(fb.Operation))
		if op != "" {
			fbByOp[op] = fb
		}
	}

	// 1. Summarizer
	sumName := strings.TrimSpace(ai.Summarizer)
	if sumName == "" {
		sumName = "extractive"
	}
	var sumFeat aiFeatureStatusView
	if strings.EqualFold(sumName, "extractive") {
		desc := "Zero-LLM offline summarization"
		if dl := strings.TrimSpace(ai.SummarizerDetailLevel); dl != "" {
			desc = fmt.Sprintf("Zero-LLM offline · detail: %s", dl)
		}
		sumFeat = aiFeatureStatusView{
			Label:       "Summarizer",
			Value:       "Extractive (offline)",
			BadgeText:   "Offline",
			BadgeClass:  "health-pending",
			Description: desc,
		}
	} else {
		var descParts []string
		if dl := strings.TrimSpace(ai.SummarizerDetailLevel); dl != "" {
			descParts = append(descParts, "Detail: "+dl)
		}
		if ai.FallbackToLocal {
			descParts = append(descParts, "Local fallback on")
		} else {
			descParts = append(descParts, "Local fallback off")
		}
		badgeText, badgeClass := "Active", "health-healthy"
		if fb, ok := fbByOp[store.AIUsageOpSummarize]; ok && fb.Count > 0 {
			badgeText, badgeClass = "Fallback", "health-warning"
		}
		sumFeat = aiFeatureStatusView{
			Label:       "Summarizer",
			Value:       sumName,
			IsCode:      true,
			BadgeText:   badgeText,
			BadgeClass:  badgeClass,
			Description: strings.Join(descParts, " · "),
		}
	}

	// 2. AI Ranking
	rankName := strings.TrimSpace(ai.Ranker)
	var rankFeat aiFeatureStatusView
	if rankName == "" {
		rankFeat = aiFeatureStatusView{
			Label:       "AI Ranking",
			Value:       "Disabled",
			BadgeText:   "Off",
			BadgeClass:  "health-pending",
			Description: "Using deterministic relevance & recency ordering",
		}
	} else {
		badgeText, badgeClass := "Active", "health-healthy"
		if fb, ok := fbByOp[store.AIUsageOpRank]; ok && fb.Count > 0 {
			badgeText, badgeClass = "Fallback", "health-warning"
		}
		rankFeat = aiFeatureStatusView{
			Label:       "AI Ranking",
			Value:       rankName,
			IsCode:      true,
			BadgeText:   badgeText,
			BadgeClass:  badgeClass,
			Description: "Editorial grading of candidate stories per interest",
		}
	}

	// 3. Embeddings
	embName := strings.TrimSpace(ai.Embedder)
	var embFeat aiFeatureStatusView
	if embName == "" {
		embFeat = aiFeatureStatusView{
			Label:       "Embeddings",
			Value:       "Disabled",
			BadgeText:   "Off",
			BadgeClass:  "health-pending",
			Description: "Using keyword + Jaccard deduplication and matching",
		}
	} else {
		badgeText, badgeClass := "Active", "health-healthy"
		if fb, ok := fbByOp["embed"]; ok && fb.Count > 0 {
			badgeText, badgeClass = "Fallback", "health-warning"
		}
		embFeat = aiFeatureStatusView{
			Label:       "Embeddings",
			Value:       embName,
			IsCode:      true,
			BadgeText:   badgeText,
			BadgeClass:  badgeClass,
			Description: "Semantic deduplication & interest matching",
		}
	}

	panel := aiStatusPanelView{
		Known:    true,
		Features: []aiFeatureStatusView{sumFeat, rankFeat, embFeat},
	}

	var runTS string
	if lastRun != nil && !lastRun.CompletedAt.IsZero() {
		runTS = lastRun.CompletedAt.In(loc).Format("Mon, Jan 2, 15:04 MST")
	}

	if ai.FallbackCount > 0 {
		panel.HasFallbacks = true
		if runTS != "" {
			panel.FallbackHeadline = fmt.Sprintf("Last run (%s) recorded %s",
				runTS, pluralizeCount(ai.FallbackCount, "AI fallback error", "AI fallback errors"))
		} else {
			panel.FallbackHeadline = fmt.Sprintf("Last run recorded %s",
				pluralizeCount(ai.FallbackCount, "AI fallback error", "AI fallback errors"))
		}
		if len(ai.Fallbacks) > 0 {
			for _, fb := range ai.Fallbacks {
				panel.Fallbacks = append(panel.Fallbacks, aiFallbackRowView{
					Operation: formatAIOperationLabel(fb.Operation),
					Provider:  fb.Provider,
					CountText: pluralizeCount(fb.Count, "fallback", "fallbacks"),
					LastError: summarize.SanitizeErrorString(fb.LastError),
				})
			}
		} else if errMsg := summarize.SanitizeErrorString(ai.LastFallbackError); errMsg != "" {
			panel.Fallbacks = append(panel.Fallbacks, aiFallbackRowView{
				Operation: "AI",
				Provider:  sumName,
				CountText: pluralizeCount(ai.FallbackCount, "fallback", "fallbacks"),
				LastError: errMsg,
			})
		}
	} else if !ai.HasLLMConfigured() {
		panel.LastRunNote = "Running in zero-LLM extractive mode. Configure summarizer.provider or OPENLEDE_AI_PROVIDER to enable AI summarization."
	} else if runTS != "" {
		panel.LastRunNote = fmt.Sprintf("Last ingestion run (%s) completed with no AI fallback errors.", runTS)
	} else {
		panel.LastRunNote = "Aggregator AI configuration detected; no completed ingestion run recorded yet for this account."
	}
	return panel
}

func formatAIOperationLabel(op string) string {
	switch strings.ToLower(strings.TrimSpace(op)) {
	case store.AIUsageOpSummarize:
		return "Summarizer"
	case store.AIUsageOpRank:
		return "AI Ranking"
	case "embed":
		return "Embeddings"
	default:
		if op == "" {
			return "AI"
		}
		return op
	}
}

func buildUsageURL(month string, household bool) string {
	q := url.Values{}
	if month != "" {
		q.Set("month", month)
	}
	if household {
		q.Set("scope", "all")
	}
	if encoded := q.Encode(); encoded != "" {
		return "/usage?" + encoded
	}
	return "/usage"
}

func (s *Server) aggregateHouseholdAIUsage(ctx context.Context, startUTC, endUTC time.Time, currentUserID int64, cachedCurrent *store.AIUsageSummary) (store.AIUsageSummary, []usageMemberRowView, error) {
	users, err := s.Store.ListUsers(ctx, false)
	if err != nil {
		return store.AIUsageSummary{}, nil, err
	}
	type bdKey struct {
		op, prov, model string
	}
	mergedMap := make(map[bdKey]*store.AIUsageBreakdown)
	var total store.AIUsageSummary
	members := make([]usageMemberRowView, 0, len(users))

	for _, u := range users {
		var uSum store.AIUsageSummary
		if cachedCurrent != nil && u.ID == currentUserID {
			uSum = *cachedCurrent
		} else {
			uSum, err = s.Store.ForUser(u.ID).GetAIUsageSummary(ctx, startUTC, endUTC)
			if err != nil {
				return store.AIUsageSummary{}, nil, err
			}
		}
		uSum = filterLLMUsageSummary(uSum)
		total.CallCount += uSum.CallCount
		total.PromptTokens += uSum.PromptTokens
		total.CompletionTokens += uSum.CompletionTokens
		if isFiniteNonNeg(uSum.CostUSD) {
			total.CostUSD += uSum.CostUSD
		}
		total.UnknownCostCalls += uSum.UnknownCostCalls

		for _, b := range uSum.Breakdown {
			k := bdKey{op: b.Operation, prov: b.Provider, model: b.Model}
			dst, ok := mergedMap[k]
			if !ok {
				cp := b
				if !isFiniteNonNeg(cp.CostUSD) {
					cp.CostUSD = 0
				}
				mergedMap[k] = &cp
			} else {
				dst.CallCount += b.CallCount
				dst.PromptTokens += b.PromptTokens
				dst.CompletionTokens += b.CompletionTokens
				if isFiniteNonNeg(b.CostUSD) {
					dst.CostUSD += b.CostUSD
				}
				dst.UnknownCostCalls += b.UnknownCostCalls
			}
		}

		name := strings.TrimSpace(u.DisplayName)
		if name == "" {
			name = u.ExternalSubject
		}
		members = append(members, usageMemberRowView{
			DisplayName:   name,
			Subject:       u.ExternalSubject,
			Role:          u.Role,
			IsCurrentUser: u.ID == currentUserID,
			Calls:         formatIntCommas(uSum.CallCount),
			TotalTokens:   formatIntCommas(uSum.PromptTokens + uSum.CompletionTokens),
			CostLabel:     formatMonthlySpendAmount(uSum),
		})
	}

	breakdown := make([]store.AIUsageBreakdown, 0, len(mergedMap))
	for _, b := range mergedMap {
		breakdown = append(breakdown, *b)
	}
	sort.Slice(breakdown, func(i, j int) bool {
		a, b := breakdown[i], breakdown[j]
		if a.CostUSD != b.CostUSD {
			return a.CostUSD > b.CostUSD
		}
		if a.CallCount != b.CallCount {
			return a.CallCount > b.CallCount
		}
		if a.Operation != b.Operation {
			return a.Operation < b.Operation
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		return a.Model < b.Model
	})
	total.Breakdown = breakdown
	return total, members, nil
}

const minUsageYear = 2000

func formatUsageTimezone(t time.Time, loc *time.Location) string {
	if loc != nil {
		if name := loc.String(); name != "" && name != "Local" {
			return name
		}
	}
	return t.Format("MST")
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	state := s.buildBaseViewState(r, "AI Usage", "usage", "/usage", "")
	bv := state.view
	displayLoc := state.displayLoc
	nowLocal := state.now.In(displayLoc)
	currentMonthStart := time.Date(nowLocal.Year(), nowLocal.Month(), 1, 0, 0, 0, 0, displayLoc)

	selectedStart := currentMonthStart
	if rawMonth := strings.TrimSpace(r.URL.Query().Get("month")); rawMonth != "" {
		if parsed, err := time.ParseInLocation("2006-01", rawMonth, displayLoc); err == nil {
			candidate := time.Date(parsed.Year(), parsed.Month(), 1, 0, 0, 0, 0, displayLoc)
			if candidate.Year() >= minUsageYear && !candidate.After(currentMonthStart) {
				selectedStart = candidate
			}
		}
	}
	isCurrentMonth := selectedStart.Year() == currentMonthStart.Year() && selectedStart.Month() == currentMonthStart.Month()

	canViewHousehold := bv.AuthActive && bv.IsAdmin
	isHouseholdScope := canViewHousehold && strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("scope")), "all")
	if bv.AuthActive || isHouseholdScope {
		w.Header().Set("Cache-Control", "no-store")
	}

	selectedMonthParam := ""
	if !isCurrentMonth {
		selectedMonthParam = selectedStart.Format("2006-01")
	}
	bv.ReturnTo = buildUsageURL(selectedMonthParam, isHouseholdScope)

	selectedEnd := time.Date(selectedStart.Year(), selectedStart.Month()+1, 1, 0, 0, 0, 0, displayLoc)
	var (
		summary       store.AIUsageSummary
		memberRows    []usageMemberRowView
		err           error
		currentUserID int64
	)
	if u, ok := UserFromContext(r.Context()); ok {
		currentUserID = u.ID
	}
	if isHouseholdScope {
		var cachedCurrent *store.AIUsageSummary
		if isCurrentMonth && currentUserID > 0 && state.currentMonthErr == nil {
			cachedCurrent = &state.currentMonthUsage
		}
		summary, memberRows, err = s.aggregateHouseholdAIUsage(r.Context(), selectedStart.UTC(), selectedEnd.UTC(), currentUserID, cachedCurrent)
	} else if isCurrentMonth {
		summary, err = state.currentMonthUsage, state.currentMonthErr
	} else {
		summary, err = s.storeForRequest(r).GetAIUsageSummary(r.Context(), selectedStart.UTC(), selectedEnd.UTC())
	}
	if err != nil {
		s.internalError(w, "get ai usage summary", err)
		return
	}
	summary = filterLLMUsageSummary(summary)

	var prevURL, prevLabel string
	prevStart := time.Date(selectedStart.Year(), selectedStart.Month()-1, 1, 0, 0, 0, 0, displayLoc)
	if prevStart.Year() >= minUsageYear {
		prevURL = buildUsageURL(prevStart.Format("2006-01"), isHouseholdScope)
		prevLabel = prevStart.Format("Jan 2006")
	}

	var nextURL, nextLabel string
	if selectedStart.Before(currentMonthStart) {
		nextStart := selectedEnd
		nextLabel = nextStart.Format("Jan 2006")
		if nextStart.Year() == currentMonthStart.Year() && nextStart.Month() == currentMonthStart.Month() {
			nextURL = buildUsageURL("", isHouseholdScope)
		} else {
			nextURL = buildUsageURL(nextStart.Format("2006-01"), isHouseholdScope)
		}
	}

	rows := make([]usageBreakdownView, 0, len(summary.Breakdown))
	for _, b := range summary.Breakdown {
		rows = append(rows, usageBreakdownView{
			Operation:        b.Operation,
			ProviderModel:    b.ProviderModel(),
			Calls:            formatIntCommas(b.CallCount),
			PromptTokens:     formatIntCommas(b.PromptTokens),
			CompletionTokens: formatIntCommas(b.CompletionTokens),
			TotalTokens:      formatIntCommas(b.PromptTokens + b.CompletionTokens),
			CostLabel:        formatBreakdownCost(b),
			UnknownCostCalls: b.UnknownCostCalls,
		})
	}

	monthHeading := selectedStart.Format("January 2006")
	bv.PageTitle = "AI Usage — " + monthHeading
	bv.LayoutClass = "wrap-wide"

	data := struct {
		baseView
		MonthHeading      string
		TimezoneLabel     string
		PrevMonthURL      string
		PrevMonthLabel    string
		NextMonthURL      string
		NextMonthLabel    string
		CurrentMonthURL   string
		IsCurrentMonth    bool
		CanViewHousehold  bool
		IsHouseholdScope  bool
		PersonalScopeURL  string
		HouseholdScopeURL string
		AIStatus          aiStatusPanelView
		HasUsage          bool
		TotalSpendLabel   string
		TotalCalls        string
		PromptTokens      string
		CompletionTokens  string
		TotalTokens       string
		UnknownCostCalls  int
		UnknownCallsText  string
		Breakdown         []usageBreakdownView
		MemberBreakdown   []usageMemberRowView
	}{
		baseView:          bv,
		MonthHeading:      monthHeading,
		TimezoneLabel:     formatUsageTimezone(selectedStart, displayLoc),
		PrevMonthURL:      prevURL,
		PrevMonthLabel:    prevLabel,
		NextMonthURL:      nextURL,
		NextMonthLabel:    nextLabel,
		CurrentMonthURL:   buildUsageURL("", isHouseholdScope),
		IsCurrentMonth:    isCurrentMonth,
		CanViewHousehold:  canViewHousehold,
		IsHouseholdScope:  isHouseholdScope,
		PersonalScopeURL:  buildUsageURL(selectedMonthParam, false),
		HouseholdScopeURL: buildUsageURL(selectedMonthParam, true),
		AIStatus:          buildAIStatusPanel(state.aiStatus, state.runtimeStatus.LastRun, displayLoc),
		HasUsage:          summary.CallCount > 0,
		TotalSpendLabel:   formatMonthlySpendAmount(summary),
		TotalCalls:        formatIntCommas(summary.CallCount),
		PromptTokens:      formatIntCommas(summary.PromptTokens),
		CompletionTokens:  formatIntCommas(summary.CompletionTokens),
		TotalTokens:       formatIntCommas(summary.PromptTokens + summary.CompletionTokens),
		UnknownCostCalls:  summary.UnknownCostCalls,
		UnknownCallsText:  pluralizeCount(summary.UnknownCostCalls, "call", "calls"),
		Breakdown:         rows,
		MemberBreakdown:   memberRows,
	}
	s.render(w, "usage.html", data)
}

func formatTokenTooltip(promptTokens, completionTokens int) string {
	total := promptTokens + completionTokens
	return fmt.Sprintf("%s input + %s output tokens (%s total)",
		formatIntCommas(promptTokens),
		formatIntCommas(completionTokens),
		formatIntCommas(total),
	)
}

func formatIntCommas(n int) string {
	s := strconv.Itoa(n)
	neg := ""
	if strings.HasPrefix(s, "-") {
		neg = "-"
		s = s[1:]
	}
	if len(s) <= 3 {
		return neg + s
	}
	var b strings.Builder
	b.WriteString(neg)
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}
	for i := rem; i < len(s); i += 3 {
		if b.Len() > len(neg) {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

type storyArticleView struct {
	store.Article
	OutboundURL   string
	ReaderURL     string
	Domain        string
	IsPaywalled   bool
	DomainBlocked bool
}

type readerNotice struct {
	Title   string
	Message string
	Blocked bool
}

const readerFetchTimeout = 15 * time.Second

func splitStoryParagraphs(st *store.Story) []string {
	if st == nil {
		return nil
	}
	var paras []string
	for _, p := range strings.Split(st.DetailedSummary, "\n\n") {
		p = strings.TrimSpace(p)
		if p != "" {
			paras = append(paras, p)
		}
	}
	if len(paras) == 0 && strings.TrimSpace(st.BriefSummary) != "" {
		paras = []string{st.BriefSummary}
	}
	return paras
}

func buildStoryArticleViews(st *store.Story, detector *paywall.Detector) []storyArticleView {
	if st == nil {
		return nil
	}
	articles := make([]storyArticleView, 0, len(st.Articles))
	for _, art := range st.Articles {
		outURL := sanitizeArticleOutboundURL(art)
		domain := extractArticleDomain(art, outURL)
		isPaywalled := art.PaywallStatus == paywall.StatusPaywalled
		domainBlocked := detector != nil && ((outURL != "" && detector.IsBlockedURL(outURL)) ||
			(art.CanonicalURL != "" && detector.IsBlockedURL(art.CanonicalURL)))
		var readerURL string
		if !isPaywalled && !domainBlocked && outURL != "" && art.ID > 0 {
			readerURL = fmt.Sprintf("/stories/%d/reader/%d", st.ID, art.ID)
		}
		articles = append(articles, storyArticleView{
			Article:       art,
			OutboundURL:   outURL,
			ReaderURL:     readerURL,
			Domain:        domain,
			IsPaywalled:   isPaywalled,
			DomainBlocked: domainBlocked,
		})
	}
	return articles
}

func firstReaderURL(articles []storyArticleView) string {
	for _, art := range articles {
		if art.ReaderURL != "" {
			return art.ReaderURL
		}
	}
	return ""
}

func firstOutboundURL(articles []storyArticleView) string {
	for _, art := range articles {
		if art.ReaderURL != "" && art.OutboundURL != "" {
			return art.OutboundURL
		}
	}
	for _, art := range articles {
		if art.OutboundURL != "" {
			return art.OutboundURL
		}
	}
	return ""
}

func buildReadableSourceOptions(articles []storyArticleView, activeArticleID int64) []readerSourceOption {
	var opts []readerSourceOption
	for _, art := range articles {
		if art.ReaderURL == "" {
			continue
		}
		name := strings.TrimSpace(art.SourceName)
		if name == "" {
			name = strings.TrimSpace(art.Domain)
		}
		if name == "" {
			name = "Source"
		}
		opts = append(opts, readerSourceOption{
			ArticleID:  art.ID,
			SourceName: name,
			Domain:     art.Domain,
			ReaderURL:  art.ReaderURL,
			AllowCopy:  art.AllowCopy,
			License:    art.License,
			Active:     activeArticleID > 0 && art.ID == activeArticleID,
		})
	}
	return opts
}

func editionURLForDate(date string) string {
	date = strings.TrimSpace(date)
	if date == "" {
		return "/"
	}
	return "/editions/" + date
}

func (s *Server) handleStory(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	repo := s.storeForRequest(r)
	st, err := repo.GetStory(r.Context(), id)
	if err != nil {
		s.internalError(w, "get story", err)
		return
	}
	if st == nil {
		http.NotFound(w, r)
		return
	}

	if r.URL.Query().Get("auto_read") != "0" && st.ReadAt == nil {
		if _, markErr := repo.SetStoryRead(r.Context(), st.ID, true); markErr != nil {
			log.Printf("auto-mark-read story %d failed: %v", st.ID, markErr)
		} else {
			nowUTC := s.now().UTC()
			st.ReadAt = &nowUTC
		}
	}

	detector, customBlocked, configBlocked, err := s.effectivePaywallState(r.Context(), repo)
	if err != nil {
		s.internalError(w, "load blocked domains", err)
		return
	}
	knownBlocked := makeBlockedDomainSet(customBlocked, configBlocked)

	paras := splitStoryParagraphs(st)
	articles := buildStoryArticleViews(st, detector)
	readableSources := buildReadableSourceOptions(articles, 0)

	storyURL := fmt.Sprintf("/stories/%d", st.ID)
	currentURL := storyURL
	if st.ReadAt == nil && r.URL.Query().Get("auto_read") == "0" {
		currentURL = appendQueryParams(storyURL, map[string]string{"auto_read": "0"})
	}
	readReturnTo := storyURL
	if st.ReadAt != nil {
		readReturnTo = appendQueryParams(storyURL, map[string]string{"auto_read": "0"})
	}
	editionURL := editionURLForDate(st.EditionDate)
	flash := formatDomainBlockFlash(r.URL.Query(), knownBlocked)
	base := s.buildBaseView(r, st.Title, "edition", currentURL, flash)
	base.LayoutClass = "wrap-reading"
	data := struct {
		baseView
		Story            *store.Story
		Cost             storyCostDisplay
		Articles         []storyArticleView
		ReadableSources  []readerSourceOption
		PrimaryReaderURL string
		Paragraphs       []string
		CurrentURL       string
		ReadReturnTo     string
		EditionURL       string
		TopicURL         string
	}{
		baseView:         base,
		Story:            st,
		Cost:             formatStoryCost(st),
		Articles:         articles,
		ReadableSources:  readableSources,
		PrimaryReaderURL: firstReaderURL(articles),
		Paragraphs:       paras,
		CurrentURL:       currentURL,
		ReadReturnTo:     readReturnTo,
		EditionURL:       editionURL,
		TopicURL:         buildEditionURL(editionURL, normalizeTopic(st.PrimaryTopic), ""),
	}
	s.render(w, "story.html", data)
}

var errReaderBlockedRedirect = errors.New("redirect to blocked paywall domain")

type readerViewData struct {
	baseView
	Story           *store.Story
	Article         store.Article
	Topic           string
	TopicURL        string
	StoryURL        string
	EditionURL      string
	ReaderURL       string
	OutboundURL     string
	Domain          string
	DisplayTitle    string
	Byline          string
	License         string
	ReadMinutes     int
	Blocks          []paywall.ContentBlock
	Notice          *readerNotice
	ReadableSources []readerSourceOption
	ReadReturnTo    string
	SaveReturnTo    string
	Counts          *editionCountTotals
}

type readerRequestMeta struct {
	story           *store.Story
	article         store.Article
	topic           string
	topicURL        string
	storyURL        string
	editionURL      string
	readerURL       string
	outboundURL     string
	domain          string
	displayTitle    string
	author          string
	readableSources []readerSourceOption
	paneOnly        bool
}

func (s *Server) handleStoryReader(w http.ResponseWriter, r *http.Request) {
	// Never cache live-fetched copyrighted article text in browser or proxy caches.
	w.Header().Set("Cache-Control", "no-store")

	st, art, ok := s.lookupStoryArticle(w, r)
	if !ok {
		return
	}

	detector, _, _, err := s.effectivePaywallState(r.Context(), s.storeForRequest(r))
	if err != nil {
		s.internalError(w, "load blocked domains for reader", err)
		return
	}

	storyArticles := buildStoryArticleViews(st, detector)
	readableSources := buildReadableSourceOptions(storyArticles, art.ID)
	meta := newReaderRequestMeta(st, art, readableSources, r.URL.Query().Get("pane") == "1")

	// Re-verify stored paywall status and both config + persisted blocked domains before fetching.
	if art.PaywallStatus == paywall.StatusPaywalled {
		s.renderReaderNotice(w, r, meta, http.StatusForbidden, true, false,
			"Reader View unavailable",
			"This article is marked as paywalled, so OpenLede will not fetch or display its full text. You can still open the original article directly on the publisher's site.")
		return
	}
	if isArticleDomainBlocked(detector, art, meta.outboundURL) {
		s.renderReaderNotice(w, r, meta, http.StatusForbidden, true, false,
			"Reader View unavailable — blocked domain",
			"This article's domain is on the paywall blocklist, so OpenLede will not fetch or display its full text. You can still visit the publisher directly.")
		return
	}
	if meta.outboundURL == "" {
		s.renderReaderNotice(w, r, meta, http.StatusBadRequest, true, true,
			"Reader View unavailable",
			"This article does not have a valid HTTP or HTTPS address to fetch.")
		return
	}

	fetchCtx, cancel := context.WithTimeout(r.Context(), readerFetchTimeout)
	defer cancel()
	fetchCtx = ingest.WithRedirectCheck(fetchCtx, func(u *url.URL) error {
		if u != nil && detector.IsBlockedURL(u.String()) {
			return errReaderBlockedRedirect
		}
		return nil
	})

	body, statusCode, finalURL, fetchErr := s.fetcher().Get(fetchCtx, meta.outboundURL)
	if r.Context().Err() != nil {
		return
	}

	// Defense-in-depth check in case a custom transport resolved to a blocked final URL.
	if errors.Is(fetchErr, errReaderBlockedRedirect) || (finalURL != "" && detector.IsBlockedURL(finalURL)) {
		s.renderReaderNotice(w, r, meta, http.StatusForbidden, true, false,
			"Reader View unavailable — blocked domain",
			"This article redirected to a domain on the paywall blocklist, so OpenLede will not display its full text. You can open the original link directly.")
		return
	}

	if fetchErr != nil {
		code, blocked, hideOutbound, title, msg := classifyReaderFetchError(statusCode, fetchErr)
		s.renderReaderNotice(w, r, meta, code, blocked, hideOutbound, title, msg)
		return
	}

	if isNonHTMLBinaryBody(body) {
		s.renderReaderNotice(w, r, meta, http.StatusOK, false, false,
			"Unsupported document format",
			"This link points to a non-HTML document that cannot be displayed in Reader View. Open the original article in a new tab to view it.")
		return
	}

	checkURL := finalURL
	if checkURL == "" {
		checkURL = meta.outboundURL
	}
	verdict := detector.Analyze(checkURL, statusCode, string(body), art.License, art.AllowCopy)
	if verdict.Status == paywall.StatusPaywalled {
		s.renderReaderNotice(w, r, meta, http.StatusForbidden, true, false,
			"Paywall detected",
			"OpenLede detected paywall or subscriber-only signals on this page and will not display its full text. You can open the original article directly on the publisher's site.")
		return
	}
	if verdict.Status != paywall.StatusFree {
		s.renderReaderNotice(w, r, meta, http.StatusOK, false, false,
			"Could not verify free access",
			"OpenLede could not confirm that this article is freely accessible. You can open the original article directly in a new tab.")
		return
	}

	extracted := verdict.Article
	if !extracted.HasReadableContent() {
		s.renderReaderNotice(w, r, meta, http.StatusOK, false, false,
			"Readable content could not be extracted",
			"OpenLede could not extract clean article text from this page — it may require JavaScript or use an unsupported layout. You can open the original article directly in a new tab.")
		return
	}

	if r.URL.Query().Get("auto_read") != "0" && st.ReadAt == nil {
		repo := s.storeForRequest(r)
		if _, markErr := repo.SetStoryRead(r.Context(), st.ID, true); markErr != nil {
			log.Printf("auto-mark-read reader story %d failed: %v", st.ID, markErr)
		} else {
			nowUTC := s.now().UTC()
			st.ReadAt = &nowUTC
			meta.story = st
		}
	}

	s.renderReaderExtracted(w, r, meta, verdict)
}

func (s *Server) lookupStoryArticle(w http.ResponseWriter, r *http.Request) (*store.Story, store.Article, bool) {
	storyID, err := strconv.ParseInt(r.PathValue("storyID"), 10, 64)
	if err != nil || storyID <= 0 {
		http.NotFound(w, r)
		return nil, store.Article{}, false
	}
	articleID, err := strconv.ParseInt(r.PathValue("articleID"), 10, 64)
	if err != nil || articleID <= 0 {
		http.NotFound(w, r)
		return nil, store.Article{}, false
	}
	st, err := s.storeForRequest(r).GetStory(r.Context(), storyID)
	if err != nil {
		s.internalError(w, "get story for reader", err)
		return nil, store.Article{}, false
	}
	if st == nil {
		http.NotFound(w, r)
		return nil, store.Article{}, false
	}
	for _, candidate := range st.Articles {
		if candidate.ID == articleID {
			return st, candidate, true
		}
	}
	http.NotFound(w, r)
	return nil, store.Article{}, false
}

func newReaderRequestMeta(st *store.Story, art store.Article, readableSources []readerSourceOption, paneOnly bool) readerRequestMeta {
	outboundURL := sanitizeArticleOutboundURL(art)
	displayTitle := strings.TrimSpace(art.Title)
	if displayTitle == "" {
		displayTitle = st.Title
	}
	topic := normalizeTopic(st.PrimaryTopic)
	editionURL := editionURLForDate(st.EditionDate)
	return readerRequestMeta{
		story:           st,
		article:         art,
		topic:           topic,
		topicURL:        buildEditionURL(editionURL, topic, ""),
		storyURL:        fmt.Sprintf("/stories/%d", st.ID),
		editionURL:      editionURL,
		readerURL:       fmt.Sprintf("/stories/%d/reader/%d", st.ID, art.ID),
		outboundURL:     outboundURL,
		domain:          extractArticleDomain(art, outboundURL),
		displayTitle:    displayTitle,
		author:          paywall.NormalizeByline(art.Author),
		readableSources: readableSources,
		paneOnly:        paneOnly,
	}
}

func isArticleDomainBlocked(detector *paywall.Detector, art store.Article, outboundURL string) bool {
	return (art.OriginalURL != "" && detector.IsBlockedURL(art.OriginalURL)) ||
		(art.CanonicalURL != "" && detector.IsBlockedURL(art.CanonicalURL)) ||
		(outboundURL != "" && detector.IsBlockedURL(outboundURL))
}

func classifyReaderFetchError(statusCode int, fetchErr error) (httpStatus int, blocked, hideOutbound bool, title, message string) {
	switch {
	case errors.Is(fetchErr, ingest.ErrBlockedAddress) || errors.Is(fetchErr, ingest.ErrBlockedRedirect):
		return http.StatusForbidden, true, true,
			"Reader View blocked for security",
			"This article URL resolves to a restricted or non-public network address, so OpenLede blocked the fetch."
	case statusCode == http.StatusPaymentRequired:
		return http.StatusForbidden, true, false,
			"Paywall detected",
			"The publisher indicated this article requires payment or a subscription (HTTP 402), so OpenLede will not display it in Reader View."
	case statusCode == http.StatusForbidden:
		return http.StatusOK, false, false,
			"Publisher blocked automated access",
			"The publisher returned HTTP 403 Forbidden for automated requests. You can open the original article directly in a new tab."
	case statusCode == http.StatusTooManyRequests:
		return http.StatusOK, false, false,
			"Publisher rate-limited request",
			"The publisher temporarily rate-limited automated requests (HTTP 429). Try again shortly or open the original article directly in a new tab."
	case isTimeoutError(fetchErr):
		return http.StatusOK, false, false,
			"Publisher request timed out",
			"The publisher took too long to respond while loading this article. You can open the original article directly in a new tab."
	case statusCode >= 400:
		return http.StatusOK, false, false,
			"Could not load article",
			fmt.Sprintf("The publisher returned HTTP %d while loading this article. You can try opening the original article directly in a new tab.", statusCode)
	default:
		return http.StatusOK, false, false,
			"Could not reach publisher",
			"OpenLede could not connect to the publisher right now. You can try opening the original article directly in a new tab."
	}
}

func (s *Server) renderReaderNotice(w http.ResponseWriter, r *http.Request, meta readerRequestMeta, statusCode int, blocked, hideOutbound bool, title, message string) {
	out := meta.outboundURL
	if hideOutbound {
		out = ""
	}
	s.renderReaderPage(w, r, meta, statusCode, meta.displayTitle, meta.author, meta.article.License, out, 0, nil, &readerNotice{
		Title:   title,
		Message: message,
		Blocked: blocked,
	})
}

func (s *Server) renderReaderExtracted(w http.ResponseWriter, r *http.Request, meta readerRequestMeta, verdict paywall.Result) {
	extracted := verdict.Article
	title := meta.displayTitle
	if title == "" && extracted.Title != "" {
		title = extracted.Title
	}
	blocks := trimDuplicateLeadingHeading(extracted.Blocks, title)
	byline := extracted.Byline
	if byline == "" {
		byline = meta.author
	}
	license := meta.article.License
	if license == "" {
		license = verdict.License
	}
	readMinutes := (extracted.WordCount + 199) / 200
	if readMinutes < 1 {
		readMinutes = 1
	}
	s.renderReaderPage(w, r, meta, http.StatusOK, title, byline, license, meta.outboundURL, readMinutes, blocks, nil)
}

func (s *Server) renderReaderPage(w http.ResponseWriter, r *http.Request, meta readerRequestMeta, statusCode int, title, byline, license, outURL string, readMinutes int, blocks []paywall.ContentBlock, notice *readerNotice) {
	// Avoid redirecting back to meta.readerURL on standalone state toggles, which would
	// trigger a redundant live upstream fetch to the publisher.
	readReturnTo := meta.storyURL
	if meta.story != nil && meta.story.ReadAt != nil {
		readReturnTo = appendQueryParams(meta.storyURL, map[string]string{"auto_read": "0"})
	} else if meta.story != nil && meta.story.ReadAt == nil {
		readReturnTo = storyAnchorReturnURL(meta.editionURL, meta.story.ID)
	}
	saveReturnTo := meta.storyURL
	var paneCounts *editionCountTotals
	if meta.paneOnly {
		paneReturnTo := safeRedirectTarget(r.URL.Query().Get("return_to"), meta.editionURL)
		readReturnTo = paneReturnTo
		saveReturnTo = paneReturnTo
		if meta.story != nil {
			paneCounts = computeEditionCountsForReturnTo(r.Context(), s.storeForRequest(r), meta.story.EditionDate, paneReturnTo)
		}
	}
	data := readerViewData{
		Story:           meta.story,
		Article:         meta.article,
		Topic:           meta.topic,
		TopicURL:        meta.topicURL,
		StoryURL:        meta.storyURL,
		EditionURL:      meta.editionURL,
		ReaderURL:       meta.readerURL,
		OutboundURL:     outURL,
		Domain:          meta.domain,
		DisplayTitle:    title,
		Byline:          byline,
		License:         license,
		ReadMinutes:     readMinutes,
		Blocks:          blocks,
		Notice:          notice,
		ReadableSources: meta.readableSources,
		ReadReturnTo:    readReturnTo,
		SaveReturnTo:    saveReturnTo,
		Counts:          paneCounts,
	}
	if meta.paneOnly {
		s.renderFragment(w, statusCode, "reader.html", "reader_pane", data)
		return
	}
	pageTitle := "Reader View"
	if title != "" {
		pageTitle = title + " — Reader View"
	}
	base := s.buildBaseView(r, pageTitle, "edition", meta.readerURL, "")
	base.LayoutClass = "wrap-reading"
	data.baseView = base
	s.renderStatus(w, statusCode, "reader.html", data)
}

func trimDuplicateLeadingHeading(blocks []paywall.ContentBlock, title string) []paywall.ContentBlock {
	if len(blocks) == 0 || blocks[0].Kind != paywall.BlockHeading {
		return blocks
	}
	normTitle := strings.ToLower(ingest.CleanWhitespace(title))
	normHeading := strings.ToLower(ingest.CleanWhitespace(blocks[0].Text))
	if normTitle != "" && normHeading == normTitle {
		return blocks[1:]
	}
	return blocks
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isNonHTMLBinaryBody(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	ct := strings.ToLower(http.DetectContentType(body))
	for _, prefix := range []string{
		"application/pdf",
		"application/zip",
		"application/x-gzip",
		"application/octet-stream",
		"image/",
		"audio/",
		"video/",
	} {
		if strings.HasPrefix(ct, prefix) {
			return true
		}
	}
	return false
}

func (s *Server) handleBlockStoryDomain(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	repo := s.storeForRequest(r)
	st, err := repo.GetStory(r.Context(), id)
	if err != nil {
		s.internalError(w, "get story for block domain", err)
		return
	}
	if st == nil {
		http.NotFound(w, r)
		return
	}

	domain, added, marked, err := repo.BlockDomainAndMarkArticlesPaywalled(r.Context(), r.FormValue("domain"))
	if err != nil {
		if errors.Is(err, store.ErrInvalidDomain) {
			http.Error(w, "domain must be a valid hostname (e.g. example.com)", http.StatusBadRequest)
			return
		}
		s.internalError(w, "block story domain", err)
		return
	}

	status := "domain_blocked"
	if !added {
		status = "domain_already_blocked"
	}
	target := safeRedirectTarget(r.FormValue("return_to"), fmt.Sprintf("/stories/%d", id))
	http.Redirect(w, r, appendQueryParams(target, map[string]string{
		"status": status,
		"domain": domain,
		"marked": strconv.FormatInt(marked, 10),
	}), http.StatusSeeOther)
}

type editionCountTotals struct {
	All    int `json:"all"`
	Unread int `json:"unread"`
	Saved  int `json:"saved"`
}

type storyToggleResponse struct {
	ID     int64               `json:"id"`
	Read   bool                `json:"read"`
	ReadAt string              `json:"read_at,omitempty"`
	Saved  bool                `json:"saved"`
	Counts *editionCountTotals `json:"counts,omitempty"`
}

func (s *Server) handleSetStoryRead(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	read, ok := parseBoolFormValue(r.FormValue("read"))
	if !ok {
		http.Error(w, "read must be 0 or 1", http.StatusBadRequest)
		return
	}
	found, err := s.storeForRequest(r).SetStoryRead(r.Context(), id, read)
	if err != nil {
		s.internalError(w, "set story read", err)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	if wantsJSONResponse(r) {
		s.writeStoryToggleJSON(w, r, id)
		return
	}
	target := safeRedirectTarget(r.FormValue("return_to"), fmt.Sprintf("/stories/%d", id))
	if !read {
		if u, parseErr := url.Parse(target); parseErr == nil && u.Path == fmt.Sprintf("/stories/%d", id) {
			target = appendQueryParams(target, map[string]string{"auto_read": "0"})
		}
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) handleSetStorySaved(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	saved, ok := parseBoolFormValue(r.FormValue("saved"))
	if !ok {
		http.Error(w, "saved must be 0 or 1", http.StatusBadRequest)
		return
	}
	found, err := s.storeForRequest(r).SetStorySaved(r.Context(), id, saved)
	if err != nil {
		s.internalError(w, "set story saved", err)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	if wantsJSONResponse(r) {
		s.writeStoryToggleJSON(w, r, id)
		return
	}
	target := safeRedirectTarget(r.FormValue("return_to"), fmt.Sprintf("/stories/%d", id))
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) writeStoryToggleJSON(w http.ResponseWriter, r *http.Request, storyID int64) {
	repo := s.storeForRequest(r)
	st, err := repo.GetStory(r.Context(), storyID)
	if err != nil {
		s.internalError(w, "get story after toggle", err)
		return
	}
	if st == nil {
		http.NotFound(w, r)
		return
	}

	resp := storyToggleResponse{
		ID:    storyID,
		Read:  st.ReadAt != nil,
		Saved: st.Saved,
	}
	if st.ReadAt != nil {
		resp.ReadAt = st.ReadAt.Format("2006-01-02 15:04 UTC")
	}
	if counts := computeEditionCountsForReturnTo(r.Context(), repo, st.EditionDate, r.FormValue("return_to")); counts != nil {
		resp.Counts = counts
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

func computeEditionCountsForReturnTo(ctx context.Context, repo store.Repository, editionDate, rawReturnTo string) *editionCountTotals {
	if editionDate == "" || repo == nil {
		return nil
	}
	selectedTopic := ""
	if safeTarget := safeRedirectTarget(rawReturnTo, ""); safeTarget != "" {
		if u, err := url.Parse(safeTarget); err == nil {
			selectedTopic = strings.TrimSpace(u.Query().Get("topic"))
		}
	}
	states, err := repo.ListEditionStoryStates(ctx, editionDate)
	if err != nil {
		return nil
	}
	counts := &editionCountTotals{}
	for _, st := range states {
		if !topicMatchesBranch(normalizeTopic(st.PrimaryTopic), selectedTopic) {
			continue
		}
		counts.All++
		if st.ReadAt == nil {
			counts.Unread++
		}
		if st.Saved {
			counts.Saved++
		}
	}
	return counts
}

func wantsJSONResponse(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Requested-With")), "XMLHttpRequest") {
		return true
	}
	for _, part := range strings.Split(r.Header.Get("Accept"), ",") {
		mediaType := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		if strings.EqualFold(mediaType, "application/json") {
			return true
		}
	}
	return false
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	topic := strings.TrimSpace(r.URL.Query().Get("topic"))
	savedOnly := r.URL.Query().Get("saved") == "1" || strings.EqualFold(r.URL.Query().Get("saved"), "true")
	hasCriteria := query != "" || topic != "" || savedOnly

	repo := s.storeForRequest(r)
	interests, _ := repo.ListInterestsFlat(r.Context(), false)
	topicOptions := make([]string, 0, len(interests)+1)
	seenTopic := make(map[string]struct{}, len(interests)+1)
	for _, it := range interests {
		if _, ok := seenTopic[it.Path]; !ok {
			seenTopic[it.Path] = struct{}{}
			topicOptions = append(topicOptions, it.Path)
		}
	}
	if topic != "" {
		if _, ok := seenTopic[topic]; !ok {
			topicOptions = append(topicOptions, topic)
		}
	}

	var results []searchResultView
	if hasCriteria {
		rawResults, err := repo.SearchStories(r.Context(), store.SearchOptions{
			Query:     query,
			Topic:     topic,
			SavedOnly: savedOnly,
			Limit:     50,
		})
		if err != nil {
			s.internalError(w, "search stories", err)
			return
		}
		results = make([]searchResultView, 0, len(rawResults))
		for _, res := range rawResults {
			results = append(results, searchResultView{
				Story:        res.Story,
				SnippetParts: splitSnippetParts(res.Snippet),
				TopicURL:     buildEditionURL("/editions/"+res.Story.EditionDate, normalizeTopic(res.Story.PrimaryTopic), ""),
			})
		}
	}

	pageTitle := "Search Archive"
	if query != "" {
		pageTitle = fmt.Sprintf("Search: %s", query)
	} else if savedOnly {
		pageTitle = "Saved Stories"
	}

	currentURL := buildSearchURL(query, topic, savedOnly)
	base := s.buildBaseView(r, pageTitle, "search", currentURL, "")
	base.LayoutClass = "wrap-wide"
	data := struct {
		baseView
		Query        string
		Topic        string
		SavedOnly    bool
		HasCriteria  bool
		Results      []searchResultView
		TopicOptions []string
		CurrentURL   string
	}{
		baseView:     base,
		Query:        query,
		Topic:        topic,
		SavedOnly:    savedOnly,
		HasCriteria:  hasCriteria,
		Results:      results,
		TopicOptions: topicOptions,
		CurrentURL:   currentURL,
	}
	s.render(w, "search.html", data)
}

func (s *Server) fetcher() *ingest.Fetcher {
	if s.Fetcher != nil {
		return s.Fetcher
	}
	defCfg := config.Default()
	return ingest.NewFetcher(defCfg.Ingest.UserAgent, time.Duration(defCfg.Ingest.TimeoutSeconds)*time.Second)
}

type sourceRowView struct {
	store.Source
	KindLabel      string
	Health         string
	HealthLabel    string
	InBackoff      bool
	ShowRetry      bool
	LastFetchedStr string
	LastErrorAtStr string
	NextRetryAtStr string
	FailureLabel   string
}

func sourceHealthLabel(health string) string {
	switch health {
	case store.SourceHealthHealthy:
		return "Healthy"
	case store.SourceHealthWarning:
		return "Warning"
	case store.SourceHealthFailing:
		return "Failing"
	default:
		return "Pending"
	}
}

type blockedDomainRowView struct {
	Domain       string
	CreatedAtStr string
	InConfig     bool
}

func (s *Server) effectivePaywallState(ctx context.Context, repo store.Repository) (*paywall.Detector, []store.BlockedDomain, []string, error) {
	customBlocked, err := repo.ListBlockedDomains(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	configBlocked := paywall.NormalizeDomains(s.ConfigBlockedDomains)
	merged := make([]string, 0, len(configBlocked)+len(customBlocked))
	merged = append(merged, configBlocked...)
	for _, bd := range customBlocked {
		merged = append(merged, bd.Domain)
	}
	return paywall.NewDetector(merged, nil), customBlocked, configBlocked, nil
}

func makeBlockedDomainSet(custom []store.BlockedDomain, configDomains []string) map[string]struct{} {
	set := make(map[string]struct{}, len(custom)+len(configDomains))
	for _, d := range configDomains {
		set[d] = struct{}{}
	}
	for _, bd := range custom {
		set[bd.Domain] = struct{}{}
	}
	return set
}

func sanitizeArticleOutboundURL(a store.Article) string {
	if u := ingest.SanitizeOutboundURL(a.OriginalURL); u != "" {
		return u
	}
	return ingest.SanitizeOutboundURL(a.CanonicalURL)
}

func extractArticleDomain(a store.Article, outboundURL string) string {
	if outboundURL != "" {
		if d, err := paywall.ExtractDomain(outboundURL); err == nil {
			return d
		}
	}
	if a.CanonicalURL != "" {
		if d, err := paywall.ExtractDomain(a.CanonicalURL); err == nil {
			return d
		}
	}
	return ""
}

func (s *Server) handleSourcesPage(w http.ResponseWriter, r *http.Request) {
	repo := s.storeForRequest(r)
	sources, err := repo.ListSources(r.Context(), false)
	if err != nil {
		s.internalError(w, "list sources", err)
		return
	}
	_, customBlocked, configBlocked, err := s.effectivePaywallState(r.Context(), repo)
	if err != nil {
		s.internalError(w, "list blocked domains", err)
		return
	}
	knownBlocked := makeBlockedDomainSet(customBlocked, configBlocked)
	configSet := make(map[string]struct{}, len(configBlocked))
	for _, d := range configBlocked {
		configSet[d] = struct{}{}
	}

	curatedFilter := parseCuratedSourceFilter(r.URL.Query())
	curatedReturnTo := buildCuratedSourcesURL(curatedFilter)

	base, displayLoc := s.buildBaseViewWithLoc(r, "Sources", "sources", curatedReturnTo, formatSourcesFlash(r.URL.Query(), knownBlocked))
	base.LayoutClass = "wrap-wide"
	base.PageScript = sourcesPageScriptPath
	now := s.now()

	existingNorm := existingNormalizedSourceURLs(sources)
	srcCat := s.sourceCatalog()
	allCurated := srcCat.All()
	curatedViews := make([]curatedSourceView, 0, len(allCurated))
	for _, entry := range allCurated {
		view := buildCuratedSourceView(entry, existingNorm, nil, false, false)
		if matchesCuratedSourceFilter(view, curatedFilter) {
			curatedViews = append(curatedViews, view)
		}
	}

	var healthyCount, warningCount, failingCount, pendingCount int
	rows := make([]sourceRowView, 0, len(sources))
	for _, src := range sources {
		health := src.HealthStatus()
		switch health {
		case store.SourceHealthHealthy:
			healthyCount++
		case store.SourceHealthWarning:
			warningCount++
		case store.SourceHealthFailing:
			failingCount++
		default:
			pendingCount++
		}
		inBackoff := src.InBackoff(now)
		row := sourceRowView{
			Source:      src,
			KindLabel:   ingest.SourceKindLabel(src.Kind),
			Health:      health,
			HealthLabel: sourceHealthLabel(health),
			InBackoff:   src.Enabled && inBackoff,
			ShowRetry:   src.ConsecutiveFailures > 0 || inBackoff,
		}
		if src.LastFetchedAt != nil {
			row.LastFetchedStr = src.LastFetchedAt.In(displayLoc).Format("Jan 02 15:04")
		}
		if src.LastErrorAt != nil {
			row.LastErrorAtStr = src.LastErrorAt.In(displayLoc).Format("Jan 02 15:04")
		}
		if src.NextRetryAt != nil {
			row.NextRetryAtStr = src.NextRetryAt.In(displayLoc).Format("Jan 02 15:04 MST")
		}
		if src.ConsecutiveFailures == 1 {
			row.FailureLabel = "1 failure"
		} else if src.ConsecutiveFailures > 1 {
			row.FailureLabel = fmt.Sprintf("%d consecutive failures", src.ConsecutiveFailures)
		}
		rows = append(rows, row)
	}

	blockedRows := make([]blockedDomainRowView, 0, len(customBlocked))
	for _, bd := range customBlocked {
		_, inCfg := configSet[bd.Domain]
		row := blockedDomainRowView{
			Domain:   bd.Domain,
			InConfig: inCfg,
		}
		if !bd.CreatedAt.IsZero() {
			row.CreatedAtStr = bd.CreatedAt.In(displayLoc).Format("Jan 02 15:04")
		}
		blockedRows = append(blockedRows, row)
	}

	data := struct {
		baseView
		Sources              []sourceRowView
		SourceKinds          []ingest.SourceKindOption
		HealthyCount         int
		WarningCount         int
		FailingCount         int
		PendingCount         int
		BlockedDomains       []blockedDomainRowView
		ConfigBlockedDomains []string
		CuratedSources       []curatedSourceView
		CuratedTotalCount    int
		CuratedCategories    []string
		CuratedRegions       []string
		CuratedFilter        curatedSourceFilter
		CuratedReturnTo      string
	}{
		baseView:             base,
		Sources:              rows,
		SourceKinds:          ingest.BuiltinSourceKindOptions(),
		HealthyCount:         healthyCount,
		WarningCount:         warningCount,
		FailingCount:         failingCount,
		PendingCount:         pendingCount,
		BlockedDomains:       blockedRows,
		ConfigBlockedDomains: configBlocked,
		CuratedSources:       curatedViews,
		CuratedTotalCount:    len(allCurated),
		CuratedCategories:    srcCat.Categories(),
		CuratedRegions:       srcCat.Regions(),
		CuratedFilter:        curatedFilter,
		CuratedReturnTo:      curatedReturnTo,
	}
	s.render(w, "sources.html", data)
}

func formatSourcesFlash(q url.Values, knownBlocked map[string]struct{}) string {
	if msg := formatDomainBlockFlash(q, knownBlocked); msg != "" {
		return msg
	}
	switch q.Get("status") {
	case "source_added":
		return "Source added."
	case "catalog_source_added":
		added := parseNonNegInt(q.Get("added"))
		skipped := parseNonNegInt(q.Get("skipped"))
		switch {
		case added == 1 && skipped == 0:
			return "Curated source added."
		case added > 0 && skipped > 0:
			return fmt.Sprintf("Added %s (%s already configured).",
				pluralizeCount(added, "curated source", "curated sources"), pluralizeCount(skipped, "source", "sources"))
		case added > 1:
			return fmt.Sprintf("Added %s.", pluralizeCount(added, "curated source", "curated sources"))
		case skipped > 0:
			return "Selected curated source is already configured."
		default:
			return "Curated sources updated."
		}
	case "source_discovered":
		return "Feed auto-discovered and source added."
	case "source_retry_ok":
		return "Source retry succeeded — feed is healthy and ready for the next refresh."
	case "source_retry_failed":
		return "Source retry failed — see error details below."
	case "opml_imported":
		added := parseNonNegInt(q.Get("added"))
		skipped := parseNonNegInt(q.Get("skipped"))
		invalid := parseNonNegInt(q.Get("invalid"))
		if added == 0 && skipped == 0 && invalid == 0 {
			return "OPML import complete: no feeds found in file."
		}
		var parts []string
		parts = append(parts, fmt.Sprintf("%s added", pluralizeCount(added, "source", "sources")))
		if skipped > 0 {
			parts = append(parts, fmt.Sprintf("%s skipped", pluralizeCount(skipped, "duplicate", "duplicates")))
		}
		if invalid > 0 {
			parts = append(parts, fmt.Sprintf("%s ignored", pluralizeCount(invalid, "invalid URL", "invalid URLs")))
		}
		return "OPML import complete: " + strings.Join(parts, ", ") + "."
	default:
		return ""
	}
}

func formatDomainBlockFlash(q url.Values, knownBlocked map[string]struct{}) string {
	status := q.Get("status")
	if status == "domain_removed" {
		return "Custom blocked domain removed."
	}
	if status != "domain_blocked" && status != "domain_already_blocked" {
		return ""
	}

	var verifiedDomain string
	if raw := strings.TrimSpace(q.Get("domain")); raw != "" {
		if norm, err := paywall.NormalizeDomain(raw); err == nil {
			if _, ok := knownBlocked[norm]; ok {
				verifiedDomain = norm
			}
		}
	}
	marked := parseNonNegInt(q.Get("marked"))

	switch status {
	case "domain_blocked":
		if verifiedDomain != "" {
			if marked > 0 {
				return fmt.Sprintf("Blocked %s and marked %s paywalled.", verifiedDomain, pluralizeCount(marked, "article", "articles"))
			}
			return fmt.Sprintf("Blocked %s for future ingestion.", verifiedDomain)
		}
		if marked > 0 {
			return fmt.Sprintf("Domain added to paywall blocklist and marked %s paywalled.", pluralizeCount(marked, "article", "articles"))
		}
		return "Domain added to paywall blocklist."
	case "domain_already_blocked":
		if verifiedDomain != "" {
			if marked > 0 {
				return fmt.Sprintf("%s is already blocked; marked %s paywalled.", verifiedDomain, pluralizeCount(marked, "matching article", "matching articles"))
			}
			return fmt.Sprintf("%s is already on the paywall blocklist.", verifiedDomain)
		}
		if marked > 0 {
			return fmt.Sprintf("Domain is already blocked; marked %s paywalled.", pluralizeCount(marked, "matching article", "matching articles"))
		}
		return "Domain is already on the paywall blocklist."
	default:
		return ""
	}
}

func (s *Server) handleAddBlockedDomain(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	domain, added, marked, err := s.storeForRequest(r).BlockDomainAndMarkArticlesPaywalled(r.Context(), r.FormValue("domain"))
	if err != nil {
		if errors.Is(err, store.ErrInvalidDomain) {
			http.Error(w, "domain must be a valid hostname (e.g. example.com)", http.StatusBadRequest)
			return
		}
		s.internalError(w, "add blocked domain", err)
		return
	}
	status := "domain_blocked"
	if !added {
		status = "domain_already_blocked"
	}
	target := safeRedirectTarget(r.FormValue("return_to"), "/sources")
	http.Redirect(w, r, appendQueryParams(target, map[string]string{
		"status": status,
		"domain": domain,
		"marked": strconv.FormatInt(marked, 10),
	}), http.StatusSeeOther)
}

func (s *Server) handleDeleteBlockedDomain(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	removed, err := s.storeForRequest(r).RemoveBlockedDomain(r.Context(), r.FormValue("domain"))
	if err != nil {
		if errors.Is(err, store.ErrInvalidDomain) {
			http.Error(w, "domain must be a valid hostname (e.g. example.com)", http.StatusBadRequest)
			return
		}
		s.internalError(w, "delete blocked domain", err)
		return
	}
	target := safeRedirectTarget(r.FormValue("return_to"), "/sources")
	if removed {
		target = appendQueryParams(target, map[string]string{"status": "domain_removed"})
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func parseNonNegInt(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

const discoveryRequestTimeout = 20 * time.Second

func (s *Server) handleAddSource(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	rawURL := strings.TrimSpace(r.FormValue("url"))
	if _, err := ingest.ValidateHTTPURL(rawURL); err != nil {
		http.Error(w, "source URL must be a valid http:// or https:// address", http.StatusBadRequest)
		return
	}
	kind := ingest.NormalizeSourceKind(r.FormValue("kind"))

	discoverCtx, cancel := context.WithTimeout(r.Context(), discoveryRequestTimeout)
	defer cancel()
	discovered, err := s.fetcher().ValidateSource(discoverCtx, rawURL, kind)
	if err != nil {
		log.Printf("source validation failed for %q (kind=%q): %v", rawURL, kind, err)
		switch {
		case errors.Is(err, ingest.ErrUnknownSourceKind):
			http.Error(w, "unsupported source adapter type", http.StatusBadRequest)
		case errors.Is(err, ingest.ErrBlockedAddress):
			http.Error(w, "source URL or discovered feed points to a blocked non-public address", http.StatusBadRequest)
		case errors.Is(err, ingest.ErrNoFeedFound):
			http.Error(w, "no RSS, Atom, or JSON feed found at that URL", http.StatusBadRequest)
		default:
			http.Error(w, "unable to fetch or validate source URL", http.StatusBadRequest)
		}
		return
	}

	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = discovered.Title
	}
	src := store.Source{
		Name:          name,
		URL:           discovered.URL,
		Kind:          discovered.Kind,
		License:       r.FormValue("license"),
		AllowFullCopy: r.FormValue("allow_full_copy") == "1",
		Enabled:       true,
	}
	if _, err := s.storeForRequest(r).AddSource(r.Context(), src); err != nil {
		log.Printf("add source failed: %v", err)
		http.Error(w, "unable to add source (check that URL is valid and not a duplicate)", http.StatusBadRequest)
		return
	}
	status := "source_added"
	if discovered.Discovered {
		status = "source_discovered"
	}
	http.Redirect(w, r, "/sources?status="+status, http.StatusSeeOther)
}

const maxOPMLUploadBytes = 2 << 20 // 2 MiB cap for OPML import

func (s *Server) handleImportOPML(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxOPMLUploadBytes)

	var (
		data []byte
		err  error
	)
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err = r.ParseMultipartForm(maxOPMLUploadBytes); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, "OPML file exceeds maximum size", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "invalid OPML upload", http.StatusBadRequest)
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		file, _, fileErr := r.FormFile("opml")
		if fileErr != nil {
			file, _, fileErr = r.FormFile("file")
		}
		if fileErr != nil {
			http.Error(w, "please choose an OPML file to import", http.StatusBadRequest)
			return
		}
		defer file.Close()
		data, err = io.ReadAll(io.LimitReader(file, maxOPMLUploadBytes+1))
	} else {
		data, err = io.ReadAll(r.Body)
	}
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "OPML file exceeds maximum size", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "unable to read OPML upload", http.StatusBadRequest)
		return
	}
	if len(data) > maxOPMLUploadBytes {
		http.Error(w, "OPML file exceeds maximum size", http.StatusRequestEntityTooLarge)
		return
	}
	if len(bytes.TrimSpace(data)) == 0 {
		http.Error(w, "please choose an OPML file to import", http.StatusBadRequest)
		return
	}

	parsed, err := ingest.ParseOPML(data)
	if err != nil {
		log.Printf("parse OPML failed: %v", err)
		http.Error(w, "invalid OPML file", http.StatusBadRequest)
		return
	}

	toImport := make([]store.Source, 0, len(parsed.Entries))
	for _, entry := range parsed.Entries {
		toImport = append(toImport, store.Source{
			Name:    entry.Name,
			URL:     entry.URL,
			Kind:    entry.Kind,
			Enabled: true,
		})
	}

	res, err := s.storeForRequest(r).ImportSources(r.Context(), toImport)
	if err != nil {
		s.internalError(w, "import OPML sources", err)
		return
	}

	skipped := parsed.DuplicateInFile + res.Duplicate
	invalid := parsed.InvalidURLs + res.Invalid
	redirectURL := fmt.Sprintf("/sources?status=opml_imported&added=%d&skipped=%d&invalid=%d", res.Added, skipped, invalid)
	http.Redirect(w, r, redirectURL, http.StatusSeeOther)
}

func (s *Server) handleExportOPML(w http.ResponseWriter, r *http.Request) {
	sources, err := s.storeForRequest(r).ListSources(r.Context(), false)
	if err != nil {
		s.internalError(w, "export OPML sources", err)
		return
	}
	entries := make([]ingest.OPMLEntry, 0, len(sources))
	for _, src := range sources {
		entries = append(entries, ingest.OPMLEntry{
			Name: src.Name,
			URL:  src.URL,
			Kind: src.Kind,
		})
	}
	data, err := ingest.MarshalOPML(s.SiteTitle+" Sources", entries, s.now().UTC())
	if err != nil {
		s.internalError(w, "marshal OPML", err)
		return
	}
	w.Header().Set("Content-Type", "text/x-opml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="openlede-sources.opml"`)
	_, _ = w.Write(data)
}

func (s *Server) handleToggleSource(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	enabled := r.FormValue("enabled") == "1"
	if err := s.storeForRequest(r).SetSourceEnabled(r.Context(), id, enabled); err != nil {
		s.internalError(w, "toggle source", err)
		return
	}
	http.Redirect(w, r, "/sources", http.StatusSeeOther)
}

const retryRequestTimeout = 20 * time.Second

func (s *Server) handleRetrySource(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	repo := s.storeForRequest(r)
	src, err := repo.GetSource(r.Context(), id)
	if err != nil {
		s.internalError(w, "get source for retry", err)
		return
	}
	if src == nil {
		http.NotFound(w, r)
		return
	}

	retryCtx, cancel := context.WithTimeout(r.Context(), retryRequestTimeout)
	defer cancel()

	// Bypass conditional headers on manual retry so we validate full source parsing,
	// and clear cached validators on recovery so the next pipeline pass ingests missed items.
	_, fetchErr := s.fetcher().FetchSourceConditional(retryCtx, ingest.SourceSpec{
		Name:     src.Name,
		URL:      src.URL,
		Kind:     src.Kind,
		MaxItems: 1,
	})
	if r.Context().Err() != nil {
		return
	}
	nowUTC := s.now().UTC()
	if fetchErr != nil {
		log.Printf("manual retry failed for source %q (%s): %v", src.Name, src.URL, fetchErr)
		if _, _, recErr := repo.RecordSourceFetchError(r.Context(), src.ID, nowUTC, fetchErr.Error()); recErr != nil {
			s.internalError(w, "record source retry error", recErr)
			return
		}
		http.Redirect(w, r, "/sources?status=source_retry_failed", http.StatusSeeOther)
		return
	}
	if err := repo.RecordSourceFetchSuccess(r.Context(), src.ID, nowUTC, "", ""); err != nil {
		s.internalError(w, "record source retry success", err)
		return
	}
	http.Redirect(w, r, "/sources?status=source_retry_ok", http.StatusSeeOther)
}

func (s *Server) handleDeleteSource(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.storeForRequest(r).DeleteSource(r.Context(), id); err != nil {
		s.internalError(w, "delete source", err)
		return
	}
	http.Redirect(w, r, "/sources", http.StatusSeeOther)
}

type interestRowView struct {
	store.Interest
	ParentPath     string
	AncestorPaused bool
	NeedsSource    bool
}

func (s *Server) handleInterestsPage(w http.ResponseWriter, r *http.Request) {
	repo := s.storeForRequest(r)
	interests, err := repo.ListInterestsFlat(r.Context(), false)
	if err != nil {
		s.internalError(w, "list interests", err)
		return
	}
	byID := make(map[int64]store.Interest, len(interests))
	for _, it := range interests {
		byID[it.ID] = it
	}
	rows := make([]interestRowView, 0, len(interests))
	for _, it := range interests {
		var parentPath string
		if it.ParentID != nil {
			if p, ok := byID[*it.ParentID]; ok {
				parentPath = p.Path
			}
		}
		ancestorPaused := false
		cur := it.ParentID
		visited := make(map[int64]struct{})
		for cur != nil {
			if _, seen := visited[*cur]; seen {
				break
			}
			visited[*cur] = struct{}{}
			p, ok := byID[*cur]
			if !ok {
				break
			}
			if !p.Enabled {
				ancestorPaused = true
				break
			}
			cur = p.ParentID
		}
		rows = append(rows, interestRowView{
			Interest:       it,
			ParentPath:     parentPath,
			AncestorPaused: ancestorPaused,
		})
	}
	cov := s.computeInterestSourceCoverage(r.Context(), repo, rows)
	for i := range rows {
		if cov.NeedsSourceByPath[rows[i].Path] {
			rows[i].NeedsSource = true
		}
	}
	uncoveredPreview := cov.UncoveredTopics
	uncoveredOverflow := 0
	if len(uncoveredPreview) > 4 {
		uncoveredOverflow = len(uncoveredPreview) - 4
		uncoveredPreview = uncoveredPreview[:4]
	}
	justAddedFromCatalog := r.URL.Query().Get("status") == "catalog_added" && parseNonNegInt(r.URL.Query().Get("added")) > 0
	showSourceCallout := len(cov.UncoveredTopics) > 0 || (justAddedFromCatalog && cov.UnaddedRecommendedCount > 0)

	base := s.buildBaseView(r, "Interests", "interests", "/interests", formatInterestsFlash(r.URL.Query()))
	base.LayoutClass = "wrap-wide"
	data := struct {
		baseView
		Interests               []interestRowView
		ShowSourceCallout       bool
		UnaddedRecommendedCount int
		UncoveredTopics         []string
		UncoveredPreview        []string
		UncoveredOverflow       int
	}{
		baseView:                base,
		Interests:               rows,
		ShowSourceCallout:       showSourceCallout,
		UnaddedRecommendedCount: cov.UnaddedRecommendedCount,
		UncoveredTopics:         cov.UncoveredTopics,
		UncoveredPreview:        uncoveredPreview,
		UncoveredOverflow:       uncoveredOverflow,
	}
	s.render(w, "interests.html", data)
}

func parseOptionalMaxStories(raw string) (int, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, true
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func (s *Server) handleAddInterest(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	var parentID *int64
	if rawParent := strings.TrimSpace(r.FormValue("parent_id")); rawParent != "" {
		pid, err := strconv.ParseInt(rawParent, 10, 64)
		if err != nil || pid <= 0 {
			http.Error(w, "invalid parent_id", http.StatusBadRequest)
			return
		}
		parentID = &pid
	}
	weight := 1.0
	if rawWeight := strings.TrimSpace(r.FormValue("weight")); rawWeight != "" {
		wVal, err := strconv.ParseFloat(rawWeight, 64)
		if err != nil || !(wVal > 0 && wVal <= 20) {
			http.Error(w, "weight must be a positive number up to 20", http.StatusBadRequest)
			return
		}
		weight = wVal
	}
	maxStories, ok := parseOptionalMaxStories(r.FormValue("max_stories"))
	if !ok {
		http.Error(w, "max_stories must be a non-negative integer (0 for default)", http.StatusBadRequest)
		return
	}
	keywords := splitCSV(r.FormValue("keywords"))
	exclude := splitCSV(r.FormValue("exclude"))
	if _, err := s.storeForRequest(r).AddInterest(r.Context(), parentID, r.FormValue("name"), keywords, exclude, weight, maxStories); err != nil {
		log.Printf("add interest failed: %v", err)
		http.Error(w, "unable to add interest (check name, parent, and uniqueness)", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/interests", http.StatusSeeOther)
}

func (s *Server) handleUpdateInterest(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		http.Error(w, "interest name is required", http.StatusBadRequest)
		return
	}
	rawWeight := strings.TrimSpace(r.FormValue("weight"))
	weight, err := strconv.ParseFloat(rawWeight, 64)
	if err != nil || !(weight > 0 && weight <= 20) {
		http.Error(w, "weight must be a positive number up to 20", http.StatusBadRequest)
		return
	}
	maxStories, ok := parseOptionalMaxStories(r.FormValue("max_stories"))
	if !ok {
		http.Error(w, "max_stories must be a non-negative integer (0 for default)", http.StatusBadRequest)
		return
	}
	keywords := splitCSV(r.FormValue("keywords"))
	exclude := splitCSV(r.FormValue("exclude"))
	if err := s.storeForRequest(r).UpdateInterest(r.Context(), id, name, keywords, exclude, weight, maxStories); err != nil {
		switch {
		case errors.Is(err, store.ErrInterestNotFound):
			http.NotFound(w, r)
		case errors.Is(err, store.ErrInterestConflict):
			http.Error(w, "an interest with that topic path already exists", http.StatusBadRequest)
		case errors.Is(err, store.ErrInvalidInterest):
			http.Error(w, "invalid interest fields", http.StatusBadRequest)
		default:
			s.internalError(w, "update interest", err)
		}
		return
	}
	http.Redirect(w, r, "/interests", http.StatusSeeOther)
}

func (s *Server) handleToggleInterest(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	enabled, ok := parseBoolFormValue(r.FormValue("enabled"))
	if !ok {
		http.Error(w, "enabled must be 0 or 1", http.StatusBadRequest)
		return
	}
	found, err := s.storeForRequest(r).SetInterestEnabled(r.Context(), id, enabled)
	if err != nil {
		s.internalError(w, "toggle interest", err)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "/interests", http.StatusSeeOther)
}

func (s *Server) handleDeleteInterest(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.storeForRequest(r).DeleteInterest(r.Context(), id); err != nil {
		s.internalError(w, "delete interest", err)
		return
	}
	http.Redirect(w, r, "/interests", http.StatusSeeOther)
}

func (s *Server) handleRunIngest(w http.ResponseWriter, r *http.Request) {
	pipe := s.pipelineForRequest(r)
	if pipe == nil {
		repo := s.storeForRequest(r)
		req, queued, err := repo.RequestRefresh(r.Context())
		if err != nil {
			s.internalError(w, "request refresh", err)
			return
		}
		status := "refresh_queued"
		if !queued {
			if req.State == store.RefreshStateRunning {
				status = "refresh_busy"
			} else {
				status = "refresh_already_queued"
			}
		} else if schedState, err := repo.GetSchedulerState(r.Context()); err != nil || formatScheduleStatus(schedState, s.now()) == "" {
			status = "refresh_queued_offline"
		}
		http.Redirect(w, r, "/?status="+status, http.StatusSeeOther)
		return
	}

	if s.bgWG != nil {
		s.bgWG.Add(1)
	}
	started := make(chan bool, 1)
	go func() {
		if s.bgWG != nil {
			defer s.bgWG.Done()
		}
		// Briefly invoke RunOnce; Pipeline enforces exclusive locking internally.
		stats, err := pipe.RunOnce(s.baseCtx)
		if errors.Is(err, pipeline.ErrAlreadyRunning) {
			started <- false
			return
		}
		select {
		case started <- true:
		default:
		}
		if err != nil {
			if s.baseCtx.Err() == nil {
				log.Printf("manual ingest failed: %v", err)
			}
			return
		}
		log.Printf("manual ingest complete: %d stories (%d summaries cached) from %d articles (%d paywalled skipped) in %s",
			stats.StoriesBuilt, stats.SummariesReused, stats.ArticlesIngest, stats.PaywalledSkip, stats.Duration.Round(10*time.Millisecond))
	}()

	// Wait briefly to see if Pipeline immediately rejected with ErrAlreadyRunning.
	status := "refresh_started"
	select {
	case ok := <-started:
		if !ok {
			status = "refresh_busy"
		}
	case <-time.After(25 * time.Millisecond):
	}
	http.Redirect(w, r, "/?status="+status, http.StatusSeeOther)
}

func (s *Server) handleSetTheme(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	theme, ok := parseThemePreference(r.FormValue("theme"))
	if !ok {
		http.Error(w, "theme must be light, dark, or system", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     themeCookieName,
		Value:    theme,
		Path:     "/",
		MaxAge:   themeCookieMaxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPSRequest(r),
	})
	target := safeRedirectTarget(r.FormValue("return_to"), "/")
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) handleSetHideRead(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	hide, ok := parseBoolFormValue(r.FormValue("hide_read"))
	if !ok {
		http.Error(w, "hide_read must be 0 or 1", http.StatusBadRequest)
		return
	}
	if repo := s.storeForRequest(r); repo != nil {
		if err := repo.SetHideRead(r.Context(), hide); err != nil {
			s.internalError(w, "set hide read preference", err)
			return
		}
	}
	target := safeRedirectTarget(r.FormValue("return_to"), "/")
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func parseThemePreference(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case themeLight:
		return themeLight, true
	case themeDark:
		return themeDark, true
	case themeSystem:
		return themeSystem, true
	default:
		return "", false
	}
}

func readThemePreference(r *http.Request) string {
	if r == nil {
		return themeSystem
	}
	c, err := r.Cookie(themeCookieName)
	if err != nil {
		return themeSystem
	}
	if theme, ok := parseThemePreference(c.Value); ok {
		return theme
	}
	return themeSystem
}

func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if idx := strings.IndexByte(proto, ','); idx >= 0 {
		proto = proto[:idx]
	}
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	s.renderStatus(w, http.StatusOK, name, data)
}

func (s *Server) renderStatus(w http.ResponseWriter, statusCode int, name string, data any) {
	s.renderFragment(w, statusCode, name, name, data)
}

func (s *Server) renderFragment(w http.ResponseWriter, statusCode int, pageName, blockName string, data any) {
	var buf bytes.Buffer
	if err := s.templates[pageName].ExecuteTemplate(&buf, blockName, data); err != nil {
		s.internalError(w, "render "+pageName+":"+blockName, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(statusCode)
	_, _ = buf.WriteTo(w)
}

func (s *Server) internalError(w http.ResponseWriter, op string, err error) {
	log.Printf("http error (%s): %v", op, err)
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func normalizeTopic(topic string) string {
	topic = strings.TrimSpace(topic)
	if topic == "" {
		return "General"
	}
	return topic
}

func normalizeEditionFilter(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "all":
		return "all"
	case "unread":
		return "unread"
	case "saved":
		return "saved"
	default:
		return ""
	}
}

func topicMatchesBranch(topic, branch string) bool {
	if branch == "" {
		return true
	}
	return topic == branch || strings.HasPrefix(topic, branch+" > ")
}

func buildTopicPills(stories []store.Story, basePath, selectedTopic, selectedFilter string) []topicPill {
	if len(stories) == 0 {
		return nil
	}
	counts := make(map[string]int)
	for _, st := range stories {
		topic := normalizeTopic(st.PrimaryTopic)
		parts := strings.Split(topic, " > ")
		prefix := ""
		for i, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if i == 0 || prefix == "" {
				prefix = part
			} else {
				prefix += " > " + part
			}
			counts[prefix]++
		}
	}

	paths := make([]string, 0, len(counts))
	for p := range counts {
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool {
		li := strings.ToLower(paths[i])
		lj := strings.ToLower(paths[j])
		if li != lj {
			return li < lj
		}
		return paths[i] < paths[j]
	})

	pills := make([]topicPill, 0, 1+len(paths))
	pills = append(pills, topicPill{
		Path:   "",
		Label:  "All",
		Count:  len(stories),
		Active: selectedTopic == "",
		URL:    buildEditionURL(basePath, "", selectedFilter),
	})
	for _, p := range paths {
		pills = append(pills, topicPill{
			Path:   p,
			Label:  p,
			Count:  counts[p],
			Active: selectedTopic == p,
			URL:    buildEditionURL(basePath, p, selectedFilter),
		})
	}
	return pills
}

func buildEditionURL(basePath, topic, filter string) string {
	return buildEditionURLWithStory(basePath, topic, filter, 0, false)
}

func buildEditionURLWithStory(basePath, topic, filter string, storyID int64, pane bool) string {
	q := url.Values{}
	if topic != "" {
		q.Set("topic", topic)
	}
	if filter != "" {
		q.Set("filter", filter)
	}
	if storyID > 0 {
		q.Set("story", strconv.FormatInt(storyID, 10))
	}
	if pane {
		q.Set("pane", "1")
	}
	if encoded := q.Encode(); encoded != "" {
		return basePath + "?" + encoded
	}
	return basePath
}

func buildSearchURL(query, topic string, savedOnly bool) string {
	q := url.Values{}
	if query != "" {
		q.Set("q", query)
	}
	if topic != "" {
		q.Set("topic", topic)
	}
	if savedOnly {
		q.Set("saved", "1")
	}
	if encoded := q.Encode(); encoded != "" {
		return "/search?" + encoded
	}
	return "/search"
}

func parseBoolFormValue(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true":
		return true, true
	case "0", "false":
		return false, true
	default:
		return false, false
	}
}

func storyAnchorReturnURL(baseURL string, anchorStoryID int64) string {
	if anchorStoryID <= 0 {
		return baseURL
	}
	return fmt.Sprintf("%s#story-%d", baseURL, anchorStoryID)
}

func isSafeRedirectFragment(frag string) bool {
	if frag == "" || len(frag) > 64 {
		return false
	}
	for i := 0; i < len(frag); i++ {
		c := frag[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func safeRedirectTarget(raw, fallback string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, "/\\") {
		return fallback
	}
	if strings.ContainsAny(raw, "\r\n\x00\\") {
		return fallback
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" {
		return fallback
	}
	target := u.RequestURI()
	if u.Fragment != "" && isSafeRedirectFragment(u.Fragment) {
		target += "#" + u.Fragment
	}
	return target
}

func appendQueryParams(target string, params map[string]string) string {
	u, err := url.Parse(target)
	if err != nil {
		return target
	}
	q := u.Query()
	for k, v := range params {
		if v == "" {
			q.Del(k)
		} else {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.RequestURI()
}

func splitSnippetParts(raw string) []snippetPart {
	if raw == "" {
		return nil
	}
	var parts []snippetPart
	rest := raw
	for len(rest) > 0 {
		start := strings.Index(rest, store.FTSSnippetStart)
		if start < 0 {
			parts = append(parts, snippetPart{Text: rest})
			break
		}
		if start > 0 {
			parts = append(parts, snippetPart{Text: rest[:start]})
		}
		rest = rest[start+len(store.FTSSnippetStart):]
		end := strings.Index(rest, store.FTSSnippetEnd)
		if end < 0 {
			if rest != "" {
				parts = append(parts, snippetPart{Text: rest, Match: true})
			}
			break
		}
		if end > 0 {
			parts = append(parts, snippetPart{Text: rest[:end], Match: true})
		}
		rest = rest[end+len(store.FTSSnippetEnd):]
	}
	return parts
}
