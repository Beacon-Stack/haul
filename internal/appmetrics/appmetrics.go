// Package appmetrics adds Haul's own figures to what /metrics serves:
// torrents and transfers, peers, stalls, ports, the VPN and disk space.
// The figures every Beacon app has in common (requests, log lines,
// memory) come from pulse/pkg/metrics. Counters for adds, renames, moves
// and tracker checks are in torrent.Session.Instrument, where those
// things happen.
//
// A label value always comes from a short fixed list or from the
// categories set up in Haul. Torrent names, info hashes, paths, tracker
// addresses and IP addresses are never labels.
package appmetrics

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/beacon-stack/pulse/pkg/metrics"

	"github.com/beacon-stack/haul/internal/api/ws"
	"github.com/beacon-stack/haul/internal/core/category"
	"github.com/beacon-stack/haul/internal/core/torrent"
	"github.com/beacon-stack/haul/internal/events"
)

// Deps is where the figures are read from. Anything nil is left out.
type Deps struct {
	Session    *torrent.Session
	Categories *category.Service
	DB         *sql.DB
	// DataDir is the folder holding the database.
	DataDir string
	WSHub   *ws.Hub
}

// Register adds Haul's figures to m.
func Register(m *metrics.Registry, d Deps) {
	if d.Session != nil {
		m.Snapshot("torrents", func(_ context.Context, s *metrics.Set) error { return torrents(d, s) })
		m.Snapshot("engine", func(_ context.Context, s *metrics.Set) error { engine(d.Session, s); return nil })
		m.Snapshot("disk", func(_ context.Context, s *metrics.Set) error { return disk(d, s) })
		m.Snapshot("vpn", func(_ context.Context, s *metrics.Set) error { vpn(s); return nil })
	}
	if d.DB != nil {
		m.Snapshot("history", func(ctx context.Context, s *metrics.Set) error { return history(ctx, d.DB, s) })
	}
	if d.WSHub != nil {
		m.Gauge("haul_websocket_clients", "Browsers holding a live-update connection.", func() float64 { return float64(d.WSHub.Clients()) })
		m.Snapshot("websocket", func(_ context.Context, s *metrics.Set) error {
			s.Counter("haul_websocket_events_dropped_total", "Live updates not delivered because a browser was too slow to take them.", float64(d.WSHub.Dropped()))
			return nil
		})
	}
}

func flag(on bool) float64 {
	if on {
		return 1
	}
	return 0
}

// states are the ones Haul puts a torrent in. torrent.Status also has
// "checking" and "failed", which nothing sets.
var states = []torrent.Status{
	torrent.StatusDownloading, torrent.StatusSeeding, torrent.StatusPaused, torrent.StatusQueued, torrent.StatusCompleted,
}

var stallReasons = []string{
	torrent.ReasonNoPeersEver, torrent.ReasonNoPeers, torrent.ReasonNoSeeders, torrent.ReasonNoDataReceived,
}

// knownCategories get their own label even when nobody has set them up in
// Haul: "tv" and "movies" are what Pilot and Prism send by default.
var knownCategories = []string{"tv", "movies"}

// torrents counts the torrent list, the same reading the UI shows.
func torrents(d Deps, s *metrics.Set) error {
	perCategory := map[string]int{"none": 0, "other": 0}
	for _, name := range knownCategories {
		perCategory[name] = 0
	}
	if d.Categories != nil {
		cats, err := d.Categories.List()
		if err != nil {
			return err
		}
		for _, c := range cats {
			perCategory[c.Name] = 0
		}
		s.Gauge("haul_categories", "Categories set up in Haul.", float64(len(cats)))
	}
	perState := map[torrent.Status]int{}
	for _, state := range states {
		perState[state] = 0
	}
	perRequester := map[string]int{"pilot": 0, "prism": 0, "manual": 0, "other": 0, "none": 0}

	var active, waiting, attention, seeds int
	var down, up, size, have, uploaded int64
	for _, t := range d.Session.List() {
		perState[t.Status]++
		perCategory[bucket(perCategory, t.Category)]++
		perRequester[bucket(perRequester, strings.ToLower(t.Requester))]++
		if t.Status == torrent.StatusDownloading {
			// Size is only known once the metadata has arrived.
			if t.Size > 0 {
				active++
			} else {
				waiting++
			}
		}
		if t.StalledAt != nil {
			attention++
		}
		seeds += t.Seeds
		down += t.DownloadRate
		up += t.UploadRate
		size += t.Size
		have += t.Downloaded
		uploaded += t.Uploaded
	}

	for state, n := range perState {
		s.Gauge("haul_torrents", "Torrents by state: downloading, seeding, paused (by the user or the stall check), queued (waiting for a download slot), completed (finished and not seeding). A torrent waiting for its metadata counts as downloading.", float64(n), "state", string(state))
	}
	for name, n := range perCategory {
		s.Gauge("haul_torrents_by_category", "Torrents by category. A category not set up in Haul is counted under other.", float64(n), "category", name)
	}
	for name, n := range perRequester {
		s.Gauge("haul_torrents_by_requester", "Torrents by who asked for them: pilot, prism, manual, other, or none when nobody said.", float64(n), "requester", name)
	}
	s.Gauge("haul_active_downloads", "Torrents downloading now, the ones haul_max_active_downloads limits.", float64(active))
	s.Gauge("haul_max_active_downloads", "Most torrents allowed to download at once; 0 is no limit.", float64(max(d.Session.MaxActiveDownloads(), 0)))
	s.Gauge("haul_torrents_awaiting_metadata", "Magnet links whose file list has not arrived yet.", float64(waiting))
	s.Gauge("haul_seeds_connected", "Connected peers that have the whole torrent.", float64(seeds))
	s.Gauge("haul_download_rate_bytes_per_second", "Download speed of all torrents, smoothed as the UI shows it. rate(haul_downloaded_bytes_total) is exact.", float64(down))
	s.Gauge("haul_upload_rate_bytes_per_second", "Upload speed of all torrents, smoothed as the UI shows it. rate(haul_uploaded_bytes_total) is exact.", float64(up))
	s.Gauge("haul_torrents_size_bytes", "Size of all torrents in the list.", float64(size))
	s.Gauge("haul_torrents_completed_bytes", "How much of haul_torrents_size_bytes is on disk.", float64(have))
	ratio := 0.0
	if have > 0 {
		ratio = float64(uploaded) / float64(have)
	}
	s.Gauge("haul_seed_ratio", "Bytes uploaded since startup divided by bytes on disk, over all torrents in the list. Haul does not keep upload totals across restarts.", ratio)

	stalled := map[string]int{"other": 0}
	for _, reason := range stallReasons {
		stalled[reason] = 0
	}
	for _, t := range d.Session.ListStalled() {
		stalled[bucket(stalled, t.Reason)]++
	}
	for reason, n := range stalled {
		s.Gauge("haul_torrents_stalled", "Running torrents making no progress, by reason; no_peers_ever is a dead torrent. Always 0 for the first ten minutes after startup.", float64(n), "reason", reason)
	}
	s.Gauge("haul_torrents_needing_attention", "Torrents the stall check gave up on and paused; they stay so until resumed.", float64(attention))
	return nil
}

// bucket returns the label value for v: v itself when it is one of the
// keys, "none" when it is empty, otherwise "other".
func bucket(known map[string]int, v string) string {
	if v == "" {
		v = "none"
	}
	if _, ok := known[v]; ok {
		return v
	}
	return "other"
}

// engine reports the torrent engine's own totals and settings.
func engine(session *torrent.Session, s *metrics.Set) {
	e := session.EngineStats()
	s.Counter("haul_downloaded_bytes_total", "Torrent data received since startup, removed torrents included.", float64(e.Downloaded))
	s.Counter("haul_uploaded_bytes_total", "Torrent data sent since startup, removed torrents included.", float64(e.Uploaded))
	s.Counter("haul_wire_received_bytes_total", "Everything received from peers since startup, protocol traffic included.", float64(e.WireRead))
	s.Counter("haul_wire_sent_bytes_total", "Everything sent to peers since startup, protocol traffic included.", float64(e.WireWritten))
	s.Counter("haul_hashed_bytes_total", "Bytes read back to check their hash since startup.", float64(e.Hashed))
	s.Counter("haul_chunks_received_total", "Chunks of torrent data received since startup.", float64(e.ChunksRead))
	s.Counter("haul_chunks_wasted_total", "Chunks received that were not needed.", float64(e.ChunksWasted))
	s.Counter("haul_pieces_total", "Downloaded pieces checked against their hash, by result (good, bad). Bad ones are fetched again.", float64(e.PiecesGood), "result", "good")
	s.Counter("haul_pieces_total", "Downloaded pieces checked against their hash, by result (good, bad). Bad ones are fetched again.", float64(e.PiecesBad), "result", "bad")

	for source, n := range e.PeersBySource {
		s.Gauge("haul_peers_connected", "Connected peers by how Haul learned of them: tracker, dht, pex, incoming, other. No incoming peers for a long time suggests the announced port cannot be reached.", float64(n), "source", source)
	}
	s.Gauge("haul_peers_known", "Peer addresses known for all torrents, connected or not.", float64(e.PeersKnown))
	s.Gauge("haul_peers_dialing", "Connections to peers being opened.", float64(e.PeersDialing))

	s.Gauge("haul_dht_enabled", "1 when DHT is running.", flag(e.DHT != nil))
	if e.DHT != nil {
		s.Gauge("haul_dht_nodes", "Nodes in the DHT table.", float64(e.DHT.Nodes))
		s.Gauge("haul_dht_good_nodes", "Nodes in the DHT table that answered lately or are yet to be asked.", float64(e.DHT.GoodNodes))
		s.Gauge("haul_dht_bad_nodes", "DHT nodes blocked for misbehaving.", float64(e.DHT.BadNodes))
		s.Gauge("haul_dht_outstanding_queries", "DHT queries waiting for an answer.", float64(e.DHT.Outstanding))
		s.Counter("haul_dht_queries_total", "DHT queries sent since startup.", float64(e.DHT.Queries))
		s.Counter("haul_dht_announces_total", "DHT announces a node accepted since startup.", float64(e.DHT.Announces))
	}

	s.Gauge("haul_listen_port", "The port Haul listens on for peers.", float64(session.ListenPort()))
	s.Gauge("haul_configured_listen_port", "The port Haul was told to listen on, 0 for any. haul_listen_port differs when it was in use.", float64(e.ConfiguredPort))
	s.Gauge("haul_announce_port", "The port Haul tells trackers and peers to connect to.", float64(session.AnnouncePort()))
	s.Gauge("haul_port_forwarded", "1 when the announced port is one the VPN forwards.", flag(e.PortForwarded))
	s.Gauge("haul_download_limit_bytes_per_second", "Download speed limit; 0 is no limit.", float64(e.DownloadLimit))
	s.Gauge("haul_upload_limit_bytes_per_second", "Upload speed limit; 0 is no limit.", float64(e.UploadLimit))
	s.Gauge("haul_alt_speed_active", "1 while alternative speed mode is on.", flag(session.IsAltSpeedActive()))

	s.Gauge("haul_storage_open", "Torrents whose files the engine has open.", float64(e.StorageOpen))
	s.Gauge("haul_storage_mapped", "Torrents whose files are mapped into memory; idle ones are let go.", float64(e.StorageMapped))
	s.Gauge("haul_resume_saved", "1 when download progress is saved to disk, 0 when the store could not be opened and a restart starts from nothing.", flag(e.ResumeSaved))
	s.Gauge("haul_piece_watchers", "Browser pages following a torrent's pieces live.", float64(e.PieceWatchers))
	if e.StallsCheckedAt > 0 {
		s.Gauge("haul_stall_check_timestamp_seconds", "When torrents were last checked for stalls, in Unix time. It runs every 30 seconds.", float64(e.StallsCheckedAt))
	}
}

// vpn reports the last VPN check, once there has been one.
func vpn(s *metrics.Set) {
	at := torrent.VPNCheckedAt()
	if at.IsZero() {
		return
	}
	active, _, ip := torrent.GetVPNStatus()
	s.Gauge("haul_vpn_active", "1 when the last check found a VPN tunnel.", flag(active))
	s.Gauge("haul_external_ip_known", "1 when the last check could look up Haul's public address, 0 when the internet could not be reached.", flag(ip != ""))
	s.Gauge("haul_vpn_check_timestamp_seconds", "When the VPN was last checked, in Unix time. It runs every five minutes.", float64(at.Unix()))
}

// disk reports the space on the filesystems Haul writes to. A folder
// that cannot be read, or does not exist yet, is left out.
func disk(d Deps, s *metrics.Set) error {
	space := func(folder, category, path string) {
		if path == "" {
			return
		}
		free, total := torrent.DiskSpace(path)
		if total == 0 {
			return
		}
		s.Gauge("haul_disk_free_bytes", "Free space where Haul writes, by folder: downloads (the download folder), category (a category's own save folder), data (the database). A folder that cannot be read is missing.", float64(free), "folder", folder, "category", category)
		s.Gauge("haul_disk_size_bytes", "Size of the filesystem behind haul_disk_free_bytes.", float64(total), "folder", folder, "category", category)
	}
	space("downloads", "", d.Session.DownloadDir())
	space("data", "", d.DataDir)
	if d.Categories == nil {
		return nil
	}
	cats, err := d.Categories.List()
	if err != nil {
		return err
	}
	for _, c := range cats {
		space("category", c.Name, c.SavePath)
	}
	return nil
}

// history counts what the database remembers, which outlives both
// restarts and the torrents themselves. The torrents query keeps to
// columns stored before the .torrent bytes: reading a later one
// (removed_at) makes SQLite walk through those bytes for every row.
func history(ctx context.Context, db *sql.DB, s *metrics.Set) error {
	var all, completed, size, activity, bytes int64
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*), COUNT(completed_at), COALESCE(SUM(CASE WHEN completed_at IS NOT NULL THEN size_bytes END), 0)
		FROM torrents`).Scan(&all, &completed, &size); err != nil {
		return err
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM torrent_events`).Scan(&activity); err != nil {
		return err
	}
	if err := db.QueryRowContext(ctx, `SELECT page_count * page_size FROM pragma_page_count(), pragma_page_size()`).Scan(&bytes); err != nil {
		return err
	}
	s.Gauge("haul_history_torrents", "Torrents Haul remembers, removed ones included.", float64(all))
	s.Gauge("haul_history_completed_torrents", "Remembered torrents that finished downloading.", float64(completed))
	s.Gauge("haul_history_completed_bytes", "Total size of the remembered torrents that finished downloading.", float64(size))
	s.Gauge("haul_activity_events", "Entries in the activity history.", float64(activity))
	s.Gauge("haul_database_size_bytes", "Size of the database.", float64(bytes))
	return nil
}

// eventCounter counts what the event bus carries.
type eventCounter struct {
	completed  prometheus.Counter
	removed    prometheus.Counter
	stalls     *prometheus.CounterVec
	queueMoves *prometheus.CounterVec
	seedLimits *prometheus.CounterVec

	// Info hashes already counted as finished or dead. Moving a finished
	// torrent publishes its completion again, and a dead torrent is
	// published at every stall check. Removal forgets the hash.
	mu       sync.Mutex
	finished map[string]bool
	dead     map[string]bool
}

var (
	queueActions = []string{"queued", "resumed"}
	seedActions  = []string{"pause", "remove", "remove_with_data"}
)

// CountEvents counts torrents finishing, stalling, being removed and
// moving through the queue. Call it once, before the session exists, so
// nothing is missed.
func CountEvents(m *metrics.Registry, bus *events.Bus) {
	c := &eventCounter{
		completed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "haul_torrents_completed_total",
			Help: "Torrents that finished downloading.",
		}),
		removed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "haul_torrents_removed_total",
			Help: "Torrents removed, by anyone or by a seed limit.",
		}),
		stalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "haul_stall_events_total",
			Help: "Torrents found dead (no_peers_ever, counted once each) or paused after stalling (the other reasons).",
		}, []string{"reason"}),
		queueMoves: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "haul_queue_moves_total",
			Help: "Torrents the download limit put on hold (queued) or let run again (resumed).",
		}, []string{"action"}),
		seedLimits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "haul_seed_limits_reached_total",
			Help: "Torrents that reached their seed limit, by limit (ratio, time) and what was done (pause, remove, remove_with_data).",
		}, []string{"limit", "action"}),
		finished: map[string]bool{},
		dead:     map[string]bool{},
	}
	// Present from the start, so "none yet" reads as 0.
	for _, reason := range stallReasons {
		c.stalls.WithLabelValues(reason)
	}
	for _, action := range queueActions {
		c.queueMoves.WithLabelValues(action)
	}
	for _, action := range seedActions {
		c.seedLimits.WithLabelValues("ratio", action)
		c.seedLimits.WithLabelValues("time", action)
	}
	m.Registerer().MustRegister(c.completed, c.removed, c.stalls, c.queueMoves, c.seedLimits)
	bus.Subscribe(c.handle)
}

func (c *eventCounter) handle(_ context.Context, e events.Event) {
	switch e.Type {
	case events.TypeTorrentCompleted:
		if c.first(c.finished, e.InfoHash) {
			c.completed.Inc()
		}
	case events.TypeTorrentRemoved:
		c.mu.Lock()
		delete(c.finished, e.InfoHash)
		delete(c.dead, e.InfoHash)
		c.mu.Unlock()
		c.removed.Inc()
	case events.TypeTorrentStalled:
		reason, _ := e.Data["reason"].(string)
		if reason == torrent.ReasonNoPeersEver && !c.first(c.dead, e.InfoHash) {
			return
		}
		c.stalls.WithLabelValues(oneOf(stallReasons, reason, "other")).Inc()
	case events.TypeTorrentStateChanged:
		if action, _ := e.Data["queue_action"].(string); action != "" {
			c.queueMoves.WithLabelValues(oneOf(queueActions, action, "other")).Inc()
			return
		}
		limit := ""
		switch e.Data["reason"] {
		case "seed_ratio_limit":
			limit = "ratio"
		case "seed_time_limit":
			limit = "time"
		default:
			return
		}
		// An action Haul doesn't know pauses the torrent.
		action, _ := e.Data["action"].(string)
		c.seedLimits.WithLabelValues(limit, oneOf(seedActions, action, "pause")).Inc()
	}
}

// first reports whether hash is new to seen, and adds it.
func (c *eventCounter) first(seen map[string]bool, hash string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if seen[hash] {
		return false
	}
	seen[hash] = true
	return true
}

func oneOf(known []string, v, otherwise string) string {
	if slices.Contains(known, v) {
		return v
	}
	return otherwise
}
