package dedup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jcucci/openlede/internal/embed"
	"github.com/jcucci/openlede/internal/store"
)

func TestClusterArticlesAndShouldPrefer(t *testing.T) {
	now := time.Now().UTC()

	// Exact duplicate hash: open-licensed copy MUST win over longer non-copy excerpt.
	openCopy := store.Article{
		ID:             1,
		SourceName:     "Wikinews",
		CanonicalURL:   "https://en.wikinews.org/wiki/ab",
		Title:          "All Blacks defeat Ireland at Eden Park in rugby test",
		Excerpt:        "Short excerpt",
		FullText:       "Full CC-BY article body.",
		AllowCopy:      true,
		ContentHash:    "samehash",
		MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
		RelevanceScore: 8.5,
		PublishedAt:    now,
	}
	nonCopyLongerExcerpt := store.Article{
		ID:             2,
		SourceName:     "Mirror",
		CanonicalURL:   "https://mirror.example/ab",
		Title:          "All Blacks defeat Ireland at Eden Park in rugby test",
		Excerpt:        "Much longer excerpt without full copy permission that must not replace the open copy",
		AllowCopy:      false,
		ContentHash:    "samehash",
		MatchedTopics:  []string{"Sports"},
		RelevanceScore: 8.5,
		PublishedAt:    now.Add(-5 * time.Minute),
	}
	corroborating := store.Article{
		ID:             3,
		SourceName:     "BBC Sport",
		CanonicalURL:   "https://bbc.co.uk/sport/rugby/2",
		Title:          "All Blacks beat Ireland at Eden Park in dramatic rugby test",
		Excerpt:        "The All Blacks edged Ireland 24-21 at Eden Park with a late penalty.",
		ContentHash:    "hash2",
		MatchedTopics:  []string{"Sports"}, // tied score should NOT overwrite leader's PrimaryTopic
		RelevanceScore: 8.5,
		PublishedAt:    now.Add(-10 * time.Minute),
	}
	distinct := store.Article{
		ID:             4,
		SourceName:     "Lobste.rs",
		CanonicalURL:   "https://lobste.rs/linux-wayland",
		Title:          "Linux 6.19 kernel improves Wayland frame pacing",
		Excerpt:        "New DRM scheduling patches cut display latency on desktop Linux.",
		ContentHash:    "hash3",
		MatchedTopics:  []string{"Technology > Linux & Self-Hosting"},
		RelevanceScore: 5.0,
		PublishedAt:    now.Add(-20 * time.Minute),
	}

	clusters := ClusterArticles([]store.Article{openCopy, nonCopyLongerExcerpt, corroborating, distinct}, 0.38)
	if len(clusters) != 2 {
		t.Fatalf("expected 2 clusters, got %d", len(clusters))
	}
	if clusters[0].PrimaryTopic != "Sports > Rugby > NZ All Blacks" {
		t.Errorf("expected leader PrimaryTopic preserved on tie, got %q", clusters[0].PrimaryTopic)
	}
	if len(clusters[0].Articles) != 2 {
		t.Fatalf("expected 2 unique articles in first cluster, got %d", len(clusters[0].Articles))
	}
	if !clusters[0].Articles[0].AllowCopy {
		t.Error("expected open-copy article to win exact-hash dedup over longer non-copy excerpt")
	}
	if clusters[0].Signature == "" {
		t.Error("expected non-empty cluster signature")
	}
}

func TestClusterArticlesCrossDay(t *testing.T) {
	day1 := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	day2 := day1.Add(24 * time.Hour)

	day1Art1 := store.Article{
		ID:             10,
		SourceName:     "RNZ Sport",
		CanonicalURL:   "https://rnz.co.nz/ab-ireland",
		Title:          "All Blacks defeat Ireland at Eden Park in rugby thriller",
		Excerpt:        "New Zealand All Blacks held off Ireland 24-21 in Auckland.",
		ContentHash:    "hash-d1-a1",
		MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
		RelevanceScore: 8.5,
		PublishedAt:    day1,
	}
	day1Art2 := store.Article{
		ID:             11,
		SourceName:     "BBC Sport",
		CanonicalURL:   "https://bbc.co.uk/ab-ireland",
		Title:          "All Blacks beat Ireland at Eden Park in dramatic rugby test",
		Excerpt:        "All Blacks edged Ireland 24-21 at Eden Park with a late penalty.",
		ContentHash:    "hash-d1-a2",
		MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
		RelevanceScore: 8.0,
		PublishedAt:    day1.Add(10 * time.Minute),
	}

	day1Clusters := ClusterArticles([]store.Article{day1Art1, day1Art2}, 0.38)
	if len(day1Clusters) != 1 {
		t.Fatalf("expected 1 day1 cluster, got %d", len(day1Clusters))
	}

	prior := PriorHistory{
		ArticleIDs: map[int64]struct{}{
			day1Art1.ID: {},
			day1Art2.ID: {},
		},
		ContentHashes: map[string]struct{}{
			day1Art1.ContentHash: {},
			day1Art2.ContentHash: {},
		},
		Stories: []store.PriorStoryRef{{
			ID:               1,
			EditionDate:      "2026-11-30",
			PrimaryTopic:     day1Clusters[0].PrimaryTopic,
			Title:            day1Art1.Title,
			BriefSummary:     day1Art1.Excerpt,
			ClusterSignature: day1Clusters[0].Signature,
		}},
	}

	t.Run("excludes verbatim carryover and exact content-hash mirror", func(t *testing.T) {
		syndicatedMirror := store.Article{
			ID:             99,
			SourceName:     "Syndication Mirror",
			CanonicalURL:   "https://mirror.example/ab-ireland",
			Title:          day1Art1.Title,
			Excerpt:        day1Art1.Excerpt,
			ContentHash:    day1Art1.ContentHash, // same content hash as yesterday
			MatchedTopics:  day1Art1.MatchedTopics,
			RelevanceScore: 8.5,
			PublishedAt:    day2,
		}
		res := ClusterArticlesCrossDay([]store.Article{day1Art1, day1Art2, syndicatedMirror}, prior, CrossDayOptions{
			SimilarityThreshold: 0.38,
			MinUpdateArticles:   2,
		})
		if len(res.Clusters) != 0 {
			t.Fatalf("expected 0 clusters for carryover + mirror, got %d", len(res.Clusters))
		}
		if res.SkippedPriorArticles != 3 {
			t.Errorf("expected 3 skipped prior articles, got %d", res.SkippedPriorArticles)
		}
	})

	t.Run("suppresses single straggler article matching prior story", func(t *testing.T) {
		straggler := store.Article{
			ID:             20,
			SourceName:     "Late Wire",
			CanonicalURL:   "https://latewire.example/ab-ireland-recap",
			Title:          "All Blacks defeat Ireland at Eden Park in rugby match recap",
			Excerpt:        "New Zealand All Blacks held off Ireland 24-21 at Eden Park.",
			ContentHash:    "hash-d2-straggler",
			MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
			RelevanceScore: 7.5,
			PublishedAt:    day2,
		}
		brandNew := store.Article{
			ID:             21,
			SourceName:     "Lobste.rs",
			CanonicalURL:   "https://lobste.rs/sqlite-wal",
			Title:          "SQLite WAL checkpoint tuning for self-hosted Go apps",
			Excerpt:        "Practical tips for low-latency embedded databases on Linux.",
			ContentHash:    "hash-d2-new",
			MatchedTopics:  []string{"Technology > Linux & Self-Hosting"},
			RelevanceScore: 5.0,
			PublishedAt:    day2,
		}
		res := ClusterArticlesCrossDay([]store.Article{day1Art1, straggler, brandNew}, prior, CrossDayOptions{
			SimilarityThreshold: 0.38,
			MinUpdateArticles:   2,
		})
		if len(res.Clusters) != 1 {
			t.Fatalf("expected only brandNew cluster, got %d", len(res.Clusters))
		}
		if res.Clusters[0].Articles[0].ID != brandNew.ID || res.Clusters[0].IsUpdate {
			t.Errorf("expected brandNew non-update cluster, got %+v", res.Clusters[0])
		}
		if res.SkippedPriorStories != 1 {
			t.Errorf("expected 1 skipped prior story, got %d", res.SkippedPriorStories)
		}
	})

	t.Run("duplicate content hashes among follow-ups do not falsely trigger update", func(t *testing.T) {
		dup1 := store.Article{
			ID:             30,
			SourceName:     "Wire A",
			CanonicalURL:   "https://wirea.example/ab-ireland-followup",
			Title:          "All Blacks defeat Ireland at Eden Park: post-match injury review",
			Excerpt:        "All Blacks and Ireland assess injuries after the 24-21 Eden Park rugby thriller.",
			ContentHash:    "hash-same-followup",
			MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
			RelevanceScore: 8.0,
			PublishedAt:    day2,
		}
		dup2 := dup1
		dup2.ID = 31
		dup2.SourceName = "Wire B"
		dup2.CanonicalURL = "https://wireb.example/ab-ireland-followup"

		res := ClusterArticlesCrossDay([]store.Article{dup1, dup2}, prior, CrossDayOptions{
			SimilarityThreshold: 0.38,
			MinUpdateArticles:   2,
		})
		if len(res.Clusters) != 0 {
			t.Fatalf("expected duplicate follow-up hashes to collapse to 1 and be suppressed, got %d clusters", len(res.Clusters))
		}
	})

	t.Run("surfaces developing story as Update when >= 2 new corroborating articles arrive", func(t *testing.T) {
		followUp1 := store.Article{
			ID:             40,
			SourceName:     "RNZ Sport",
			CanonicalURL:   "https://rnz.co.nz/ab-ireland-injury-update",
			Title:          "All Blacks beat Ireland at Eden Park: injury update after rugby test",
			Excerpt:        "All Blacks coaching staff confirm injury news after edging Ireland 24-21 at Eden Park.",
			ContentHash:    "hash-d2-fu1",
			MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
			RelevanceScore: 8.2,
			PublishedAt:    day2,
		}
		followUp2 := store.Article{
			ID:             41,
			SourceName:     "BBC Sport",
			CanonicalURL:   "https://bbc.co.uk/ab-ireland-disciplinary",
			Title:          "All Blacks defeat Ireland at Eden Park: citing review after rugby thriller",
			Excerpt:        "World Rugby reviews penalty incidents from the All Blacks 24-21 victory over Ireland at Eden Park.",
			ContentHash:    "hash-d2-fu2",
			MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
			RelevanceScore: 7.9,
			PublishedAt:    day2.Add(30 * time.Minute),
		}

		res := ClusterArticlesCrossDay([]store.Article{day1Art1, day1Art2, followUp1, followUp2}, prior, CrossDayOptions{
			SimilarityThreshold: 0.38,
			MinUpdateArticles:   2,
		})
		if len(res.Clusters) != 1 {
			t.Fatalf("expected 1 update cluster, got %d", len(res.Clusters))
		}
		cl := res.Clusters[0]
		if !cl.IsUpdate {
			t.Error("expected cluster to be marked IsUpdate=true")
		}
		if cl.PreviousEditionDate != "2026-11-30" {
			t.Errorf("expected PreviousEditionDate=2026-11-30, got %q", cl.PreviousEditionDate)
		}
		if len(cl.Articles) != 2 {
			t.Fatalf("expected only the 2 new follow-up articles in update cluster, got %d", len(cl.Articles))
		}
		for _, a := range cl.Articles {
			if a.ID == day1Art1.ID || a.ID == day1Art2.ID {
				t.Errorf("prior day article %d leaked into update cluster", a.ID)
			}
		}
		if res.UpdateStories != 1 {
			t.Errorf("expected UpdateStories=1, got %d", res.UpdateStories)
		}
	})

	t.Run("falls back to title and brief summary when legacy prior story has empty signature", func(t *testing.T) {
		legacyPrior := PriorHistory{
			Stories: []store.PriorStoryRef{{
				ID:               99,
				EditionDate:      "2026-11-29",
				PrimaryTopic:     "Sports > Rugby > NZ All Blacks",
				Title:            day1Art1.Title,
				BriefSummary:     day1Art1.Excerpt,
				ClusterSignature: "",
			}},
		}
		straggler := store.Article{
			ID:             50,
			SourceName:     "Late Outlet",
			CanonicalURL:   "https://late.example/ab",
			Title:          "All Blacks defeat Ireland at Eden Park in rugby thriller recap",
			Excerpt:        "New Zealand All Blacks held off Ireland 24-21 in Auckland.",
			ContentHash:    "hash-legacy-straggler",
			MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
			RelevanceScore: 7.0,
			PublishedAt:    day2,
		}
		res := ClusterArticlesCrossDay([]store.Article{straggler}, legacyPrior, CrossDayOptions{
			SimilarityThreshold: 0.38,
			MinUpdateArticles:   2,
		})
		if len(res.Clusters) != 0 || res.SkippedPriorStories != 1 {
			t.Fatalf("expected legacy prior story fallback to suppress straggler, got clusters=%d skipped=%d", len(res.Clusters), res.SkippedPriorStories)
		}
	})

	t.Run("collapses multi-day developing story chain into a single update thread", func(t *testing.T) {
		day3 := day2.Add(24 * time.Hour)

		day2UpdateArt := store.Article{
			ID:             60,
			SourceName:     "RNZ Sport",
			CanonicalURL:   "https://rnz.co.nz/ab-ireland-d2-update",
			Title:          "All Blacks beat Ireland at Eden Park: injury review after rugby test",
			Excerpt:        "Coaching staff review injuries and penalty calls after the All Blacks Eden Park rugby match.",
			ContentHash:    "hash-d2-chain",
			MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
			RelevanceScore: 8.1,
			PublishedAt:    day2,
		}
		day2Sig := BuildClusterSignature([]store.Article{day2UpdateArt})

		// Prior stories ordered newest edition first (Day 2 update, then Day 1 original).
		chainPrior := PriorHistory{
			ArticleIDs: map[int64]struct{}{
				day1Art1.ID:      {},
				day1Art2.ID:      {},
				day2UpdateArt.ID: {},
			},
			ContentHashes: map[string]struct{}{
				day1Art1.ContentHash:      {},
				day1Art2.ContentHash:      {},
				day2UpdateArt.ContentHash: {},
			},
			Stories: []store.PriorStoryRef{
				{
					ID:               2,
					EditionDate:      "2026-12-01",
					PrimaryTopic:     "Sports > Rugby > NZ All Blacks",
					Title:            day2UpdateArt.Title,
					BriefSummary:     day2UpdateArt.Excerpt,
					ClusterSignature: day2Sig,
				},
				{
					ID:               1,
					EditionDate:      "2026-11-30",
					PrimaryTopic:     "Sports > Rugby > NZ All Blacks",
					Title:            day1Art1.Title,
					BriefSummary:     day1Art1.Excerpt,
					ClusterSignature: day1Clusters[0].Signature,
				},
			},
		}

		// Two Day 3 articles: one closely matches Day 1's signature, the other closely matches Day 2's update.
		day3MatchDay1 := store.Article{
			ID:             70,
			SourceName:     "Wire One",
			CanonicalURL:   "https://wire1.example/ab-d3-1",
			Title:          "All Blacks defeat Ireland at Eden Park in rugby thriller: referee report",
			Excerpt:        "New Zealand All Blacks held off Ireland 24-21 in Auckland as match officials publish report.",
			ContentHash:    "hash-d3-1",
			MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
			RelevanceScore: 8.3,
			PublishedAt:    day3,
		}
		day3MatchDay2 := store.Article{
			ID:             71,
			SourceName:     "Wire Two",
			CanonicalURL:   "https://wire2.example/ab-d3-2",
			Title:          "All Blacks beat Ireland at Eden Park: injury review clears flanker",
			Excerpt:        "Coaching staff review injuries and penalty calls after the All Blacks Eden Park rugby test.",
			ContentHash:    "hash-d3-2",
			MatchedTopics:  []string{"Sports > Rugby > NZ All Blacks"},
			RelevanceScore: 8.0,
			PublishedAt:    day3.Add(15 * time.Minute),
		}

		res := ClusterArticlesCrossDay([]store.Article{day3MatchDay1, day3MatchDay2}, chainPrior, CrossDayOptions{
			SimilarityThreshold: 0.38,
			MinUpdateArticles:   2,
		})
		if len(res.Clusters) != 1 {
			t.Fatalf("expected multi-day chain follow-ups to merge into 1 update cluster, got %d", len(res.Clusters))
		}
		cl := res.Clusters[0]
		if !cl.IsUpdate || cl.PreviousEditionDate != "2026-12-01" {
			t.Errorf("expected IsUpdate=true referencing newest edition 2026-12-01, got isUpdate=%v prev=%q", cl.IsUpdate, cl.PreviousEditionDate)
		}
		if len(cl.Articles) != 2 {
			t.Fatalf("expected 2 articles in merged update cluster, got %d", len(cl.Articles))
		}
	})
}

func TestClusterKeyDeterministicRegardlessOfInputOrder(t *testing.T) {
	now := time.Now().UTC()
	a1 := store.Article{
		ID:             1,
		CanonicalURL:   "https://a.example/all-blacks",
		Title:          "All Blacks defeat Ireland at Eden Park in rugby thriller",
		Excerpt:        "New Zealand All Blacks held off Ireland 24-21 in Auckland.",
		ContentHash:    "hash-1",
		MatchedTopics:  []string{"Sports"},
		RelevanceScore: 5.0,
		PublishedAt:    now,
	}
	a2 := store.Article{
		ID:             2,
		CanonicalURL:   "https://b.example/all-blacks",
		Title:          "All Blacks beat Ireland at Eden Park in dramatic rugby test",
		Excerpt:        "All Blacks edged Ireland 24-21 at Eden Park with a late penalty.",
		ContentHash:    "hash-2",
		MatchedTopics:  []string{"Sports"},
		RelevanceScore: 5.0,
		PublishedAt:    now,
	}

	c1 := ClusterArticles([]store.Article{a1, a2}, 0.38)
	c2 := ClusterArticles([]store.Article{a2, a1}, 0.38)
	if len(c1) != 1 || len(c2) != 1 {
		t.Fatalf("expected 1 cluster in both orders, got %d and %d", len(c1), len(c2))
	}
	if c1[0].Key == "" {
		t.Fatal("expected non-empty Cluster.Key")
	}
	if c1[0].Key != c2[0].Key {
		t.Errorf("expected identical Cluster.Key across input orderings, got %q vs %q", c1[0].Key, c2[0].Key)
	}
}

func TestCosineClusteringWithMockEmbeddingServers(t *testing.T) {
	now := time.Now().UTC()

	// Two articles describing the exact same event with completely different phrasing (near-zero Jaccard overlap),
	// plus one unrelated article.
	baseArticles := []store.Article{
		{
			ID:             1,
			SourceName:     "Outlet A",
			CanonicalURL:   "https://a.example/rates",
			Title:          "Central bank hikes benchmark interest rate by 50 basis points",
			Excerpt:        "Policymakers lifted borrowing costs to curb persistent consumer price inflation.",
			ContentHash:    "hash-rates-1",
			MatchedTopics:  []string{"Economy"},
			RelevanceScore: 5.0,
			PublishedAt:    now,
		},
		{
			ID:             2,
			SourceName:     "Outlet B",
			CanonicalURL:   "https://b.example/rates",
			Title:          "Monetary authority raises lending charge half a percentage point",
			Excerpt:        "Governors tightened credit conditions amid elevated household living expenses.",
			ContentHash:    "hash-rates-2",
			MatchedTopics:  []string{"Economy"},
			RelevanceScore: 4.5,
			PublishedAt:    now.Add(-5 * time.Minute),
		},
		{
			ID:             3,
			SourceName:     "Outlet C",
			CanonicalURL:   "https://c.example/telescope",
			Title:          "Deep space observatory captures exoplanet atmosphere spectrum",
			Excerpt:        "Astronomers detected water vapor signatures around a distant dwarf star.",
			ContentHash:    "hash-space-1",
			MatchedTopics:  []string{"Science"},
			RelevanceScore: 4.0,
			PublishedAt:    now.Add(-10 * time.Minute),
		},
	}

	// Baseline: without embeddings, paraphrased articles stay in separate clusters (3 total).
	lexicalOnly := ClusterArticles(baseArticles, 0.38)
	if len(lexicalOnly) != 3 {
		t.Fatalf("expected 3 clusters under Jaccard-only mode, got %d", len(lexicalOnly))
	}

	vectorForText := func(text string) []float32 {
		lower := strings.ToLower(text)
		switch {
		case strings.Contains(lower, "central bank"):
			return []float32{0.96, 0.28, 0}
		case strings.Contains(lower, "monetary authority"):
			return []float32{0.94, 0.34, 0}
		default:
			return []float32{0, 0, 1.0}
		}
	}

	// Mock Ollama /api/embed server.
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		vecs := make([][]float32, len(req.Input))
		for i, s := range req.Input {
			vecs[i] = vectorForText(s)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": vecs})
	}))
	defer ollamaSrv.Close()

	// Mock OpenAI-compatible /v1/embeddings server.
	openaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, len(req.Input))
		for i, s := range req.Input {
			data[i] = map[string]any{"index": i, "embedding": vectorForText(s)}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer openaiSrv.Close()

	providers := []struct {
		name     string
		embedder embed.Embedder
	}{
		{"ollama", &embed.OllamaEmbedder{Endpoint: ollamaSrv.URL, Model: "nomic-embed-text", Client: ollamaSrv.Client()}},
		{"openai", &embed.OpenAIEmbedder{Endpoint: openaiSrv.URL + "/v1", Model: "text-embedding-3-small", APIKey: "k", Client: openaiSrv.Client()}},
	}

	for _, prov := range providers {
		t.Run(prov.name, func(t *testing.T) {
			arts := append([]store.Article(nil), baseArticles...)
			texts := make([]string, len(arts))
			for i, a := range arts {
				texts[i] = embed.ArticleText(a.Title, a.Excerpt, a.FullText)
			}
			vecs, err := prov.embedder.Embed(context.Background(), texts)
			if err != nil {
				t.Fatalf("%s embed failed: %v", prov.name, err)
			}
			for i := range arts {
				arts[i].Embedding = vecs[i]
			}

			clusters := ClusterArticlesWithOptions(arts, ClusterOptions{
				SimilarityThreshold: 0.38,
				SemanticThreshold:   0.85,
			})
			if len(clusters) != 2 {
				t.Fatalf("expected 2 clusters with cosine clustering, got %d", len(clusters))
			}
			if len(clusters[0].Articles) != 2 {
				t.Fatalf("expected 2 paraphrased articles merged into first cluster, got %d", len(clusters[0].Articles))
			}
			if len(clusters[0].Embedding) != 3 {
				t.Errorf("expected cluster centroid embedding of dim 3, got %v", clusters[0].Embedding)
			}
			if len(clusters[1].Articles) != 1 || clusters[1].Articles[0].ID != 3 {
				t.Errorf("expected unrelated astronomy article isolated in second cluster, got %+v", clusters[1].Articles)
			}
		})
	}
}

func TestCrossDaySemanticDeduplicationAndUpdate(t *testing.T) {
	day1 := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	day2 := day1.Add(24 * time.Hour)

	prior := PriorHistory{
		Stories: []store.PriorStoryRef{{
			ID:               1,
			EditionDate:      "2026-11-30",
			PrimaryTopic:     "Economy",
			Title:            "Central bank hikes benchmark interest rate by 50 basis points",
			BriefSummary:     "Policymakers lifted borrowing costs to curb inflation.",
			ClusterSignature: BuildClusterSignature([]store.Article{{Title: "Central bank hikes benchmark interest rate by 50 basis points"}}),
			Embedding:        []float32{0.96, 0.28, 0},
		}},
	}

	// Single paraphrased Day 2 straggler with zero keyword overlap is suppressed via cosine similarity.
	straggler := store.Article{
		ID:             10,
		CanonicalURL:   "https://late.example/rates",
		Title:          "Monetary authority lifts lending charge half a percentage point",
		Excerpt:        "Governors tightened credit conditions yesterday.",
		ContentHash:    "hash-d2-straggler",
		MatchedTopics:  []string{"Economy"},
		RelevanceScore: 4.5,
		PublishedAt:    day2,
		Embedding:      []float32{0.95, 0.31, 0},
	}
	suppressed := ClusterArticlesCrossDay([]store.Article{straggler}, prior, CrossDayOptions{
		SimilarityThreshold: 0.38,
		SemanticThreshold:   0.85,
		MinUpdateArticles:   2,
	})
	if len(suppressed.Clusters) != 0 || suppressed.SkippedPriorStories != 1 {
		t.Fatalf("expected paraphrased straggler suppressed cross-day, got clusters=%d skipped=%d", len(suppressed.Clusters), suppressed.SkippedPriorStories)
	}

	// Two paraphrased Day 2 follow-ups resurface as an Update referencing 2026-11-30.
	followUp2 := store.Article{
		ID:             11,
		CanonicalURL:   "https://late2.example/rates",
		Title:          "Bond markets slide following credit tightening decision",
		Excerpt:        "Sovereign yields jumped after borrowing costs rose.",
		ContentHash:    "hash-d2-fu2",
		MatchedTopics:  []string{"Economy"},
		RelevanceScore: 4.2,
		PublishedAt:    day2.Add(time.Hour),
		Embedding:      []float32{0.94, 0.34, 0},
	}
	res := ClusterArticlesCrossDay([]store.Article{straggler, followUp2}, prior, CrossDayOptions{
		SimilarityThreshold: 0.38,
		SemanticThreshold:   0.85,
		MinUpdateArticles:   2,
	})
	if len(res.Clusters) != 1 || !res.Clusters[0].IsUpdate || res.Clusters[0].PreviousEditionDate != "2026-11-30" {
		t.Fatalf("expected 1 cross-day update cluster referencing 2026-11-30, got %+v", res.Clusters)
	}
}
