package api

import (
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/beacon-stack/haul/internal/config"
	"github.com/beacon-stack/haul/internal/core/torrent"
	"github.com/beacon-stack/haul/internal/events"
)

// TestNewRouterRegistersEveryRoute builds the real router. Route
// registration panics when two response types in different packages
// share a name, because the API schema is keyed by type name alone, and
// nothing else in the test suite registers every route together. A
// panic here is a Haul that crash-loops at startup.
func TestNewRouterRegistersEveryRoute(t *testing.T) {
	prev := torrent.SetPublicIPDetectTimeoutForTesting(200 * time.Millisecond)
	t.Cleanup(func() { torrent.SetPublicIPDetectTimeoutForTesting(prev) })

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	var noDB *sql.DB
	session, err := torrent.NewSession(config.TorrentConfig{
		DownloadDir: t.TempDir(),
		DataDir:     t.TempDir(),
	}, noDB, events.New(logger), logger)
	if err != nil {
		t.Fatalf("creating session: %v", err)
	}
	t.Cleanup(session.Close)

	router := NewRouter(RouterConfig{
		StartTime: time.Now(),
		Logger:    logger,
		Session:   session,
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health = %d, want 200", rec.Code)
	}
}
