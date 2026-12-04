package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/dedup"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/paywall"
	"github.com/jcucci/openlede/internal/store"
	"github.com/jcucci/openlede/internal/summarize"
	"github.com/jcucci/openlede/internal/topics"
)

// ErrAlreadyRunning is returned when RunOnce is invoked while another pass is in progress.
var ErrAlreadyRunning = errors.New("ingestion run already in progress")

// RunStats reports what happened during an ingestion and edition generation pass.
type RunStats struct {
	EditionDate          string
	SourcesFetched       int
	SourcesNotModified   int
	SourcesBackedOff     int
	SourcesFailed        int
	ArticlesIngest       int
	PaywalledSkip        int
	FetchErrorSkip       int
	PriorArticlesSkipped int
	PriorStoriesSkipped  int
	UpdateStoriesBuilt   int
	StoriesBuilt         int
	SummariesReused      int
	Duration             time.Duration
}

// Pipeline coordinates fetching, paywall/license filtering, topic matching, dedup, and summarization.
type Pipeline struct {
	Cfg        *config.Config
	Store      *store.Store
	Fetcher    *ingest.Fetcher
	Detector   *paywall.Detector
	Summarizer summarize.Summarizer
	Now        func() time.Time // optional clock override; defaults to time.Now

	mu sync.Mutex
}

func (p *Pipeline) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func New(cfg *config.Config, st *store.Store) *Pipeline {
	return &Pipeline{
		Cfg:        cfg,
		Store:      st,
		Fetcher:    ingest.NewFetcher(cfg.Ingest.UserAgent, time.Duration(cfg.Ingest.TimeoutSeconds)*time.Second),
		Detector:   paywall.NewDetector(cfg.Paywall.EffectiveBlockedDomains(), cfg.Paywall.AllowedCopyLicenses),
		Summarizer: summarize.New(cfg.Summarizer),
	}
}

// RunOnce executes a full ingest -> filter -> rescore -> cluster -> summarize cycle for today's daily edition.
func (p *Pipeline) RunOnce(ctx context.Context) (RunStats, error) {
	if !p.mu.TryLock() {
		return RunStats{}, ErrAlreadyRunning
	}
	defer p.mu.Unlock()
	return p.runOnceLocked(ctx, true)
}

// RunIfTriggered acquires the pipeline lock without blocking; if idle, it invokes shouldRun(ctx)
// while holding the lock and executes a full ingestion pass only when shouldRun returns true.
// Because shouldRun runs under p.mu, a claimed refresh request can never race with another run
// or leak a stuck "running" state.
func (p *Pipeline) RunIfTriggered(ctx context.Context, shouldRun func(context.Context) (bool, error)) (RunStats, bool, error) {
	if !p.mu.TryLock() {
		return RunStats{}, false, nil
	}
	defer p.mu.Unlock()

	triggered, err := shouldRun(ctx)
	if err != nil || !triggered {
		return RunStats{}, false, err
	}
	stats, err := p.runOnceLocked(ctx, false)
	return stats, true, err
}

func (p *Pipeline) runOnceLocked(ctx context.Context, markRunning bool) (stats RunStats, err error) {
	wallStart := time.Now()
	now := p.now()
	editionDate := now.Format("2006-01-02")
	stats = RunStats{EditionDate: editionDate}

	if p.Store != nil {
		if markRunning {
			if markErr := p.Store.MarkRefreshRunning(ctx); markErr != nil && ctx.Err() == nil {
				log.Printf("warning: failed to mark refresh running: %v", markErr)
			}
		}
		defer func() {
			clearCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if clearErr := p.Store.ClearRunningRefresh(clearCtx); clearErr != nil {
				log.Printf("warning: failed to clear running refresh state: %v", clearErr)
			}
		}()
		defer func() {
			// Skip persisting stats if the run was interrupted by context cancellation (e.g. graceful shutdown).
			if ctx.Err() != nil {
				return
			}
			if stats.Duration == 0 {
				stats.Duration = time.Since(wallStart)
			}
			rec := store.LastRunStats{
				CompletedAt:        p.now().UTC(),
				EditionDate:        stats.EditionDate,
				StoriesBuilt:       stats.StoriesBuilt,
				ArticlesIngest:     stats.ArticlesIngest,
				SourcesOK:          stats.SourcesFetched,
				SourcesNotModified: stats.SourcesNotModified,
				SourcesBackedOff:   stats.SourcesBackedOff,
				SourcesFailed:      stats.SourcesFailed,
				PaywalledSkip:      stats.PaywalledSkip,
				FetchErrorSkip:     stats.FetchErrorSkip,
				SummariesReused:    stats.SummariesReused,
				DurationMs:         stats.Duration.Milliseconds(),
			}
			if err != nil {
				rec.Error = err.Error()
			}
			saveCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if saveErr := p.Store.SetLastRunStats(saveCtx, rec); saveErr != nil {
				log.Printf("warning: failed to persist last run stats: %v", saveErr)
			}
		}()
	}

	if ctx.Err() != nil {
		return stats, ctx.Err()
	}

	sources, err := p.Store.ListSources(ctx, true)
	if err != nil {
		return stats, fmt.Errorf("list sources: %w", err)
	}
	// Load the full interest hierarchy (including disabled nodes) so topics.Match
	// cleanly suppresses children under paused parents and distinguishes "all interests paused"
	// from "no interests configured yet".
	interestTree, err := p.Store.ListInterestTree(ctx, false)
	if err != nil {
		return stats, fmt.Errorf("list interests: %w", err)
	}

	detector, err := p.runtimeDetector(ctx)
	if err != nil {
		return stats, fmt.Errorf("load blocked domains: %w", err)
	}

	concurrency := p.Cfg.Ingest.Concurrency
	if concurrency < 1 {
		concurrency = 1
	}

	nowUTC := now.UTC()
	cutoff := nowUTC.Add(-time.Duration(p.Cfg.Ingest.MaxArticleAgeHours) * time.Hour)

	// Filter out feeds currently in exponential backoff before acquiring fetch workers
	// so repeatedly failing feeds never slow down healthy feeds.
	dueSources := make([]store.Source, 0, len(sources))
	for _, src := range sources {
		if src.InBackoff(nowUTC) {
			stats.SourcesBackedOff++
			log.Printf("source %q (%s) skipped: backing off until %s (%d consecutive failures)",
				src.Name, src.URL, src.NextRetryAt.UTC().Format(time.RFC3339), src.ConsecutiveFailures)
			continue
		}
		dueSources = append(dueSources, src)
	}

	type fetchResult struct {
		source store.Source
		result ingest.FeedFetchResult
		err    error
	}

	// Step 1: fetch due feeds concurrently with conditional HTTP GET headers.
	sem := make(chan struct{}, concurrency)
	feedResults := make([]fetchResult, len(dueSources))
	var wg sync.WaitGroup
	for i, src := range dueSources {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(idx int, s store.Source) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				feedResults[idx] = fetchResult{source: s, err: ctx.Err()}
				return
			}
			res, err := p.Fetcher.FetchSourceConditional(ctx, ingest.SourceSpec{
				Name:         s.Name,
				URL:          s.URL,
				Kind:         s.Kind,
				MaxItems:     p.Cfg.Ingest.MaxItemsPerFeed,
				ETag:         s.ETag,
				LastModified: s.LastModified,
			})
			feedResults[idx] = fetchResult{source: s, result: res, err: err}
		}(i, src)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return stats, ctx.Err()
	}

	type candidateItem struct {
		source store.Source
		item   ingest.FeedItem
	}
	var candidates []candidateItem
	var pendingSourceSuccess []fetchResult
	for _, res := range feedResults {
		if res.err != nil {
			stats.SourcesFailed++
			failures, nextRetry, recErr := p.Store.RecordSourceFetchError(ctx, res.source.ID, nowUTC, res.err.Error())
			if recErr != nil {
				log.Printf("warning: record source error for %q: %v", res.source.Name, recErr)
				log.Printf("source %q (%s) failed: %v", res.source.Name, res.source.URL, res.err)
			} else {
				log.Printf("source %q (%s) failed (%d consecutive, next retry %s): %v",
					res.source.Name, res.source.URL, failures, nextRetry.Format(time.RFC3339), res.err)
			}
			continue
		}
		stats.SourcesFetched++
		if res.result.NotModified {
			stats.SourcesNotModified++
			if err := p.Store.RecordSourceFetchSuccess(ctx, res.source.ID, nowUTC, res.result.ETag, res.result.LastModified); err != nil {
				log.Printf("warning: record source success for %q: %v", res.source.Name, err)
			}
			continue
		}
		// Defer persisting new ETag/Last-Modified until after Steps 2–3 finish so an
		// interrupted pass or article upsert failure cannot advance validators past uningested items.
		pendingSourceSuccess = append(pendingSourceSuccess, res)
		for _, item := range res.result.Items {
			if !item.PublishedAt.IsZero() && item.PublishedAt.Before(cutoff) {
				continue
			}
			candidates = append(candidates, candidateItem{source: res.source, item: item})
		}
	}

	// Step 2: fetch & analyze candidate article pages concurrently with a bounded worker pool.
	analyzed := make([]analyzedItem, len(candidates))
	pageSem := make(chan struct{}, concurrency)
	var pageWG sync.WaitGroup

	for i, cand := range candidates {
		if ctx.Err() != nil {
			break
		}
		pageWG.Add(1)
		go func(idx int, c candidateItem) {
			defer pageWG.Done()
			select {
			case pageSem <- struct{}{}:
				defer func() { <-pageSem }()
			case <-ctx.Done():
				return
			}
			analyzed[idx] = p.analyzeCandidate(ctx, detector, c.source, c.item, interestTree)
		}(i, cand)
	}
	pageWG.Wait()
	if ctx.Err() != nil {
		return stats, ctx.Err()
	}

	// Step 3: persist results sequentially into SQLite.
	sourceUpsertFailed := make(map[int64]bool)
	for i, a := range analyzed {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		if a.paywalled != "" {
			stats.PaywalledSkip++
			_ = p.Store.MarkArticlePaywalled(ctx, a.paywalled)
			continue
		}
		if a.fetchErr {
			stats.FetchErrorSkip++
			continue
		}
		if a.article == nil {
			continue
		}
		if _, err := p.Store.UpsertArticle(ctx, *a.article); err != nil {
			sourceUpsertFailed[candidates[i].source.ID] = true
			log.Printf("upsert article %q: %v", a.article.CanonicalURL, err)
			continue
		}
		stats.ArticlesIngest++
	}

	// Persist fetched timestamps and HTTP validators now that Steps 2–3 succeeded without cancellation.
	for _, res := range pendingSourceSuccess {
		etag, lastMod := res.result.ETag, res.result.LastModified
		if sourceUpsertFailed[res.source.ID] {
			etag, lastMod = res.source.ETag, res.source.LastModified
		}
		if err := p.Store.RecordSourceFetchSuccess(ctx, res.source.ID, nowUTC, etag, lastMod); err != nil {
			log.Printf("warning: record source success for %q: %v", res.source.Name, err)
		}
	}

	// Step 4: re-score all recent free articles against current interest tree (reflects Web UI edits).
	recentAll, err := p.Store.ListRecentFreeArticles(ctx, cutoff, 0)
	if err != nil {
		return stats, fmt.Errorf("list recent articles: %w", err)
	}
	var eligible []store.Article
	for i := range recentAll {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		art := recentAll[i]
		if detector.IsBlockedURL(art.CanonicalURL) || detector.IsBlockedURL(art.OriginalURL) {
			_ = p.Store.MarkArticlePaywalled(ctx, art.CanonicalURL)
			continue
		}
		body := art.FullText
		if len(body) < len(art.Excerpt) {
			body = art.Excerpt
		}
		m := p.scoreTopics(art.Title, body, interestTree)
		art.MatchedTopics = m.MatchedPaths
		art.RelevanceScore = m.Score
		_ = p.Store.UpdateArticleTopics(ctx, art.ID, art.MatchedTopics, art.RelevanceScore)
		if art.RelevanceScore >= p.Cfg.Edition.MinRelevanceScore {
			eligible = append(eligible, art)
		}
	}

	// Step 5: cross-day deduplicate, cluster, and summarize top stories.
	lookbackDays := p.Cfg.Edition.CrossDayLookbackDays
	if lookbackDays <= 0 {
		lookbackDays = 7
	}
	if ageDays := (p.Cfg.Ingest.MaxArticleAgeHours+23)/24 + 1; ageDays > lookbackDays {
		lookbackDays = ageDays
	}
	sinceDate := now.AddDate(0, 0, -lookbackDays).Format("2006-01-02")
	priorArticleIDs, priorContentHashes, err := p.Store.ListPriorPublishedArticleRefs(ctx, sinceDate, cutoff, editionDate)
	if err != nil {
		return stats, fmt.Errorf("list prior published articles: %w", err)
	}
	priorStories, err := p.Store.ListPriorStories(ctx, sinceDate, editionDate)
	if err != nil {
		return stats, fmt.Errorf("list prior stories: %w", err)
	}

	dedupRes := dedup.ClusterArticlesCrossDay(eligible, dedup.PriorHistory{
		ArticleIDs:    priorArticleIDs,
		ContentHashes: priorContentHashes,
		Stories:       priorStories,
	}, dedup.CrossDayOptions{
		SimilarityThreshold: p.Cfg.Edition.DedupSimilarity,
		MinUpdateArticles:   p.Cfg.Edition.MinUpdateArticles,
	})
	stats.PriorArticlesSkipped = dedupRes.SkippedPriorArticles
	stats.PriorStoriesSkipped = dedupRes.SkippedPriorStories

	clusters := dedupRes.Clusters
	if len(clusters) > p.Cfg.Edition.MaxStoriesPerDay {
		clusters = clusters[:p.Cfg.Edition.MaxStoriesPerDay]
	}

	existingEd, err := p.Store.GetEdition(ctx, editionDate)
	if err != nil {
		return stats, fmt.Errorf("load existing edition %s: %w", editionDate, err)
	}
	cachedByKey := make(map[string]store.Story)
	if existingEd != nil {
		for _, st := range existingEd.Stories {
			if st.ClusterKey != "" {
				cachedByKey[st.ClusterKey] = st
			}
		}
	}
	targetProvider := summarize.TargetProvider(p.Summarizer)

	stories := make([]store.Story, 0, len(clusters))
	articleTotal := 0
	updatesBuilt := 0
	for _, cl := range clusters {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		clusterKey := cl.Key
		if clusterKey == "" {
			clusterKey = store.ClusterKeyFromArticles(cl.Articles)
		}
		inputHash := summarize.SummaryInputHash(cl.PrimaryTopic, cl.Articles)

		var sum summarize.Summary
		if cached, ok := cachedByKey[clusterKey]; ok && canReuseCachedSummary(cached, inputHash, targetProvider) {
			sum = summarize.Summary{
				Title:    cached.Title,
				Brief:    cached.BriefSummary,
				Detailed: cached.DetailedSummary,
				Provider: cached.Provider,
			}
			stats.SummariesReused++
		} else {
			var err error
			sum, err = p.Summarizer.Summarize(ctx, cl.PrimaryTopic, cl.Articles)
			if err != nil {
				if ctx.Err() != nil {
					return stats, ctx.Err()
				}
				log.Printf("summarize story %q: %v", cl.Articles[0].Title, err)
				continue
			}
		}
		stories = append(stories, store.Story{
			EditionDate:         editionDate,
			ClusterKey:          clusterKey,
			SummaryInputHash:    inputHash,
			PrimaryTopic:        cl.PrimaryTopic,
			Title:               sum.Title,
			BriefSummary:        sum.Brief,
			DetailedSummary:     sum.Detailed,
			Score:               cl.Score,
			Provider:            sum.Provider,
			IsUpdate:            cl.IsUpdate,
			PreviousEditionDate: cl.PreviousEditionDate,
			ClusterSignature:    cl.Signature,
			Articles:            cl.Articles,
		})
		articleTotal += len(cl.Articles)
		if cl.IsUpdate {
			updatesBuilt++
		}
	}

	introNote := fmt.Sprintf("Curated %d deduplicated stories from %d open, non-paywalled articles.", len(stories), articleTotal)
	if updatesBuilt == 1 {
		introNote = fmt.Sprintf("Curated %d deduplicated stories (1 developing update) from %d open, non-paywalled articles.", len(stories), articleTotal)
	} else if updatesBuilt > 1 {
		introNote = fmt.Sprintf("Curated %d deduplicated stories (%d developing updates) from %d open, non-paywalled articles.", len(stories), updatesBuilt, articleTotal)
	}

	edition := store.Edition{
		Date:         editionDate,
		GeneratedAt:  now.UTC(),
		StoryCount:   len(stories),
		ArticleCount: articleTotal,
		IntroNote:    introNote,
		Stories:      stories,
	}
	if err := p.Store.SaveEdition(ctx, edition); err != nil {
		return stats, fmt.Errorf("save edition: %w", err)
	}

	// Prune old unreferenced articles (> 30 days) to keep SQLite compact.
	if _, err := p.Store.PruneOldArticles(ctx, now.UTC().Add(-30*24*time.Hour)); err != nil {
		log.Printf("prune old articles: %v", err)
	}

	stats.UpdateStoriesBuilt = updatesBuilt
	stats.StoriesBuilt = len(stories)
	stats.Duration = time.Since(wallStart)
	return stats, nil
}

type analyzedItem struct {
	article   *store.Article
	paywalled string
	fetchErr  bool
}

func (p *Pipeline) runtimeDetector(ctx context.Context) (*paywall.Detector, error) {
	base := p.Detector
	if base == nil {
		base = paywall.NewDetector(p.Cfg.Paywall.EffectiveBlockedDomains(), p.Cfg.Paywall.AllowedCopyLicenses)
	}
	if p.Store == nil {
		return base, nil
	}
	customBlocked, err := p.Store.ListBlockedDomains(ctx)
	if err != nil {
		return nil, err
	}
	if len(customBlocked) == 0 {
		return base, nil
	}
	extra := make([]string, len(customBlocked))
	for i, bd := range customBlocked {
		extra[i] = bd.Domain
	}
	return base.WithAdditionalBlockedDomains(extra), nil
}

func (p *Pipeline) analyzeCandidate(ctx context.Context, detector *paywall.Detector, src store.Source, item ingest.FeedItem, interestTree []store.Interest) analyzedItem {
	canonical := ingest.CanonicalizeURL(item.URL)
	outbound := ingest.SanitizeOutboundURL(item.URL)
	if outbound == "" {
		return analyzedItem{fetchErr: true}
	}
	if detector.IsBlockedURL(canonical) {
		return analyzedItem{paywalled: canonical}
	}

	var pageHTML string
	statusCode := 200
	if p.Cfg.Ingest.FetchArticlePages {
		body, code, finalURL, err := p.Fetcher.Get(ctx, item.URL)
		statusCode = code
		if finalURL != "" {
			if detector.IsBlockedURL(finalURL) {
				return analyzedItem{paywalled: ingest.CanonicalizeURL(finalURL)}
			}
			canonical = ingest.CanonicalizeURL(finalURL)
			if san := ingest.SanitizeOutboundURL(finalURL); san != "" {
				outbound = san
			}
		}
		if err != nil {
			if code == 402 {
				return analyzedItem{paywalled: canonical}
			}
			// Do not fall through as "free" on 403/404/5xx/timeouts.
			return analyzedItem{fetchErr: true}
		}
		pageHTML = string(body)
	}

	verdict := detector.Analyze(canonical, statusCode, pageHTML, src.License, src.AllowFullCopy)
	if verdict.Status == paywall.StatusPaywalled {
		return analyzedItem{paywalled: canonical}
	}
	if verdict.Status != paywall.StatusFree {
		return analyzedItem{fetchErr: true}
	}

	analysisText := item.Content
	if len(verdict.ExtractedText) > len(analysisText) {
		analysisText = verdict.ExtractedText
	}
	excerpt := item.Excerpt
	if excerpt == "" {
		excerpt = ingest.Truncate(analysisText, 400)
	}

	match := p.scoreTopics(item.Title, analysisText, interestTree)
	if match.Score == 0 {
		return analyzedItem{}
	}

	// Respect licensing: only persist full article text when copying is explicitly allowed.
	storedFullText := ""
	if verdict.AllowCopy {
		storedFullText = analysisText
	}

	art := &store.Article{
		SourceID:       src.ID,
		CanonicalURL:   canonical,
		OriginalURL:    outbound,
		Title:          item.Title,
		Author:         item.Author,
		PublishedAt:    item.PublishedAt,
		Excerpt:        excerpt,
		FullText:       storedFullText,
		License:        verdict.License,
		AllowCopy:      verdict.AllowCopy,
		PaywallStatus:  verdict.Status,
		ContentHash:    ingest.ContentHash(item.Title, analysisText),
		MatchedTopics:  match.MatchedPaths,
		RelevanceScore: match.Score,
	}
	return analyzedItem{article: art}
}

func canReuseCachedSummary(cached store.Story, inputHash, targetProvider string) bool {
	return cached.SummaryInputHash != "" &&
		cached.SummaryInputHash == inputHash &&
		targetProvider != "" &&
		cached.Provider == targetProvider &&
		strings.TrimSpace(cached.BriefSummary) != ""
}

func (p *Pipeline) scoreTopics(title, body string, interestTree []store.Interest) topics.MatchResult {
	m := topics.Match(title, body, interestTree)
	if m.Score == 0 && p.Cfg.Edition.IncludeGeneralMatch {
		minScore := p.Cfg.Edition.MinRelevanceScore
		if minScore <= 0 {
			minScore = 1.0
		}
		return topics.MatchResult{
			MatchedPaths: []string{"General"},
			PrimaryTopic: "General",
			Score:        minScore,
		}
	}
	return m
}
