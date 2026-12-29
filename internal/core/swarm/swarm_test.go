package swarm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/types/infohash"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

const (
	hashA = "e153b91ee97f0908aee5fd6b9ac1b77340543365"
	hashB = "d12eb0f8a38d4655935b3acde812fc19faa0d132"
)

// fakeTrackers answers scrapes from a table: tracker URL -> hash -> counts.
// A tracker missing from the table fails.
type fakeTrackers struct {
	mu    sync.Mutex
	table map[string]map[string]Counts
	calls map[string]int
}

func (f *fakeTrackers) scrape(_ context.Context, u string, hashes []string) ([]Counts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = make(map[string]int)
	}
	f.calls[u]++
	byHash, ok := f.table[u]
	if !ok {
		return nil, errors.New("connection refused")
	}
	out := make([]Counts, len(hashes))
	for i, h := range hashes {
		out[i] = byHash[h]
	}
	return out, nil
}

func newTestChecker(f *fakeTrackers, extra ...string) *Checker {
	return NewCheckerWithScrape(extra, f.scrape)
}

func TestCheckTakesTheLargestCountNotTheSum(t *testing.T) {
	f := &fakeTrackers{table: map[string]map[string]Counts{
		"udp://one.example:1337/announce": {hashA: {Seeders: 6, Leechers: 2}},
		"udp://two.example:1337/announce": {hashA: {Seeders: 4, Leechers: 9}},
	}}
	c := newTestChecker(f)
	got := c.Check(context.Background(), []Target{{InfoHash: hashA, Trackers: []string{
		"udp://one.example:1337/announce", "udp://two.example:1337/announce", "udp://dead.example:6969/announce",
	}}}, false)

	if len(got) != 1 {
		t.Fatalf("got %d results, want 1", len(got))
	}
	r := got[0]
	if r.Seeders != 6 || r.Leechers != 9 {
		t.Fatalf("seeders/leechers = %d/%d, want 6/9 (largest per tracker, never the sum)", r.Seeders, r.Leechers)
	}
	if !r.Known || r.TrackersOK != 2 || r.TrackersTried != 3 {
		t.Fatalf("known=%v ok=%d tried=%d, want true 2 3", r.Known, r.TrackersOK, r.TrackersTried)
	}
	last := r.Trackers[len(r.Trackers)-1]
	if last.OK || last.Error != "connection refused" {
		t.Fatalf("failed tracker should sort last with its reason, got %+v", last)
	}
}

// When no tracker answers, the count is unknown. Reporting 0 would make
// a healthy torrent look dead.
func TestCheckAllTrackersDownIsUnknownNotZero(t *testing.T) {
	c := newTestChecker(&fakeTrackers{})
	r := c.Check(context.Background(), []Target{{InfoHash: hashA, Trackers: []string{"udp://dead.example:6969/announce"}}}, false)[0]
	if r.Known {
		t.Fatalf("known = true with no tracker answering: %+v", r)
	}
	if r.TrackersOK != 0 || r.TrackersTried != 1 {
		t.Fatalf("ok=%d tried=%d, want 0 1", r.TrackersOK, r.TrackersTried)
	}
}

func TestCheckBatchesHashesPerTrackerAndUsesExtraTrackers(t *testing.T) {
	shared := "udp://shared.example:1337/announce"
	f := &fakeTrackers{table: map[string]map[string]Counts{
		shared: {hashA: {Seeders: 3}, hashB: {Seeders: 70}},
	}}
	c := newTestChecker(f, shared)
	got := c.Check(context.Background(), []Target{{InfoHash: hashA}, {InfoHash: hashB}, {InfoHash: "not-a-hash"}}, false)

	if len(got) != 2 {
		t.Fatalf("got %d results, want 2 (the malformed hash is skipped)", len(got))
	}
	if got[0].InfoHash != hashA || got[0].Seeders != 3 || got[1].InfoHash != hashB || got[1].Seeders != 70 {
		t.Fatalf("results out of order or wrong: %+v", got)
	}
	if f.calls[shared] != 1 {
		t.Fatalf("tracker asked %d times, want once for both torrents", f.calls[shared])
	}
}

func TestCheckReusesRecentResults(t *testing.T) {
	u := "udp://one.example:1337/announce"
	f := &fakeTrackers{table: map[string]map[string]Counts{u: {hashA: {Seeders: 5}}}}
	c := newTestChecker(f)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	items := []Target{{InfoHash: hashA, Trackers: []string{u}}}

	c.Check(context.Background(), items, false)
	now = now.Add(2 * time.Minute)
	c.Check(context.Background(), items, false)
	if f.calls[u] != 1 {
		t.Fatalf("tracker asked %d times within five minutes, want 1", f.calls[u])
	}
	c.Check(context.Background(), items, true)
	if f.calls[u] != 2 {
		t.Fatalf("fresh check asked the tracker %d times in total, want 2", f.calls[u])
	}
	now = now.Add(6 * time.Minute)
	c.Check(context.Background(), items, false)
	if f.calls[u] != 3 {
		t.Fatalf("stale result was reused: tracker asked %d times, want 3", f.calls[u])
	}
}

func TestInstrumentCountsTrackersAsked(t *testing.T) {
	f := &fakeTrackers{table: map[string]map[string]Counts{
		"udp://up.example:1337/announce": {hashA: {Seeders: 3}},
	}}
	c := NewCheckerWithScrape(nil, f.scrape)
	c.Instrument(prometheus.NewRegistry())
	target := []Target{{InfoHash: hashA, Trackers: []string{"udp://up.example:1337/announce", "http://down.example/announce"}}}
	c.Check(context.Background(), target, false)
	c.Check(context.Background(), target, false) // reused, nobody asked

	for labels, want := range map[[2]string]float64{
		{"udp", "ok"}: 1, {"udp", "failed"}: 0, {"http", "ok"}: 0, {"http", "failed"}: 1,
	} {
		if got := testutil.ToFloat64(c.scrapes.WithLabelValues(labels[0], labels[1])); got != want {
			t.Errorf("%v = %v, want %v", labels, got, want)
		}
	}
}

func TestScrapeURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://t.example/announce", "http://t.example/scrape"},
		{"https://t.example:443/announce", "https://t.example:443/scrape"},
		{"http://t.example/x/announce.php?passkey=1", "http://t.example/x/scrape.php?passkey=1"},
		{"http://t.example/a", ""},
		{"http://t.example/", ""},
	}
	for _, c := range cases {
		u, _ := url.Parse(c.in)
		got, ok := scrapeURL(u)
		if c.want == "" {
			if ok {
				t.Errorf("scrapeURL(%q) = %q, want none", c.in, got)
			}
			continue
		}
		if !ok || got.String() != c.want {
			t.Errorf("scrapeURL(%q) = %v, %v; want %q", c.in, got, ok, c.want)
		}
	}
}

func TestScrapeHTTP(t *testing.T) {
	ih := infohash.FromHexString(hashA)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/scrape" {
			http.NotFound(w, r)
			return
		}
		if got := r.URL.Query().Get("info_hash"); got != ih.AsString() {
			t.Errorf("info_hash sent as %q, want the 20 raw bytes", got)
		}
		body, _ := bencode.Marshal(map[string]any{"files": map[string]any{
			ih.AsString(): map[string]any{"complete": 12, "incomplete": 3, "downloaded": 400},
		}})
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL + "/announce")
	other := infohash.FromHexString(hashB)
	got, err := scrapeHTTP(context.Background(), u, []infohash.T{ih, other})
	if err != nil {
		t.Fatalf("scrapeHTTP: %v", err)
	}
	if got[0] != (Counts{12, 3, 400}) {
		t.Fatalf("counts = %+v, want {12 3 400}", got[0])
	}
	if got[1] != (Counts{}) {
		t.Fatalf("a torrent the tracker left out should be zero, got %+v", got[1])
	}
}

func TestCleanTrackers(t *testing.T) {
	got := cleanTrackers([]string{
		"udp://a.example:1337/announce",
		"UDP://A.example:1337/announce",
		" http://b.example/announce ",
		"http://b.example/nope",
		"wss://c.example/announce",
		"garbage",
		"",
	})
	if len(got) != 2 || got[0] != "udp://a.example:1337/announce" || got[1] != "http://b.example/announce" {
		t.Fatalf("cleanTrackers = %q", got)
	}
}
