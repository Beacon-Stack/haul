package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/beacon-stack/pulse/pkg/auth"

	"github.com/beacon-stack/haul/internal/api"
	"github.com/beacon-stack/haul/internal/api/ws"
	"github.com/beacon-stack/haul/internal/appmetrics"
	"github.com/beacon-stack/haul/internal/config"
	"github.com/beacon-stack/haul/internal/core/activity"
	"github.com/beacon-stack/haul/internal/core/category"
	"github.com/beacon-stack/haul/internal/core/tag"
	"github.com/beacon-stack/haul/internal/core/torrent"
	"github.com/beacon-stack/haul/internal/db"
	"github.com/beacon-stack/haul/internal/db/admin"
	"github.com/beacon-stack/haul/internal/events"
	"github.com/beacon-stack/haul/internal/notifications"
	"github.com/beacon-stack/haul/internal/pulse"
	"github.com/beacon-stack/haul/internal/version"
	"github.com/beacon-stack/haul/web"
	"github.com/beacon-stack/pulse/pkg/healthcheck"
	beaconlog "github.com/beacon-stack/pulse/pkg/log"
	"github.com/beacon-stack/pulse/pkg/log/plugins/file"
	"github.com/beacon-stack/pulse/pkg/log/plugins/loki"
	"github.com/beacon-stack/pulse/pkg/metrics"
	"github.com/beacon-stack/pulse/pkg/notify"
)

// sessionAdminAdapter adapts the torrent.Session to the narrow surface
// the admin/orphan_torrents diagnostic needs (just LiveHashes — orphan
// cleanup goes directly to the DB since the rows are by definition NOT
// in memory). Defined here rather than on Session itself so the admin
// package doesn't have to import core/torrent.
type sessionAdminAdapter struct{ s *torrent.Session }

func (a *sessionAdminAdapter) LiveHashes() map[string]struct{} {
	out := make(map[string]struct{})
	for _, t := range a.s.List() {
		out[t.InfoHash] = struct{}{}
	}
	return out
}

func main() {
	// "haul healthcheck" (and the wget link) answer the container health
	// check and exit; the image has no shell or wget of its own.
	healthcheck.Run(os.Args, "http://127.0.0.1:"+envOr("HAUL_SERVER_PORT", "8484")+"/health")
	cfgFile := flag.String("config", "", "path to config file")
	flag.Parse()
	startTime := time.Now()

	// Config
	cfg, err := config.Load(*cfgFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	// Logger
	// Shared module from pulse/pkg/log — gives us stdout JSON, a ring
	// buffer behind /api/v1/system/logs, and pluggable sinks (Loki,
	// file, etc.) via env vars. Stdout is always on; plugins are
	// opt-in. SetDefault so libraries that grab slog.Default see
	// the configured handler too.
	logger, logSystem := beaconlog.New(beaconlog.Config{
		Service: "haul",
		Level:   cfg.Log.Level,
		Format:  cfg.Log.Format,
	})
	// What /metrics serves. The logger is wrapped first, so every line
	// written from here on is counted by level.
	appMetrics := metrics.New(metrics.Options{App: "haul", Version: version.Version, BuildTime: version.BuildTime})
	logger = appMetrics.WrapLogger(logger)
	slog.SetDefault(logger)
	defer logSystem.Close(context.Background())

	if url := os.Getenv("BEACON_LOG_LOKI_URL"); url != "" {
		p, err := loki.New(loki.Config{
			Service:   "haul",
			URL:       url,
			TenantID:  os.Getenv("BEACON_LOG_LOKI_TENANT"),
			BasicUser: os.Getenv("BEACON_LOG_LOKI_USER"),
			BasicPass: os.Getenv("BEACON_LOG_LOKI_PASS"),
		})
		if err != nil {
			logger.Warn("loki plugin disabled", "error", err)
		} else {
			logSystem.Add(p)
			logger.Info("log sink: loki", "url", url)
		}
	}
	if path := os.Getenv("BEACON_LOG_FILE_PATH"); path != "" {
		p, err := file.New(file.Config{Path: path})
		if err != nil {
			logger.Warn("file log plugin disabled", "error", err)
		} else {
			logSystem.Add(p)
			logger.Info("log sink: file", "path", path)
		}
	}
	dockerLogs := beaconlog.NewDockerLogsReader()

	logger.Info(version.AppName+" starting",
		"version", version.Version,
		"port", cfg.Server.Port,
	)

	// API key: from the config or environment, else one kept in a file
	// beside the database, so it (and every login session, which is signed
	// with it) survives a restart.
	dataDir := filepath.Dir(cfg.Database.Path)
	if cfg.Auth.APIKey.IsEmpty() {
		key, created, err := auth.LoadOrCreateKey(filepath.Join(dataDir, "api_key"))
		if err != nil {
			logger.Error("failed to load or create the API key", "error", err)
			os.Exit(1)
		}
		cfg.Auth.APIKey = config.Secret(key)
		if created {
			logger.Info("created an API key", "file", filepath.Join(dataDir, "api_key"))
		}
	}

	// Who may use the app. Settings live in auth.json beside the database.
	gate, err := auth.Open(auth.Options{
		App:           "Haul",
		APIKey:        cfg.Auth.APIKey.Value(),
		AllowedHosts:  auth.ListFromEnv("HAUL_SERVER_ALLOWED_HOSTS"),
		LocalNetworks: auth.ListFromEnv("HAUL_AUTH_LOCAL_NETWORKS"),
	}, dataDir, auth.Settings{})
	if err != nil {
		logger.Error("failed to load login settings", "error", err)
		os.Exit(1)
	}
	switch gate.Settings().Mode() {
	case auth.RequiredEverywhere:
		logger.Info("a login is required from every address")
	case auth.RequiredOutside:
		logger.Info("the local network needs no login; other addresses log in")
	default:
		logger.Info("no login: the local network gets in, other addresses are refused")
	}

	// Database
	database, err := db.Open(cfg.Database)
	if err != nil {
		logger.Error("database connection failed", "error", err)
		os.Exit(1)
	}
	defer database.Close()

	logger.Info("database connected",
		"path", cfg.Database.Path,
	)

	if err := db.Migrate(database.SQL); err != nil {
		logger.Error("database migration failed", "error", err)
		os.Exit(1)
	}
	logger.Info("database migrations up to date")

	// Event bus
	bus := events.New(logger)
	appmetrics.CountEvents(appMetrics, bus)

	// WebSocket hub
	wsHub := ws.NewHub(logger)
	bus.Subscribe(wsHub.HandleEvent)

	// Activity history persister
	// Writes lifecycle events to torrent_events so the Activity page can
	// render history that survives restarts. Filters noisy types
	// internally; safe to subscribe even when the DB is offline.
	bus.Subscribe(activity.NewPersister(database.SQL, logger).HandleEvent)

	// Torrent session
	session, err := torrent.NewSession(cfg.Torrent, database.SQL, bus, logger)
	if err != nil {
		logger.Error("torrent session failed", "error", err)
		os.Exit(1)
	}
	defer session.Close()
	session.Instrument(appMetrics.Registerer())

	logger.Info("torrent engine started",
		"download_dir", cfg.Torrent.DownloadDir,
		"dht", cfg.Torrent.EnableDHT,
		"pex", cfg.Torrent.EnablePEX,
		"utp", cfg.Torrent.EnableUTP,
	)

	// Auto-add `.torrent` files dropped into the configured directory.
	// Empty WatchDir disables the watcher entirely.
	if cfg.Torrent.WatchDir != "" {
		if err := session.StartWatchDir(context.Background(), cfg.Torrent.WatchDir); err != nil {
			logger.Warn("watch dir startup failed; auto-add disabled", "error", err)
		}
	}

	// Pulse integration
	// Registers with Pulse using retry/backoff (~2 minutes). If Pulse is
	// unreachable, Haul continues in standalone mode. The service API key
	// is sent during registration so Pilot/Prism can discover and
	// authenticate with this Haul instance automatically.
	pulseIntegration, pulseErr := pulse.New(cfg.Pulse, cfg.Server.Host, cfg.Server.Port, cfg.Auth.APIKey.Value(), logger)
	if pulseErr != nil {
		logger.Warn("pulse unavailable — running standalone", "error", pulseErr)
	}
	if pulseIntegration != nil {
		defer pulseIntegration.Close()
		pulseIntegration.Client.Instrument(appMetrics.Registerer())
	}

	// Services
	categorySvc := category.NewService(database.SQL)
	tagSvc := tag.NewService(database.SQL)

	// Notifications
	// Through Pulse when connected to one that has channels, otherwise from
	// Haul's own channels (pulse/pkg/notify). Config-file webhooks are
	// brought over as channels once.
	notifyStore, notifyOutbox, err := notifications.Setup(context.Background(), notifications.Deps{
		DB: database.SQL, Torrents: session, Bus: bus, Log: logger, Webhooks: cfg.Webhooks,
		Metrics: appMetrics.Registerer(),
		Hub: func() notify.Hub {
			if pulseIntegration == nil || pulseIntegration.Client == nil {
				return nil
			}
			return pulseIntegration.Client.NotifyHub()
		},
	})
	if err != nil {
		logger.Error("notifications unavailable", "error", err)
		os.Exit(1)
	}
	go notifyOutbox.Run(context.Background())
	go (&notify.HealthWatcher{Outbox: notifyOutbox, Check: notifications.HealthCheck(session.GetHealth)}).Run(context.Background())

	// on_add_command and on_complete_command are not supported: running
	// a shell command built from a torrent's name would let a crafted
	// name run commands inside Haul. Notifications do that job. Warn if
	// a config still sets them.
	if cfg.Torrent.OnAddCommand != "" || cfg.Torrent.OnCompleteCommand != "" {
		logger.Warn("on_add_command and on_complete_command are no longer supported and are ignored; use notifications instead (Settings → Notifications, or Pulse)")
	}

	// VPN check (non-blocking — IP lookup can be slow in containers)
	go func() {
		torrent.CheckVPN()
		vpnActive, vpnIface, extIP := torrent.GetVPNStatus()
		if vpnActive {
			logger.Info("VPN detected", "interface", vpnIface, "external_ip", extIP)
		} else {
			logger.Warn("no VPN detected — torrent traffic is NOT encrypted", "external_ip", extIP)
		}
	}()

	// Follow the VPN's forwarded port, so Haul announces a port peers
	// can actually reach.
	if cfg.Torrent.ForwardedPortFile != "" {
		go session.WatchForwardedPort(context.Background(), cfg.Torrent.ForwardedPortFile)
	}

	// Background checkers
	go func() {
		seedTicker := time.NewTicker(60 * time.Second)
		stallTicker := time.NewTicker(30 * time.Second)
		healthTicker := time.NewTicker(30 * time.Second)
		scheduleTicker := time.NewTicker(60 * time.Second)
		vpnTicker := time.NewTicker(5 * time.Minute)
		defer seedTicker.Stop()
		defer stallTicker.Stop()
		defer healthTicker.Stop()
		defer scheduleTicker.Stop()
		defer vpnTicker.Stop()
		for {
			select {
			case <-seedTicker.C:
				session.CheckSeedLimits(context.Background())
			case <-stallTicker.C:
				session.CheckStalls(context.Background())
			case <-healthTicker.C:
				session.PublishHealth(context.Background())
			case <-vpnTicker.C:
				torrent.CheckVPN()
			case <-scheduleTicker.C:
				session.CheckSpeedSchedule(cfg.Schedule)
			}
		}
	}()

	// Admin diagnostics (gated by HAUL_ADMIN_DIAGNOSTICS_ENABLED)
	// Off by default; operators flip it on in .env when they need to
	// inspect/clean orphan DB rows. When off the router skips registering
	// the routes entirely (404 on every /api/v1/admin/* path).
	var adminGate *api.AdminGate
	if cfg.Admin.DiagnosticsEnabled {
		adminRegistry := admin.New(database.SQL, logger)
		adminRegistry.Register(admin.NewOrphanTorrents(database.SQL, &sessionAdminAdapter{session}))
		adminGate = &api.AdminGate{
			DiagnosticsEnabled: true,
			Registry:           adminRegistry,
		}

		// Daily purge sweep: drops cleanup_history rows older than retention.
		retentionDays := cfg.Cleanup.RetentionDays
		if retentionDays <= 0 {
			retentionDays = 30
		}
		retention := time.Duration(retentionDays) * 24 * time.Hour
		go func() {
			// Run once shortly after startup so a bench / fresh container
			// gets a clean slate without waiting 24h.
			time.Sleep(30 * time.Second)
			if _, err := adminRegistry.PurgeOlderThan(context.Background(), retention); err != nil {
				logger.Warn("cleanup_history initial purge failed", "error", err)
			}
			t := time.NewTicker(24 * time.Hour)
			defer t.Stop()
			for range t.C {
				if _, err := adminRegistry.PurgeOlderThan(context.Background(), retention); err != nil {
					logger.Warn("cleanup_history daily purge failed", "error", err)
				}
			}
		}()
		logger.Info("admin diagnostics enabled",
			"retention_days", retentionDays,
		)
	}

	appMetrics.DB(database.SQL, "main")
	appmetrics.Register(appMetrics, appmetrics.Deps{
		Session:    session,
		Categories: categorySvc,
		DB:         database.SQL,
		DataDir:    dataDir,
		WSHub:      wsHub,
	})

	// HTTP router
	router := api.NewRouter(api.RouterConfig{
		Gate:         gate,
		StartTime:    startTime,
		DBPath:       cfg.Database.Path,
		Logger:       logger,
		Session:      session,
		WSHub:        wsHub,
		Categories:   categorySvc,
		Tags:         tagSvc,
		DB:           database.SQL,
		Admin:        adminGate,
		Pulse:        pulseIntegration,
		LogSystem:    logSystem,
		DockerLogs:   dockerLogs,
		NotifyStore:  notifyStore,
		NotifyOutbox: notifyOutbox,
		Metrics:      appMetrics,
	})

	addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
	srv := &http.Server{
		Addr:         addr,
		Handler:      rootHandler(router, web.ServeStatic()),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	// Start
	go func() {
		logger.Info("HTTP server listening", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("server error", "error", err)
			os.Exit(1)
		}
	}()

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	sig := <-quit
	logger.Info("shutting down", "signal", sig.String())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("server shutdown error", "error", err)
	}

	logger.Info(version.AppName + " stopped")
}

// rootHandler sends the API's paths to router and everything else to the
// embedded web UI. A route outside /api/ must be listed here, or the UI
// answers it with its index page.
func rootHandler(router, ui http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/api/", router)
	mux.Handle("/health", router)
	mux.Handle("/metrics", router)
	mux.Handle("/", ui)
	return mux
}

// envOr returns the environment variable, or def when it's unset.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
