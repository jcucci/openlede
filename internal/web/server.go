package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/store"
)

//go:embed templates/*.html static/*
var assets embed.FS

// Server serves the OpenLede daily briefing web UI and management endpoints.
type Server struct {
	SiteTitle string
	Store     *store.Store
	Pipeline  *pipeline.Pipeline // optional; nil in read-only web container mode

	baseCtx   context.Context
	bgWG      *sync.WaitGroup
	templates map[string]*template.Template
	nowFunc   func() time.Time
}

// NewServer builds the HTTP server handler. Pass lifecycleCtx and bgWG so manual
// refreshes respect graceful shutdown before SQLite closes.
func NewServer(siteTitle string, st *store.Store, pipe *pipeline.Pipeline, lifecycleCtx context.Context, bgWG *sync.WaitGroup) (*Server, error) {
	if siteTitle == "" {
		siteTitle = "OpenLede Daily"
	}
	if lifecycleCtx == nil {
		lifecycleCtx = context.Background()
	}
	funcs := template.FuncMap{
		"join": strings.Join,
		"outboundURL": func(a store.Article) string {
			if u := ingest.SanitizeOutboundURL(a.OriginalURL); u != "" {
				return u
			}
			return ingest.SanitizeOutboundURL(a.CanonicalURL)
		},
	}
	pages := []string{"edition.html", "story.html", "sources.html", "interests.html"}
	tmpls := make(map[string]*template.Template, len(pages))
	for _, p := range pages {
		t, err := template.New(p).Funcs(funcs).ParseFS(assets, "templates/layout.html", "templates/"+p)
		if err != nil {
			return nil, fmt.Errorf("parse template %s: %w", p, err)
		}
		tmpls[p] = t
	}
	return &Server{
		SiteTitle: siteTitle,
		Store:     st,
		Pipeline:  pipe,
		baseCtx:   lifecycleCtx,
		bgWG:      bgWG,
		templates: tmpls,
		nowFunc:   time.Now,
	}, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	staticFS, _ := fs.Sub(assets, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))

	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /{$}", s.handleLatestEdition)
	mux.HandleFunc("GET /editions/{date}", s.handleEditionByDate)
	mux.HandleFunc("GET /stories/{id}", s.handleStory)

	mux.HandleFunc("GET /sources", s.handleSourcesPage)
	mux.HandleFunc("POST /sources", s.handleAddSource)
	mux.HandleFunc("POST /sources/{id}/toggle", s.handleToggleSource)
	mux.HandleFunc("POST /sources/{id}/delete", s.handleDeleteSource)

	mux.HandleFunc("GET /interests", s.handleInterestsPage)
	mux.HandleFunc("POST /interests", s.handleAddInterest)
	mux.HandleFunc("POST /interests/{id}/delete", s.handleDeleteInterest)

	mux.HandleFunc("POST /ingest", s.handleRunIngest)

	// Protect all state-changing endpoints against cross-origin CSRF via Fetch Metadata / Origin checks.
	csrf := http.NewCrossOriginProtection()
	return withSecurityHeaders(csrf.Handler(mux))
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'none'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

var statusMessages = map[string]string{
	"refresh_started": "Edition refresh started in background. Reload in a few seconds.",
	"refresh_busy":    "An edition refresh is already in progress.",
}

type baseView struct {
	SiteTitle      string
	PageTitle      string
	ActiveNav      string
	CanIngest      bool
	Flash          string
	ScheduleStatus string
}

const (
	scheduleInProgressGrace = 15 * time.Minute
	healthDBTimeout         = 250 * time.Millisecond
)

func (s *Server) now() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

func (s *Server) buildBaseView(ctx context.Context, pageTitle, activeNav, flash string) baseView {
	var schedStatus string
	if state, err := s.Store.GetSchedulerState(ctx); err == nil {
		schedStatus = formatScheduleStatus(state, s.now())
	}
	return baseView{
		SiteTitle:      s.SiteTitle,
		PageTitle:      pageTitle,
		ActiveNav:      activeNav,
		CanIngest:      s.Pipeline != nil,
		Flash:          flash,
		ScheduleStatus: schedStatus,
	}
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

type topicGroup struct {
	Topic   string
	Stories []store.Story
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	payload := map[string]any{"status": "ok"}
	healthCtx, cancel := context.WithTimeout(r.Context(), healthDBTimeout)
	defer cancel()
	if state, err := s.Store.GetSchedulerState(healthCtx); err == nil && state != nil && !state.NextRunAt.IsZero() {
		payload["next_run_at"] = state.NextRunAt.Format(time.RFC3339)
		payload["schedule_mode"] = state.Mode
		payload["schedule_spec"] = state.Spec
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) handleLatestEdition(w http.ResponseWriter, r *http.Request) {
	ed, err := s.Store.GetLatestEdition(r.Context())
	if err != nil {
		s.internalError(w, "get latest edition", err)
		return
	}
	s.renderEdition(w, r, ed)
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
	s.renderEdition(w, r, ed)
}

func (s *Server) renderEdition(w http.ResponseWriter, r *http.Request, ed *store.Edition) {
	editions, _ := s.Store.ListEditions(r.Context(), 14)

	var groups []topicGroup
	if ed != nil {
		idxByTopic := make(map[string]int)
		for _, st := range ed.Stories {
			topic := st.PrimaryTopic
			if topic == "" {
				topic = "General"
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

	data := struct {
		baseView
		Edition  *store.Edition
		Editions []store.Edition
		Groups   []topicGroup
	}{
		baseView: s.buildBaseView(r.Context(), title, "edition", statusMessages[r.URL.Query().Get("status")]),
		Edition:  ed,
		Editions: editions,
		Groups:   groups,
	}
	s.render(w, "edition.html", data)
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

	data := struct {
		baseView
		Story      *store.Story
		Paragraphs []string
	}{
		baseView:   s.buildBaseView(r.Context(), st.Title, "edition", ""),
		Story:      st,
		Paragraphs: paras,
	}
	s.render(w, "story.html", data)
}

func (s *Server) handleSourcesPage(w http.ResponseWriter, r *http.Request) {
	sources, err := s.Store.ListSources(r.Context(), false)
	if err != nil {
		s.internalError(w, "list sources", err)
		return
	}
	data := struct {
		baseView
		Sources []store.Source
	}{
		baseView: s.buildBaseView(r.Context(), "Sources", "sources", ""),
		Sources:  sources,
	}
	s.render(w, "sources.html", data)
}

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
	src := store.Source{
		Name:          r.FormValue("name"),
		URL:           rawURL,
		License:       r.FormValue("license"),
		AllowFullCopy: r.FormValue("allow_full_copy") == "1",
		Enabled:       true,
	}
	if _, err := s.Store.AddSource(r.Context(), src); err != nil {
		log.Printf("add source failed: %v", err)
		http.Error(w, "unable to add source (check that URL is valid and not a duplicate)", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/sources", http.StatusSeeOther)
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

func (s *Server) handleInterestsPage(w http.ResponseWriter, r *http.Request) {
	interests, err := s.Store.ListInterestsFlat(r.Context(), false)
	if err != nil {
		s.internalError(w, "list interests", err)
		return
	}
	data := struct {
		baseView
		Interests []store.Interest
	}{
		baseView:  s.buildBaseView(r.Context(), "Interests", "interests", ""),
		Interests: interests,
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
		if err != nil || wVal <= 0 || wVal > 20 {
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
		http.Error(w, "ingestion is disabled in serve-only mode", http.StatusServiceUnavailable)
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
