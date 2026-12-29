package torrent

import (
	"github.com/anacrolix/dht/v2"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/time/rate"
)

// What /metrics needs from the session: counters for things that happen
// here and leave no event on the bus, and readings of the torrent engine
// that no API route shows. internal/appmetrics turns the readings into
// metrics.

// counters are the session's own metrics, set by Instrument.
type counters struct {
	added     *prometheus.CounterVec
	addFailed *prometheus.CounterVec
	renames   *prometheus.CounterVec
	moves     *prometheus.CounterVec
	watched   *prometheus.CounterVec
}

// Instrument starts counting adds, renames, moves, watch folder files and
// tracker checks. Without it nothing is counted. Call it once, right
// after NewSession.
func (s *Session) Instrument(reg prometheus.Registerer) {
	vec := func(name, help string, labels ...string) *prometheus.CounterVec {
		v := prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, labels)
		reg.MustRegister(v)
		return v
	}
	c := &counters{
		added:     vec("haul_torrents_added_total", "Torrents added, by how they arrived (magnet, http, data-uri, file). Torrents restored at startup are not counted.", "source"),
		addFailed: vec("haul_torrent_add_failures_total", "Torrents that could not be added, by how they arrived (magnet, http, data-uri, file, empty, unknown).", "source"),
		renames:   vec("haul_renames_total", "Files and folders renamed after a download finished, by kind (file, folder) and outcome (ok, failed).", "kind", "outcome"),
		moves:     vec("haul_moves_total", "Torrents moved to another save folder, by outcome (ok, failed).", "outcome"),
		watched:   vec("haul_watch_dir_files_total", "Files picked up from the watch folder, by outcome (added, invalid, unreadable).", "outcome"),
	}
	// Present from the start, so "none yet" reads as 0.
	for _, source := range []string{"magnet", "http", "data-uri", "file"} {
		c.added.WithLabelValues(source)
		c.addFailed.WithLabelValues(source)
	}
	for _, outcome := range []string{"ok", "failed"} {
		c.renames.WithLabelValues("file", outcome)
		c.renames.WithLabelValues("folder", outcome)
		c.moves.WithLabelValues(outcome)
	}
	for _, outcome := range []string{"added", "invalid", "unreadable"} {
		c.watched.WithLabelValues(outcome)
	}
	s.swarm.Instrument(reg)
	s.counters.Store(c)
}

func outcomeOf(err error) string {
	if err != nil {
		return "failed"
	}
	return "ok"
}

// countAdd takes a source from classifyAddSource.
func (s *Session) countAdd(source string, err error) {
	c := s.counters.Load()
	switch {
	case c == nil:
	case err != nil:
		c.addFailed.WithLabelValues(source).Inc()
	default:
		c.added.WithLabelValues(source).Inc()
	}
}

func (s *Session) countRename(kind string, err error) {
	if c := s.counters.Load(); c != nil {
		c.renames.WithLabelValues(kind, outcomeOf(err)).Inc()
	}
}

func (s *Session) countMove(err error) {
	if c := s.counters.Load(); c != nil {
		c.moves.WithLabelValues(outcomeOf(err)).Inc()
	}
}

func (s *Session) countWatched(outcome string) {
	if c := s.counters.Load(); c != nil {
		c.watched.WithLabelValues(outcome).Inc()
	}
}

// EngineStats is a reading of the torrent engine as a whole. The byte and
// piece totals count from startup and include torrents removed since.
type EngineStats struct {
	// Downloaded and Uploaded are torrent data; WireRead and WireWritten
	// add the protocol's own traffic.
	Downloaded, Uploaded  int64
	WireRead, WireWritten int64
	Hashed                int64
	// ChunksWasted is how many of ChunksRead were already had.
	ChunksRead, ChunksWasted int64
	// PiecesGood and PiecesBad count downloaded pieces that passed or
	// failed their hash check.
	PiecesGood, PiecesBad int64

	PeersKnown   int
	PeersDialing int
	// PeersBySource counts connected peers by how Haul learned of them;
	// the keys are peerSourceName's.
	PeersBySource map[string]int

	// DHT is nil when DHT is off.
	DHT *DHTStats

	// StorageOpen is how many torrents have their files open, and
	// StorageMapped how many of those are mapped into memory.
	StorageOpen, StorageMapped int

	// ResumeSaved is false when download progress is only kept in memory
	// and a restart would check or fetch everything again.
	ResumeSaved bool
	// ConfiguredPort is the port asked for, 0 for any. ListenPort differs
	// when it was taken. PortForwarded reports a forwarded port from the VPN.
	ConfiguredPort int
	PortForwarded  bool
	// StallsCheckedAt is when CheckStalls last ran, in Unix time; 0 when
	// it hasn't.
	StallsCheckedAt int64
	// PieceWatchers is how many pages follow a torrent's pieces live.
	PieceWatchers int64
	// DownloadLimit and UploadLimit are in bytes per second, 0 for none.
	DownloadLimit, UploadLimit int64
}

// DHTStats sums the engine's DHT servers (one per listening address).
type DHTStats struct {
	Nodes, GoodNodes, BadNodes int
	Outstanding                int
	Queries, Announces         int64
}

// EngineStats reads the engine's own totals. It holds the engine's lock
// only as long as the torrent list does.
func (s *Session) EngineStats() EngineStats {
	st := s.client.Stats()
	out := EngineStats{
		Downloaded:      st.BytesReadData.Int64(),
		Uploaded:        st.BytesWrittenData.Int64(),
		WireRead:        st.BytesRead.Int64(),
		WireWritten:     st.BytesWritten.Int64(),
		Hashed:          st.BytesHashed.Int64(),
		ChunksRead:      st.ChunksRead.Int64(),
		ChunksWasted:    st.ChunksReadWasted.Int64(),
		PiecesGood:      st.PiecesDirtiedGood.Int64(),
		PiecesBad:       st.PiecesDirtiedBad.Int64(),
		PeersKnown:      st.TotalPeers,
		PeersDialing:    st.ActiveHalfOpenAttempts,
		PeersBySource:   s.peersBySource(),
		ResumeSaved:     s.resumeSaved,
		ConfiguredPort:  s.cfg.ListenPort,
		PortForwarded:   s.announcePort.Load() != 0,
		StallsCheckedAt: s.stallsChecked.Load(),
		PieceWatchers:   s.pieceWatchers.Load(),
		DownloadLimit:   limitOf(s.downloadLimiter),
		UploadLimit:     limitOf(s.uploadLimiter),
	}
	out.StorageOpen, out.StorageMapped = s.mmapPool.counts()
	for _, srv := range s.client.DhtServers() {
		ds, ok := srv.Stats().(dht.ServerStats)
		if !ok {
			continue
		}
		if out.DHT == nil {
			out.DHT = &DHTStats{}
		}
		out.DHT.Nodes += ds.Nodes
		out.DHT.GoodNodes += ds.GoodNodes
		out.DHT.BadNodes += int(ds.BadNodes)
		out.DHT.Outstanding += ds.OutstandingTransactions
		out.DHT.Queries += ds.OutboundQueriesAttempted
		out.DHT.Announces += ds.SuccessfulOutboundAnnouncePeerQueries
	}
	return out
}

// peersBySource counts connected peers across all torrents.
func (s *Session) peersBySource() map[string]int {
	s.mu.RLock()
	ready := make([]*managedTorrent, 0, len(s.torrents))
	for _, mt := range s.torrents {
		if mt.ready.Load() {
			ready = append(ready, mt)
		}
	}
	s.mu.RUnlock()

	out := map[string]int{"tracker": 0, "dht": 0, "pex": 0, "incoming": 0, "other": 0}
	for _, mt := range ready {
		for _, pc := range mt.t.PeerConns() {
			out[peerSourceName(pc.Discovery)]++
		}
	}
	return out
}

func limitOf(l *rate.Limiter) int64 {
	if l == nil || l.Limit() == rate.Inf {
		return 0
	}
	return int64(l.Limit())
}
