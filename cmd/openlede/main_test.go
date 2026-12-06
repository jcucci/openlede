package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/schedule"
	"github.com/jcucci/openlede/internal/store"
	"github.com/jcucci/openlede/internal/web"
)

// TestSplitContainerRemoteRefreshEndToEnd simulates the two-container Docker / Portainer setup:
//   - aggregator container (`openlede daemon`): polls SQLite and runs pipeline on demand
//   - web container (`openlede serve`, Pipeline == nil): enqueues refresh_requested on POST /ingest
//
// Both open separate *store.Store handles against the same WAL SQLite file with zero HTTP link.
func TestSplitContainerRemoteRefreshEndToEnd(t *testing.T) {
	now := time.Now().UTC()

	var feedSrv *httptest.Server
	feedSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Homelab Wire</title>
<item>
  <title>Self-hosted Docker homelab guide simplifies Portainer stacks</title>
  <link>%s/homelab-story</link>
  <description>A practical guide to running lightweight Go and SQLite services in Portainer.</description>
  <pubDate>%s</pubDate>
</item>
</channel></rss>`, feedSrv.URL, now.Add(-30*time.Minute).Format(time.RFC1123Z))
		case "/homelab-story":
			fmt.Fprint(w, `<html><body><article><p>Running lightweight Docker stacks with SQLite WAL coordination simplifies homelab operations in Portainer.</p></article></body></html>`)
		case "/failing.xml":
			http.Error(w, "temporary outage", http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer feedSrv.Close()

	dbPath := filepath.Join(t.TempDir(), "openlede.db")

	cfg := config.Default()
	cfg.Storage.SQLitePath = dbPath
	cfg.Schedule.Interval = "6h"
	cfg.Schedule.RunImmediately = false
	cfg.Sources = []config.SourceConfig{
		{Name: "Homelab Wire", URL: feedSrv.URL + "/feed.xml"},
		{Name: "Flaky Feed", URL: feedSrv.URL + "/failing.xml"},
	}
	cfg.Interests = []config.InterestConfig{
		{Name: "Technology > Self-Hosting", Keywords: []string{"docker", "portainer", "sqlite", "homelab"}, Weight: 1.5},
	}

	// Container 1: aggregator store & daemon loop.
	stAgg, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open aggregator store: %v", err)
	}
	defer stAgg.Close()
	if err := stAgg.SeedFromConfig(context.Background(), cfg); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	// Container 2: web store & HTTP server with Pipeline == nil.
	stWeb, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open web store: %v", err)
	}
	defer stWeb.Close()

	sched, err := schedule.NewInterval(6*time.Hour, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	pipe := pipeline.New(cfg, stAgg)
	pipe.Fetcher.AllowPrivateNetworks = true

	daemonCtx, cancelDaemon := context.WithCancel(context.Background())
	daemonDone := make(chan struct{})
	go func() {
		defer close(daemonDone)
		runLoopWithPollInterval(daemonCtx, stAgg, pipe, sched, false, 20*time.Millisecond)
	}()

	webSrv, err := web.NewServer("OpenLede Homelab", stWeb, nil, context.Background(), nil)
	if err != nil {
		cancelDaemon()
		<-daemonDone
		t.Fatalf("NewServer: %v", err)
	}
	handler := webSrv.Handler()

	// Wait until aggregator has published its initial SchedulerState.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st, _ := stWeb.GetSchedulerState(context.Background()); st != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// User clicks "Refresh Edition" in the web container.
	postReq := httptest.NewRequest(http.MethodPost, "/ingest", nil)
	postReq.Header.Set("Sec-Fetch-Site", "same-origin")
	postRec := httptest.NewRecorder()
	handler.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusSeeOther || postRec.Header().Get("Location") != "/?status=refresh_queued" {
		cancelDaemon()
		<-daemonDone
		t.Fatalf("POST /ingest expected 303 -> /?status=refresh_queued, got %d %q", postRec.Code, postRec.Header().Get("Location"))
	}

	// Poll until aggregator completes the remote refresh and persists LastRunStats + edition.
	var lastRun *store.LastRunStats
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		lr, err := stWeb.GetLastRunStats(context.Background())
		req, _ := stWeb.GetRefreshRequest(context.Background())
		if err == nil && lr != nil && req == nil {
			lastRun = lr
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if lastRun == nil {
		cancelDaemon()
		<-daemonDone
		t.Fatalf("timed out waiting for aggregator to process remote refresh request")
	}
	if lastRun.StoriesBuilt != 1 || lastRun.SourcesOK != 1 || lastRun.SourcesFailed != 1 {
		cancelDaemon()
		<-daemonDone
		t.Fatalf("unexpected LastRunStats: %+v", lastRun)
	}

	// Verify Web UI renders the newly built story, last-run stats, and next scheduled run.
	homeRec := httptest.NewRecorder()
	handler.ServeHTTP(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if homeRec.Code != http.StatusOK {
		t.Fatalf("GET / returned %d", homeRec.Code)
	}
	homeBody := homeRec.Body.String()
	for _, want := range []string{
		"Self-hosted Docker homelab guide simplifies Portainer stacks",
		"1 story, 1 source ok, 1 failed",
		"1 story built",
		"Next edition:",
		"Next scheduled run:",
	} {
		if !strings.Contains(homeBody, want) {
			t.Errorf("expected GET / body to contain %q", want)
		}
	}

	// Verify /healthz reports both next_run_at and last_run.
	healthRec := httptest.NewRecorder()
	handler.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var health map[string]any
	if err := json.Unmarshal(healthRec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if health["status"] != "ok" || health["next_run_at"] == nil || health["last_run"] == nil {
		t.Errorf("expected status, next_run_at, and last_run in /healthz, got %+v", health)
	}

	// Graceful shutdown clears scheduler state while preserving last_run_stats.
	cancelDaemon()
	select {
	case <-daemonDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for aggregator graceful shutdown")
	}

	if schedState, err := stWeb.GetSchedulerState(context.Background()); err != nil || schedState != nil {
		t.Errorf("expected scheduler_state cleared on shutdown, got (%+v, %v)", schedState, err)
	}
	if persisted, err := stWeb.GetLastRunStats(context.Background()); err != nil || persisted == nil || persisted.StoriesBuilt != 1 {
		t.Errorf("expected last_run_stats preserved after shutdown, got (%+v, %v)", persisted, err)
	}
}

func TestPortainerStackZeroHostConfigFiles(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "portainer", "stack.yml"))
	if err != nil {
		t.Fatalf("read deploy/portainer/stack.yml: %v", err)
	}

	var stack struct {
		Services map[string]struct {
			Image       string            `yaml:"image"`
			Command     []string          `yaml:"command"`
			Volumes     []string          `yaml:"volumes"`
			Ports       []string          `yaml:"ports"`
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
		Volumes map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(raw, &stack); err != nil {
		t.Fatalf("parse deploy/portainer/stack.yml: %v", err)
	}

	agg, ok := stack.Services["aggregator"]
	if !ok {
		t.Fatal("missing aggregator service in deploy/portainer/stack.yml")
	}
	webSvc, ok := stack.Services["web"]
	if !ok {
		t.Fatal("missing web service in deploy/portainer/stack.yml")
	}
	if _, ok := stack.Volumes["openlede-data"]; !ok {
		t.Fatal("missing named volume openlede-data in deploy/portainer/stack.yml")
	}
	if len(agg.Ports) != 0 {
		t.Errorf("aggregator should not publish any HTTP control port, got ports=%v", agg.Ports)
	}
	for name, svc := range stack.Services {
		for _, v := range svc.Volumes {
			if strings.HasPrefix(v, ".") || strings.HasPrefix(v, "/") {
				t.Errorf("service %q mounts host path %q; Portainer stack must require zero host config files", name, v)
			}
		}
	}
	if agg.Environment["OPENLEDE_DB"] != "/data/openlede.db" || webSvc.Environment["OPENLEDE_DB"] != "/data/openlede.db" {
		t.Errorf("both aggregator and web must share OPENLEDE_DB=/data/openlede.db")
	}

	// Verify the bundled config.example.yaml referenced by aggregator loads cleanly.
	cfg, err := config.Load(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("config.example.yaml failed to load: %v", err)
	}
	if len(cfg.Sources) == 0 || len(cfg.Interests) == 0 {
		t.Errorf("expected starter sources and interests in config.example.yaml, got %d sources / %d interests", len(cfg.Sources), len(cfg.Interests))
	}
}

type cliRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn cliRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func TestCLISourceAddDiscoveryAndSSRF(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head><link rel="alternate" type="application/atom+xml" href="/blog/atom.xml"></head></html>`)
		case "/blog/atom.xml":
			w.Header().Set("Content-Type", "application/atom+xml")
			fmt.Fprint(w, `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><title>CLI Blog</title></feed>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer siteSrv.Close()

	f := ingest.NewFetcher("TestCLI", 5*time.Second)
	f.AllowPrivateNetworks = true

	var out bytes.Buffer
	if err := runSourceAdd(ctx, st, f, &out, "", siteSrv.URL+"/", "CC-BY-4.0", true); err != nil {
		t.Fatalf("runSourceAdd(discovery): %v", err)
	}
	if !strings.Contains(out.String(), "discovered feed "+siteSrv.URL+"/blog/atom.xml") {
		t.Errorf("expected discovery output, got %q", out.String())
	}

	sources, err := st.ListSources(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sources[0].Name != "CLI Blog" || sources[0].URL != siteSrv.URL+"/blog/atom.xml" || sources[0].Kind != "atom" || !sources[0].AllowFullCopy {
		t.Fatalf("unexpected source saved by CLI add: %+v", sources)
	}

	// SSRF check: discovered loopback feed is blocked when AllowPrivateNetworks is false.
	var secretHits atomic.Int32
	secretSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secretHits.Add(1)
		fmt.Fprint(w, `<rss version="2.0"><channel><title>Secret</title></channel></rss>`)
	}))
	defer secretSrv.Close()

	strictFetcher := ingest.NewFetcher("TestCLI", 5*time.Second)
	origTransport := strictFetcher.Client.Transport
	strictFetcher.Client.Transport = cliRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "public.example" {
			body := fmt.Sprintf(`<html><head><link rel="alternate" type="application/rss+xml" href="%s/secret.xml"></head></html>`, secretSrv.URL)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/html"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		}
		return origTransport.RoundTrip(req)
	})

	err = runSourceAdd(ctx, st, strictFetcher, &out, "", "https://public.example/", "", false)
	if !errors.Is(err, ingest.ErrBlockedAddress) {
		t.Errorf("expected ErrBlockedAddress from CLI source add SSRF test, got %v", err)
	}
	if secretHits.Load() != 0 {
		t.Errorf("secret server must never be contacted, got %d hits", secretHits.Load())
	}
}

func TestCLISourceImportAndExport(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := st.AddSource(ctx, store.Source{
		Name:    "Seeded Feed",
		URL:     "https://seeded.example/rss.xml",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	opmlInput := `<?xml version="1.0" encoding="UTF-8"?>
<opml version="2.0">
  <head><title>CLI Import</title></head>
  <body>
    <outline text="Seeded Dup" xmlUrl="https://seeded.example/rss.xml"/>
    <outline text="New Feed" xmlUrl="https://new.example/feed.xml"/>
    <outline text="Invalid" xmlUrl="ftp://bad.example/feed.xml"/>
  </body>
</opml>`

	var importOut bytes.Buffer
	if err := runSourceImport(ctx, st, strings.NewReader(opmlInput), &importOut); err != nil {
		t.Fatalf("runSourceImport: %v", err)
	}
	if !strings.Contains(importOut.String(), "imported 1 sources (1 duplicates skipped, 1 invalid URLs ignored)") {
		t.Errorf("unexpected CLI import output: %q", importOut.String())
	}

	var exportOut bytes.Buffer
	if err := runSourceExport(ctx, st, "OpenLede CLI", &exportOut); err != nil {
		t.Fatalf("runSourceExport: %v", err)
	}
	parsed, err := ingest.ParseOPML(exportOut.Bytes())
	if err != nil {
		t.Fatalf("ParseOPML(CLI export): %v", err)
	}
	if len(parsed.Entries) != 2 {
		t.Fatalf("expected 2 exported sources, got %d: %+v", len(parsed.Entries), parsed.Entries)
	}

	// Oversized CLI OPML input returns explicit size-limit error instead of truncating.
	oversized := bytes.Repeat([]byte("a"), maxOPMLCLIBytes+1)
	if err := runSourceImport(ctx, st, bytes.NewReader(oversized), &importOut); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
		t.Errorf("expected explicit size-limit error for oversized CLI OPML, got %v", err)
	}
}

func TestCLISourceAddWithAdapterKind(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	lemmySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/post/list" && r.URL.Query().Get("community_name") == "golang" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"posts":[{"post":{"id":1,"name":"Go Post","url":"https://go.dev/blog/1"},"creator":{"name":"alice"}}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer lemmySrv.Close()

	f := ingest.NewFetcher("TestCLI", 5*time.Second)
	f.AllowPrivateNetworks = true

	var out bytes.Buffer
	if err := runSourceAddWithKind(ctx, st, f, &out, "", lemmySrv.URL+"/c/golang", "lemmy", "", false); err != nil {
		t.Fatalf("runSourceAddWithKind(lemmy): %v", err)
	}
	if !strings.Contains(out.String(), "[lemmy]") {
		t.Errorf("expected CLI output to include [lemmy], got %q", out.String())
	}

	sources, err := st.ListSources(ctx, false)
	if err != nil || len(sources) != 1 {
		t.Fatalf("expected 1 source, got %+v err=%v", sources, err)
	}
	if sources[0].Kind != ingest.SourceKindLemmy || !strings.HasPrefix(sources[0].Name, "!golang@") {
		t.Errorf("unexpected saved Lemmy source: %+v", sources[0])
	}

	// Unknown kind fails with ErrUnknownSourceKind.
	if err := runSourceAddWithKind(ctx, st, f, &out, "", lemmySrv.URL+"/c/golang", "bogus-kind", "", false); !errors.Is(err, ingest.ErrUnknownSourceKind) {
		t.Errorf("expected ErrUnknownSourceKind, got %v", err)
	}

	// SSRF protection blocks loopback when AllowPrivateNetworks is false.
	strictFetcher := ingest.NewFetcher("TestCLI", 5*time.Second)
	if err := runSourceAddWithKind(ctx, st, strictFetcher, &out, "", lemmySrv.URL+"/c/golang", "lemmy", "", false); !errors.Is(err, ingest.ErrBlockedAddress) {
		t.Errorf("expected ErrBlockedAddress, got %v", err)
	}
}

func TestLoadAppZeroConfigSingleUserSQLite(t *testing.T) {
	// Run inside an empty temp dir with no config.yaml and no driver/auth env vars.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tmpDir := t.TempDir()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	dbPath := filepath.Join(tmpDir, "single-user.db")
	t.Setenv("OPENLEDE_CONFIG", "")
	t.Setenv("OPENLEDE_STORAGE_DRIVER", "")
	t.Setenv("OPENLEDE_DB", dbPath)

	cfg, repo, err := loadApp("", true)
	if err != nil {
		t.Fatalf("loadApp zero-config single-user failed: %v", err)
	}
	defer repo.Close()

	if cfg.Storage.Driver != store.DriverSQLite {
		t.Errorf("expected default driver %q, got %q", store.DriverSQLite, cfg.Storage.Driver)
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Errorf("expected SQLite file created at %q: %v", dbPath, err)
	}

	// Unsupported driver surfaces a clear error without silent fallback.
	t.Setenv("OPENLEDE_STORAGE_DRIVER", "postgres")
	if _, _, err := loadApp("", false); !errors.Is(err, store.ErrUnsupportedDriver) {
		t.Errorf("expected ErrUnsupportedDriver when OPENLEDE_STORAGE_DRIVER=postgres, got %v", err)
	}
}

func TestDaemonStartupRunImmediatelyNotSkippedByRefreshPoll(t *testing.T) {
	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>Startup Wire</title></channel></rss>`)
	}))
	defer feedSrv.Close()

	// Run multiple iterations to exercise startup scheduling vs. immediate refresh polling under SQLite SetMaxOpenConns(1).
	for i := 0; i < 5; i++ {
		dbPath := filepath.Join(t.TempDir(), fmt.Sprintf("openlede-%d.db", i))
		cfg := config.Default()
		cfg.Storage.SQLitePath = dbPath
		cfg.Schedule.Interval = "6h"
		cfg.Schedule.RunImmediately = true
		cfg.Sources = []config.SourceConfig{{Name: "Startup Wire", URL: feedSrv.URL + "/feed.xml"}}
		cfg.Interests = []config.InterestConfig{{Name: "Tech", Keywords: []string{"linux"}}}

		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatalf("iter %d: open store: %v", i, err)
		}
		if err := st.SeedFromConfig(context.Background(), cfg); err != nil {
			_ = st.Close()
			t.Fatalf("iter %d: seed config: %v", i, err)
		}

		sched, err := schedule.NewInterval(6*time.Hour, time.UTC)
		if err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		pipe := pipeline.New(cfg, st)
		pipe.Fetcher.AllowPrivateNetworks = true

		daemonCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runLoopWithPollInterval(daemonCtx, st, pipe, sched, true, 5*time.Millisecond)
		}()

		var lastRun *store.LastRunStats
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			lr, lrErr := st.GetLastRunStats(context.Background())
			if lrErr == nil && lr != nil {
				lastRun = lr
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("iter %d: timed out waiting for daemon shutdown", i)
		}
		_ = st.Close()

		if lastRun == nil {
			t.Fatalf("iter %d: startup run_immediately ingest did not run (likely skipped by refresh poll race)", i)
		}
		if lastRun.SourcesOK != 1 {
			t.Fatalf("iter %d: expected SourcesOK=1, got %+v", i, lastRun)
		}
	}
}
