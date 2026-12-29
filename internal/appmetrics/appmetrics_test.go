package appmetrics_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	lt "github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/beacon-stack/pulse/pkg/auth"
	"github.com/beacon-stack/pulse/pkg/metrics"

	"github.com/beacon-stack/haul/internal/api"
	"github.com/beacon-stack/haul/internal/api/ws"
	"github.com/beacon-stack/haul/internal/appmetrics"
	"github.com/beacon-stack/haul/internal/config"
	"github.com/beacon-stack/haul/internal/core/category"
	"github.com/beacon-stack/haul/internal/core/tag"
	"github.com/beacon-stack/haul/internal/core/torrent"
	"github.com/beacon-stack/haul/internal/db"
	"github.com/beacon-stack/haul/internal/events"
)

const (
	apiKey      = "test-api-key-12345"
	payloadSize = 128 * 1024 // four 32 KiB pieces
)

type app struct {
	url     string
	bus     *events.Bus
	session *torrent.Session
	cats    *category.Service
}

// server is Haul with an empty database, served the way main wires it.
func server(t *testing.T) app {
	t.Helper()
	ipTimeout := torrent.SetPublicIPDetectTimeoutForTesting(200 * time.Millisecond)
	grace := torrent.SetSessionStartupGraceForTesting(0)
	t.Cleanup(func() {
		torrent.SetPublicIPDetectTimeoutForTesting(ipTimeout)
		torrent.SetSessionStartupGraceForTesting(grace)
	})

	dataDir := t.TempDir()
	database, err := db.Open(config.DatabaseConfig{Path: filepath.Join(dataDir, "haul.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := db.Migrate(database.SQL); err != nil {
		t.Fatal(err)
	}

	m := metrics.New(metrics.Options{App: "haul", Version: "test", BuildTime: "now"})
	logger := m.WrapLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	bus := events.New(logger)
	appmetrics.CountEvents(m, bus)
	session, err := torrent.NewSession(config.TorrentConfig{
		DownloadDir:         t.TempDir(),
		DataDir:             dataDir,
		MaxActiveDownloads:  5,
		GlobalDownloadLimit: 50 << 20,
	}, database.SQL, bus, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	session.Instrument(m.Registerer())

	hub := ws.NewHub(logger)
	cats := category.NewService(database.SQL)
	m.DB(database.SQL, "main")
	appmetrics.Register(m, appmetrics.Deps{
		Session: session, Categories: cats, DB: database.SQL, DataDir: dataDir, WSHub: hub,
	})
	ts := httptest.NewServer(api.NewRouter(api.RouterConfig{
		Gate:       auth.New(auth.Options{App: "Haul", APIKey: apiKey}, auth.Settings{}),
		StartTime:  time.Now(),
		Logger:     logger,
		Session:    session,
		WSHub:      hub,
		Categories: cats,
		Tags:       tag.NewService(database.SQL),
		DB:         database.SQL,
		Metrics:    m,
	}))
	t.Cleanup(ts.Close)
	return app{url: ts.URL, bus: bus, session: session, cats: cats}
}

// makeTorrent writes a random file into dir and returns its .torrent.
func makeTorrent(t *testing.T, dir, name string) *metainfo.MetaInfo {
	t.Helper()
	payload := make([]byte, payloadSize)
	_, _ = rand.Read(payload)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	info := metainfo.Info{PieceLength: 32 * 1024, Name: name}
	if err := info.BuildFromFilePath(path); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	return &metainfo.MetaInfo{InfoBytes: infoBytes}
}

func (a app) add(t *testing.T, mi *metainfo.MetaInfo, req torrent.AddRequest) string {
	t.Helper()
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	req.File = buf.Bytes()
	info, err := a.session.Add(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return info.InfoHash
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func get(t *testing.T, url string, hdr ...string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func has(t *testing.T, body string, lines ...string) {
	t.Helper()
	have := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		have[line] = true
	}
	for _, want := range lines {
		if !have[want] {
			name, _, _ := strings.Cut(want, "{")
			var near []string
			for line := range have {
				if strings.HasPrefix(line, name) {
					near = append(near, "  "+line)
				}
			}
			t.Errorf("the scrape has no line\n  %s\nlines about it:\n%s", want, strings.Join(near, "\n"))
		}
	}
}

func TestMetrics_HaulFigures(t *testing.T) {
	a := server(t)
	animeDir := t.TempDir()
	if err := a.cats.Create(category.Category{Name: "anime", SavePath: animeDir}); err != nil {
		t.Fatal(err)
	}

	// A peer that has the first torrent and wants the second, which it
	// and Haul are both missing, so that connection stays open.
	peerDir := t.TempDir()
	first := makeTorrent(t, peerDir, "First.Secret.Name.mkv")
	second := makeTorrent(t, t.TempDir(), "Second.Secret.Name.mkv")
	third := makeTorrent(t, t.TempDir(), "Third.Secret.Name.mkv")
	fourth := makeTorrent(t, t.TempDir(), "Fourth.Secret.Name.mkv")
	cfg := lt.NewDefaultClientConfig()
	cfg.ListenPort, cfg.NoDHT, cfg.DisablePEX, cfg.DisableIPv6, cfg.DisableUTP, cfg.Seed = 0, true, true, true, true, true
	cfg.DefaultStorage = storage.NewFile(peerDir)
	peer, err := lt.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })

	savePath := t.TempDir()
	hash := a.add(t, first, torrent.AddRequest{Category: "tv", Metadata: &torrent.RequesterMetadata{Requester: "pilot"}})
	a.add(t, second, torrent.AddRequest{Category: "anime"})
	pausedHash := a.add(t, third, torrent.AddRequest{Category: "never set up", SavePath: savePath, Paused: true})
	gone := a.add(t, fourth, torrent.AddRequest{SavePath: savePath})
	if err := a.session.Remove(context.Background(), gone, false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.session.Add(context.Background(), torrent.AddRequest{URI: "ftp://example.com/x.torrent"}); err == nil {
		t.Fatal("an ftp address was accepted")
	}
	a.session.AddNoPeersTorrentForTesting("dead", time.Now().Add(-time.Hour))

	haul := []lt.PeerInfo{{Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: a.session.ListenPort()}, Trusted: true}}
	for _, mi := range []*metainfo.MetaInfo{first, second} {
		pt, err := peer.AddTorrent(mi)
		if err != nil {
			t.Fatal(err)
		}
		_ = pt.VerifyDataContext(context.Background())
		pt.DownloadAll()
		pt.AddPeers(haul)
	}

	// Everything is read before the first scrape: figures are kept for ten
	// seconds once read.
	eventually(t, "the download", func() bool {
		done, _ := a.session.Get(hash)
		stopped, _ := a.session.Get(pausedHash)
		return done.Status == torrent.StatusSeeding && stopped.Status == torrent.StatusPaused
	})
	eventually(t, "the peer", func() bool { return a.session.EngineStats().PeersBySource["incoming"] > 0 })
	eventually(t, "the completion to be saved", func() bool {
		recs, err := a.session.LookupHistory(context.Background(), torrent.HistoryFilter{InfoHash: hash})
		return err == nil && len(recs) == 1 && recs[0].CompletedAt != ""
	})

	// A dead torrent is published at every check, and a finished one again
	// when it is moved; each counts once.
	for range 3 {
		a.bus.Publish(context.Background(), events.Event{Type: events.TypeTorrentStalled, InfoHash: "dead", Data: map[string]any{"reason": torrent.ReasonNoPeersEver}})
		a.bus.Publish(context.Background(), events.Event{Type: events.TypeTorrentCompleted, InfoHash: hash})
	}
	a.bus.Publish(context.Background(), events.Event{Type: events.TypeTorrentStalled, InfoHash: "x", Data: map[string]any{"reason": torrent.ReasonNoSeeders}})
	a.bus.Publish(context.Background(), events.Event{Type: events.TypeTorrentStateChanged, InfoHash: "x", Data: map[string]any{"queue_action": "queued"}})
	a.bus.Publish(context.Background(), events.Event{Type: events.TypeTorrentStateChanged, InfoHash: "x", Data: map[string]any{"reason": "seed_ratio_limit", "action": "remove"}})
	get(t, a.url+"/health")

	// Events are delivered in the background; the last scrape is checked.
	var body string
	eventually(t, "the events to be counted", func() bool {
		var code int
		code, body = get(t, a.url+"/metrics", "X-Api-Key", apiKey)
		if code != http.StatusOK {
			t.Fatalf("/metrics = %d %s", code, body)
		}
		for _, line := range []string{
			`haul_torrents_completed_total{app="haul"} 1`,
			`haul_torrents_removed_total{app="haul"} 1`,
			`haul_stall_events_total{app="haul",reason="no_peers_ever"} 1`,
			`haul_stall_events_total{app="haul",reason="no_seeders"} 1`,
			`haul_queue_moves_total{action="queued",app="haul"} 1`,
			`haul_seed_limits_reached_total{action="remove",app="haul",limit="ratio"} 1`,
		} {
			if !strings.Contains(body, line+"\n") {
				return false
			}
		}
		return true
	})
	port := strconv.Itoa(a.session.ListenPort())
	has(t, body,
		`haul_torrents{app="haul",state="seeding"} 1`,
		`haul_torrents{app="haul",state="downloading"} 2`,
		`haul_torrents{app="haul",state="paused"} 1`,
		`haul_torrents{app="haul",state="queued"} 0`,
		`haul_torrents_by_category{app="haul",category="tv"} 1`,
		`haul_torrents_by_category{app="haul",category="anime"} 1`,
		`haul_torrents_by_category{app="haul",category="movies"} 0`,
		`haul_torrents_by_category{app="haul",category="other"} 1`,
		`haul_torrents_by_category{app="haul",category="none"} 1`,
		`haul_torrents_by_requester{app="haul",requester="pilot"} 1`,
		`haul_torrents_by_requester{app="haul",requester="none"} 3`,
		`haul_categories{app="haul"} 1`,
		`haul_active_downloads{app="haul"} 1`,
		`haul_max_active_downloads{app="haul"} 5`,
		`haul_torrents_awaiting_metadata{app="haul"} 1`,
		`haul_torrents_size_bytes{app="haul"} 393216`,
		`haul_torrents_completed_bytes{app="haul"} 131072`,
		`haul_torrents_stalled{app="haul",reason="no_peers_ever"} 1`,
		`haul_torrents_stalled{app="haul",reason="no_seeders"} 0`,
		`haul_torrents_needing_attention{app="haul"} 0`,
		`haul_torrents_added_total{app="haul",source="file"} 4`,
		`haul_torrent_add_failures_total{app="haul",source="unknown"} 1`,
		`haul_downloaded_bytes_total{app="haul"} 131072`,
		`haul_uploaded_bytes_total{app="haul"} 0`,
		`haul_seed_ratio{app="haul"} 0`,
		`haul_pieces_total{app="haul",result="good"} 4`,
		`haul_pieces_total{app="haul",result="bad"} 0`,
		`haul_peers_connected{app="haul",source="tracker"} 0`,
		`haul_dht_enabled{app="haul"} 0`,
		`haul_listen_port{app="haul"} `+port,
		`haul_announce_port{app="haul"} `+port,
		`haul_port_forwarded{app="haul"} 0`,
		`haul_download_limit_bytes_per_second{app="haul"} 5.24288e+07`,
		`haul_upload_limit_bytes_per_second{app="haul"} 0`,
		`haul_resume_saved{app="haul"} 1`,
		`haul_storage_open{app="haul"} 3`,
		`haul_history_torrents{app="haul"} 4`,
		`haul_history_completed_torrents{app="haul"} 1`,
		`haul_history_completed_bytes{app="haul"} 131072`,
		`haul_websocket_clients{app="haul"} 0`,
		`haul_websocket_events_dropped_total{app="haul"} 0`,
		`haul_tracker_scrapes_total{app="haul",outcome="failed",protocol="udp"} 0`,
		`haul_renames_total{app="haul",kind="file",outcome="ok"} 0`,
		`beacon_metrics_collect_success{app="haul",collector="torrents"} 1`,
		`beacon_metrics_collect_success{app="haul",collector="engine"} 1`,
		`beacon_metrics_collect_success{app="haul",collector="disk"} 1`,
		`beacon_metrics_collect_success{app="haul",collector="history"} 1`,
		`beacon_http_requests_total{app="haul",method="GET",route="/health",status="200"} 1`,
	)
	for _, series := range []string{
		`haul_peers_connected{app="haul",source="incoming"} `,
		`haul_disk_free_bytes{app="haul",category="",folder="downloads"} `,
		`haul_disk_free_bytes{app="haul",category="",folder="data"} `,
		`haul_disk_free_bytes{app="haul",category="anime",folder="category"} `,
	} {
		if _, rest, ok := strings.Cut(body, series); !ok || strings.HasPrefix(rest, "0\n") {
			t.Errorf("%q is missing or 0", series)
		}
	}
	// Nothing that names a torrent, a place or an address, and no secret.
	for _, private := range []string{apiKey, "Secret.Name", hash, pausedHash, "never set up", animeDir, savePath, "127.0.0.1"} {
		if strings.Contains(body, private) {
			t.Errorf("the scrape contains %q", private)
		}
	}
	if t.Failed() {
		t.Log(body)
	}
}

// /metrics says what Haul is doing, so it is behind the gate like the
// rest of the API: an address that is not local gets nothing without the
// key.
func TestMetrics_NeedsTheSameAccessAsTheAPI(t *testing.T) {
	a := server(t)
	outside := []string{"X-Forwarded-For", "203.0.113.9"}
	if code, body := get(t, a.url+"/metrics", outside...); code != http.StatusUnauthorized || strings.Contains(body, "haul_") {
		t.Errorf("a stranger got %d from /metrics: %.80s", code, body)
	}
	if code, _ := get(t, a.url+"/metrics", append(outside, "X-Api-Key", "wrong")...); code != http.StatusUnauthorized {
		t.Errorf("a wrong key got %d from /metrics", code)
	}
	if code, body := get(t, a.url+"/metrics", append(outside, "X-Api-Key", apiKey)...); code != http.StatusOK || strings.Contains(body, apiKey) {
		t.Errorf("the right key got %d from /metrics, key in the answer: %t", code, strings.Contains(body, apiKey))
	}
	// What Prometheus can send without custom headers: params: {apikey: [...]}.
	if code, body := get(t, a.url+"/metrics?apikey="+apiKey, outside...); code != http.StatusOK || strings.Contains(body, apiKey) {
		t.Errorf("?apikey= got %d from /metrics, key in the answer: %t", code, strings.Contains(body, apiKey))
	}
	// A scraper on the same machine or network needs no key.
	if code, _ := get(t, a.url+"/metrics"); code != http.StatusOK {
		t.Errorf("a local scraper got %d from /metrics", code)
	}
}
