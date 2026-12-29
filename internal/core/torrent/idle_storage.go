package torrent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	mmapSpan "github.com/anacrolix/torrent/mmap-span"
	"github.com/anacrolix/torrent/storage"
	"github.com/edsrzf/mmap-go"
)

// Memory-mapped torrent storage that lets go of a torrent's mappings
// while nothing is reading or writing it.
//
// anacrolix's own mmap storage maps every file of a torrent when the
// torrent is opened and keeps it mapped until the torrent is dropped. The
// kernel's page tables for a mapping grow with every page touched and are
// only freed on unmap, at roughly 2 MB per GB of data. A finished torrent
// that sits in the list, paused or seeding to nobody, therefore keeps
// costing memory for as long as Haul runs: 100 GB of finished torrents
// is ~200 MB of page tables plus whatever file pages are still mapped.
//
// This storage keeps mmap's speed while data is moving, but unmaps a
// torrent once it has seen no I/O for idleUnmapAfter and maps it again
// on the next read or write.

const (
	// idleUnmapAfter is how long a torrent goes without a read or write
	// before its files are unmapped. An active download or upload touches
	// its storage many times a second, so this only ever fires on a
	// torrent that has genuinely gone quiet.
	idleUnmapAfter = 2 * time.Minute
	// idleSweepEvery is how often idle torrents are looked for.
	idleSweepEvery = 30 * time.Second
)

// mmapPool tracks every open torrent's storage so one sweeper can unmap
// the idle ones.
type mmapPool struct {
	mu       sync.Mutex
	torrents map[*idleTorrent]struct{}
	stop     chan struct{}
	stopOnce sync.Once
}

// newMMapPool starts the idle sweeper. Close stops it.
func newMMapPool() *mmapPool {
	p := &mmapPool{
		torrents: make(map[*idleTorrent]struct{}),
		stop:     make(chan struct{}),
	}
	go p.run()
	return p
}

func (p *mmapPool) run() {
	ticker := time.NewTicker(idleSweepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			p.sweep(time.Now(), idleUnmapAfter)
		case <-p.stop:
			return
		}
	}
}

// sweep unmaps every torrent idle for at least maxIdle as of now, and
// returns how many it unmapped.
func (p *mmapPool) sweep(now time.Time, maxIdle time.Duration) int {
	p.mu.Lock()
	open := make([]*idleTorrent, 0, len(p.torrents))
	for t := range p.torrents {
		open = append(open, t)
	}
	p.mu.Unlock()

	var n int
	for _, t := range open {
		if t.releaseIfIdle(now, maxIdle) {
			n++
		}
	}
	return n
}

// Close stops the sweeper. Mappings are released as their torrents close.
func (p *mmapPool) Close() {
	p.stopOnce.Do(func() { close(p.stop) })
}

func (p *mmapPool) add(t *idleTorrent) {
	p.mu.Lock()
	p.torrents[t] = struct{}{}
	p.mu.Unlock()
}

func (p *mmapPool) remove(t *idleTorrent) {
	p.mu.Lock()
	delete(p.torrents, t)
	p.mu.Unlock()
}

// counts returns how many torrents have storage open and how many of
// those are mapped right now.
func (p *mmapPool) counts() (open, mapped int) {
	p.mu.Lock()
	all := make([]*idleTorrent, 0, len(p.torrents))
	for t := range p.torrents {
		all = append(all, t)
	}
	p.mu.Unlock()
	for _, t := range all {
		if t.mapped() {
			mapped++
		}
	}
	return len(all), mapped
}

// idleStorage is a storage.ClientImpl rooted at one directory.
type idleStorage struct {
	baseDir string
	pc      storage.PieceCompletion
	pool    *mmapPool
}

func newIdleStorage(baseDir string, pc storage.PieceCompletion, pool *mmapPool) *idleStorage {
	return &idleStorage{baseDir: baseDir, pc: pc, pool: pool}
}

// OpenTorrent maps the torrent's files straight away, creating them at
// full length if they aren't there, exactly as anacrolix's mmap storage
// does. Only what happens after the torrent goes idle differs.
func (s *idleStorage) OpenTorrent(_ context.Context, info *metainfo.Info, infoHash metainfo.Hash) (storage.TorrentImpl, error) {
	t := &idleTorrent{
		info:     info,
		infoHash: infoHash,
		baseDir:  s.baseDir,
		pc:       s.pc,
		pool:     s.pool,
	}
	span, err := t.mapFiles(true)
	if err != nil {
		return storage.TorrentImpl{}, err
	}
	t.span = span
	t.touch(time.Now())
	s.pool.add(t)
	return storage.TorrentImpl{Piece: t.piece, Close: t.close}, nil
}

// Close closes the piece-completion store, like the storage it replaces.
// The client calls it on its default storage at shutdown; the store is
// shared, so per-folder storages are never closed themselves.
func (s *idleStorage) Close() error {
	return s.pc.Close()
}

// idleTorrent is one torrent's storage. span is nil while unmapped.
type idleTorrent struct {
	info     *metainfo.Info
	infoHash metainfo.Hash
	baseDir  string
	pc       storage.PieceCompletion
	pool     *mmapPool

	// lastUsed is the UnixNano time of the last read, write or flush.
	lastUsed atomic.Int64

	// mu is held for reading across every use of span, so the sweeper
	// (which takes it for writing) can never unmap memory mid-copy.
	mu     sync.RWMutex
	span   *mmapSpan.MMapSpan
	closed bool
}

func (t *idleTorrent) touch(now time.Time) { t.lastUsed.Store(now.UnixNano()) }

// mapped reports whether the torrent's files are currently mapped.
func (t *idleTorrent) mapped() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.span != nil
}

// withSpan runs fn against the torrent's mapping, mapping the files
// again first if they were released.
func (t *idleTorrent) withSpan(fn func(*mmapSpan.MMapSpan) error) error {
	t.touch(time.Now())
	t.mu.RLock()
	for t.span == nil {
		t.mu.RUnlock()
		if err := t.remap(); err != nil {
			return err
		}
		t.mu.RLock()
	}
	defer t.mu.RUnlock()
	return fn(t.span)
}

func (t *idleTorrent) remap() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return os.ErrClosed
	}
	if t.span != nil {
		return nil
	}
	// Never create or extend files here. Between the unmap and now a
	// finished torrent's files may have been moved or renamed by an
	// import; recreating them would leave empty files behind and serve
	// zeros to peers. A failed read or write is the honest result.
	span, err := t.mapFiles(false)
	if err != nil {
		return fmt.Errorf("mapping torrent files again: %w", err)
	}
	t.span = span
	return nil
}

// releaseIfIdle unmaps the torrent if nothing has used it for maxIdle.
func (t *idleTorrent) releaseIfIdle(now time.Time, maxIdle time.Duration) bool {
	if now.UnixNano()-t.lastUsed.Load() < int64(maxIdle) {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// Re-check under the lock: a reader may have slipped in.
	if t.span == nil || now.UnixNano()-t.lastUsed.Load() < int64(maxIdle) {
		return false
	}
	// Unmapping a shared mapping loses nothing: dirty pages stay in the
	// page cache and are written back by the kernel.
	_ = t.span.Close()
	t.span = nil
	return true
}

func (t *idleTorrent) close() error {
	t.pool.remove(t)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	if t.span == nil {
		return nil
	}
	err := t.span.Close()
	t.span = nil
	return err
}

// mapFiles maps every file of the torrent. With create, missing files
// and directories are created and short files extended to full length;
// without it, either is an error.
func (t *idleTorrent) mapFiles(create bool) (_ *mmapSpan.MMapSpan, err error) {
	var maps []storage.FileMapping
	defer func() {
		if err != nil {
			for _, m := range maps {
				_ = m.Unmap()
			}
		}
	}()
	for _, f := range t.info.UpvertedFiles() {
		safe, perr := storage.ToSafeFilePath(append([]string{t.info.BestName()}, f.BestPath()...)...)
		if perr != nil {
			return nil, perr
		}
		m, merr := mapFile(filepath.Join(t.baseDir, safe), f.Length, create)
		if merr != nil {
			return nil, fmt.Errorf("file %q: %w", f.DisplayPath(t.info), merr)
		}
		maps = append(maps, m)
	}
	return mmapSpan.New(maps, t.info.FileSegmentsIndex()), nil
}

func mapFile(name string, size int64, create bool) (_ storage.FileMapping, err error) {
	flags := os.O_RDWR
	if create {
		if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
			return nil, fmt.Errorf("making directory: %w", err)
		}
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(name, flags, 0o644)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = file.Close()
		}
	}()
	fi, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if fi.Size() < size {
		if !create {
			// Mapping past the end of a file faults on access.
			return nil, fmt.Errorf("file is %d bytes, expected %d", fi.Size(), size)
		}
		if err = file.Truncate(size); err != nil {
			return nil, err
		}
	}
	if size == 0 {
		// A zero-length region can't be mapped.
		return storage.WrapFileMapping(nil, file), nil
	}
	if int64(int(size)) != size {
		return nil, errors.New("size too large for system")
	}
	region, err := mmap.MapRegion(file, int(size), mmap.RDWR, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("mapping region: %w", err)
	}
	return storage.WrapFileMapping(region, file), nil
}

func (t *idleTorrent) piece(p metainfo.Piece) storage.PieceImpl {
	return idlePiece{t: t, p: p}
}

// idlePiece is one piece of an idleTorrent.
type idlePiece struct {
	t *idleTorrent
	p metainfo.Piece
}

func (ip idlePiece) ReadAt(b []byte, off int64) (n int, err error) {
	werr := ip.t.withSpan(func(span *mmapSpan.MMapSpan) error {
		n, err = io.NewSectionReader(span, ip.p.Offset(), ip.p.Length()).ReadAt(b, off)
		return nil
	})
	if werr != nil {
		return 0, werr
	}
	return n, err
}

func (ip idlePiece) WriteAt(b []byte, off int64) (n int, err error) {
	length := ip.p.Length()
	if off >= length {
		return 0, io.EOF
	}
	if off+int64(len(b)) > length {
		b = b[:length-off]
	}
	werr := ip.t.withSpan(func(span *mmapSpan.MMapSpan) error {
		n, err = span.WriteAt(b, ip.p.Offset()+off)
		return nil
	})
	if werr != nil {
		return 0, werr
	}
	return n, err
}

func (ip idlePiece) pieceKey() metainfo.PieceKey {
	return metainfo.PieceKey{InfoHash: ip.t.infoHash, Index: ip.p.Index()}
}

func (ip idlePiece) Completion() storage.Completion {
	c, err := ip.t.pc.Get(ip.pieceKey())
	if err != nil {
		panic(err)
	}
	return c
}

func (ip idlePiece) MarkComplete() error {
	if err := ip.t.pc.Set(ip.pieceKey(), true); err != nil {
		return err
	}
	return ip.flush()
}

func (ip idlePiece) MarkNotComplete() error {
	return ip.t.pc.Set(ip.pieceKey(), false)
}

// flush syncs the torrent's mappings to disk. A torrent that is unmapped
// has nothing of its own left to flush.
func (ip idlePiece) flush() error {
	ip.t.touch(time.Now())
	ip.t.mu.RLock()
	defer ip.t.mu.RUnlock()
	if ip.t.span == nil {
		return nil
	}
	return ip.t.span.Flush()
}
