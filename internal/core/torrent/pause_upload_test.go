package torrent

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	lt "github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/beacon-stack/haul/internal/config"
	"github.com/beacon-stack/haul/internal/events"
)

// TestSessionIntegration_PausedTorrentDoesNotUpload pins that a paused
// torrent serves no data. The Session holds a complete copy and is
// paused; a leecher on loopback asks for it and must get nothing until
// the torrent is resumed. Without this, "Stop seeding when complete"
// leaves completed torrents uploading, and the dashboard shows upload
// speed with nothing active.
func TestSessionIntegration_PausedTorrentDoesNotUpload(t *testing.T) {
	t.Run("paused", func(t *testing.T) {
		testStoppedTorrentDoesNotUpload(t, func(s *Session, hash string) {
			if err := s.Pause(hash); err != nil {
				t.Fatalf("Pause: %v", err)
			}
		})
	})
	// Switching "Stop seeding when complete" on must also stop a
	// torrent that finished while it was off.
	t.Run("stop seeding switched on", func(t *testing.T) {
		testStoppedTorrentDoesNotUpload(t, func(s *Session, _ string) {
			s.SetPauseOnComplete(true)
		})
	})
}

func testStoppedTorrentDoesNotUpload(t *testing.T, stop func(s *Session, hash string)) {
	originalTimeout := publicIPDetectTimeout
	publicIPDetectTimeout = 200 * time.Millisecond
	t.Cleanup(func() { publicIPDetectTimeout = originalTimeout })

	// The Session's download dir already holds the complete payload.
	downloadDir := t.TempDir()
	const fileName = "payload.bin"
	const fileSize = 256 * 1024
	payload := make([]byte, fileSize)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("generating payload: %v", err)
	}
	payloadPath := filepath.Join(downloadDir, fileName)
	if err := os.WriteFile(payloadPath, payload, 0o644); err != nil {
		t.Fatalf("writing payload: %v", err)
	}

	info := metainfo.Info{PieceLength: 32 * 1024, Name: fileName}
	if err := info.BuildFromFilePath(payloadPath); err != nil {
		t.Fatalf("building metainfo: %v", err)
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatalf("encoding info: %v", err)
	}
	mi := metainfo.MetaInfo{InfoBytes: infoBytes}
	var torrentFile bytes.Buffer
	if err := mi.Write(&torrentFile); err != nil {
		t.Fatalf("encoding metainfo: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	var noDB *sql.DB
	session, err := NewSession(config.TorrentConfig{
		ListenPort:  0,
		DownloadDir: downloadDir,
		DataDir:     t.TempDir(),
	}, noDB, events.New(slog.Default()), logger)
	if err != nil {
		t.Fatalf("creating haul session: %v", err)
	}
	t.Cleanup(session.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	added, err := session.Add(ctx, AddRequest{File: torrentFile.Bytes(), SavePath: downloadDir})
	if err != nil {
		t.Fatalf("Session.Add: %v", err)
	}
	hash := added.InfoHash

	session.mu.RLock()
	mt := session.torrents[hash]
	session.mu.RUnlock()
	if mt == nil {
		t.Fatalf("torrent %s not found in session after Add", hash)
	}
	select {
	case <-mt.t.GotInfo():
	case <-time.After(5 * time.Second):
		t.Fatal("session torrent GotInfo timed out")
	}
	if err := mt.t.VerifyDataContext(ctx); err != nil {
		t.Fatalf("verifying session data: %v", err)
	}
	if missing := mt.t.BytesMissing(); missing != 0 {
		t.Fatalf("session should hold the complete payload, %d bytes missing", missing)
	}

	readyDeadline := time.Now().Add(5 * time.Second)
	for !mt.ready.Load() {
		if time.Now().After(readyDeadline) {
			t.Fatal("session torrent never became ready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	stop(session, hash)
	if got, err := session.Get(hash); err != nil {
		t.Fatalf("Get: %v", err)
	} else if got.Status != StatusCompleted {
		t.Fatalf("stopped complete torrent has status %q, want %q", got.Status, StatusCompleted)
	}

	// A bare leecher that wants the whole torrent from the Session.
	leecherCfg := lt.NewDefaultClientConfig()
	leecherRoot := t.TempDir()
	leecherCfg.DataDir = leecherRoot
	leecherCfg.ListenPort = 0
	leecherCfg.NoDHT = true
	leecherCfg.DisablePEX = true
	leecherCfg.DisableIPv6 = true
	leecherCfg.DefaultStorage = storage.NewFile(leecherRoot)
	leecher, err := lt.NewClient(leecherCfg)
	if err != nil {
		t.Fatalf("creating leecher client: %v", err)
	}
	t.Cleanup(func() { leecher.Close() })

	lTorrent, err := leecher.AddTorrent(&mi)
	if err != nil {
		t.Fatalf("leecher adding torrent: %v", err)
	}
	<-lTorrent.GotInfo()
	lTorrent.DownloadAll()

	// The Session listens on the wildcard address; dial it on loopback.
	sessionAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: session.client.LocalPort()}
	peers := []lt.PeerInfo{{Addr: sessionAddr, Source: lt.PeerSourceDirect, Trusted: true}}
	if lTorrent.AddPeers(peers) == 0 {
		t.Fatal("leecher refused every session address")
	}

	// The unpaused transfer finishes in well under a second, so two
	// seconds of silence is a real refusal. The resume below proves the
	// two could reach each other all along.
	time.Sleep(2 * time.Second)
	stats := mt.t.Stats()
	if up := stats.ConnStats.BytesWrittenData.Int64(); up != 0 {
		t.Fatalf("paused torrent uploaded %d bytes", up)
	}
	if got := lTorrent.BytesCompleted(); got != 0 {
		t.Fatalf("leecher got %d bytes from a paused torrent", got)
	}

	// Resuming must let the same peer finish. A paused torrent turns
	// connections away, so the leecher has to be pointed at it again.
	if err := session.Resume(hash); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	lTorrent.AddPeers(peers)
	doneDeadline := time.Now().Add(15 * time.Second)
	for lTorrent.BytesCompleted() < fileSize {
		if time.Now().After(doneDeadline) {
			t.Fatalf("leecher got %d / %d bytes after resume", lTorrent.BytesCompleted(), fileSize)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
