package torrent

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	lt "github.com/anacrolix/torrent"
)

// announcePortListener makes the engine announce a different port from
// the one it listens on.
//
// Behind a VPN with port forwarding, peers reach Haul on the provider's
// forwarded port, which the VPN container redirects to the listen port.
// The engine tells trackers and peers the port of its first listener, so
// without this it announces the listen port, which nobody outside can
// reach, and Haul only ever gets the connections it opens itself.
//
// The wrapper leaves accepting alone and reports the announce port from
// Addr() whenever one is set.
type announcePortListener struct {
	lt.Listener
	port *atomic.Int32
}

func (l announcePortListener) Addr() net.Addr {
	addr := l.Listener.Addr()
	p := int(l.port.Load())
	if p == 0 {
		return addr
	}
	switch a := addr.(type) {
	case *net.TCPAddr:
		return &net.TCPAddr{IP: a.IP, Port: p, Zone: a.Zone}
	case *net.UDPAddr:
		return &net.UDPAddr{IP: a.IP, Port: p, Zone: a.Zone}
	}
	return addr
}

// wrapListeners swaps every engine listener for one that reports the
// announce port. It must run before any torrent is added. Listeners()
// hands back the engine's own slice, which is what makes replacing the
// elements take effect; TestAnnouncePort fails if that ever changes.
func wrapListeners(client *lt.Client, port *atomic.Int32) {
	ls := client.Listeners()
	for i := range ls {
		ls[i] = announcePortListener{Listener: ls[i], port: port}
	}
}

// ListenPort returns the port the engine is bound to.
func (s *Session) ListenPort() int { return s.listenPort }

// AnnouncePort returns the port Haul tells trackers and peers to connect
// to: the forwarded port when one is known, otherwise the listen port.
func (s *Session) AnnouncePort() int {
	if p := int(s.announcePort.Load()); p != 0 {
		return p
	}
	return s.listenPort
}

// SetAnnouncePort changes the announced port. 0 goes back to the listen
// port. Every active torrent re-announces so trackers learn the new port
// now, not at their next interval.
func (s *Session) SetAnnouncePort(port int) {
	if port < 0 || port > 65535 {
		return
	}
	if int(s.announcePort.Swap(int32(port))) == port {
		return
	}
	s.logger.Info("announce port changed", "announce_port", s.AnnouncePort(), "listen_port", s.listenPort)

	s.mu.RLock()
	var hashes []string
	for hash, mt := range s.torrents {
		if !mt.paused && mt.ready.Load() {
			hashes = append(hashes, hash)
		}
	}
	s.mu.RUnlock()
	for _, hash := range hashes {
		if err := s.Reannounce(hash); err != nil {
			s.logger.Warn("re-announce after port change failed", "hash", hash, "error", err)
		}
	}
}

// readForwardedPort reads a port number from a VPN port-forwarding status
// file (Gluetun's VPN_PORT_FORWARDING_STATUS_FILE: the port on the first
// line). ok is false when the file is missing or holds no usable port.
func readForwardedPort(path string) (port int, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	first, _, _ := strings.Cut(strings.TrimSpace(string(data)), "\n")
	n, err := strconv.Atoi(strings.TrimSpace(first))
	if err != nil || n <= 0 || n > 65535 {
		return 0, false
	}
	return n, true
}

// forwardedPortPoll is how often the status file is re-read.
var forwardedPortPoll = 30 * time.Second

// WatchForwardedPort keeps the announce port equal to the port in the
// status file at path until ctx ends. The VPN gives out a new port when
// it reconnects or the old one expires. A file that goes missing or
// empty (VPN down) leaves the last known port in place: the VPN usually
// comes back with the same one.
func (s *Session) WatchForwardedPort(ctx context.Context, path string) {
	if port, ok := readForwardedPort(path); ok {
		s.SetAnnouncePort(port)
	} else {
		s.logger.Warn("forwarded port file has no port yet; announcing the listen port until it does",
			"path", path, "listen_port", s.listenPort)
	}
	ticker := time.NewTicker(forwardedPortPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if port, ok := readForwardedPort(path); ok {
				s.SetAnnouncePort(port)
			}
		}
	}
}
