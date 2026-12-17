package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/ingest"
	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/schedule"
	"github.com/jcucci/openlede/internal/store"
	"github.com/jcucci/openlede/internal/web"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "run":
		err = cmdRun(args)
	case "ingest":
		err = cmdIngest(args)
	case "daemon":
		err = cmdDaemon(args)
	case "serve":
		err = cmdServe(args)
	case "sync-config":
		err = cmdSyncConfig(args)
	case "source":
		err = cmdSource(args)
	case "user":
		err = cmdUser(args)
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		usage()
		os.Exit(1)
	}

	if err != nil {
		log.Fatalf("openlede %s: %v", cmd, err)
	}
}

func usage() {
	fmt.Println(`openlede — personal, paywall-free daily news briefing

Usage:
  openlede <command> [flags]

Commands:
  run          Run both the web UI and scheduled background aggregator (best for local use)
  ingest       Run a single ingestion + daily edition build pass and exit
  daemon       Run continuous scheduled ingestion only (for systemd / Docker aggregator container)
  serve        Serve the daily edition web UI only (for Docker web container)
  sync-config  Upsert sources & interests from config.yaml into SQLite
  source       Manage news sources via CLI (openlede source list | add | import | export)
  user         Manage family user accounts via CLI (openlede user list | add | passwd | disable | enable)

Flags (for run, ingest, daemon, serve, sync-config):
  -config <path>   Path to YAML config file (default: config.yaml if present)`)
}

func loadApp(configPath string, seed bool) (*config.Config, store.Repository, error) {
	if configPath == "" {
		if envCfg := strings.TrimSpace(os.Getenv("OPENLEDE_CONFIG")); envCfg != "" {
			configPath = envCfg
		} else if _, err := os.Stat("config.yaml"); err == nil {
			configPath = "config.yaml"
		}
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, nil, err
	}
	st, err := store.OpenFromConfig(cfg.Storage)
	if err != nil {
		return nil, nil, err
	}
	if seed {
		if err := st.SeedFromConfig(context.Background(), cfg); err != nil {
			_ = st.Close()
			return nil, nil, err
		}
	}
	return cfg, st, nil
}

func cmdSyncConfig(args []string) error {
	fs := flag.NewFlagSet("sync-config", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.yaml")
	_ = fs.Parse(args)

	cfg, st, err := loadApp(*cfgPath, false)
	if err != nil {
		return err
	}
	defer st.Close()

	if err := st.SyncFromConfig(context.Background(), cfg); err != nil {
		return err
	}
	log.Printf("synced %d sources and %d top-level interest groups from config", len(cfg.Sources), len(cfg.Interests))
	return nil
}

func cmdIngest(args []string) error {
	fs := flag.NewFlagSet("ingest", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.yaml")
	userFlag := fs.String("user", "", "optional user ID or subject to ingest (defaults to all enabled users)")
	_ = fs.Parse(args)

	cfg, st, err := loadApp(*cfgPath, true)
	if err != nil {
		return err
	}
	defer st.Close()

	sched, err := schedule.FromConfig(cfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	coord := newDaemonScheduler(cfg, st, sched)
	return coord.runIngestForUsers(ctx, *userFlag)
}

func cmdDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.yaml")
	_ = fs.Parse(args)

	cfg, st, err := loadApp(*cfgPath, true)
	if err != nil {
		return err
	}
	defer st.Close()

	sched, err := schedule.FromConfig(cfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	coord := newDaemonScheduler(cfg, st, sched)
	coord.Run(ctx, cfg.Schedule.RunImmediately, defaultRefreshPollInterval)
	return nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.yaml")
	addrFlag := fs.String("addr", "", "override listen address (e.g. :8080)")
	_ = fs.Parse(args)

	// Read-only startup: do not re-seed on serve.
	cfg, st, err := loadApp(*cfgPath, false)
	if err != nil {
		return err
	}
	defer st.Close()

	addr := cfg.Server.Addr
	if *addrFlag != "" {
		addr = *addrFlag
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv, err := web.NewServer(cfg.Server.Title, st, nil, ctx, nil)
	if err != nil {
		return err
	}
	if err := srv.ConfigureAuth(cfg.Auth); err != nil {
		return err
	}
	if cfg.Auth.Mode != "" && cfg.Auth.Mode != config.AuthModeNone {
		log.Printf("authentication enabled (mode=%s)", cfg.Auth.Mode)
	}
	srv.Fetcher = ingest.NewFetcher(cfg.Ingest.UserAgent, time.Duration(cfg.Ingest.TimeoutSeconds)*time.Second)
	srv.ConfigBlockedDomains = cfg.Paywall.EffectiveBlockedDomains()
	return serveHTTP(ctx, addr, srv.Handler())
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.yaml")
	addrFlag := fs.String("addr", "", "override listen address (e.g. :8080)")
	_ = fs.Parse(args)

	cfg, st, err := loadApp(*cfgPath, true)
	if err != nil {
		return err
	}
	defer st.Close()

	addr := cfg.Server.Addr
	if *addrFlag != "" {
		addr = *addrFlag
	}

	sched, err := schedule.FromConfig(cfg)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Clear any stale "running" flag from a prior unclean exit and persist the initial schedule
	// before starting the HTTP server so the first page load shows accurate state without racing.
	coord := newDaemonScheduler(cfg, st, sched)
	coord.PrepareInitialState(ctx)

	defaultPipe := coord.PipelineForUser(store.DefaultUserID)
	var bgWG sync.WaitGroup
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		coord.Run(ctx, cfg.Schedule.RunImmediately, 0)
	}()

	srv, err := web.NewServer(cfg.Server.Title, st, defaultPipe, ctx, &bgWG)
	if err != nil {
		stop()
		bgWG.Wait()
		return err
	}
	if err := srv.ConfigureAuth(cfg.Auth); err != nil {
		stop()
		bgWG.Wait()
		return err
	}
	if cfg.Auth.Mode != "" && cfg.Auth.Mode != config.AuthModeNone {
		log.Printf("authentication enabled (mode=%s)", cfg.Auth.Mode)
	}
	srv.PipelineForUser = coord.PipelineForUser
	serveErr := serveHTTP(ctx, addr, srv.Handler())
	stop()
	// Wait for scheduler and any in-flight manual refresh before closing storage.
	bgWG.Wait()
	return serveErr
}

func cmdSource(args []string) error {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "Usage: openlede source [list | add -url <url> [-kind <kind>] [-name <name>] [-license <lic>] [-allow-copy] | import [-file] <path|-> | export [-out <path>]]")
		os.Exit(1)
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		fs := flag.NewFlagSet("source list", flag.ExitOnError)
		cfgPath := fs.String("config", "", "path to config.yaml")
		_ = fs.Parse(rest)

		_, st, err := loadApp(*cfgPath, false)
		if err != nil {
			return err
		}
		defer st.Close()

		sources, err := st.ListSources(context.Background(), false)
		if err != nil {
			return err
		}
		for _, src := range sources {
			status := "enabled"
			if !src.Enabled {
				status = "paused"
			}
			kind := ingest.NormalizeSourceKind(src.Kind)
			health := src.HealthStatus()
			if src.ConsecutiveFailures > 0 {
				fmt.Printf("[%d] %-24s %-15s %-8s %-8s (%d failures) %s\n", src.ID, src.Name, kind, status, health, src.ConsecutiveFailures, src.URL)
			} else {
				fmt.Printf("[%d] %-24s %-15s %-8s %-8s %s\n", src.ID, src.Name, kind, status, health, src.URL)
			}
		}
		return nil

	case "add":
		fs := flag.NewFlagSet("source add", flag.ExitOnError)
		cfgPath := fs.String("config", "", "path to config.yaml")
		name := fs.String("name", "", "source display name (auto-filled from source if omitted)")
		rawURL := fs.String("url", "", "feed, website, or adapter source URL")
		kind := fs.String("kind", ingest.SourceKindAuto, "source adapter kind (auto, rss, atom, jsonfeed, reddit, lemmy, github-releases, mastodon, bluesky)")
		license := fs.String("license", "", "optional content license (e.g. CC-BY-4.0)")
		allowCopy := fs.Bool("allow-copy", false, "allow storing local full-text copies")
		_ = fs.Parse(rest)

		cfg, st, err := loadApp(*cfgPath, true)
		if err != nil {
			return err
		}
		defer st.Close()

		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()

		fetcher := ingest.NewFetcher(cfg.Ingest.UserAgent, time.Duration(cfg.Ingest.TimeoutSeconds)*time.Second)
		return runSourceAddWithKind(ctx, st, fetcher, os.Stdout, *name, *rawURL, *kind, *license, *allowCopy)

	case "import":
		fs := flag.NewFlagSet("source import", flag.ExitOnError)
		cfgPath := fs.String("config", "", "path to config.yaml")
		filePath := fs.String("file", "", "path to OPML 2.0 file (or '-' for stdin)")
		_ = fs.Parse(rest)

		target := strings.TrimSpace(*filePath)
		if target == "" && fs.NArg() > 0 {
			target = strings.TrimSpace(fs.Arg(0))
		}
		if target == "" {
			return errors.New("missing OPML file path (use -file <path> or pass <path> / '-')")
		}

		_, st, err := loadApp(*cfgPath, true)
		if err != nil {
			return err
		}
		defer st.Close()

		var r io.Reader
		if target == "-" {
			r = os.Stdin
		} else {
			f, err := os.Open(target)
			if err != nil {
				return fmt.Errorf("open OPML file %q: %w", target, err)
			}
			defer f.Close()
			r = f
		}
		return runSourceImport(context.Background(), st, r, os.Stdout)

	case "export":
		fs := flag.NewFlagSet("source export", flag.ExitOnError)
		cfgPath := fs.String("config", "", "path to config.yaml")
		outPath := fs.String("out", "", "optional output file path (writes to stdout if omitted)")
		_ = fs.Parse(rest)

		cfg, st, err := loadApp(*cfgPath, false)
		if err != nil {
			return err
		}
		defer st.Close()

		if p := strings.TrimSpace(*outPath); p != "" {
			f, err := os.Create(p)
			if err != nil {
				return fmt.Errorf("create OPML output %q: %w", p, err)
			}
			exportErr := runSourceExport(context.Background(), st, cfg.Server.Title, f)
			closeErr := f.Close()
			if exportErr != nil {
				return exportErr
			}
			if closeErr != nil {
				return fmt.Errorf("close OPML output %q: %w", p, closeErr)
			}
			return nil
		}
		return runSourceExport(context.Background(), st, cfg.Server.Title, os.Stdout)

	default:
		return fmt.Errorf("unknown source subcommand %q (expected list, add, import, or export)", sub)
	}
}

const maxOPMLCLIBytes = 10 << 20 // 10 MiB safety cap for CLI OPML import

func runSourceAdd(ctx context.Context, st store.SourceRepository, fetcher *ingest.Fetcher, out io.Writer, name, rawURL, license string, allowCopy bool) error {
	return runSourceAddWithKind(ctx, st, fetcher, out, name, rawURL, ingest.SourceKindAuto, license, allowCopy)
}

func runSourceAddWithKind(ctx context.Context, st store.SourceRepository, fetcher *ingest.Fetcher, out io.Writer, name, rawURL, kind, license string, allowCopy bool) error {
	rawURL = strings.TrimSpace(rawURL)
	if _, err := ingest.ValidateHTTPURL(rawURL); err != nil {
		return fmt.Errorf("invalid source URL: %w", err)
	}

	discovered, err := fetcher.ValidateSource(ctx, rawURL, kind)
	if err != nil {
		return fmt.Errorf("validate source %q: %w", rawURL, err)
	}

	srcName := strings.TrimSpace(name)
	if srcName == "" {
		srcName = discovered.Title
	}
	if srcName == "" {
		srcName = discovered.URL
	}

	id, err := st.AddSource(ctx, store.Source{
		Name:          srcName,
		URL:           discovered.URL,
		Kind:          discovered.Kind,
		License:       license,
		AllowFullCopy: allowCopy,
		Enabled:       true,
	})
	if err != nil {
		return err
	}
	if discovered.Discovered {
		fmt.Fprintf(out, "discovered feed %s from %s\n", discovered.URL, rawURL)
	}
	fmt.Fprintf(out, "added source #%d: %s [%s] (%s)\n", id, srcName, discovered.Kind, discovered.URL)
	return nil
}

func runSourceImport(ctx context.Context, st store.SourceRepository, in io.Reader, out io.Writer) error {
	data, err := io.ReadAll(io.LimitReader(in, maxOPMLCLIBytes+1))
	if err != nil {
		return fmt.Errorf("read OPML: %w", err)
	}
	if len(data) > maxOPMLCLIBytes {
		return fmt.Errorf("OPML input exceeds maximum size of %d bytes", maxOPMLCLIBytes)
	}
	parsed, err := ingest.ParseOPML(data)
	if err != nil {
		return err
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

	res, err := st.ImportSources(ctx, toImport)
	if err != nil {
		return err
	}
	skipped := parsed.DuplicateInFile + res.Duplicate
	invalid := parsed.InvalidURLs + res.Invalid
	fmt.Fprintf(out, "imported %d sources (%d duplicates skipped, %d invalid URLs ignored)\n", res.Added, skipped, invalid)
	return nil
}

func runSourceExport(ctx context.Context, st store.SourceRepository, siteTitle string, out io.Writer) error {
	sources, err := st.ListSources(ctx, false)
	if err != nil {
		return err
	}
	entries := make([]ingest.OPMLEntry, 0, len(sources))
	for _, src := range sources {
		entries = append(entries, ingest.OPMLEntry{
			Name: src.Name,
			URL:  src.URL,
			Kind: src.Kind,
		})
	}
	title := strings.TrimSpace(siteTitle)
	if title == "" {
		title = "OpenLede Daily"
	}
	data, err := ingest.MarshalOPML(title+" Sources", entries, time.Now().UTC())
	if err != nil {
		return err
	}
	_, err = out.Write(data)
	return err
}

func persistSchedulerState(ctx context.Context, st store.RuntimeRepository, sched *schedule.Schedule, next time.Time) {
	if err := st.SetSchedulerState(ctx, store.SchedulerState{
		Mode:      string(sched.Mode()),
		Spec:      sched.Spec(),
		Timezone:  sched.Timezone(),
		NextRunAt: next,
	}); err != nil && ctx.Err() == nil {
		log.Printf("warning: failed to persist scheduler state: %v", err)
	}
}

const (
	defaultRefreshPollInterval = 2 * time.Second
	refreshPollTimeout         = 5 * time.Second
)

func runLoop(ctx context.Context, st store.RuntimeRepository, pipe *pipeline.Pipeline, sched *schedule.Schedule, runImmediately bool) {
	runLoopWithPollInterval(ctx, st, pipe, sched, runImmediately, defaultRefreshPollInterval)
}

func runLoopWithPollInterval(
	ctx context.Context,
	st store.RuntimeRepository,
	pipe *pipeline.Pipeline,
	sched *schedule.Schedule,
	runImmediately bool,
	pollInterval time.Duration,
) {
	// In standalone daemon mode (pollInterval > 0), clear any stale "running" flag left behind
	// by an unclean previous exit while preserving any queued "pending" remote refresh request.
	// Single-process `cmdRun` (pollInterval == 0) clears this synchronously before starting HTTP.
	if pollInterval > 0 {
		_ = st.ClearRunningRefresh(ctx)
	}

	defer func() {
		clearCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = st.ClearSchedulerState(clearCtx)
		_ = st.ClearRunningRefresh(clearCtx)
	}()

	logRunResult := func(runCtx context.Context, trigger string, stats pipeline.RunStats, err error) {
		if errors.Is(err, pipeline.ErrAlreadyRunning) {
			log.Printf("%s ingest skipped: another run is already in progress", trigger)
			return
		}
		if err != nil {
			if runCtx.Err() == nil {
				log.Printf("%s ingest failed: %v", trigger, err)
			}
			return
		}
		log.Printf("edition %s updated (%s): %d stories (%d summaries cached) from %d articles (%d sources ok, %d failed, %d paywalled skipped%s) in %s",
			stats.EditionDate, trigger, stats.StoriesBuilt, stats.SummariesReused, stats.ArticlesIngest,
			stats.SourcesFetched, stats.SourcesFailed, stats.PaywalledSkip, formatFunnelLogSuffix(stats), stats.Duration.Round(time.Millisecond))
	}

	var pollWG sync.WaitGroup
	if pollInterval > 0 {
		pollWG.Add(1)
		go func() {
			defer pollWG.Done()
			pollRefreshRequests(ctx, st, pipe, pollInterval, func(runCtx context.Context, stats pipeline.RunStats, err error) {
				logRunResult(runCtx, "remote", stats, err)
			})
		}()
	}

	first := true
	onScheduled := func(next time.Time) {
		persistSchedulerState(ctx, st, sched, next)
		wait := max(time.Until(next).Round(time.Second), 0)
		if first {
			first = false
			log.Printf("scheduler started (%s); next run at %s (in %s)",
				sched.Description(), next.Format("2006-01-02 15:04:05 MST"), wait)
			return
		}
		log.Printf("next scheduled run at %s (in %s)", next.Format("2006-01-02 15:04:05 MST"), wait)
	}

	sched.Run(ctx, runImmediately, func(runCtx context.Context) {
		stats, err := pipe.RunOnce(runCtx)
		logRunResult(runCtx, "scheduled", stats, err)
	}, onScheduled)

	pollWG.Wait()
}

// pollRefreshRequests watches shared storage for on-demand refresh requests
// enqueued by the standalone web container (`openlede serve`). Claiming and running happen
// under the pipeline lock via RunIfTriggered so a claimed request can never be dropped or leak "running".
func pollRefreshRequests(
	ctx context.Context,
	st store.RuntimeRepository,
	pipe *pipeline.Pipeline,
	interval time.Duration,
	onResult func(context.Context, pipeline.RunStats, error),
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	check := func() {
		stats, ran, err := pipe.RunIfTriggered(ctx, func(claimCtx context.Context) (bool, error) {
			pollCtx, cancel := context.WithTimeout(claimCtx, refreshPollTimeout)
			defer cancel()
			claimed, claimErr := st.ClaimRefreshRequest(pollCtx)
			if claimErr != nil || !claimed {
				return false, claimErr
			}
			log.Printf("remote refresh request claimed")
			return true, nil
		})
		if !ran {
			if err != nil && ctx.Err() == nil {
				log.Printf("warning: failed to poll refresh_requested: %v", err)
			}
			return
		}
		if onResult != nil {
			onResult(ctx, stats, err)
		}
	}

	// Check once immediately so a refresh queued before startup/restart is picked up without delay.
	check()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}

func serveHTTP(ctx context.Context, addr string, handler http.Handler) error {
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		displayAddr := addr
		if strings.HasPrefix(displayAddr, ":") {
			displayAddr = "0.0.0.0" + displayAddr
		}
		log.Printf("web UI listening on http://%s", displayAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}
