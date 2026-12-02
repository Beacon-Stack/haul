package torrent

import (
	"context"
	"testing"

	lt "github.com/anacrolix/torrent"

	"github.com/beacon-stack/haul/internal/config"
	"github.com/beacon-stack/haul/internal/core/swarm"
)

func TestSwarm(t *testing.T) {
	s := newPortTestSession(t, config.TorrentConfig{})
	// Every tracker says 7 seeders, 2 leechers, except one that is down.
	const down = "udp://tracker.opentrackr.org:1337/announce"
	s.swarm = swarm.NewCheckerWithScrape(nil, func(_ context.Context, u string, hashes []string) ([]swarm.Counts, error) {
		if u == down {
			return nil, context.DeadlineExceeded
		}
		out := make([]swarm.Counts, len(hashes))
		for i := range out {
			out[i] = swarm.Counts{Seeders: 7, Leechers: 2}
		}
		return out, nil
	})
	s.SetAnnouncePort(29841)

	if _, err := s.Swarm(context.Background(), "0000000000000000000000000000000000000000", false); err == nil {
		t.Fatal("Swarm of an unknown torrent should fail")
	}

	const magnet = "magnet:?xt=urn:btih:e153b91ee97f0908aee5fd6b9ac1b77340543365&tr=" +
		"udp%3A%2F%2Ftracker.opentrackr.org%3A1337%2Fannounce&tr=udp%3A%2F%2Fexample.invalid%3A6969%2Fannounce"
	added, err := s.Add(context.Background(), AddRequest{URI: magnet, Paused: true})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	info, err := s.Swarm(context.Background(), added.InfoHash, false)
	if err != nil {
		t.Fatalf("Swarm: %v", err)
	}
	if !info.TrackerKnown || info.TrackerSeeders != 7 || info.TrackerLeechers != 2 {
		t.Fatalf("tracker counts = known %v, %d seeders, %d leechers; want true, 7, 2",
			info.TrackerKnown, info.TrackerSeeders, info.TrackerLeechers)
	}
	if info.TrackersTried < 2 || info.TrackersOK != info.TrackersTried-1 {
		t.Fatalf("trackers ok/tried = %d/%d, want all but the one that is down", info.TrackersOK, info.TrackersTried)
	}
	var sawDown bool
	for _, tr := range info.Trackers {
		if tr.URL == down {
			sawDown = true
			if tr.OK || tr.Error != "no answer (timed out)" {
				t.Fatalf("down tracker reported as %+v", tr)
			}
		}
	}
	if !sawDown {
		t.Fatal("the torrent's own tracker is missing from the per-tracker list")
	}
	if info.Connected != 0 || info.Incoming != 0 {
		t.Fatalf("a torrent with no peers shows connected=%d incoming=%d", info.Connected, info.Incoming)
	}
	if info.AnnouncePort != 29841 || info.ListenPort != s.ListenPort() {
		t.Fatalf("ports = listen %d announce %d", info.ListenPort, info.AnnouncePort)
	}
}

func TestPeerSourceName(t *testing.T) {
	cases := map[lt.PeerSource]string{
		lt.PeerSourceTracker:         "tracker",
		lt.PeerSourceDhtGetPeers:     "dht",
		lt.PeerSourceDhtAnnouncePeer: "dht",
		lt.PeerSourcePex:             "pex",
		lt.PeerSourceIncoming:        "incoming",
		lt.PeerSourceDirect:          "other",
	}
	for src, want := range cases {
		if got := peerSourceName(src); got != want {
			t.Errorf("peerSourceName(%q) = %q, want %q", src, got, want)
		}
	}
}
