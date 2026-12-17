package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/dedup"
	"github.com/jcucci/openlede/internal/embed"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/paywall"
	"github.com/jcucci/openlede/internal/rank"
	"github.com/jcucci/openlede/internal/store"
	"github.com/jcucci/openlede/internal/summarize"
	"github.com/jcucci/openlede/internal/topics"
)

// ErrAlreadyRunning is returned when RunOnce is invoked while another pass is in progress.
var ErrAlreadyRunning = errors.New("ingestion run already in progress")

// RunStats reports what happened during an ingestion and edition generation pass.
type RunStats struct {
	EditionDate             string
	SourcesFetched          int
	SourcesNotModified      int
	SourcesBackedOff        int
	SourcesFailed           int
	ArticlesIngest          int
	RecentArticlesEvaluated int
	EligibleArticles        int
	PaywalledSkip           int
	FetchErrorSkip          int
	PriorArticlesSkipped    int
	PriorStoriesSkipped     int
	ClustersBeforeSelection int
	DroppedByCaps           int
	UpdateStoriesBuilt      int
	StoriesBuilt            int
	SummariesReused         int
	TopicsRanked            int
	AIFallbacks             int
	AIStatus                store.AIRunStatus
	Duration                time.Duration
}

// Pipeline coordinates fetching, paywall/license filtering, topic matching, dedup, and summarization.
type Pipeline struct {
	Cfg        *config.Config
	Store      store.Repository
	Fetcher    *ingest.Fetcher
	Detector   *paywall.Detector
	Summarizer summarize.Summarizer
	Embedder   embed.Embedder   // optional; nil when embeddings are disabled
	Ranker     rank.Ranker      // optional; nil when AI story ranking is disabled
	Location   *time.Location   // optional user timezone for edition dates; defaults to local time
	Now        func() time.Time // optional clock override; defaults to time.Now

	mu      sync.Mutex
	running bool
}

// SetLocation safely updates the timezone used to compute edition dates, even if a run is in progress.
func (p *Pipeline) SetLocation(loc *time.Location) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.Location = loc
	p.mu.Unlock()
}

func (p *Pipeline) location() *time.Location {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	loc := p.Location
	p.mu.Unlock()
	return loc
}

func (p *Pipeline) now() time.Time {
	var t time.Time
	if p.Now != nil {
		t = p.Now()
	} else {
		t = time.Now()
	}
	if loc := p.location(); loc != nil {
		return t.In(loc)
	}
	return t
}

func New(cfg *config.Config, st store.Repository) *Pipeline {
	return &Pipeline{
		Cfg:        cfg,
		Store:      normalizeRepository(st),
		Fetcher:    ingest.NewFetcher(cfg.Ingest.UserAgent, time.Duration(cfg.Ingest.TimeoutSeconds)*time.Second),
		Detector:   paywall.NewDetector(cfg.Paywall.EffectiveBlockedDomains(), cfg.Paywall.AllowedCopyLicenses),
		Summarizer: summarize.New(cfg.Summarizer),
		Embedder:   embed.New(cfg.Embeddings),
		Ranker:     rank.New(cfg.Edition.AIRanking, cfg.Summarizer),
	}
}

// ConfiguredAIStatus describes the active AI features and provider/model identifiers
// configured on this pipeline (with zero fallback error fields).
func (p *Pipeline) ConfiguredAIStatus() store.AIRunStatus {
	if p == nil {
		return store.AIRunStatus{Summarizer: "extractive"}
	}
	status := store.AIRunStatus{
		Summarizer: summarize.TargetProvider(p.Summarizer),
	}
	if status.Summarizer == "" {
		status.Summarizer = "extractive"
	}
	if dl := summarize.TargetDetailLevel(p.Summarizer); dl != "" {
		status.SummarizerDetailLevel = dl
	} else if p.Cfg != nil {
		status.SummarizerDetailLevel = config.NormalizeDetailLevel(p.Cfg.Summarizer.DetailLevel)
	}
	if _, ok := p.Summarizer.(*summarize.FallbackSummarizer); ok {
		status.FallbackToLocal = true
	} else if p.Cfg != nil && status.Summarizer != "extractive" {
		status.FallbackToLocal = p.Cfg.Summarizer.FallbackToLocal
	}
	if p.Ranker != nil {
		status.Ranker = strings.TrimSpace(p.Ranker.Name())
	}
	if p.Embedder != nil {
		status.Embedder = strings.TrimSpace(p.Embedder.Name())
	}
	return status
}

// ConfiguredAIStatusFromConfig derives the active AI provider status directly from cfg
// so daemon startup can publish aggregator AI settings before the first ingestion pass finishes.
func ConfiguredAIStatusFromConfig(cfg *config.Config) store.AIRunStatus {
	if cfg == nil {
		return store.AIRunStatus{Summarizer: "extractive"}
	}
	sum := summarize.New(cfg.Summarizer)
	emb := embed.New(cfg.Embeddings)
	rnk := rank.New(cfg.Edition.AIRanking, cfg.Summarizer)
	tmp := &Pipeline{
		Cfg:        cfg,
		Summarizer: sum,
		Embedder:   emb,
		Ranker:     rnk,
	}
	return tmp.ConfiguredAIStatus()
}

func (p *Pipeline) configuredSecrets() []string {
	var envNames []string
	if p != nil && p.Cfg != nil {
		if n := strings.TrimSpace(p.Cfg.Summarizer.APIKeyEnv); n != "" {
			envNames = append(envNames, n)
		}
		if n := strings.TrimSpace(p.Cfg.Edition.AIRanking.APIKeyEnv); n != "" {
			envNames = append(envNames, n)
		}
		if n := strings.TrimSpace(p.Cfg.Embeddings.APIKeyEnv); n != "" {
			envNames = append(envNames, n)
		}
	}
	envNames = append(envNames, "OPENLEDE_AI_API_KEY", "OPENLEDE_EMBED_API_KEY")

	seen := make(map[string]struct{}, len(envNames))
	var secrets []string
	for _, name := range envNames {
		val := strings.TrimSpace(os.Getenv(name))
		if len(val) < 6 {
			continue
		}
		if _, ok := seen[val]; ok {
			continue
		}
		seen[val] = struct{}{}
		secrets = append(secrets, val)
	}
	return secrets
}

type aiFallbackTracker struct {
	secrets []string
	status  store.AIRunStatus
	index   map[string]int
}

func newAIFallbackTracker(base store.AIRunStatus, secrets []string) *aiFallbackTracker {
	return &aiFallbackTracker{
		secrets: secrets,
		status:  base.ConfigOnly(),
		index:   make(map[string]int),
	}
}

func (t *aiFallbackTracker) recordError(operation, provider string, err error) {
	if err == nil {
		return
	}
	t.recordSanitized(operation, provider, summarize.SanitizeError(err, t.secrets...))
}

func (t *aiFallbackTracker) recordSanitized(operation, provider, msg string) {
	operation = strings.TrimSpace(operation)
	if operation == "" {
		operation = "ai"
	}
	provider = strings.TrimSpace(provider)
	clean := summarize.SanitizeErrorString(msg, t.secrets...)
	if clean == "" {
		clean = "provider error"
	}
	t.status.FallbackCount++
	t.status.LastFallbackError = clean

	key := operation + "\x00" + provider
	if idx, ok := t.index[key]; ok {
		t.status.Fallbacks[idx].Count++
		t.status.Fallbacks[idx].LastError = clean
		return
	}
	t.index[key] = len(t.status.Fallbacks)
	t.status.Fallbacks = append(t.status.Fallbacks, store.AIFallbackDiagnostic{
		Operation: operation,
		Provider:  provider,
		Count:     1,
		LastError: clean,
	})
}

func (t *aiFallbackTracker) snapshot() store.AIRunStatus {
	out := t.status
	if len(t.status.Fallbacks) > 0 {
		out.Fallbacks = append([]store.AIFallbackDiagnostic(nil), t.status.Fallbacks...)
	}
	return out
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

func (p *Pipeline) tryStart() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running {
		return false
	}
	p.running = true
	return true
}

func (p *Pipeline) tryStartIf(ctx context.Context, shouldRun func(context.Context) (bool, error)) (bool, error) {
	if shouldRun == nil {
		return false, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running {
		return false, nil
	}
	triggered, err := shouldRun(ctx)
	if err != nil || !triggered {
		return false, err
	}
	p.running = true
	return true, nil
}

func (p *Pipeline) finishRun() {
	p.mu.Lock()
	p.running = false
	p.mu.Unlock()
}

// RunOnce executes a full ingest -> filter -> rescore -> cluster -> summarize cycle for today's daily edition.
func (p *Pipeline) RunOnce(ctx context.Context) (RunStats, error) {
	if !p.tryStart() {
		return RunStats{}, ErrAlreadyRunning
	}
	defer p.finishRun()
	return p.runOnceLocked(ctx, true)
}

// RunIfTriggered checks whether an ingestion run is already active; if idle, it invokes shouldRun(ctx)
// while holding p.mu and executes a full ingestion pass only when shouldRun returns true.
// Because p.mu is held only across state checks and shouldRun (never across the ingestion pass itself),
// concurrent RunOnce callers wait briefly for shouldRun rather than failing with ErrAlreadyRunning
// on an idle poll, while busy runs still skip immediately without invoking shouldRun.
func (p *Pipeline) RunIfTriggered(ctx context.Context, shouldRun func(context.Context) (bool, error)) (RunStats, bool, error) {
	started, err := p.tryStartIf(ctx, shouldRun)
	if err != nil || !started {
		return RunStats{}, false, err
	}
	defer p.finishRun()
	stats, err := p.runOnceLocked(ctx, false)
	return stats, true, err
}

func (p *Pipeline) runOnceLocked(ctx context.Context, markRunning bool) (stats RunStats, err error) {
	wallStart := time.Now()
	now := p.now()
	editionDate := now.Format("2006-01-02")
	aiTracker := newAIFallbackTracker(p.ConfiguredAIStatus(), p.configuredSecrets())
	stats = RunStats{
		EditionDate: editionDate,
		AIStatus:    aiTracker.snapshot(),
	}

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
			aiSnap := aiTracker.snapshot()
			stats.AIStatus = aiSnap
			stats.AIFallbacks = aiSnap.FallbackCount
			rec := store.LastRunStats{
				CompletedAt:             p.now().UTC(),
				EditionDate:             stats.EditionDate,
				StoriesBuilt:            stats.StoriesBuilt,
				ArticlesIngest:          stats.ArticlesIngest,
				RecentArticlesEvaluated: stats.RecentArticlesEvaluated,
				EligibleArticles:        stats.EligibleArticles,
				PriorArticlesSkipped:    stats.PriorArticlesSkipped,
				PriorStoriesSkipped:     stats.PriorStoriesSkipped,
				ClustersBeforeSelection: stats.ClustersBeforeSelection,
				DroppedByCaps:           stats.DroppedByCaps,
				SourcesOK:               stats.SourcesFetched,
				SourcesNotModified:      stats.SourcesNotModified,
				SourcesBackedOff:        stats.SourcesBackedOff,
				SourcesFailed:           stats.SourcesFailed,
				PaywalledSkip:           stats.PaywalledSkip,
				FetchErrorSkip:          stats.FetchErrorSkip,
				SummariesReused:         stats.SummariesReused,
				DurationMs:              stats.Duration.Milliseconds(),
				AI:                      &aiSnap,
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
	log.Printf("starting ingest for edition %s (%d enabled sources)", editionDate, len(sources))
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

	activeEmbedder := p.Embedder
	var interestVecs map[string][]float32
	if activeEmbedder != nil && len(interestTree) > 0 {
		var embErr error
		interestVecs, embErr = p.ensureInterestEmbeddings(ctx, activeEmbedder, interestTree)
		if embErr != nil {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			log.Printf("warning: embedding provider %s unavailable (%v); falling back to keyword + Jaccard pipeline", activeEmbedder.Name(), embErr)
			aiTracker.recordError("embed", activeEmbedder.Name(), embErr)
			activeEmbedder = nil
			interestVecs = nil
		}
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
	retainZeroMatch := activeEmbedder != nil && len(interestVecs) > 0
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
			analyzed[idx] = p.analyzeCandidate(ctx, detector, c.source, c.item, interestTree, retainZeroMatch)
		}(i, cand)
	}
	pageWG.Wait()
	if ctx.Err() != nil {
		return stats, ctx.Err()
	}

	if activeEmbedder != nil {
		if embErr := p.enrichAnalyzedWithEmbeddings(ctx, activeEmbedder, analyzed, interestTree, interestVecs); embErr != nil {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			log.Printf("warning: embedding provider %s unavailable during ingest (%v); falling back to keyword + Jaccard pipeline", activeEmbedder.Name(), embErr)
			aiTracker.recordError("embed", activeEmbedder.Name(), embErr)
			activeEmbedder = nil
			interestVecs = nil
			for i := range analyzed {
				if analyzed[i].article != nil && !analyzed[i].keywordMatched {
					analyzed[i].article = nil
				}
			}
		}
	}

	// Step 3: persist results sequentially into storage.
	// Retain extracted full text transiently in memory for the current run's
	// summarization pass without persisting copyrighted copies in SQLite.
	sourceUpsertFailed := make(map[int64]bool)
	transientTextByID := make(map[int64]string)
	transientTextByURL := make(map[string]string)
	transientFetched := make(map[string]bool)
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
		artID, err := p.Store.UpsertArticle(ctx, *a.article)
		if err != nil {
			sourceUpsertFailed[candidates[i].source.ID] = true
			log.Printf("upsert article %q: %v", a.article.CanonicalURL, err)
			continue
		}
		if p.Cfg.Ingest.FetchArticlePages {
			transientFetched[a.article.CanonicalURL] = true
		}
		if a.analysisText != "" {
			if artID > 0 && len(a.analysisText) > len(transientTextByID[artID]) {
				transientTextByID[artID] = a.analysisText
			}
			if len(a.analysisText) > len(transientTextByURL[a.article.CanonicalURL]) {
				transientTextByURL[a.article.CanonicalURL] = a.analysisText
			}
		}
		if activeEmbedder != nil && len(a.embedding) > 0 && !a.embeddingCached {
			if embErr := p.Store.UpsertArticleEmbedding(ctx, store.ArticleEmbedding{
				ArticleID:   artID,
				Model:       activeEmbedder.Name(),
				ContentHash: a.article.ContentHash,
				Dimensions:  len(a.embedding),
				Vector:      embed.EncodeVector(a.embedding),
			}); embErr != nil {
				log.Printf("warning: save embedding for article %d: %v", artID, embErr)
			}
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
	activeRecent := make([]store.Article, 0, len(recentAll))
	for i := range recentAll {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		art := recentAll[i]
		if detector.IsBlockedURL(art.CanonicalURL) || detector.IsBlockedURL(art.OriginalURL) {
			_ = p.Store.MarkArticlePaywalled(ctx, art.CanonicalURL)
			continue
		}
		activeRecent = append(activeRecent, art)
	}

	var articleVecs map[int64][]float32
	if activeEmbedder != nil && len(activeRecent) > 0 {
		var embErr error
		articleVecs, embErr = p.ensureArticleEmbeddings(ctx, activeEmbedder, activeRecent)
		if embErr != nil {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			log.Printf("warning: embedding provider %s unavailable during rescore (%v); falling back to keyword + Jaccard pipeline", activeEmbedder.Name(), embErr)
			aiTracker.recordError("embed", activeEmbedder.Name(), embErr)
			activeEmbedder = nil
			interestVecs = nil
			articleVecs = nil
		}
	}

	var eligible []store.Article
	for i := range activeRecent {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		art := activeRecent[i]
		body := art.FullText
		if len(body) < len(art.Excerpt) {
			body = art.Excerpt
		}
		hasFullBody := art.FullText != ""
		if t := transientTextByID[art.ID]; len(t) > len(body) {
			body = t
			hasFullBody = true
		}
		if t := transientTextByURL[art.CanonicalURL]; len(t) > len(body) {
			body = t
			hasFullBody = true
		}
		var semOpts *topics.SemanticOptions
		vec := articleVecs[art.ID]
		if activeEmbedder != nil && len(vec) > 0 && len(interestVecs) > 0 {
			semOpts = &topics.SemanticOptions{
				ArticleEmbedding:   vec,
				InterestEmbeddings: interestVecs,
				Threshold:          p.Cfg.Embeddings.TopicThreshold,
			}
		}
		m := p.scoreTopics(art.Title, body, interestTree, semOpts)
		matchedTopics := m.MatchedPaths
		relevanceScore := m.Score

		// When an article was ingested in an earlier pass without persisted full text
		// (AllowCopy=false) and was not re-fetched in this pass (e.g. conditional 304),
		// re-scoring against only the short RSS excerpt would wipe valid body matches to 0.
		// Preserve still-active, non-excluded topic matches from the original full-text
		// pass unless the current rescore produces an equal or stronger real interest match.
		if !hasFullBody && art.RelevanceScore > 0 && len(art.MatchedTopics) > 0 {
			preserved := topics.FilterActiveMatchedPaths(art.Title, body, art.MatchedTopics, interestTree)
			if len(preserved) > 0 {
				preservedScore := art.RelevanceScore
				if len(preserved) < len(art.MatchedTopics) {
					preservedScore = art.RelevanceScore * float64(len(preserved)) / float64(len(art.MatchedTopics))
					if art.RelevanceScore >= p.Cfg.Edition.MinRelevanceScore && p.Cfg.Edition.MinRelevanceScore > 0 && preservedScore < p.Cfg.Edition.MinRelevanceScore {
						preservedScore = p.Cfg.Edition.MinRelevanceScore
					}
				}
				isGeneralFallback := len(interestTree) > 0 && m.PrimaryTopic == "General" && len(m.MatchedPaths) == 1
				effectiveScore := relevanceScore
				if isGeneralFallback {
					effectiveScore = 0
				}
				if effectiveScore < preservedScore {
					if isGeneralFallback {
						matchedTopics = preserved
					} else {
						matchedTopics = mergeTopicPaths(preserved, matchedTopics)
					}
					relevanceScore = preservedScore
				}
			}
		}

		art.MatchedTopics = matchedTopics
		art.RelevanceScore = relevanceScore
		_ = p.Store.UpdateArticleTopics(ctx, art.ID, art.MatchedTopics, art.RelevanceScore)
		if art.RelevanceScore >= p.Cfg.Edition.MinRelevanceScore {
			if activeEmbedder != nil && len(vec) > 0 {
				art.Embedding = vec
			}
			eligible = append(eligible, art)
		}
	}
	stats.RecentArticlesEvaluated = len(activeRecent)
	stats.EligibleArticles = len(eligible)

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
	semanticDedupThreshold := 0.0
	if activeEmbedder != nil {
		semanticDedupThreshold = p.Cfg.Embeddings.DedupThreshold
		if math.IsNaN(semanticDedupThreshold) || semanticDedupThreshold <= 0 || semanticDedupThreshold > 1 {
			semanticDedupThreshold = 0.82
		}
		modelName := activeEmbedder.Name()
		for i := range priorStories {
			if priorStories[i].EmbeddingModel != modelName || len(priorStories[i].EmbeddingBlob) == 0 {
				continue
			}
			if vec, decErr := embed.DecodeVector(priorStories[i].EmbeddingBlob); decErr == nil && len(vec) > 0 {
				priorStories[i].Embedding = vec
			}
		}
	}

	dedupRes := dedup.ClusterArticlesCrossDay(eligible, dedup.PriorHistory{
		ArticleIDs:    priorArticleIDs,
		ContentHashes: priorContentHashes,
		Stories:       priorStories,
	}, dedup.CrossDayOptions{
		SimilarityThreshold: p.Cfg.Edition.DedupSimilarity,
		SemanticThreshold:   semanticDedupThreshold,
		MinUpdateArticles:   p.Cfg.Edition.MinUpdateArticles,
	})
	stats.PriorArticlesSkipped = dedupRes.SkippedPriorArticles
	stats.PriorStoriesSkipped = dedupRes.SkippedPriorStories
	stats.ClustersBeforeSelection = len(dedupRes.Clusters)

	type pendingAIUsage struct {
		clusterKey string
		usage      store.AIUsage
	}
	var pendingUsages []pendingAIUsage
	appendUsage := func(operation, clusterKey, providerSpec string, promptTokens, completionTokens int, costUSD float64, costKnown bool) {
		prov, model := summarize.SplitProviderModel(providerSpec)
		if prov == "" || prov == "extractive" {
			return
		}
		pendingUsages = append(pendingUsages, pendingAIUsage{
			clusterKey: clusterKey,
			usage: store.AIUsage{
				CreatedAt:        p.now().UTC(),
				Operation:        operation,
				Provider:         prov,
				Model:            model,
				PromptTokens:     promptTokens,
				CompletionTokens: completionTokens,
				CostUSD:          costUSD,
				CostKnown:        costKnown,
			},
		})
	}
	flushPendingUsages := func(storyIDByKey map[string]int64) {
		if p.Store == nil || len(pendingUsages) == 0 {
			return
		}
		recCtx := ctx
		var cancel context.CancelFunc
		if recCtx.Err() != nil {
			recCtx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
		}
		for _, item := range pendingUsages {
			u := item.usage
			if item.clusterKey != "" {
				if id, ok := storyIDByKey[item.clusterKey]; ok && id > 0 {
					idCopy := id
					u.StoryID = &idCopy
				}
			}
			if _, recErr := p.Store.RecordAIUsage(recCtx, u); recErr != nil {
				if u.StoryID != nil {
					// A concurrent story deletion (e.g. DeleteSource) can invalidate the FK;
					// retry without StoryID so the billable usage record is never lost.
					u.StoryID = nil
					if _, retryErr := p.Store.RecordAIUsage(recCtx, u); retryErr == nil {
						continue
					}
				}
				log.Printf("warning: record ai_usage for %s:%s: %v", u.Provider, u.Model, recErr)
			}
		}
		pendingUsages = nil
	}

	maxStoriesPerDay := p.Cfg.Edition.MaxStoriesPerDay
	if maxStoriesPerDay <= 0 {
		maxStoriesPerDay = 25
	}
	clusters, topicsRanked, rankErr := SelectBalancedClustersWithRanker(
		ctx,
		dedupRes.Clusters,
		interestTree,
		p.Cfg.Edition.MaxStoriesPerInterest,
		maxStoriesPerDay,
		RankSelectionOptions{
			Ranker:                   p.Ranker,
			MaxCandidatesPerInterest: p.Cfg.Edition.AIRanking.MaxCandidatesPerInterest,
			Concurrency:              concurrency,
			OnUsage: func(res rank.Result) {
				appendUsage(store.AIUsageOpRank, "", res.Provider, res.PromptTokens, res.CompletionTokens, res.CostUSD, res.CostKnown)
			},
			OnFallback: func(provider, _ string, rankErr error) {
				aiTracker.recordError(store.AIUsageOpRank, provider, rankErr)
			},
		},
	)
	stats.TopicsRanked = topicsRanked
	if rankErr != nil {
		flushPendingUsages(nil)
		return stats, rankErr
	}
	if len(dedupRes.Clusters) > len(clusters) {
		stats.DroppedByCaps = len(dedupRes.Clusters) - len(clusters)
	}

	existingEd, err := p.Store.GetEdition(ctx, editionDate)
	if err != nil {
		flushPendingUsages(nil)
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
	targetDetailLevel := summarize.TargetDetailLevel(p.Summarizer)
	if targetDetailLevel == "" {
		targetDetailLevel = config.NormalizeDetailLevel(p.Cfg.Summarizer.DetailLevel)
	}

	clusterKeys := make([]string, len(clusters))
	inputHashes := make([]string, len(clusters))
	cacheMiss := make([]bool, len(clusters))
	for i, cl := range clusters {
		key := cl.Key
		if key == "" {
			key = store.ClusterKeyFromArticles(cl.Articles)
		}
		clusterKeys[i] = key
		inputHashes[i] = summarize.SummaryInputHashWithDetail(cl.PrimaryTopic, cl.Articles, targetDetailLevel)
		if cached, ok := cachedByKey[key]; !ok || !canReuseCachedSummary(cached, inputHashes[i], targetProvider) {
			cacheMiss[i] = true
		}
	}

	if err := p.hydrateMissingTransientTexts(ctx, detector, clusters, cacheMiss, transientTextByID, transientTextByURL, transientFetched); err != nil {
		flushPendingUsages(nil)
		return stats, err
	}

	stories := make([]store.Story, 0, len(clusters))
	articleTotal := 0
	updatesBuilt := 0
	for i, cl := range clusters {
		if ctx.Err() != nil {
			flushPendingUsages(nil)
			return stats, ctx.Err()
		}
		clusterKey := clusterKeys[i]
		inputHash := inputHashes[i]

		var sum summarize.Summary
		if !cacheMiss[i] {
			cached := cachedByKey[clusterKey]
			sum = summarize.Summary{
				Title:            cached.Title,
				Brief:            cached.BriefSummary,
				Detailed:         cached.DetailedSummary,
				Provider:         cached.Provider,
				PromptTokens:     cached.PromptTokens,
				CompletionTokens: cached.CompletionTokens,
				CostUSD:          cached.CostUSD,
				CostKnown:        cached.CostKnown,
			}
			stats.SummariesReused++
		} else {
			sumArticles := prepareSummaryArticles(cl.Articles, transientTextByID, transientTextByURL)
			var err error
			sum, err = p.Summarizer.Summarize(ctx, cl.PrimaryTopic, sumArticles)
			if sum.FailedUsage != nil {
				fu := sum.FailedUsage
				failedKey := clusterKey
				if err != nil {
					failedKey = ""
				}
				appendUsage(store.AIUsageOpSummarize, failedKey, fu.Provider, fu.PromptTokens, fu.CompletionTokens, fu.CostUSD, fu.CostKnown)
			}
			if err != nil {
				if sum.PromptTokens > 0 || sum.CompletionTokens > 0 {
					appendUsage(store.AIUsageOpSummarize, "", sum.Provider, sum.PromptTokens, sum.CompletionTokens, sum.CostUSD, sum.CostKnown)
				}
				if ctx.Err() != nil {
					flushPendingUsages(nil)
					return stats, ctx.Err()
				}
				log.Printf("summarize story %q: %v", cl.Articles[0].Title, err)
				aiTracker.recordError(store.AIUsageOpSummarize, targetProvider, err)
				continue
			}
			if sum.FallbackFrom != "" {
				aiTracker.recordSanitized(store.AIUsageOpSummarize, sum.FallbackFrom, sum.FallbackErr)
			}
			appendUsage(store.AIUsageOpSummarize, clusterKey, sum.Provider, sum.PromptTokens, sum.CompletionTokens, sum.CostUSD, sum.CostKnown)
		}
		var storyEmbBlob []byte
		var storyEmbModel string
		if activeEmbedder != nil && len(cl.Embedding) > 0 {
			storyEmbBlob = embed.EncodeVector(cl.Embedding)
			storyEmbModel = activeEmbedder.Name()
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
			PromptTokens:        sum.PromptTokens,
			CompletionTokens:    sum.CompletionTokens,
			CostUSD:             sum.CostUSD,
			CostKnown:           sum.CostKnown,
			IsUpdate:            cl.IsUpdate,
			PreviousEditionDate: cl.PreviousEditionDate,
			ClusterSignature:    cl.Signature,
			EmbeddingBlob:       storyEmbBlob,
			EmbeddingModel:      storyEmbModel,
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
		flushPendingUsages(nil)
		return stats, fmt.Errorf("save edition: %w", err)
	}
	if len(pendingUsages) > 0 {
		storyIDByKey, loadErr := p.Store.GetEditionStoryIDs(ctx, editionDate)
		if loadErr != nil {
			log.Printf("warning: load saved story IDs for edition %s: %v", editionDate, loadErr)
		}
		flushPendingUsages(storyIDByKey)
	}

	// Prune old unreferenced articles (> 30 days) to keep storage compact.
	if _, err := p.Store.PruneOldArticles(ctx, now.UTC().Add(-30*24*time.Hour)); err != nil {
		log.Printf("prune old articles: %v", err)
	}

	stats.UpdateStoriesBuilt = updatesBuilt
	stats.StoriesBuilt = len(stories)
	stats.AIStatus = aiTracker.snapshot()
	stats.AIFallbacks = stats.AIStatus.FallbackCount
	stats.Duration = time.Since(wallStart)
	return stats, nil
}

type analyzedItem struct {
	article         *store.Article
	analysisText    string
	keywordMatched  bool
	embedding       []float32
	embeddingCached bool
	paywalled       string
	fetchErr        bool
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

func (p *Pipeline) analyzeCandidate(ctx context.Context, detector *paywall.Detector, src store.Source, item ingest.FeedItem, interestTree []store.Interest, retainZeroMatch bool) analyzedItem {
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
	excerpt := chooseArticleExcerpt(item.Excerpt, analysisText)

	match := p.scoreTopics(item.Title, analysisText, interestTree, nil)
	if match.Score == 0 && !retainZeroMatch {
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
	return analyzedItem{
		article:        art,
		analysisText:   analysisText,
		keywordMatched: match.Score > 0,
	}
}

func mergeTopicPaths(primary, extra []string) []string {
	seen := make(map[string]struct{}, len(primary)+len(extra))
	out := make([]string, 0, len(primary)+len(extra))
	for _, p := range primary {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, p := range extra {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

func isBoilerplateExcerpt(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" || lower == "comments" || lower == "discussion" || lower == "read more" {
		return true
	}
	if strings.HasPrefix(lower, "article url:") && strings.Contains(lower, "comments url:") {
		return true
	}
	return false
}

// chooseArticleExcerpt returns a concise (<= 400-rune) excerpt for metadata, dedup,
// and ranking without storing full copyrighted text. It replaces empty or low-signal
// aggregator boilerplate excerpts (e.g. Lobste.rs "Comments" or hnrss.org "Article URL: ...")
// with a truncated lead snippet from analysisText when richer text was extracted.
func chooseArticleExcerpt(feedExcerpt, analysisText string) string {
	ex := strings.TrimSpace(feedExcerpt)
	analysis := strings.TrimSpace(analysisText)
	if ex == "" {
		return ingest.Truncate(analysis, 400)
	}
	if analysis == "" {
		return ex
	}
	candidate := ingest.Truncate(analysis, 400)
	if isBoilerplateExcerpt(candidate) {
		return ex
	}
	if isBoilerplateExcerpt(ex) {
		return candidate
	}
	if len([]rune(ex)) < 40 && len([]rune(candidate)) > len([]rune(ex)) {
		return candidate
	}
	return ex
}

func canReuseCachedSummary(cached store.Story, inputHash, targetProvider string) bool {
	return cached.SummaryInputHash != "" &&
		cached.SummaryInputHash == inputHash &&
		targetProvider != "" &&
		cached.Provider == targetProvider &&
		strings.TrimSpace(cached.BriefSummary) != ""
}

const maxOnTheFlySummaryFetches = 5

// hydrateMissingTransientTexts concurrently fetches extracted text (bounded by
// Ingest.Concurrency) for cache-miss cluster articles that were ingested in an
// earlier run and have no persisted FullText. Extracted text is kept strictly in
// memory in transientByID/transientByURL and never persisted to SQLite.
func (p *Pipeline) hydrateMissingTransientTexts(
	ctx context.Context,
	detector *paywall.Detector,
	clusters []dedup.Cluster,
	cacheMiss []bool,
	transientByID map[int64]string,
	transientByURL map[string]string,
	fetchedURLs map[string]bool,
) error {
	if !p.Cfg.Ingest.FetchArticlePages || p.Fetcher == nil {
		return nil
	}

	var toFetch []store.Article
	for ci, cl := range clusters {
		if !cacheMiss[ci] {
			continue
		}
		perCluster := 0
		for _, a := range cl.Articles {
			if perCluster >= maxOnTheFlySummaryFetches {
				break
			}
			if a.FullText != "" {
				continue
			}
			if a.ID > 0 && len(transientByID[a.ID]) > 0 {
				continue
			}
			if len(transientByURL[a.CanonicalURL]) > 0 {
				continue
			}
			if fetchedURLs[a.CanonicalURL] {
				continue
			}
			fetchedURLs[a.CanonicalURL] = true
			toFetch = append(toFetch, a)
			perCluster++
		}
	}
	if len(toFetch) == 0 {
		return nil
	}

	concurrency := p.Cfg.Ingest.Concurrency
	if concurrency < 1 {
		concurrency = 1
	}
	extracted := make([]string, len(toFetch))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i, art := range toFetch {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(idx int, a store.Article) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			txt, err := p.fetchTransientText(ctx, detector, a)
			if err == nil {
				extracted[idx] = txt
			}
		}(i, art)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	for i, a := range toFetch {
		txt := extracted[i]
		if txt == "" {
			continue
		}
		if len(txt) > len(transientByURL[a.CanonicalURL]) {
			transientByURL[a.CanonicalURL] = txt
		}
		if a.ID > 0 && len(txt) > len(transientByID[a.ID]) {
			transientByID[a.ID] = txt
		}
	}
	return nil
}

// prepareSummaryArticles returns a shallow copy of articles hydrated with transient
// extracted full text (in memory only, never persisted to SQLite) for summarization.
func prepareSummaryArticles(
	articles []store.Article,
	transientByID map[int64]string,
	transientByURL map[string]string,
) []store.Article {
	out := make([]store.Article, len(articles))
	copy(out, articles)
	for i := range out {
		a := &out[i]
		if a.ID > 0 {
			if txt := transientByID[a.ID]; len(txt) > len(a.FullText) && len(txt) > len(a.TransientText) {
				a.TransientText = txt
			}
		}
		if txt := transientByURL[a.CanonicalURL]; len(txt) > len(a.FullText) && len(txt) > len(a.TransientText) {
			a.TransientText = txt
		}
	}
	return out
}

func (p *Pipeline) fetchTransientText(ctx context.Context, detector *paywall.Detector, art store.Article) (string, error) {
	fetchURL := strings.TrimSpace(art.OriginalURL)
	if fetchURL == "" {
		fetchURL = strings.TrimSpace(art.CanonicalURL)
	}
	if fetchURL == "" {
		return "", nil
	}
	if detector != nil && (detector.IsBlockedURL(fetchURL) || detector.IsBlockedURL(art.CanonicalURL)) {
		return "", nil
	}
	body, code, finalURL, err := p.Fetcher.Get(ctx, fetchURL)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	canonical := art.CanonicalURL
	if finalURL != "" {
		if detector != nil && detector.IsBlockedURL(finalURL) {
			return "", nil
		}
		canonical = ingest.CanonicalizeURL(finalURL)
	}
	if err != nil {
		return "", nil
	}
	if detector == nil {
		return "", nil
	}
	verdict := detector.Analyze(canonical, code, string(body), art.License, art.AllowCopy)
	if verdict.Status != paywall.StatusFree {
		return "", nil
	}
	return verdict.ExtractedText, nil
}

func (p *Pipeline) scoreTopics(title, body string, interestTree []store.Interest, sem *topics.SemanticOptions) topics.MatchResult {
	m := topics.MatchWithEmbeddings(title, body, interestTree, sem)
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

func collectEnabledInterests(nodes []store.Interest, out *[]store.Interest) {
	for _, n := range nodes {
		if !n.Enabled {
			continue
		}
		*out = append(*out, n)
		collectEnabledInterests(n.Children, out)
	}
}

func (p *Pipeline) ensureInterestEmbeddings(ctx context.Context, emb embed.Embedder, tree []store.Interest) (map[string][]float32, error) {
	var enabled []store.Interest
	collectEnabledInterests(tree, &enabled)
	if len(enabled) == 0 {
		return nil, nil
	}

	modelName := emb.Name()
	cached, err := p.Store.ListInterestEmbeddings(ctx, modelName)
	if err != nil {
		return nil, err
	}

	vecs := make(map[string][]float32, len(enabled))
	type pendingNode struct {
		node store.Interest
		hash string
		text string
	}
	var missing []pendingNode
	for _, node := range enabled {
		text := embed.InterestText(node.Path, node.Keywords)
		hash := embed.TextHash(text)
		if c, ok := cached[node.ID]; ok && c.TextHash == hash {
			if vec, decErr := embed.DecodeVector(c.Vector); decErr == nil && len(vec) > 0 {
				vecs[node.Path] = vec
				continue
			}
		}
		missing = append(missing, pendingNode{node: node, hash: hash, text: text})
	}

	if len(missing) > 0 {
		texts := make([]string, len(missing))
		for i, m := range missing {
			texts[i] = m.text
		}
		computed, err := emb.Embed(ctx, texts)
		if err != nil {
			return nil, err
		}
		if len(computed) != len(missing) {
			return nil, fmt.Errorf("embedder %s returned %d vectors for %d interests", modelName, len(computed), len(missing))
		}
		for i, m := range missing {
			vec := computed[i]
			vecs[m.node.Path] = vec
			if m.node.ID > 0 {
				if saveErr := p.Store.UpsertInterestEmbedding(ctx, store.InterestEmbedding{
					InterestID: m.node.ID,
					Model:      modelName,
					TextHash:   m.hash,
					Dimensions: len(vec),
					Vector:     embed.EncodeVector(vec),
				}); saveErr != nil {
					log.Printf("warning: save interest embedding for %q: %v", m.node.Path, saveErr)
				}
			}
		}
	}
	return vecs, nil
}

func (p *Pipeline) enrichAnalyzedWithEmbeddings(
	ctx context.Context,
	emb embed.Embedder,
	analyzed []analyzedItem,
	interestTree []store.Interest,
	interestVecs map[string][]float32,
) error {
	var urls []string
	seenURL := make(map[string]struct{})
	for _, a := range analyzed {
		if a.article == nil {
			continue
		}
		if _, ok := seenURL[a.article.CanonicalURL]; !ok {
			seenURL[a.article.CanonicalURL] = struct{}{}
			urls = append(urls, a.article.CanonicalURL)
		}
	}
	if len(urls) == 0 {
		return nil
	}

	cachedByURL, err := p.Store.GetArticleEmbeddingsByCanonicalURL(ctx, urls, emb.Name())
	if err != nil {
		return err
	}

	type batchGroup struct {
		text    string
		indices []int
	}
	var groups []batchGroup
	groupByKey := make(map[string]int)

	for i := range analyzed {
		art := analyzed[i].article
		if art == nil {
			continue
		}
		if c, ok := cachedByURL[art.CanonicalURL]; ok && c.ContentHash == art.ContentHash {
			if vec, decErr := embed.DecodeVector(c.Vector); decErr == nil && len(vec) > 0 {
				analyzed[i].embedding = vec
				analyzed[i].embeddingCached = true
				continue
			}
		}
		key := art.CanonicalURL + "\x00" + art.ContentHash
		if gIdx, ok := groupByKey[key]; ok {
			groups[gIdx].indices = append(groups[gIdx].indices, i)
			continue
		}
		groupByKey[key] = len(groups)
		groups = append(groups, batchGroup{
			text:    embed.ArticleText(art.Title, art.Excerpt, analyzed[i].analysisText),
			indices: []int{i},
		})
	}

	if len(groups) > 0 {
		texts := make([]string, len(groups))
		for i, g := range groups {
			texts[i] = g.text
		}
		computed, err := emb.Embed(ctx, texts)
		if err != nil {
			return err
		}
		if len(computed) != len(groups) {
			return fmt.Errorf("embedder %s returned %d vectors for %d candidates", emb.Name(), len(computed), len(groups))
		}
		for i, g := range groups {
			for _, idx := range g.indices {
				analyzed[idx].embedding = computed[i]
			}
		}
	}

	if len(interestVecs) > 0 {
		for i := range analyzed {
			art := analyzed[i].article
			if art == nil {
				continue
			}
			var semOpts *topics.SemanticOptions
			if len(analyzed[i].embedding) > 0 {
				semOpts = &topics.SemanticOptions{
					ArticleEmbedding:   analyzed[i].embedding,
					InterestEmbeddings: interestVecs,
					Threshold:          p.Cfg.Embeddings.TopicThreshold,
				}
			}
			match := p.scoreTopics(art.Title, analyzed[i].analysisText, interestTree, semOpts)
			if match.Score == 0 {
				analyzed[i].article = nil
				continue
			}
			art.MatchedTopics = match.MatchedPaths
			art.RelevanceScore = match.Score
		}
	}
	return nil
}

func (p *Pipeline) ensureArticleEmbeddings(ctx context.Context, emb embed.Embedder, articles []store.Article) (map[int64][]float32, error) {
	if len(articles) == 0 {
		return nil, nil
	}
	modelName := emb.Name()
	ids := make([]int64, len(articles))
	for i, a := range articles {
		ids[i] = a.ID
	}
	cached, err := p.Store.GetArticleEmbeddings(ctx, ids, modelName)
	if err != nil {
		return nil, err
	}

	vecs := make(map[int64][]float32, len(articles))
	var missing []store.Article
	for _, a := range articles {
		if c, ok := cached[a.ID]; ok && c.ContentHash == a.ContentHash {
			if vec, decErr := embed.DecodeVector(c.Vector); decErr == nil && len(vec) > 0 {
				vecs[a.ID] = vec
				continue
			}
		}
		missing = append(missing, a)
	}

	if len(missing) > 0 {
		texts := make([]string, len(missing))
		for i, a := range missing {
			texts[i] = embed.ArticleText(a.Title, a.Excerpt, a.FullText)
		}
		computed, err := emb.Embed(ctx, texts)
		if err != nil {
			return nil, err
		}
		if len(computed) != len(missing) {
			return nil, fmt.Errorf("embedder %s returned %d vectors for %d articles", modelName, len(computed), len(missing))
		}
		for i, a := range missing {
			vec := computed[i]
			vecs[a.ID] = vec
			if saveErr := p.Store.UpsertArticleEmbedding(ctx, store.ArticleEmbedding{
				ArticleID:   a.ID,
				Model:       modelName,
				ContentHash: a.ContentHash,
				Dimensions:  len(vec),
				Vector:      embed.EncodeVector(vec),
			}); saveErr != nil {
				log.Printf("warning: save embedding for article %d: %v", a.ID, saveErr)
			}
		}
	}
	return vecs, nil
}
