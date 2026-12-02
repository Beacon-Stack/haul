package torrent

import (
	"context"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/beacon-stack/haul/internal/config"
	"github.com/beacon-stack/haul/internal/events"
)

func newPortTestSession(t *testing.T, cfg config.TorrentConfig) *Session {
	t.Helper()
	originalTimeout := publicIPDetectTimeout
	publicIPDetectTimeout = 200 * time.Millisecond
	t.Cleanup(func() { publicIPDetectTimeout = originalTimeout })

	cfg.ListenPort = 0
	cfg.DownloadDir = t.TempDir()
	cfg.DataDir = t.TempDir()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	var noDB *sql.DB
	s, err := NewSession(cfg, noDB, events.New(logger), logger)
	if err != nil {
		t.Fatalf("creating haul session: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// TestAnnouncePort pins that the engine itself reports the announce port.
// client.LocalPort() is what goes into tracker announces and the peer
// handshake, so if it still returns the listen port, peers are told a
// port they can't reach. This fails if a library update stops
// wrapListeners from taking effect.
func TestAnnouncePort(t *testing.T) {
	s := newPortTestSession(t, config.TorrentConfig{})

	listen := s.ListenPort()
	if listen == 0 {
		t.Fatal("session has no listen port")
	}
	if got := s.client.LocalPort(); got != listen {
		t.Fatalf("with no announce port the engine reports %d, want the listen port %d", got, listen)
	}
	if got := s.AnnouncePort(); got != listen {
		t.Fatalf("AnnouncePort() = %d, want the listen port %d", got, listen)
	}

	s.SetAnnouncePort(29841)
	if got := s.client.LocalPort(); got != 29841 {
		t.Fatalf("engine reports port %d after SetAnnouncePort(29841); trackers would be told the wrong port", got)
	}
	if got := s.AnnouncePort(); got != 29841 {
		t.Fatalf("AnnouncePort() = %d, want 29841", got)
	}
	if got := s.ListenPort(); got != listen {
		t.Fatalf("ListenPort() changed to %d, want %d", got, listen)
	}

	s.SetAnnouncePort(0)
	if got := s.client.LocalPort(); got != listen {
		t.Fatalf("engine reports %d after clearing the announce port, want %d", got, listen)
	}
}

func TestSessionReadsForwardedPortAtStartup(t *testing.T) {
	file := filepath.Join(t.TempDir(), "forwarded_port")
	if err := os.WriteFile(file, []byte("29841\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newPortTestSession(t, config.TorrentConfig{ForwardedPortFile: file})
	if got := s.client.LocalPort(); got != 29841 {
		t.Fatalf("engine reports port %d, want 29841 from the forwarded port file", got)
	}
}

func TestReadForwardedPort(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name, content string
		want          int
		ok            bool
	}{
		{"port and newline", "29841\n", 29841, true},
		{"bare port", "29841", 29841, true},
		{"several ports uses the first", "29841\n29842\n", 29841, true},
		{"empty", "", 0, false},
		{"zero", "0\n", 0, false},
		{"not a number", "none\n", 0, false},
		{"out of range", "70000\n", 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			file := filepath.Join(dir, "port")
			if err := os.WriteFile(file, []byte(c.content), 0o644); err != nil {
				t.Fatal(err)
			}
			got, ok := readForwardedPort(file)
			if got != c.want || ok != c.ok {
				t.Fatalf("readForwardedPort(%q) = %d, %v; want %d, %v", c.content, got, ok, c.want, c.ok)
			}
		})
	}
	if _, ok := readForwardedPort(filepath.Join(dir, "missing")); ok {
		t.Fatal("a missing file must not yield a port")
	}
}

// TestWatchForwardedPort: the port follows the file, and a file that
// goes away (VPN down) keeps the last known port.
func TestWatchForwardedPort(t *testing.T) {
	originalPoll := forwardedPortPoll
	forwardedPortPoll = 20 * time.Millisecond
	t.Cleanup(func() { forwardedPortPoll = originalPoll })

	s := newPortTestSession(t, config.TorrentConfig{})
	file := filepath.Join(t.TempDir(), "forwarded_port")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.WatchForwardedPort(ctx, file); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	waitPort := func(want int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for s.client.LocalPort() != want {
			if time.Now().After(deadline) {
				t.Fatalf("engine reports port %d, want %d", s.client.LocalPort(), want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	if err := os.WriteFile(file, []byte("29841\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitPort(29841)

	if err := os.WriteFile(file, []byte("40123\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitPort(40123)

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := s.client.LocalPort(); got != 40123 {
		t.Fatalf("port dropped to %d when the file went away, want it kept at 40123", got)
	}
}
