package torrent

import (
	"context"
	"fmt"
	"time"

	lt "github.com/anacrolix/torrent"

	"github.com/beacon-stack/haul/internal/core/swarm"
)

// SwarmInfo explains how many peers a torrent has and why: what the
// trackers say exists, how many of those Haul has found, and how many it
// is actually connected to.
type SwarmInfo struct {
	// What trackers report right now. TrackerKnown is false when none
	// answered, in which case the two counts mean nothing.
	TrackerSeeders  int                   `json:"tracker_seeders"`
	TrackerLeechers int                   `json:"tracker_leechers"`
	TrackerKnown    bool                  `json:"tracker_known"`
	TrackersOK      int                   `json:"trackers_ok"`
	TrackersTried   int                   `json:"trackers_tried"`
	CheckedAt       time.Time             `json:"checked_at"`
	Trackers        []swarm.TrackerResult `json:"trackers"`

	// The funnel inside Haul. Found is every peer address learned from
	// trackers, DHT and peer exchange; Dialing is connections being
	// opened; Connected is established connections.
	Found          int `json:"found"`
	Dialing        int `json:"dialing"`
	Connected      int `json:"connected"`
	ConnectedSeeds int `json:"connected_seeds"`
	// Incoming is how many of the connected peers dialled Haul. Zero
	// over a long time, with peers connected, suggests nobody outside can
	// reach the announce port.
	Incoming int `json:"incoming"`
	// BySource counts connected peers by how Haul learned of them:
	// tracker, dht, pex, incoming, other.
	BySource map[string]int `json:"by_source"`

	ListenPort   int `json:"listen_port"`
	AnnouncePort int `json:"announce_port"`
}

// peerSourceName maps the engine's peer-source codes to words.
func peerSourceName(src lt.PeerSource) string {
	switch src {
	case lt.PeerSourceTracker:
		return "tracker"
	case lt.PeerSourceDhtGetPeers, lt.PeerSourceDhtAnnouncePeer:
		return "dht"
	case lt.PeerSourcePex:
		return "pex"
	case lt.PeerSourceIncoming:
		return "incoming"
	default:
		return "other"
	}
}

// Swarm returns the swarm diagnosis for a torrent. It asks the torrent's
// trackers for their counts, reusing answers under five minutes old
// unless fresh is set.
func (s *Session) Swarm(ctx context.Context, hash string, fresh bool) (*SwarmInfo, error) {
	s.mu.RLock()
	mt, ok := s.torrents[hash]
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("torrent not found: %s", hash)
	}

	info := &SwarmInfo{
		BySource:     map[string]int{},
		Trackers:     []swarm.TrackerResult{},
		ListenPort:   s.listenPort,
		AnnouncePort: s.AnnouncePort(),
	}

	trackers, _ := s.Trackers(hash)
	urls := make([]string, 0, len(trackers))
	for _, t := range trackers {
		urls = append(urls, t.URL)
	}
	if res := s.swarm.Check(ctx, []swarm.Target{{InfoHash: hash, Trackers: urls}}, fresh); len(res) == 1 {
		r := res[0]
		info.TrackerSeeders, info.TrackerLeechers, info.TrackerKnown = r.Seeders, r.Leechers, r.Known
		info.TrackersOK, info.TrackersTried, info.CheckedAt = r.TrackersOK, r.TrackersTried, r.CheckedAt
		if r.Trackers != nil {
			info.Trackers = r.Trackers
		}
	}

	if !mt.ready.Load() {
		return info, nil
	}
	stats := mt.t.Stats()
	conns := mt.t.PeerConns()
	numPieces := uint64(mt.t.NumPieces())
	info.Found = stats.TotalPeers
	info.Dialing = stats.HalfOpenPeers
	info.Connected = len(conns)
	for _, pc := range conns {
		if numPieces > 0 && pc.PeerPieces().GetCardinality() == numPieces {
			info.ConnectedSeeds++
		}
		src := peerSourceName(pc.Discovery)
		info.BySource[src]++
		if src == "incoming" {
			info.Incoming++
		}
	}
	// TotalPeers counts addresses waiting to be tried plus those in use;
	// never show fewer found than connected.
	info.Found = max(info.Found, info.Connected)
	return info, nil
}

// CheckSwarms asks trackers about torrents that may not be in Haul at
// all, for Pilot and Prism to check a release before grabbing it.
func (s *Session) CheckSwarms(ctx context.Context, items []swarm.Target) []swarm.Report {
	return s.swarm.Check(ctx, items, false)
}
