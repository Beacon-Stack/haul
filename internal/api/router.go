package api

import (
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/beacon-stack/pulse/pkg/auth"
	"github.com/beacon-stack/pulse/pkg/auth/authapi"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"

	"github.com/beacon-stack/haul/internal/api/middleware"
	v1 "github.com/beacon-stack/haul/internal/api/v1"
	"github.com/beacon-stack/haul/internal/api/ws"
	"github.com/beacon-stack/haul/internal/core/category"
	"github.com/beacon-stack/haul/internal/core/tag"
	"github.com/beacon-stack/haul/internal/core/torrent"
	adminpkg "github.com/beacon-stack/haul/internal/db/admin"
	"github.com/beacon-stack/haul/internal/pulse"
	"github.com/beacon-stack/haul/internal/version"
	beaconlog "github.com/beacon-stack/pulse/pkg/log"
	"github.com/beacon-stack/pulse/pkg/metrics"
	"github.com/beacon-stack/pulse/pkg/notify"
	"github.com/beacon-stack/pulse/pkg/notify/notifyapi"
)

// sanitizeFilename strips characters that would confuse filesystems or
// Content-Disposition parsers. We don't try for full RFC 5987 — just
// drop the obvious offenders.
func sanitizeFilename(s string) string {
	r := strings.NewReplacer(
		`"`, "_",
		`\`, "_",
		"/", "_",
		"\x00", "",
		"\n", " ",
		"\r", " ",
	)
	return r.Replace(s)
}

// RouterConfig holds everything the router needs.
type RouterConfig struct {
	// Gate decides who may use the app (pulse/pkg/auth). When nil, one is
	// built with default settings: no login, local network only.
	Gate       *auth.Auth
	StartTime  time.Time // shown on the System page
	DBPath     string
	Logger     *slog.Logger
	Session    *torrent.Session
	WSHub      *ws.Hub
	Categories *category.Service
	Tags       *tag.Service
	DB         *sql.DB
	// Admin gates the diagnostics + cleanup-history endpoints. When nil
	// or DiagnosticsEnabled=false the routes are not registered at all
	// (404 on every /api/v1/admin/* path).
	Admin *AdminGate
	// Pulse is the optional integration used to discover sibling
	// services for the Activity page deep-links. Nil when Haul is
	// running standalone — the peers endpoint then returns an empty map.
	Pulse *pulse.Integration
	// LogSystem + DockerLogs come from pulse/pkg/log. When LogSystem
	// is non-nil, /api/v1/system/{logs,log-level} are registered.
	// When DockerLogs is also non-nil, /api/v1/system/logs/docker
	// is registered for full-history access.
	LogSystem *beaconlog.System
	// Notifications (pulse/pkg/notify); nil leaves the API out.
	NotifyStore  *notify.Store
	NotifyOutbox *notify.Outbox
	DockerLogs   *beaconlog.DockerLogsReader
	// Metrics is what GET /metrics serves. Nil leaves the route out.
	Metrics *metrics.Registry
}

// AdminGate is the runtime knob for the admin-only endpoints. Held by
// RouterConfig so routes can choose to skip registration when disabled.
type AdminGate struct {
	DiagnosticsEnabled bool
	Registry           *adminpkg.Registry
}

// NewRouter builds and returns the application HTTP handler.
func NewRouter(cfg RouterConfig) http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.SecurityHeaders)
	// Transport-level body cap. Sized above the add-torrent operation's
	// own 16 MiB MaxBodyBytes (torrents.go), which in turn sits above the
	// 10 MiB decoded-payload limit (maxTorrentFileBytes) — each layer only
	// needs to be generous enough not to shadow the one below it.
	r.Use(middleware.MaxRequestBodySize(50 << 20))
	r.Use(beaconlog.RequestLogger(cfg.Logger, beaconlog.RequestOptions{Quiet: []string{"/health", "/api/v1/health"}}))
	// Outside Recovery, so the 500 a panic becomes is counted.
	r.Use(cfg.Metrics.Middleware)
	r.Use(middleware.Recovery(cfg.Logger))

	// Who may use the app: by default the local network without a login.
	// Login, logout and status are the only open /api routes.
	gate := cfg.Gate
	if gate == nil {
		gate = auth.New(auth.Options{App: "Haul"}, auth.Settings{})
	}
	r.Get("/api/v1/auth/status", gate.StatusHandler())
	r.Post("/api/v1/auth/login", gate.LoginHandler())
	r.Post("/api/v1/auth/logout", gate.LogoutHandler())

	// Everything registered on protected goes through the gate. It is
	// attached per route, not by path prefix, so nothing routes around it.
	protected := r.With(gate.Middleware)

	// Metrics for Prometheus. Behind the gate like everything else: the
	// figures say what Haul is doing. A scraper on the local network gets
	// in as any local caller does; one elsewhere sends the API key
	// (X-Api-Key, or ?apikey=).
	if cfg.Metrics != nil {
		protected.Method(http.MethodGet, "/metrics", cfg.Metrics.Handler())
	}

	// WebSocket
	if cfg.WSHub != nil {
		protected.Get("/api/v1/ws", cfg.WSHub.ServeHTTP)
	}

	// Live piece stream for one torrent's detail page.
	protected.Get("/api/v1/torrents/{hash}/pieces/live", ws.PiecesHandler(cfg.Session.WatchPieces, cfg.Logger))

	// .torrent file export. Registered as a chi route because Huma
	// shapes responses as JSON; we want to stream raw BYTEA bytes with
	// a Content-Disposition header so a browser fetch can save-as.
	protected.Get("/api/v1/torrents/{hash}/torrent_file", func(w http.ResponseWriter, r *http.Request) {
		hash := chi.URLParam(r, "hash")
		data, err := cfg.Session.ExportTorrent(hash)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		// Try to get the torrent name for the filename header. Falls
		// back to the hash if metadata isn't available.
		name := hash
		if info, err := cfg.Session.Get(hash); err == nil && info.Name != "" {
			name = info.Name
		}
		w.Header().Set("Content-Type", "application/x-bittorrent")
		w.Header().Set("Content-Disposition", `attachment; filename="`+sanitizeFilename(name)+`.torrent"`)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		_, _ = w.Write(data)
	})

	// Health check
	r.Get("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	// Huma API
	humaConfig := huma.DefaultConfig(version.AppName+" API", version.Version)
	humaConfig.DocsPath = "/api/docs"
	humaConfig.OpenAPIPath = "/api/openapi"
	humaAPI := humachi.New(protected, humaConfig)

	authapi.Register(humaAPI, gate)

	v1.RegisterTorrentRoutes(humaAPI, cfg.Session)
	v1.RegisterTorrentControlRoutes(humaAPI, cfg.Session)
	v1.RegisterSwarmRoutes(humaAPI, cfg.Session)
	v1.RegisterHistoryRoutes(humaAPI, cfg.Session)
	v1.RegisterActivityRoutes(humaAPI, cfg.DB)
	v1.RegisterPeerRoutes(humaAPI, cfg.Pulse)
	v1.RegisterResearchRoutes(humaAPI, cfg.Session, cfg.Pulse)

	if cfg.NotifyStore != nil && cfg.NotifyOutbox != nil {
		notifyapi.Register(humaAPI, notifyapi.Options{App: "Haul", Store: cfg.NotifyStore, Outbox: cfg.NotifyOutbox})
	}
	if cfg.LogSystem != nil {
		beaconlog.RegisterRoutesWithDocker(humaAPI, cfg.LogSystem, cfg.DockerLogs)
	}
	v1.RegisterCategoryRoutes(humaAPI, cfg.Categories)
	v1.RegisterTagRoutes(humaAPI, cfg.Tags)
	v1.RegisterStatsRoutes(humaAPI, cfg.Session)
	v1.RegisterSystemRoutes(humaAPI, cfg.StartTime, cfg.DBPath)
	v1.RegisterUpdateRoutes(humaAPI)
	v1.RegisterSettingsRoutes(humaAPI, cfg.DB, cfg.Session)
	v1.RegisterHealthRoutes(humaAPI, cfg.Session)

	// Admin diagnostics — only registered when explicitly enabled, so
	// the published image's API surface stays minimal for the common
	// case. Operators flip HAUL_ADMIN_DIAGNOSTICS_ENABLED=true.
	if cfg.Admin != nil && cfg.Admin.DiagnosticsEnabled && cfg.Admin.Registry != nil {
		v1.RegisterAdminDiagnosticsRoutes(humaAPI, cfg.Admin.Registry)
		v1.RegisterAdminCleanupHistoryRoutes(humaAPI, cfg.Admin.Registry)
	}

	return r
}
