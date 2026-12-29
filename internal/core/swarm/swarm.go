// Package swarm asks trackers how many seeders and leechers a torrent
// has, without joining it.
//
// A tracker scrape (BEP 48, and BEP 15 for UDP) returns counts for an
// info hash and registers nothing, so it is safe to run for torrents
// nobody has added. Haul uses it to show per-tracker status for a running
// torrent, and Pilot and Prism use it to check a release's advertised
// seed count before grabbing. An indexer's own number is whatever its
// site last cached, which is often hours old.
//
// The counts are still what trackers say: a seeder behind NAT or with no
// free upload slots is counted but may never serve a byte.
package swarm

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/tracker"
	"github.com/anacrolix/torrent/types/infohash"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	// perTrackerTimeout bounds one tracker. Dead trackers are common in
	// magnet links, and a UDP tracker that is gone never answers.
	perTrackerTimeout = 6 * time.Second
	// maxTrackers bounds how many trackers one check talks to.
	maxTrackers = 24
	// maxHashesPerScrape keeps a UDP scrape inside one packet (BEP 15
	// allows about 74 hashes).
	maxHashesPerScrape = 50
	// cacheTTL is how long a result is reused. Trackers update their
	// counts on announce intervals of many minutes, so asking again
	// sooner learns nothing.
	cacheTTL = 5 * time.Minute
)

// TrackerResult is one tracker's answer for one torrent.
type TrackerResult struct {
	URL        string `json:"url"`
	OK         bool   `json:"ok"`
	Seeders    int    `json:"seeders"`
	Leechers   int    `json:"leechers"`
	Completed  int    `json:"completed"`
	Error      string `json:"error,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

// Report is what the trackers said about one torrent.
type Report struct {
	InfoHash string `json:"info_hash"`
	// Seeders and Leechers are the largest counts any one tracker
	// reported. Peers announce to several trackers at once, so adding the
	// trackers up would count the same peers repeatedly.
	Seeders  int `json:"seeders"`
	Leechers int `json:"leechers"`
	// TrackersOK is how many trackers answered, of TrackersTried. With
	// none, Seeders is unknown, not zero: see Known.
	TrackersOK    int             `json:"trackers_ok"`
	TrackersTried int             `json:"trackers_tried"`
	Known         bool            `json:"known"`
	CheckedAt     time.Time       `json:"checked_at"`
	Trackers      []TrackerResult `json:"trackers,omitempty"`
}

// Target is one torrent to check and the trackers to ask about it.
type Target struct {
	InfoHash string   `json:"info_hash"`
	Trackers []string `json:"trackers,omitempty"`
}

// ScrapeFunc asks one tracker about a batch of info hashes (40-character
// hex). The result has one entry per hash, in order.
type ScrapeFunc func(ctx context.Context, trackerURL string, hashes []string) ([]Counts, error)

// Counts is one tracker's numbers for one torrent.
type Counts struct{ Seeders, Leechers, Completed int }

// Checker runs scrapes and remembers recent results.
type Checker struct {
	// extraTrackers are asked about every torrent in addition to its own:
	// a magnet link often lists few trackers or dead ones.
	extraTrackers []string
	scrape        ScrapeFunc
	now           func() time.Time
	// scrapes counts trackers asked; nil until Instrument.
	scrapes *prometheus.CounterVec

	mu    sync.Mutex
	cache map[string]Report
}

// NewChecker returns a Checker that also asks extraTrackers about every
// torrent.
func NewChecker(extraTrackers []string) *Checker {
	return NewCheckerWithScrape(extraTrackers, scrapeTracker)
}

// NewCheckerWithScrape is NewChecker with the network call replaced, for
// tests.
func NewCheckerWithScrape(extraTrackers []string, scrape ScrapeFunc) *Checker {
	return &Checker{
		extraTrackers: extraTrackers,
		scrape:        scrape,
		now:           time.Now,
		cache:         make(map[string]Report),
	}
}

// Instrument counts every tracker asked, by protocol and whether it
// answered. Call it before the first Check.
func (c *Checker) Instrument(reg prometheus.Registerer) {
	c.scrapes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "haul_tracker_scrapes_total",
		Help: "Trackers asked for a torrent's seeder and leecher counts, by protocol (udp, http) and outcome (ok, failed). Announces, which the torrent engine makes itself, are not included.",
	}, []string{"protocol", "outcome"})
	for _, protocol := range []string{"udp", "http"} {
		c.scrapes.WithLabelValues(protocol, "ok")
		c.scrapes.WithLabelValues(protocol, "failed")
	}
	reg.MustRegister(c.scrapes)
}

func (c *Checker) countScrape(trackerURL string, err error) {
	if c.scrapes == nil {
		return
	}
	protocol, outcome := "http", "ok"
	if strings.HasPrefix(strings.ToLower(trackerURL), "udp") {
		protocol = "udp"
	}
	if err != nil {
		outcome = "failed"
	}
	c.scrapes.WithLabelValues(protocol, outcome).Inc()
}

// NormalizeHash returns the 40-character lowercase hex form of an info
// hash, or false if h isn't one.
func NormalizeHash(h string) (string, bool) {
	h = strings.ToLower(strings.TrimSpace(h))
	if len(h) != 40 {
		return "", false
	}
	if _, err := hex.DecodeString(h); err != nil {
		return "", false
	}
	return h, true
}

// Check asks the trackers about every item and returns one Report per
// valid item, in order. Items with a malformed hash are skipped. Results
// newer than five minutes are reused unless fresh is set.
func (c *Checker) Check(ctx context.Context, items []Target, fresh bool) []Report {
	type want struct {
		hash     string
		trackers []string
	}
	var order []string
	wants := make(map[string]*want)
	for _, it := range items {
		h, ok := NormalizeHash(it.InfoHash)
		if !ok {
			continue
		}
		w := wants[h]
		if w == nil {
			w = &want{hash: h}
			wants[h] = w
			order = append(order, h)
		}
		w.trackers = append(w.trackers, it.Trackers...)
	}

	results := make(map[string]Report, len(order))
	// byTracker: which hashes each tracker gets asked about.
	byTracker := make(map[string][]string)
	var trackerOrder []string
	now := c.now()
	c.mu.Lock()
	for _, h := range order {
		if cached, ok := c.cache[h]; ok && !fresh && now.Sub(cached.CheckedAt) < cacheTTL {
			results[h] = cached
			continue
		}
		for _, u := range cleanTrackers(append(wants[h].trackers, c.extraTrackers...)) {
			if _, seen := byTracker[u]; !seen {
				trackerOrder = append(trackerOrder, u)
			}
			byTracker[u] = append(byTracker[u], h)
		}
	}
	c.mu.Unlock()

	// Ask the trackers shared by the most torrents first when there are
	// too many to ask them all.
	sort.SliceStable(trackerOrder, func(i, j int) bool {
		return len(byTracker[trackerOrder[i]]) > len(byTracker[trackerOrder[j]])
	})
	if len(trackerOrder) > maxTrackers {
		trackerOrder = trackerOrder[:maxTrackers]
	}

	type answer struct {
		hash string
		res  TrackerResult
	}
	answers := make(chan []answer, len(trackerOrder))
	for _, u := range trackerOrder {
		hashes := byTracker[u]
		if len(hashes) > maxHashesPerScrape {
			hashes = hashes[:maxHashesPerScrape]
		}
		go func(u string, hashes []string) {
			tctx, cancel := context.WithTimeout(ctx, perTrackerTimeout)
			defer cancel()
			start := time.Now()
			got, err := c.scrape(tctx, u, hashes)
			took := time.Since(start).Milliseconds()
			if ctx.Err() == nil {
				// A check its caller gave up on says nothing about the tracker.
				c.countScrape(u, err)
			}
			out := make([]answer, len(hashes))
			for i, h := range hashes {
				r := TrackerResult{URL: u, DurationMS: took}
				switch {
				case err != nil:
					r.Error = shortError(err)
				case i >= len(got):
					r.Error = "tracker left this torrent out of its answer"
				default:
					r.OK = true
					r.Seeders, r.Leechers, r.Completed = got[i].Seeders, got[i].Leechers, got[i].Completed
				}
				out[i] = answer{hash: h, res: r}
			}
			answers <- out
		}(u, hashes)
	}

	perHash := make(map[string][]TrackerResult)
	for range trackerOrder {
		for _, a := range <-answers {
			perHash[a.hash] = append(perHash[a.hash], a.res)
		}
	}

	checkedAt := c.now()
	c.mu.Lock()
	for _, h := range order {
		if _, done := results[h]; done {
			continue
		}
		r := summarize(h, perHash[h], checkedAt)
		results[h] = r
		// Only remember answers: a check where every tracker failed is
		// worth retrying next time.
		if r.Known {
			c.cache[h] = r
		}
	}
	for h, r := range c.cache {
		if checkedAt.Sub(r.CheckedAt) > 2*cacheTTL {
			delete(c.cache, h)
		}
	}
	c.mu.Unlock()

	out := make([]Report, 0, len(order))
	for _, h := range order {
		out = append(out, results[h])
	}
	return out
}

func summarize(hash string, trackers []TrackerResult, at time.Time) Report {
	// Trackers that answered first, most seeders first, then failures.
	sort.SliceStable(trackers, func(i, j int) bool {
		a, b := trackers[i], trackers[j]
		if a.OK != b.OK {
			return a.OK
		}
		return a.Seeders > b.Seeders
	})
	r := Report{InfoHash: hash, CheckedAt: at, Trackers: trackers, TrackersTried: len(trackers)}
	for _, t := range trackers {
		if !t.OK {
			continue
		}
		r.TrackersOK++
		r.Seeders = max(r.Seeders, t.Seeders)
		r.Leechers = max(r.Leechers, t.Leechers)
	}
	r.Known = r.TrackersOK > 0
	return r
}

// cleanTrackers drops duplicates and anything that can't be scraped.
func cleanTrackers(urls []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			continue
		}
		switch u.Scheme {
		case "udp", "udp4", "udp6":
		case "http", "https":
			if _, ok := scrapeURL(u); !ok {
				continue
			}
		default:
			continue
		}
		key := strings.ToLower(u.Scheme + "://" + u.Host + u.Path)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, raw)
	}
	return out
}

// scrapeURL turns an HTTP announce URL into its scrape URL. By
// convention (BEP 48) only a path whose last part starts with "announce"
// can be scraped.
func scrapeURL(announce *url.URL) (*url.URL, bool) {
	i := strings.LastIndex(announce.Path, "/")
	last := announce.Path[i+1:]
	if !strings.HasPrefix(last, "announce") {
		return nil, false
	}
	u := *announce
	u.Path = announce.Path[:i+1] + "scrape" + strings.TrimPrefix(last, "announce")
	return &u, true
}

func scrapeTracker(ctx context.Context, trackerURL string, hexHashes []string) ([]Counts, error) {
	u, err := url.Parse(trackerURL)
	if err != nil {
		return nil, err
	}
	hashes := make([]infohash.T, len(hexHashes))
	for i, h := range hexHashes {
		hashes[i] = infohash.FromHexString(h)
	}
	if u.Scheme == "http" || u.Scheme == "https" {
		return scrapeHTTP(ctx, u, hashes)
	}
	cl, err := tracker.NewClient(trackerURL, tracker.NewClientOpts{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = cl.Close() }()
	resp, err := cl.Scrape(ctx, hashes)
	if err != nil {
		return nil, err
	}
	out := make([]Counts, len(resp))
	for i, r := range resp {
		out[i] = Counts{int(r.Seeders), int(r.Leechers), int(r.Completed)}
	}
	return out, nil
}

var httpClient = &http.Client{Timeout: perTrackerTimeout}

func scrapeHTTP(ctx context.Context, announce *url.URL, hashes []infohash.T) ([]Counts, error) {
	u, ok := scrapeURL(announce)
	if !ok {
		return nil, errors.New("tracker has no scrape address")
	}
	q := u.Query()
	for _, h := range hashes {
		q.Add("info_hash", h.AsString())
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tracker answered %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var decoded struct {
		Files map[string]struct {
			Complete   int `bencode:"complete"`
			Incomplete int `bencode:"incomplete"`
			Downloaded int `bencode:"downloaded"`
		} `bencode:"files"`
		Failure string `bencode:"failure reason"`
	}
	if err := bencode.Unmarshal(body, &decoded); err != nil {
		return nil, errors.New("tracker's answer wasn't a scrape response")
	}
	if decoded.Failure != "" {
		return nil, errors.New(decoded.Failure)
	}
	// A torrent the tracker doesn't know is left out; that is a real
	// answer of zero.
	out := make([]Counts, len(hashes))
	for i, h := range hashes {
		if f, ok := decoded.Files[h.AsString()]; ok {
			out[i] = Counts{f.Complete, f.Incomplete, f.Downloaded}
		}
	}
	return out, nil
}

// shortError turns a network error into a few words for the UI.
func shortError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "no answer (timed out)"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "no such host"):
		return "address not found"
	case strings.Contains(msg, "connection refused"):
		return "connection refused"
	case strings.Contains(msg, "i/o timeout"), strings.Contains(msg, "deadline exceeded"):
		return "no answer (timed out)"
	}
	if len(msg) > 120 {
		msg = msg[:120] + "…"
	}
	return msg
}
