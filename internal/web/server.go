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
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/paywall"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

// Server serves the OpenLede daily briefing web UI and management endpoints.
type Server struct {
	SiteTitle            string
	Store                store.Repository
	Pipeline             *pipeline.Pipeline // optional; nil in read-only web container mode
	Fetcher              *ingest.Fetcher    // SSRF-safe fetcher used for feed auto-discovery
	ConfigBlockedDomains []string           // configured paywall domains merged with persisted blocklist at runtime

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
	pages := []string{"edition.html", "story.html", "search.html", "sources.html", "interests.html"}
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
	mux.HandleFunc("GET /{$}", s.handleLatestEdition)
	mux.HandleFunc("GET /editions/{date}", s.handleEditionByDate)
	mux.HandleFunc("GET /stories/{id}", s.handleStory)
	mux.HandleFunc("POST /stories/{id}/read", s.handleSetStoryRead)
	mux.HandleFunc("POST /stories/{id}/save", s.handleSetStorySaved)
	mux.HandleFunc("POST /stories/{id}/block-domain", s.handleBlockStoryDomain)
	mux.HandleFunc("GET /search", s.handleSearch)

	mux.HandleFunc("GET /sources", s.handleSourcesPage)
	mux.HandleFunc("POST /sources", s.handleAddSource)
	mux.HandleFunc("POST /sources/blocked-domains", s.handleAddBlockedDomain)
	mux.HandleFunc("POST /sources/blocked-domains/delete", s.handleDeleteBlockedDomain)
	mux.HandleFunc("POST /sources/import", s.handleImportOPML)
	mux.HandleFunc("GET /sources/export.opml", s.handleExportOPML)
	mux.HandleFunc("POST /sources/{id}/toggle", s.handleToggleSource)
	mux.HandleFunc("POST /sources/{id}/retry", s.handleRetrySource)
	mux.HandleFunc("POST /sources/{id}/delete", s.handleDeleteSource)

	mux.HandleFunc("GET /interests", s.handleInterestsPage)
	mux.HandleFunc("POST /interests", s.handleAddInterest)
	mux.HandleFunc("POST /interests/{id}", s.handleUpdateInterest)
	mux.HandleFunc("POST /interests/{id}/toggle", s.handleToggleInterest)
	mux.HandleFunc("POST /interests/{id}/delete", s.handleDeleteInterest)

	mux.HandleFunc("POST /ingest", s.handleRunIngest)
	mux.HandleFunc("POST /preferences/theme", s.handleSetTheme)

	// Protect all state-changing endpoints against cross-origin CSRF via Fetch Metadata / Origin checks.
	csrf := http.NewCrossOriginProtection()
	return withSecurityHeaders(csrf.Handler(mux))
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

type baseView struct {
	SiteTitle      string
	PageTitle      string
	ActiveNav      string
	Theme          string
	ReturnTo       string
	CanIngest      bool
	Flash          string
	ScheduleStatus string
	RefreshStatus  string
	LastRunShort   string
	LastRunDetail  string
	NextRunFooter  string
}

const (
	scheduleInProgressGrace = 15 * time.Minute
	healthDBTimeout         = 250 * time.Millisecond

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
	bv, _ := s.buildBaseViewWithLoc(r, pageTitle, activeNav, returnTo, flash)
	return bv
}

func (s *Server) buildBaseViewWithLoc(r *http.Request, pageTitle, activeNav, returnTo, flash string) (baseView, *time.Location) {
	ctx := r.Context()
	now := s.now()
	runtimeStatus, _ := s.Store.GetRuntimeStatus(ctx)
	schedState := runtimeStatus.Scheduler
	refreshReq := runtimeStatus.Refresh
	lastRun := runtimeStatus.LastRun

	displayLoc := now.Location()
	if schedState != nil && !schedState.NextRunAt.IsZero() {
		displayLoc = schedState.NextRunAt.Location()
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

	return baseView{
		SiteTitle:      s.SiteTitle,
		PageTitle:      pageTitle,
		ActiveNav:      activeNav,
		Theme:          readThemePreference(r),
		ReturnTo:       safeRedirectTarget(returnTo, "/"),
		CanIngest:      s.Pipeline != nil || s.Store != nil,
		Flash:          flash,
		ScheduleStatus: schedStatus,
		RefreshStatus:  refreshStatus,
		LastRunShort:   lastRunShort,
		LastRunDetail:  lastRunDetail,
		NextRunFooter:  nextRunFooter,
	}, displayLoc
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

type topicGroup struct {
	Topic   string
	Stories []store.Story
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
	OK                 bool      `json:"ok"`
	CompletedAt        time.Time `json:"completed_at"`
	EditionDate        string    `json:"edition_date"`
	StoriesBuilt       int       `json:"stories_built"`
	ArticlesIngest     int       `json:"articles_ingested"`
	SourcesOK          int       `json:"sources_ok"`
	SourcesNotModified int       `json:"sources_not_modified,omitempty"`
	SourcesBackedOff   int       `json:"sources_backed_off,omitempty"`
	SourcesFailed      int       `json:"sources_failed"`
	PaywalledSkip      int       `json:"paywalled_skipped"`
	FetchErrorSkip     int       `json:"fetch_error_skipped"`
	SummariesReused    int       `json:"summaries_reused"`
	DurationMs         int64     `json:"duration_ms"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	payload := map[string]any{"status": "ok"}
	healthCtx, cancel := context.WithTimeout(r.Context(), healthDBTimeout)
	defer cancel()
	if rt, err := s.Store.GetRuntimeStatus(healthCtx); err == nil {
		if rt.Scheduler != nil && !rt.Scheduler.NextRunAt.IsZero() {
			payload["next_run_at"] = rt.Scheduler.NextRunAt.Format(time.RFC3339)
			payload["schedule_mode"] = rt.Scheduler.Mode
			payload["schedule_spec"] = rt.Scheduler.Spec
		}
		if rt.Refresh != nil && rt.Refresh.IsFresh(s.now()) {
			payload["refresh_state"] = rt.Refresh.State
		}
		if rt.LastRun != nil {
			payload["last_run"] = healthLastRun{
				OK:                 rt.LastRun.Error == "",
				CompletedAt:        rt.LastRun.CompletedAt,
				EditionDate:        rt.LastRun.EditionDate,
				StoriesBuilt:       rt.LastRun.StoriesBuilt,
				ArticlesIngest:     rt.LastRun.ArticlesIngest,
				SourcesOK:          rt.LastRun.SourcesOK,
				SourcesNotModified: rt.LastRun.SourcesNotModified,
				SourcesBackedOff:   rt.LastRun.SourcesBackedOff,
				SourcesFailed:      rt.LastRun.SourcesFailed,
				PaywalledSkip:      rt.LastRun.PaywalledSkip,
				FetchErrorSkip:     rt.LastRun.FetchErrorSkip,
				SummariesReused:    rt.LastRun.SummariesReused,
				DurationMs:         rt.LastRun.DurationMs,
			}
		}
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) handleLatestEdition(w http.ResponseWriter, r *http.Request) {
	ed, err := s.Store.GetLatestEdition(r.Context())
	if err != nil {
		s.internalError(w, "get latest edition", err)
		return
	}
	s.renderEdition(w, r, ed, "/")
}

func (s *Server) handleEditionByDate(w http.ResponseWriter, r *http.Request) {
	date := r.PathValue("date")
	ed, err := s.Store.GetEdition(r.Context(), date)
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
	editions, _ := s.Store.ListEditions(r.Context(), 14)

	selectedTopic := strings.TrimSpace(r.URL.Query().Get("topic"))
	selectedFilter := normalizeEditionFilter(r.URL.Query().Get("filter"))

	var (
		groups          []topicGroup
		topicPills      []topicPill
		dateLinks       []editionDateLink
		topicMatchCount int
		unreadCount     int
		savedCount      int
	)

	for _, item := range editions {
		dateLinks = append(dateLinks, editionDateLink{
			Date:   item.Date,
			Active: ed != nil && item.Date == ed.Date,
			URL:    buildEditionURL("/editions/"+item.Date, selectedTopic, selectedFilter),
		})
	}

	if ed != nil {
		topicPills = buildTopicPills(ed.Stories, basePath, selectedTopic, selectedFilter)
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
				continue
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
			groups[idx].Stories = append(groups[idx].Stories, st)
		}
	}

	title := "Today's Edition"
	if ed != nil {
		title = "Edition " + ed.Date
	}

	currentURL := buildEditionURL(basePath, selectedTopic, selectedFilter)
	data := struct {
		baseView
		Edition         *store.Edition
		EditionDates    []editionDateLink
		Groups          []topicGroup
		TopicPills      []topicPill
		SelectedTopic   string
		SelectedFilter  string
		TopicMatchCount int
		UnreadCount     int
		SavedCount      int
		AllFilterURL    string
		UnreadFilterURL string
		SavedFilterURL  string
		ClearFilterURL  string
		CurrentURL      string
	}{
		baseView:        s.buildBaseView(r, title, "edition", currentURL, statusMessages[r.URL.Query().Get("status")]),
		Edition:         ed,
		EditionDates:    dateLinks,
		Groups:          groups,
		TopicPills:      topicPills,
		SelectedTopic:   selectedTopic,
		SelectedFilter:  selectedFilter,
		TopicMatchCount: topicMatchCount,
		UnreadCount:     unreadCount,
		SavedCount:      savedCount,
		AllFilterURL:    buildEditionURL(basePath, selectedTopic, ""),
		UnreadFilterURL: buildEditionURL(basePath, selectedTopic, "unread"),
		SavedFilterURL:  buildEditionURL(basePath, selectedTopic, "saved"),
		ClearFilterURL:  basePath,
		CurrentURL:      currentURL,
	}
	s.render(w, "edition.html", data)
}

type storyArticleView struct {
	store.Article
	OutboundURL   string
	Domain        string
	IsPaywalled   bool
	DomainBlocked bool
}

func (s *Server) handleStory(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	st, err := s.Store.GetStory(r.Context(), id)
	if err != nil {
		s.internalError(w, "get story", err)
		return
	}
	if st == nil {
		http.NotFound(w, r)
		return
	}

	detector, customBlocked, configBlocked, err := s.effectivePaywallState(r.Context())
	if err != nil {
		s.internalError(w, "load blocked domains", err)
		return
	}
	knownBlocked := makeBlockedDomainSet(customBlocked, configBlocked)

	var paras []string
	for _, p := range strings.Split(st.DetailedSummary, "\n\n") {
		p = strings.TrimSpace(p)
		if p != "" {
			paras = append(paras, p)
		}
	}
	if len(paras) == 0 {
		paras = []string{st.BriefSummary}
	}

	articles := make([]storyArticleView, 0, len(st.Articles))
	for _, art := range st.Articles {
		outURL := sanitizeArticleOutboundURL(art)
		domain := extractArticleDomain(art, outURL)
		domainBlocked := (outURL != "" && detector.IsBlockedURL(outURL)) ||
			(art.CanonicalURL != "" && detector.IsBlockedURL(art.CanonicalURL))
		articles = append(articles, storyArticleView{
			Article:       art,
			OutboundURL:   outURL,
			Domain:        domain,
			IsPaywalled:   art.PaywallStatus == paywall.StatusPaywalled,
			DomainBlocked: domainBlocked,
		})
	}

	storyURL := fmt.Sprintf("/stories/%d", st.ID)
	flash := formatDomainBlockFlash(r.URL.Query(), knownBlocked)
	data := struct {
		baseView
		Story      *store.Story
		Articles   []storyArticleView
		Paragraphs []string
		CurrentURL string
		TopicURL   string
	}{
		baseView:   s.buildBaseView(r, st.Title, "edition", storyURL, flash),
		Story:      st,
		Articles:   articles,
		Paragraphs: paras,
		CurrentURL: storyURL,
		TopicURL:   buildEditionURL("/editions/"+st.EditionDate, normalizeTopic(st.PrimaryTopic), ""),
	}
	s.render(w, "story.html", data)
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
	st, err := s.Store.GetStory(r.Context(), id)
	if err != nil {
		s.internalError(w, "get story for block domain", err)
		return
	}
	if st == nil {
		http.NotFound(w, r)
		return
	}

	domain, added, marked, err := s.Store.BlockDomainAndMarkArticlesPaywalled(r.Context(), r.FormValue("domain"))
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
	found, err := s.Store.SetStoryRead(r.Context(), id, read)
	if err != nil {
		s.internalError(w, "set story read", err)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	target := safeRedirectTarget(r.FormValue("return_to"), fmt.Sprintf("/stories/%d", id))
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
	found, err := s.Store.SetStorySaved(r.Context(), id, saved)
	if err != nil {
		s.internalError(w, "set story saved", err)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	target := safeRedirectTarget(r.FormValue("return_to"), fmt.Sprintf("/stories/%d", id))
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	topic := strings.TrimSpace(r.URL.Query().Get("topic"))
	savedOnly := r.URL.Query().Get("saved") == "1" || strings.EqualFold(r.URL.Query().Get("saved"), "true")
	hasCriteria := query != "" || topic != "" || savedOnly

	interests, _ := s.Store.ListInterestsFlat(r.Context(), false)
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
		rawResults, err := s.Store.SearchStories(r.Context(), store.SearchOptions{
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
		baseView:     s.buildBaseView(r, pageTitle, "search", currentURL, ""),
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

func (s *Server) effectivePaywallState(ctx context.Context) (*paywall.Detector, []store.BlockedDomain, []string, error) {
	customBlocked, err := s.Store.ListBlockedDomains(ctx)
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
	sources, err := s.Store.ListSources(r.Context(), false)
	if err != nil {
		s.internalError(w, "list sources", err)
		return
	}
	_, customBlocked, configBlocked, err := s.effectivePaywallState(r.Context())
	if err != nil {
		s.internalError(w, "list blocked domains", err)
		return
	}
	knownBlocked := makeBlockedDomainSet(customBlocked, configBlocked)
	configSet := make(map[string]struct{}, len(configBlocked))
	for _, d := range configBlocked {
		configSet[d] = struct{}{}
	}

	base, displayLoc := s.buildBaseViewWithLoc(r, "Sources", "sources", "/sources", formatSourcesFlash(r.URL.Query(), knownBlocked))
	now := s.now()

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
	domain, added, marked, err := s.Store.BlockDomainAndMarkArticlesPaywalled(r.Context(), r.FormValue("domain"))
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
	removed, err := s.Store.RemoveBlockedDomain(r.Context(), r.FormValue("domain"))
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
	if _, err := s.Store.AddSource(r.Context(), src); err != nil {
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

	res, err := s.Store.ImportSources(r.Context(), toImport)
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
	sources, err := s.Store.ListSources(r.Context(), false)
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
	if err := s.Store.SetSourceEnabled(r.Context(), id, enabled); err != nil {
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
	src, err := s.Store.GetSource(r.Context(), id)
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
		if _, _, recErr := s.Store.RecordSourceFetchError(r.Context(), src.ID, nowUTC, fetchErr.Error()); recErr != nil {
			s.internalError(w, "record source retry error", recErr)
			return
		}
		http.Redirect(w, r, "/sources?status=source_retry_failed", http.StatusSeeOther)
		return
	}
	if err := s.Store.RecordSourceFetchSuccess(r.Context(), src.ID, nowUTC, "", ""); err != nil {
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
	if err := s.Store.DeleteSource(r.Context(), id); err != nil {
		s.internalError(w, "delete source", err)
		return
	}
	http.Redirect(w, r, "/sources", http.StatusSeeOther)
}

type interestRowView struct {
	store.Interest
	ParentPath     string
	AncestorPaused bool
}

func (s *Server) handleInterestsPage(w http.ResponseWriter, r *http.Request) {
	interests, err := s.Store.ListInterestsFlat(r.Context(), false)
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
	data := struct {
		baseView
		Interests []interestRowView
	}{
		baseView:  s.buildBaseView(r, "Interests", "interests", "/interests", ""),
		Interests: rows,
	}
	s.render(w, "interests.html", data)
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
	keywords := splitCSV(r.FormValue("keywords"))
	exclude := splitCSV(r.FormValue("exclude"))
	if _, err := s.Store.AddInterest(r.Context(), parentID, r.FormValue("name"), keywords, exclude, weight); err != nil {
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
	keywords := splitCSV(r.FormValue("keywords"))
	exclude := splitCSV(r.FormValue("exclude"))
	if err := s.Store.UpdateInterest(r.Context(), id, name, keywords, exclude, weight); err != nil {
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
	found, err := s.Store.SetInterestEnabled(r.Context(), id, enabled)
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
	if err := s.Store.DeleteInterest(r.Context(), id); err != nil {
		s.internalError(w, "delete interest", err)
		return
	}
	http.Redirect(w, r, "/interests", http.StatusSeeOther)
}

func (s *Server) handleRunIngest(w http.ResponseWriter, r *http.Request) {
	if s.Pipeline == nil {
		req, queued, err := s.Store.RequestRefresh(r.Context())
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
		} else if schedState, err := s.Store.GetSchedulerState(r.Context()); err != nil || formatScheduleStatus(schedState, s.now()) == "" {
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
		stats, err := s.Pipeline.RunOnce(s.baseCtx)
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
	var buf bytes.Buffer
	if err := s.templates[name].ExecuteTemplate(&buf, name, data); err != nil {
		s.internalError(w, "render "+name, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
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
	q := url.Values{}
	if topic != "" {
		q.Set("topic", topic)
	}
	if filter != "" {
		q.Set("filter", filter)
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
	return u.RequestURI()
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
