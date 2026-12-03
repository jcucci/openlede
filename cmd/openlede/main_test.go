package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/jcucci/openlede/internal/config"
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
