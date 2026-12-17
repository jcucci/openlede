package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jcucci/openlede/internal/catalog"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/store"
)

const (
	sourcesPageScriptPath          = "/static/sources.js"
	maxPreselectedOnboardingSource = 6
)

type curatedSourceView struct {
	ID               string
	Name             string
	URL              string
	Kind             string
	KindLabel        string
	Category         string
	Region           string
	License          string
	AllowFullCopy    bool
	IsOpenLicense    bool
	LicenseBadgeText string
	Description      string
	Topics           []string
	MatchedTopics    []string
	AlreadyAdded     bool
	Recommended      bool
	Preselected      bool
	SearchText       string
}

type curatedSourceFilter struct {
	Query    string
	Category string
	Region   string
	License  string // "", "open", "free"
}

func (f curatedSourceFilter) Active() bool {
	return f.Query != "" || f.Category != "" || f.Region != "" || f.License != ""
}

type onboardingSourcesPageData struct {
	baseView
	InterestsAdded      int
	InterestsSkipped    int
	ConfiguredInterests []string
	RecommendedSources  []curatedSourceView
	OtherSources        []curatedSourceView
	TotalCuratedCount   int
	Categories          []string
	Regions             []string
	ErrorMessage        string
}

func (s *Server) sourceCatalog() *catalog.SourceCatalog {
	if s != nil && s.SourceCatalog != nil {
		return s.SourceCatalog
	}
	return catalog.DefaultSources()
}

func existingNormalizedSourceURLs(sources []store.Source) map[string]struct{} {
	set := make(map[string]struct{}, len(sources))
	for _, src := range sources {
		if norm := ingest.CanonicalizeURL(src.URL); norm != "" {
			set[norm] = struct{}{}
		}
	}
	return set
}

func formatSourceLicenseBadge(entry catalog.SourceEntry) string {
	if entry.AllowFullCopy {
		if strings.EqualFold(entry.License, "PUBLIC-DOMAIN") {
			return "Public Domain · Open Copy"
		}
		return entry.License + " · Open Copy"
	}
	if entry.IsOpenLicense() {
		return entry.License
	}
	return "Free to read"
}

func buildCuratedSourceView(entry catalog.SourceEntry, existingNorm map[string]struct{}, matchedTopics []string, recommended, preselected bool) curatedSourceView {
	_, alreadyAdded := existingNorm[entry.NormalizedURL]
	if alreadyAdded {
		preselected = false
	}
	licenseBadge := formatSourceLicenseBadge(entry)
	searchParts := []string{
		entry.Name,
		entry.Category,
		entry.Region,
		entry.License,
		licenseBadge,
		entry.Description,
		strings.Join(entry.TopicPaths, " "),
		strings.Join(entry.Topics, " "),
	}
	return curatedSourceView{
		ID:               entry.ID,
		Name:             entry.Name,
		URL:              entry.URL,
		Kind:             entry.Kind,
		KindLabel:        ingest.SourceKindLabel(entry.Kind),
		Category:         entry.Category,
		Region:           entry.Region,
		License:          entry.License,
		AllowFullCopy:    entry.AllowFullCopy,
		IsOpenLicense:    entry.IsOpenLicense(),
		LicenseBadgeText: licenseBadge,
		Description:      entry.Description,
		Topics:           entry.TopicPaths,
		MatchedTopics:    matchedTopics,
		AlreadyAdded:     alreadyAdded,
		Recommended:      recommended,
		Preselected:      preselected,
		SearchText:       strings.ToLower(strings.Join(searchParts, " ")),
	}
}

func parseCuratedSourceFilter(q url.Values) curatedSourceFilter {
	lic := strings.ToLower(strings.TrimSpace(q.Get("license")))
	if lic != "open" && lic != "free" {
		lic = ""
	}
	return curatedSourceFilter{
		Query:    strings.TrimSpace(q.Get("q")),
		Category: strings.TrimSpace(q.Get("category")),
		Region:   strings.TrimSpace(q.Get("region")),
		License:  lic,
	}
}

func matchesCuratedSourceFilter(view curatedSourceView, f curatedSourceFilter) bool {
	if f.Category != "" && !strings.EqualFold(view.Category, f.Category) {
		return false
	}
	if f.Region != "" && !strings.EqualFold(view.Region, f.Region) {
		return false
	}
	switch f.License {
	case "open":
		if !view.IsOpenLicense {
			return false
		}
	case "free":
		if view.IsOpenLicense {
			return false
		}
	}
	if f.Query != "" {
		q := strings.ToLower(f.Query)
		if !strings.Contains(view.SearchText, q) {
			return false
		}
	}
	return true
}

func buildCuratedSourcesURL(f curatedSourceFilter) string {
	params := url.Values{}
	if f.Query != "" {
		params.Set("q", f.Query)
	}
	if f.Category != "" {
		params.Set("category", f.Category)
	}
	if f.Region != "" {
		params.Set("region", f.Region)
	}
	if f.License != "" {
		params.Set("license", f.License)
	}
	if encoded := params.Encode(); encoded != "" {
		return "/sources?" + encoded
	}
	return "/sources"
}

func (s *Server) addCatalogSources(ctx context.Context, repo store.Repository, rawIDs []string) (added, skipped int, err error) {
	cat := s.sourceCatalog()
	ids := cleanSelectedPaths(rawIDs)
	if len(ids) == 0 {
		return 0, 0, nil
	}

	entries := make([]catalog.SourceEntry, 0, len(ids))
	for _, id := range ids {
		entry, ok := cat.ByID(id)
		if !ok {
			return 0, 0, fmt.Errorf("%w: %q", catalog.ErrUnknownSourceID, id)
		}
		entries = append(entries, entry)
	}

	existing, err := repo.ListSources(ctx, false)
	if err != nil {
		return 0, 0, err
	}
	existingNorm := existingNormalizedSourceURLs(existing)

	for _, entry := range entries {
		if _, exists := existingNorm[entry.NormalizedURL]; exists {
			skipped++
			continue
		}
		_, addErr := repo.AddSource(ctx, store.Source{
			Name:          entry.Name,
			URL:           entry.URL,
			Kind:          entry.Kind,
			License:       entry.License,
			AllowFullCopy: entry.AllowFullCopy,
			Enabled:       true,
		})
		if addErr != nil {
			// Handle concurrent duplicate creation idempotently via Repository.
			refreshed, listErr := repo.ListSources(ctx, false)
			if listErr == nil {
				existingNorm = existingNormalizedSourceURLs(refreshed)
				if _, nowExists := existingNorm[entry.NormalizedURL]; nowExists {
					skipped++
					continue
				}
			}
			return added, skipped, addErr
		}
		existingNorm[entry.NormalizedURL] = struct{}{}
		added++
	}

	return added, skipped, nil
}

func (s *Server) handleAddCatalogSource(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}

	selectedIDs := cleanSelectedPaths(r.PostForm["source_id"])
	if len(selectedIDs) == 0 {
		http.Error(w, "missing curated source selection", http.StatusBadRequest)
		return
	}

	added, skipped, err := s.addCatalogSources(r.Context(), s.storeForRequest(r), selectedIDs)
	if err != nil {
		if errors.Is(err, catalog.ErrUnknownSourceID) {
			http.Error(w, "unknown curated source selected", http.StatusBadRequest)
			return
		}
		s.internalError(w, "add curated source", err)
		return
	}

	target := safeRedirectTarget(r.PostFormValue("return_to"), "/sources")
	target = appendQueryParams(target, map[string]string{
		"status":  "catalog_source_added",
		"added":   strconv.Itoa(added),
		"skipped": strconv.Itoa(skipped),
	})
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) handleOnboardingSourcesPage(w http.ResponseWriter, r *http.Request) {
	interestsAdded := parseNonNegInt(r.URL.Query().Get("interests_added"))
	interestsSkipped := parseNonNegInt(r.URL.Query().Get("interests_skipped"))
	s.renderOnboardingSources(w, r, http.StatusOK, interestsAdded, interestsSkipped, "")
}

func (s *Server) handleOnboardingSourcesSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}

	interestsAdded := parseNonNegInt(r.PostFormValue("interests_added"))
	interestsSkipped := parseNonNegInt(r.PostFormValue("interests_skipped"))
	selectedIDs := cleanSelectedPaths(r.PostForm["source_id"])

	repo := s.storeForRequest(r)
	sourcesAdded, sourcesSkipped, err := s.addCatalogSources(r.Context(), repo, selectedIDs)
	if err != nil {
		if errors.Is(err, catalog.ErrUnknownSourceID) {
			http.Error(w, "unknown curated source selected", http.StatusBadRequest)
			return
		}
		s.internalError(w, "save onboarding sources", err)
		return
	}

	if repo != nil {
		_ = repo.SetOnboardingSkipped(r.Context(), false)
	}
	if isUnscopedOrDefaultUser(r) {
		setOnboardingSkippedCookie(w, r, false)
	}
	params := map[string]string{
		"status":          "onboarding_complete",
		"added":           strconv.Itoa(interestsAdded),
		"skipped":         strconv.Itoa(interestsSkipped),
		"sources_added":   strconv.Itoa(sourcesAdded),
		"sources_skipped": strconv.Itoa(sourcesSkipped),
	}
	http.Redirect(w, r, appendQueryParams("/", params), http.StatusSeeOther)
}

func (s *Server) renderOnboardingSources(w http.ResponseWriter, r *http.Request, statusCode, interestsAdded, interestsSkipped int, errMsg string) {
	ctx := r.Context()
	repo := s.storeForRequest(r)
	interests, err := repo.ListInterestsFlat(ctx, false)
	if err != nil {
		s.internalError(w, "list interests for onboarding step 2", err)
		return
	}
	existingSources, err := repo.ListSources(ctx, false)
	if err != nil {
		s.internalError(w, "list sources for onboarding step 2", err)
		return
	}

	existingNorm := existingNormalizedSourceURLs(existingSources)
	interestPaths := make([]string, 0, len(interests))
	for _, it := range interests {
		if it.Enabled {
			interestPaths = append(interestPaths, it.Path)
		}
	}

	srcCat := s.sourceCatalog()
	recs := srcCat.Recommend(interestPaths, s.interestCatalog())

	recIDs := make(map[string]struct{}, len(recs))
	recommendedViews := make([]curatedSourceView, 0, len(recs))
	preselectedCount := 0
	for _, rec := range recs {
		recIDs[rec.Source.ID] = struct{}{}
		_, alreadyAdded := existingNorm[rec.Source.NormalizedURL]
		preselect := false
		if !alreadyAdded && preselectedCount < maxPreselectedOnboardingSource {
			preselect = true
			preselectedCount++
		}
		recommendedViews = append(recommendedViews, buildCuratedSourceView(rec.Source, existingNorm, rec.MatchedTopics, true, preselect))
	}

	allEntries := srcCat.All()
	otherViews := make([]curatedSourceView, 0, len(allEntries))
	for _, entry := range allEntries {
		if _, isRec := recIDs[entry.ID]; isRec {
			continue
		}
		otherViews = append(otherViews, buildCuratedSourceView(entry, existingNorm, nil, false, false))
	}

	var flash string
	switch {
	case interestsAdded > 0 && interestsSkipped > 0:
		flash = fmt.Sprintf("Step 1 saved: %s added (%s already configured). Now pick paywall-free sources below.",
			pluralizeCount(interestsAdded, "interest", "interests"), pluralizeCount(interestsSkipped, "topic", "topics"))
	case interestsAdded > 0:
		flash = fmt.Sprintf("Step 1 saved: %s added. Now pick paywall-free sources matched to your topics.",
			pluralizeCount(interestsAdded, "interest", "interests"))
	case interestsSkipped > 0:
		flash = "Your selected interests were already configured. Now pick paywall-free sources below."
	}

	base := s.buildBaseView(r, "Welcome — Choose News Sources", "", "/onboarding/sources", flash)
	base.LayoutClass = "wrap-wide"
	base.PageScript = sourcesPageScriptPath

	data := onboardingSourcesPageData{
		baseView:            base,
		InterestsAdded:      interestsAdded,
		InterestsSkipped:    interestsSkipped,
		ConfiguredInterests: interestPaths,
		RecommendedSources:  recommendedViews,
		OtherSources:        otherViews,
		TotalCuratedCount:   len(allEntries),
		Categories:          srcCat.Categories(),
		Regions:             srcCat.Regions(),
		ErrorMessage:        errMsg,
	}
	s.renderStatus(w, statusCode, "onboarding_sources.html", data)
}

type interestSourceCoverage struct {
	NeedsSourceByPath       map[string]bool
	UncoveredTopics         []string
	UnaddedRecommendedCount int
}

// interestTopicCoveredByCatalogEntry reports whether a curated source covers interestPath.
// For specific subtopics (depth >= 2, e.g. "Sports > NFL" or "Sports > NFL > Cincinnati Bengals"),
// a source must match the topic, a descendant, or a specific (non-root) ancestor so broad
// root-only feeds (e.g. a rugby feed tagged "Sports") are not treated as covering unrelated sports.
func interestTopicCoveredByCatalogEntry(interestPath string, entry catalog.SourceEntry) bool {
	p := strings.TrimSpace(interestPath)
	if p == "" {
		return false
	}
	isRoot := !strings.Contains(p, " > ")
	for _, tp := range entry.TopicPaths {
		if tp == p || strings.HasPrefix(tp, p+" > ") {
			return true
		}
		if !isRoot && strings.Contains(tp, " > ") && strings.HasPrefix(p, tp+" > ") {
			return true
		}
	}
	return false
}

func (s *Server) computeInterestSourceCoverage(ctx context.Context, repo store.Repository, rows []interestRowView) interestSourceCoverage {
	cov := interestSourceCoverage{
		NeedsSourceByPath: make(map[string]bool),
	}
	if repo == nil || len(rows) == 0 {
		return cov
	}

	activePaths := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Enabled && !row.AncestorPaused {
			activePaths = append(activePaths, row.Path)
		}
	}
	if len(activePaths) == 0 {
		return cov
	}

	srcCat := s.sourceCatalog()
	// Load all configured sources (enabled and disabled) for existingNorm so disabled
	// catalog feeds are not repeatedly suggested when /onboarding/sources marks them Already added.
	existingSources, err := repo.ListSources(ctx, false)
	if err != nil {
		return cov
	}
	existingNorm := existingNormalizedSourceURLs(existingSources)

	enabledCatalogEntries := make([]catalog.SourceEntry, 0, len(existingSources))
	for _, src := range existingSources {
		if !src.Enabled {
			continue
		}
		if entry, ok := srcCat.ByNormalizedURL(src.URL); ok {
			enabledCatalogEntries = append(enabledCatalogEntries, entry)
		}
	}

	// Any topic (or ancestor of a topic) that produced stories in the last 14 days
	// is considered covered (including via custom non-catalog RSS/Reddit/etc. feeds).
	coveredByStories := make(map[string]bool)
	nowUTC := s.now().UTC()
	sinceDate := nowUTC.AddDate(0, 0, -14).Format("2006-01-02")
	beforeDate := nowUTC.AddDate(0, 0, 2).Format("2006-01-02")
	if recent, err := repo.ListPriorStories(ctx, sinceDate, beforeDate); err == nil {
		for _, ref := range recent {
			cur := strings.TrimSpace(ref.PrimaryTopic)
			for cur != "" {
				coveredByStories[cur] = true
				idx := strings.LastIndex(cur, " > ")
				if idx < 0 {
					break
				}
				cur = strings.TrimSpace(cur[:idx])
			}
		}
	}

	recs := srcCat.Recommend(activePaths, s.interestCatalog())
	unaddedEntries := make([]catalog.SourceEntry, 0, len(recs))
	for _, rec := range recs {
		if _, exists := existingNorm[rec.Source.NormalizedURL]; !exists {
			cov.UnaddedRecommendedCount++
			unaddedEntries = append(unaddedEntries, rec.Source)
		}
	}

	for _, p := range activePaths {
		if coveredByStories[p] {
			continue
		}
		coveredByConfigured := false
		for _, entry := range enabledCatalogEntries {
			if interestTopicCoveredByCatalogEntry(p, entry) {
				coveredByConfigured = true
				break
			}
		}
		if coveredByConfigured {
			continue
		}
		hasCatalogOption := false
		for _, entry := range unaddedEntries {
			if interestTopicCoveredByCatalogEntry(p, entry) {
				hasCatalogOption = true
				break
			}
		}
		if hasCatalogOption {
			cov.NeedsSourceByPath[p] = true
			cov.UncoveredTopics = append(cov.UncoveredTopics, p)
		}
	}

	return cov
}
