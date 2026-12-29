package torrent

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anacrolix/dht/v2"
	lt "github.com/anacrolix/torrent"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestInstrument_CountsWhatTheSessionDoes(t *testing.T) {
	s := newTestSessionWithDB(t, t.TempDir()+"/haul.db")
	// Nothing is counted, and nothing breaks, before Instrument.
	addTestTorrent(t, s, nil)

	reg := prometheus.NewRegistry()
	s.Instrument(reg)
	hash, data := addTestTorrent(t, s, nil)
	if err := s.SetLocation(hash, filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatal(err)
	}
	// An address it can't move to.
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLocation(hash, filepath.Join(blocker, "sub")); err == nil {
		t.Fatal("moved into a file")
	}
	dir := t.TempDir()
	for name, content := range map[string][]byte{"good.torrent": data, "bad.torrent": []byte("not a torrent")} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s.scanWatchDir(context.Background(), dir)
	s.CheckStalls(context.Background())

	if err := testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP haul_moves_total Torrents moved to another save folder, by outcome (ok, failed).
# TYPE haul_moves_total counter
haul_moves_total{outcome="failed"} 1
haul_moves_total{outcome="ok"} 1
# HELP haul_torrents_added_total Torrents added, by how they arrived (magnet, http, data-uri, file). Torrents restored at startup are not counted.
# TYPE haul_torrents_added_total counter
haul_torrents_added_total{source="data-uri"} 0
haul_torrents_added_total{source="file"} 2
haul_torrents_added_total{source="http"} 0
haul_torrents_added_total{source="magnet"} 0
# HELP haul_watch_dir_files_total Files picked up from the watch folder, by outcome (added, invalid, unreadable).
# TYPE haul_watch_dir_files_total counter
haul_watch_dir_files_total{outcome="added"} 1
haul_watch_dir_files_total{outcome="invalid"} 1
haul_watch_dir_files_total{outcome="unreadable"} 0
`), "haul_moves_total", "haul_torrents_added_total", "haul_watch_dir_files_total"); err != nil {
		t.Error(err)
	}
	if s.EngineStats().StallsCheckedAt == 0 {
		t.Error("a stall check left no time behind")
	}
}

// EngineStats reads DHT figures through an untyped library method; if its
// type changes they would silently disappear.
func TestEngineStats_KnowsTheDHTStatsType(t *testing.T) {
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server, err := dht.NewServer(&dht.ServerConfig{
		Conn:          conn,
		StartingNodes: func() ([]dht.Addr, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	var srv lt.DhtServer = lt.AnacrolixDhtServerWrapper{Server: server}
	if _, ok := srv.Stats().(dht.ServerStats); !ok {
		t.Errorf("DHT stats are a %T", srv.Stats())
	}
}
