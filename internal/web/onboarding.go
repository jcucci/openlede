package web

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/jcucci/openlede/internal/catalog"
	"github.com/jcucci/openlede/internal/store"
)

const (
	onboardingSkipCookieName   = "openlede_onboarding_skipped"
	onboardingSkipCookieMaxAge = 365 * 24 * 60 * 60
	onboardingPageScriptPath   = "/static/onboarding.js"
)

type catalogNodeView struct {
	Name            string
	Slug            string
	Path            string
	ParentPath      string
	SlugPath        string
	Description     string
	Keywords        []string
	KeywordsCSV     string
	Exclude         []string
	ExcludeCSV      string
	Weight          float64
	Depth           int
	AlreadyAdded    bool
	Selected        bool
	AddedChildCount int
	TotalChildCount int
	OpenByDefault   bool
	Children        []catalogNodeView
}

type reviewInterestView struct {
	Name         string
	Path         string
	ParentPath   string
	SlugPath     string
	KeywordsCSV  string
	ExcludeCSV   string
	Weight       float64
	AlreadyAdded bool
	AutoIncluded bool
}

type customInterestForm struct {
	Name       string
	ParentPath string
	Keywords   string
	Exclude    string
	Weight     string
}

type onboardingPageData struct {
	baseView
	IsOnboarding  bool
	FormAction    string
	BackURL       string
	ExistingCount int
	Categories    []catalogNodeView
	ParentOptions []string
	ReviewMode    bool
	ReviewItems   []reviewInterestView
	SelectedPaths []string
	Custom        customInterestForm
	ErrorMessage  string
}

type interestLibrarySubmission struct {
	selected    []string
	kwOverrides map[string]string
	exOverrides map[string]string
	custom      customInterestForm
	action      string
	fromReview  bool
}

type validatedCustomInterest struct {
	present    bool
	name       string
	parentPath string
	keywords   []string
	exclude    []string
	weight     float64
}

func (s *Server) interestCatalog() *catalog.InterestCatalog {
	if s != nil && s.Catalog != nil {
		return s.Catalog
	}
	return catalog.DefaultInterests()
}

func isOnboardingSkipped(r *http.Request) bool {
	if r == nil {
		return false
	}
	c, err := r.Cookie(onboardingSkipCookieName)
	return err == nil && strings.TrimSpace(c.Value) == "1"
}

func setOnboardingSkippedCookie(w http.ResponseWriter, r *http.Request, skipped bool) {
	c := &http.Cookie{
		Name:     onboardingSkipCookieName,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPSRequest(r),
	}
	if skipped {
		c.Value = "1"
		c.MaxAge = onboardingSkipCookieMaxAge
	} else {
		c.Value = ""
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

func (s *Server) shouldShowOnboardingBanner(r *http.Request) bool {
	repo := s.storeForRequest(r)
	if repo == nil {
		return false
	}
	hasAny, err := repo.HasInterests(r.Context())
	if err != nil || hasAny {
		return false
	}
	if skipped, err := repo.GetOnboardingSkipped(r.Context()); err == nil && skipped {
		return false
	}
	// Honor legacy browser cookie only for unscoped / single-user default requests
	// so one family member skipping onboarding on a shared browser never hides it for another user.
	if isUnscopedOrDefaultUser(r) && isOnboardingSkipped(r) {
		return false
	}
	return true
}

func formatEditionFlash(q url.Values) string {
	if q.Get("status") == "onboarding_complete" {
		added := parseNonNegInt(q.Get("added"))
		skipped := parseNonNegInt(q.Get("skipped"))
		sourcesAdded := parseNonNegInt(q.Get("sources_added"))
		sourcesSkipped := parseNonNegInt(q.Get("sources_skipped"))

		var addedParts []string
		if added > 0 {
			addedParts = append(addedParts, pluralizeCount(added, "interest", "interests"))
		}
		if sourcesAdded > 0 {
			addedParts = append(addedParts, pluralizeCount(sourcesAdded, "source", "sources"))
		}

		var skippedParts []string
		if skipped > 0 {
			skippedParts = append(skippedParts, pluralizeCount(skipped, "topic", "topics"))
		}
		if sourcesSkipped > 0 {
			skippedParts = append(skippedParts, pluralizeCount(sourcesSkipped, "source", "sources"))
		}

		switch {
		case len(addedParts) > 0 && len(skippedParts) > 0:
			return fmt.Sprintf("Onboarding complete: %s added (%s already configured). Click Refresh Edition to build your personalized briefing.",
				strings.Join(addedParts, " and "), strings.Join(skippedParts, " and "))
		case len(addedParts) > 0:
			return fmt.Sprintf("Onboarding complete: %s added. Click Refresh Edition to build your personalized briefing.",
				strings.Join(addedParts, " and "))
		case len(skippedParts) > 0:
			return "Selected setup items are already configured. Click Refresh Edition whenever you're ready."
		default:
			return "Onboarding complete. Click Refresh Edition whenever you're ready."
		}
	}
	return statusMessages[q.Get("status")]
}

func formatInterestsFlash(q url.Values) string {
	switch q.Get("status") {
	case "catalog_added", "onboarding_complete":
		added := parseNonNegInt(q.Get("added"))
		skipped := parseNonNegInt(q.Get("skipped"))
		switch {
		case added > 0 && skipped > 0:
			return fmt.Sprintf("Added %s from the library (%s already configured).",
				pluralizeCount(added, "interest", "interests"), pluralizeCount(skipped, "topic", "topics"))
		case added > 0:
			return fmt.Sprintf("Added %s from the interest library.", pluralizeCount(added, "interest", "interests"))
		case skipped > 0:
			return fmt.Sprintf("All selected interests (%d) were already configured.", skipped)
		default:
			return "Interest library updated."
		}
	default:
		return ""
	}
}

func (s *Server) handleOnboardingPage(w http.ResponseWriter, r *http.Request) {
	s.renderInterestLibrary(w, r, true, http.StatusOK, nil, false, customInterestForm{Weight: "1.5"}, "", nil, nil)
}

func (s *Server) handleBrowseInterestsPage(w http.ResponseWriter, r *http.Request) {
	s.renderInterestLibrary(w, r, false, http.StatusOK, nil, false, customInterestForm{Weight: "1.5"}, "", nil, nil)
}

func (s *Server) handleOnboardingSubmit(w http.ResponseWriter, r *http.Request) {
	s.handleInterestLibrarySubmit(w, r, true)
}

func (s *Server) handleBrowseInterestsSubmit(w http.ResponseWriter, r *http.Request) {
	s.handleInterestLibrarySubmit(w, r, false)
}

func (s *Server) handleOnboardingSkip(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	if repo := s.storeForRequest(r); repo != nil {
		if err := repo.SetOnboardingSkipped(r.Context(), true); err != nil {
			s.internalError(w, "skip onboarding", err)
			return
		}
	}
	if isUnscopedOrDefaultUser(r) {
		setOnboardingSkippedCookie(w, r, true)
	}
	target := safeRedirectTarget(r.PostFormValue("return_to"), "/")
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func parseInterestLibrarySubmission(r *http.Request) interestLibrarySubmission {
	kwOverrides, exOverrides := extractCatalogOverrides(r.PostForm)
	custom := customInterestForm{
		Name:       strings.TrimSpace(r.PostFormValue("custom_name")),
		ParentPath: strings.TrimSpace(r.PostFormValue("custom_parent_path")),
		Keywords:   strings.TrimSpace(r.PostFormValue("custom_keywords")),
		Exclude:    strings.TrimSpace(r.PostFormValue("custom_exclude")),
		Weight:     strings.TrimSpace(r.PostFormValue("custom_weight")),
	}
	if custom.Weight == "" {
		custom.Weight = "1.5"
	}
	return interestLibrarySubmission{
		selected:    cleanSelectedPaths(r.PostForm["interest"]),
		kwOverrides: kwOverrides,
		exOverrides: exOverrides,
		custom:      custom,
		action:      strings.ToLower(strings.TrimSpace(r.PostFormValue("action"))),
		fromReview:  strings.TrimSpace(r.PostFormValue("from_review")) == "1",
	}
}

func validateCustomInterest(custom customInterestForm) (validatedCustomInterest, string) {
	if custom.Name == "" {
		if custom.Keywords != "" || custom.Exclude != "" {
			return validatedCustomInterest{}, "Please enter a topic name for your custom interest."
		}
		return validatedCustomInterest{}, ""
	}
	if strings.Contains(custom.Name, " > ") || strings.ContainsRune(custom.Name, '\x00') {
		return validatedCustomInterest{}, `Custom topic name must not contain " > ".`
	}
	keywords := splitCSV(custom.Keywords)
	if len(keywords) == 0 {
		return validatedCustomInterest{}, "Please provide at least one keyword for your custom interest."
	}
	wVal, err := strconv.ParseFloat(custom.Weight, 64)
	if err != nil || math.IsNaN(wVal) || math.IsInf(wVal, 0) || !(wVal > 0 && wVal <= catalog.MaxInterestWeight) {
		return validatedCustomInterest{}, "Custom interest weight must be a positive number up to 20."
	}
	return validatedCustomInterest{
		present:    true,
		name:       custom.Name,
		parentPath: custom.ParentPath,
		keywords:   keywords,
		exclude:    splitCSV(custom.Exclude),
		weight:     wVal,
	}, ""
}

func (s *Server) handleInterestLibrarySubmit(w http.ResponseWriter, r *http.Request, isOnboarding bool) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}

	cat := s.interestCatalog()
	sub := parseInterestLibrarySubmission(r)

	resolved, err := cat.ResolveWithAncestors(sub.selected)
	if err != nil {
		if errors.Is(err, catalog.ErrUnknownInterestPath) {
			http.Error(w, "unknown catalog interest selected", http.StatusBadRequest)
			return
		}
		s.internalError(w, "resolve catalog interests", err)
		return
	}

	if len(resolved) == 0 && sub.custom.Name == "" && sub.custom.Keywords == "" && sub.custom.Exclude == "" {
		s.renderInterestLibrary(w, r, isOnboarding, http.StatusBadRequest, sub.selected, sub.fromReview, sub.custom,
			"Please select at least one topic from the library or add a custom interest.", sub.kwOverrides, sub.exOverrides)
		return
	}

	if sub.action == "review" {
		s.renderInterestLibrary(w, r, isOnboarding, http.StatusOK, sub.selected, true, sub.custom, "", sub.kwOverrides, sub.exOverrides)
		return
	}

	customVal, customErrMsg := validateCustomInterest(sub.custom)
	if customErrMsg != "" {
		s.renderInterestLibrary(w, r, isOnboarding, http.StatusBadRequest, sub.selected, sub.fromReview, sub.custom,
			customErrMsg, sub.kwOverrides, sub.exOverrides)
		return
	}

	repo := s.storeForRequest(r)
	added, skipped, userErrMsg, err := s.persistInterestSelection(r.Context(), repo, cat, sub, resolved, customVal)
	if userErrMsg != "" {
		s.renderInterestLibrary(w, r, isOnboarding, http.StatusBadRequest, sub.selected, sub.fromReview, sub.custom,
			userErrMsg, sub.kwOverrides, sub.exOverrides)
		return
	}
	if err != nil {
		s.internalError(w, "save interests", err)
		return
	}

	s.redirectAfterInterestSave(w, r, repo, isOnboarding, added, skipped)
}

func (s *Server) persistInterestSelection(
	ctx context.Context,
	repo store.Repository,
	cat *catalog.InterestCatalog,
	sub interestLibrarySubmission,
	resolved []catalog.InterestNode,
	custom validatedCustomInterest,
) (added, skipped int, userErrMsg string, err error) {
	existing, err := repo.ListInterestsFlat(ctx, false)
	if err != nil {
		return 0, 0, "", err
	}
	idByPath := make(map[string]int64, len(existing)+len(resolved)+1)
	for _, it := range existing {
		idByPath[it.Path] = it.ID
	}

	var customParentChain []catalog.InterestNode
	if custom.present && custom.parentPath != "" {
		if _, ok := idByPath[custom.parentPath]; !ok {
			if _, inCatalog := cat.ByPath(custom.parentPath); !inCatalog {
				return 0, 0, "Selected parent topic for custom interest does not exist.", nil
			}
			customParentChain, err = cat.ResolveWithAncestors([]string{custom.parentPath})
			if err != nil {
				return 0, 0, "", err
			}
		}
	}

	explicitSet := make(map[string]struct{}, len(sub.selected))
	for _, p := range sub.selected {
		explicitSet[p] = struct{}{}
	}

	addIdempotent := func(path string, parentID *int64, name string, keywords, exclude []string, weight float64, maxStories int, countSkipped bool) error {
		if _, exists := idByPath[path]; exists {
			if countSkipped {
				skipped++
			}
			return nil
		}
		newID, addErr := repo.AddInterest(ctx, parentID, name, keywords, exclude, weight, maxStories)
		if addErr != nil {
			// Handle concurrent duplicate creation idempotently via Repository.
			refreshed, listErr := repo.ListInterestsFlat(ctx, false)
			if listErr == nil {
				for _, it := range refreshed {
					idByPath[it.Path] = it.ID
				}
				if _, nowExists := idByPath[path]; nowExists {
					if countSkipped {
						skipped++
					}
					return nil
				}
			}
			return addErr
		}
		idByPath[path] = newID
		added++
		return nil
	}

	ensureCatalogNode := func(node catalog.InterestNode, countSkippedIfExplicit bool) error {
		_, wasExplicit := explicitSet[node.Path]
		countSkipped := countSkippedIfExplicit && wasExplicit
		if _, exists := idByPath[node.Path]; exists {
			if countSkipped {
				skipped++
			}
			return nil
		}
		var parentID *int64
		if node.ParentPath != "" {
			pid, ok := idByPath[node.ParentPath]
			if !ok {
				return fmt.Errorf("missing parent interest %q for %q", node.ParentPath, node.Path)
			}
			parentID = &pid
		}
		keywords := node.Keywords
		if rawKW, hasKW := sub.kwOverrides[node.SlugPath]; hasKW {
			if parsed := splitCSV(rawKW); len(parsed) > 0 {
				keywords = parsed
			}
		}
		exclude := node.Exclude
		if rawEx, hasEx := sub.exOverrides[node.SlugPath]; hasEx {
			exclude = splitCSV(rawEx)
		}
		return addIdempotent(node.Path, parentID, node.Name, keywords, exclude, node.Weight, node.MaxStories, countSkipped)
	}

	for _, node := range resolved {
		if err := ensureCatalogNode(node, true); err != nil {
			return 0, 0, "", err
		}
	}

	if custom.present {
		for _, node := range customParentChain {
			if err := ensureCatalogNode(node, false); err != nil {
				return 0, 0, "", err
			}
		}
		var parentID *int64
		customPath := custom.name
		if custom.parentPath != "" {
			pid := idByPath[custom.parentPath]
			parentID = &pid
			customPath = custom.parentPath + " > " + custom.name
		}
		if err := addIdempotent(customPath, parentID, custom.name, custom.keywords, custom.exclude, custom.weight, 0, true); err != nil {
			return 0, 0, "", err
		}
	}

	return added, skipped, "", nil
}

func (s *Server) redirectAfterInterestSave(w http.ResponseWriter, r *http.Request, repo store.Repository, isOnboarding bool, added, skipped int) {
	if isOnboarding {
		if repo != nil {
			_ = repo.SetOnboardingSkipped(r.Context(), false)
		}
		if isUnscopedOrDefaultUser(r) {
			setOnboardingSkippedCookie(w, r, false)
		}
		target := appendQueryParams("/onboarding/sources", map[string]string{
			"interests_added":   strconv.Itoa(added),
			"interests_skipped": strconv.Itoa(skipped),
		})
		http.Redirect(w, r, target, http.StatusSeeOther)
		return
	}

	target := appendQueryParams("/interests", map[string]string{
		"status":  "catalog_added",
		"added":   strconv.Itoa(added),
		"skipped": strconv.Itoa(skipped),
	})
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (s *Server) renderInterestLibrary(
	w http.ResponseWriter,
	r *http.Request,
	isOnboarding bool,
	statusCode int,
	selected []string,
	reviewMode bool,
	custom customInterestForm,
	errMsg string,
	kwOverrides map[string]string,
	exOverrides map[string]string,
) {
	existing, err := s.storeForRequest(r).ListInterestsFlat(r.Context(), false)
	if err != nil {
		s.internalError(w, "list interests", err)
		return
	}
	existingSet := make(map[string]struct{}, len(existing))
	for _, it := range existing {
		existingSet[it.Path] = struct{}{}
	}

	selectedSet := make(map[string]struct{}, len(selected))
	for _, p := range selected {
		selectedSet[p] = struct{}{}
	}

	cat := s.interestCatalog()
	roots := cat.Roots()
	categories := make([]catalogNodeView, 0, len(roots))
	for i, root := range roots {
		view := buildCatalogNodeView(root, existingSet, selectedSet, kwOverrides, exOverrides)
		if i == 0 || hasSelectedDescendant(view) {
			view.OpenByDefault = true
		}
		categories = append(categories, view)
	}

	var reviewItems []reviewInterestView
	if reviewMode && len(selected) > 0 {
		resolved, err := cat.ResolveWithAncestors(selected)
		if err != nil {
			s.internalError(w, "resolve review interests", err)
			return
		}
		reviewItems = make([]reviewInterestView, 0, len(resolved))
		for _, node := range resolved {
			_, exists := existingSet[node.Path]
			_, wasExplicit := selectedSet[node.Path]
			kwCSV := strings.Join(node.Keywords, ", ")
			if v, ok := kwOverrides[node.SlugPath]; ok && strings.TrimSpace(v) != "" {
				kwCSV = strings.TrimSpace(v)
			}
			exCSV := strings.Join(node.Exclude, ", ")
			if v, ok := exOverrides[node.SlugPath]; ok {
				exCSV = strings.TrimSpace(v)
			}
			reviewItems = append(reviewItems, reviewInterestView{
				Name:         node.Name,
				Path:         node.Path,
				ParentPath:   node.ParentPath,
				SlugPath:     node.SlugPath,
				KeywordsCSV:  kwCSV,
				ExcludeCSV:   exCSV,
				Weight:       node.Weight,
				AlreadyAdded: exists,
				AutoIncluded: !wasExplicit,
			})
		}
	}

	parentOptions := buildParentPathOptions(existing, cat.Flat())

	pageTitle := "Browse Interest Library"
	activeNav := "interests"
	formAction := "/interests/browse"
	returnTo := "/interests/browse"
	backURL := "/interests"
	if isOnboarding {
		pageTitle = "Welcome — Choose Your Interests"
		activeNav = ""
		formAction = "/onboarding"
		returnTo = "/onboarding"
		backURL = "/"
	}

	base := s.buildBaseView(r, pageTitle, activeNav, returnTo, "")
	base.LayoutClass = "wrap-wide"
	base.PageScript = onboardingPageScriptPath

	data := onboardingPageData{
		baseView:      base,
		IsOnboarding:  isOnboarding,
		FormAction:    formAction,
		BackURL:       backURL,
		ExistingCount: len(existing),
		Categories:    categories,
		ParentOptions: parentOptions,
		ReviewMode:    reviewMode,
		ReviewItems:   reviewItems,
		SelectedPaths: selected,
		Custom:        custom,
		ErrorMessage:  errMsg,
	}
	s.renderStatus(w, statusCode, "onboarding.html", data)
}

func buildCatalogNodeView(
	node catalog.InterestNode,
	existingSet, selectedSet map[string]struct{},
	kwOverrides, exOverrides map[string]string,
) catalogNodeView {
	_, alreadyAdded := existingSet[node.Path]
	_, selected := selectedSet[node.Path]
	kwCSV := strings.Join(node.Keywords, ", ")
	if v, ok := kwOverrides[node.SlugPath]; ok && strings.TrimSpace(v) != "" {
		kwCSV = strings.TrimSpace(v)
	}
	exCSV := strings.Join(node.Exclude, ", ")
	if v, ok := exOverrides[node.SlugPath]; ok {
		exCSV = strings.TrimSpace(v)
	}
	view := catalogNodeView{
		Name:         node.Name,
		Slug:         node.Slug,
		Path:         node.Path,
		ParentPath:   node.ParentPath,
		SlugPath:     node.SlugPath,
		Description:  node.Description,
		Keywords:     node.Keywords,
		KeywordsCSV:  kwCSV,
		Exclude:      node.Exclude,
		ExcludeCSV:   exCSV,
		Weight:       node.Weight,
		Depth:        node.Depth,
		AlreadyAdded: alreadyAdded,
		Selected:     selected,
	}
	if len(node.Children) > 0 {
		view.Children = make([]catalogNodeView, 0, len(node.Children))
		for _, ch := range node.Children {
			chView := buildCatalogNodeView(ch, existingSet, selectedSet, kwOverrides, exOverrides)
			view.Children = append(view.Children, chView)
			view.TotalChildCount += 1 + chView.TotalChildCount
			if chView.AlreadyAdded {
				view.AddedChildCount++
			}
			view.AddedChildCount += chView.AddedChildCount
		}
		if hasSelectedDescendant(view) {
			view.OpenByDefault = true
		}
	}
	return view
}

func hasSelectedDescendant(node catalogNodeView) bool {
	if node.Selected {
		return true
	}
	for _, ch := range node.Children {
		if hasSelectedDescendant(ch) {
			return true
		}
	}
	return false
}

func buildParentPathOptions(existing []store.Interest, flat []catalog.InterestNode) []string {
	seen := make(map[string]struct{}, len(existing)+len(flat))
	out := make([]string, 0, len(existing)+len(flat))
	for _, it := range existing {
		if _, ok := seen[it.Path]; !ok {
			seen[it.Path] = struct{}{}
			out = append(out, it.Path)
		}
	}
	for _, node := range flat {
		if node.Depth >= catalog.MaxInterestDepth {
			continue
		}
		if _, ok := seen[node.Path]; !ok {
			seen[node.Path] = struct{}{}
			out = append(out, node.Path)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		li := strings.ToLower(out[i])
		lj := strings.ToLower(out[j])
		if li != lj {
			return li < lj
		}
		return out[i] < out[j]
	})
	return out
}

func cleanSelectedPaths(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		p := strings.TrimSpace(item)
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

func extractCatalogOverrides(form url.Values) (kwOverrides, exOverrides map[string]string) {
	kwOverrides = make(map[string]string)
	exOverrides = make(map[string]string)
	for key, vals := range form {
		if len(vals) == 0 {
			continue
		}
		switch {
		case strings.HasPrefix(key, "keywords:"):
			slugPath := strings.TrimPrefix(key, "keywords:")
			if slugPath != "" {
				kwOverrides[slugPath] = vals[0]
			}
		case strings.HasPrefix(key, "exclude:"):
			slugPath := strings.TrimPrefix(key, "exclude:")
			if slugPath != "" {
				exOverrides[slugPath] = vals[0]
			}
		}
	}
	return kwOverrides, exOverrides
}
