package torrent

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// openIdleTorrent opens a two-file torrent in a temp dir and returns its
// storage, the underlying idleTorrent, and the pool that sweeps it.
func openIdleTorrent(t *testing.T) (storage.TorrentImpl, *idleTorrent, *mmapPool, string, *metainfo.Info) {
	t.Helper()
	dir := t.TempDir()
	info := &metainfo.Info{
		Name:        "show",
		PieceLength: 16,
		Files: []metainfo.FileInfo{
			{Path: []string{"a.bin"}, Length: 24},
			{Path: []string{"sub", "b.bin"}, Length: 8},
		},
		// Two 16-byte pieces; the hashes themselves are never checked here.
		Pieces: make([]byte, 40),
	}
	pool := newMMapPool()
	t.Cleanup(pool.Close)
	st := newIdleStorage(dir, storage.NewMapPieceCompletion(), pool)
	impl, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{1})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	t.Cleanup(func() { _ = impl.Close() })

	pool.mu.Lock()
	defer pool.mu.Unlock()
	for it := range pool.torrents {
		return impl, it, pool, dir, info
	}
	t.Fatal("torrent not registered with the pool")
	return impl, nil, nil, "", nil
}

// The point of the storage: a torrent nothing has touched for a while is
// unmapped, and reading it afterwards maps it again and returns the same
// bytes. Without the unmap, finished torrents hold kernel page tables for
// every byte ever touched until Haul restarts.
func TestIdleStorage_UnmapsWhenIdleAndRemapsOnUse(t *testing.T) {
	impl, it, pool, _, info := openIdleTorrent(t)

	// Piece 1 spans the end of a.bin and all of sub/b.bin.
	piece := impl.Piece(info.Piece(1))
	want := []byte("0123456789abcdef")
	if n, err := piece.WriteAt(want, 0); err != nil || n != len(want) {
		t.Fatalf("WriteAt = %d, %v", n, err)
	}
	if !it.mapped() {
		t.Fatal("torrent should be mapped while in use")
	}

	// Recently used: a sweep must leave it alone.
	if n := pool.sweep(time.Now(), time.Minute); n != 0 || !it.mapped() {
		t.Fatalf("sweep unmapped an active torrent (n=%d)", n)
	}

	// Idle past the threshold: unmapped.
	if n := pool.sweep(time.Now().Add(time.Hour), time.Minute); n != 1 {
		t.Fatalf("sweep released %d torrents, want 1", n)
	}
	if it.mapped() {
		t.Fatal("idle torrent is still mapped")
	}

	got := make([]byte, len(want))
	if n, err := piece.ReadAt(got, 0); n != len(got) || (err != nil && n != len(got)) {
		t.Fatalf("ReadAt after unmap = %d, %v", n, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("data after remap = %q, want %q", got, want)
	}
	if !it.mapped() {
		t.Error("reading should have mapped the torrent again")
	}
}

// Opening creates the files at full length, as anacrolix's mmap storage
// does — other parts of Haul and the arrs expect them to exist.
func TestIdleStorage_OpenCreatesFilesAtFullLength(t *testing.T) {
	_, _, _, dir, _ := openIdleTorrent(t)
	for name, size := range map[string]int64{"show/a.bin": 24, "show/sub/b.bin": 8} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if fi.Size() != size {
			t.Errorf("%s is %d bytes, want %d", name, fi.Size(), size)
		}
	}
}

// A finished torrent's files can be moved away by an import while it is
// unmapped. Mapping it again must fail rather than recreate empty files
// and serve zeros from them.
func TestIdleStorage_RemapDoesNotRecreateMovedFiles(t *testing.T) {
	impl, it, pool, dir, info := openIdleTorrent(t)
	pool.sweep(time.Now().Add(time.Hour), time.Minute)
	if it.mapped() {
		t.Fatal("precondition: torrent should be unmapped")
	}

	moved := filepath.Join(dir, "show", "a.bin")
	if err := os.Remove(moved); err != nil {
		t.Fatal(err)
	}

	piece := impl.Piece(info.Piece(0))
	if _, err := piece.ReadAt(make([]byte, 16), 0); err == nil {
		t.Error("ReadAt succeeded on a torrent whose file is gone")
	}
	if _, err := piece.WriteAt(make([]byte, 16), 0); err == nil {
		t.Error("WriteAt succeeded on a torrent whose file is gone")
	}
	if _, err := os.Stat(moved); !os.IsNotExist(err) {
		t.Errorf("moved file was recreated (stat err = %v)", err)
	}
	if it.mapped() {
		t.Error("torrent mapped despite a missing file")
	}
}

// A short file can't be mapped at full length without faulting on access.
func TestIdleStorage_RemapRejectsTruncatedFile(t *testing.T) {
	impl, _, pool, dir, info := openIdleTorrent(t)
	pool.sweep(time.Now().Add(time.Hour), time.Minute)
	if err := os.Truncate(filepath.Join(dir, "show", "a.bin"), 4); err != nil {
		t.Fatal(err)
	}
	_, err := impl.Piece(info.Piece(0)).ReadAt(make([]byte, 16), 0)
	if err == nil || !strings.Contains(err.Error(), "expected 24") {
		t.Errorf("ReadAt on truncated file: err = %v, want a size error", err)
	}
}

func TestIdleStorage_CloseUnmapsAndLeavesPool(t *testing.T) {
	impl, it, pool, _, info := openIdleTorrent(t)
	if err := impl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if it.mapped() {
		t.Error("closed torrent is still mapped")
	}
	pool.mu.Lock()
	n := len(pool.torrents)
	pool.mu.Unlock()
	if n != 0 {
		t.Errorf("pool still tracks %d torrents after close", n)
	}
	if _, err := impl.Piece(info.Piece(0)).ReadAt(make([]byte, 16), 0); err == nil {
		t.Error("ReadAt on a closed torrent succeeded")
	}
}

// Writes are clipped to the piece, and completion round-trips through the
// shared store whether or not the torrent is mapped.
func TestIdleStorage_PieceBoundsAndCompletion(t *testing.T) {
	impl, _, pool, _, info := openIdleTorrent(t)
	p0 := impl.Piece(info.Piece(0))
	p1 := impl.Piece(info.Piece(1))

	if _, err := p1.WriteAt(bytes.Repeat([]byte{'x'}, 16), 0); err != nil {
		t.Fatal(err)
	}
	// 20 bytes into a 16-byte piece: the overflow must not reach piece 1.
	if n, _ := p0.WriteAt(bytes.Repeat([]byte{'y'}, 20), 0); n != 16 {
		t.Errorf("oversized WriteAt wrote %d bytes, want 16", n)
	}
	got := make([]byte, 16)
	_, _ = p1.ReadAt(got, 0)
	if !bytes.Equal(got, bytes.Repeat([]byte{'x'}, 16)) {
		t.Errorf("piece 1 = %q, overwritten by a write to piece 0", got)
	}

	pool.sweep(time.Now().Add(time.Hour), time.Minute)
	if err := p0.MarkComplete(); err != nil {
		t.Fatalf("MarkComplete while unmapped: %v", err)
	}
	if c := p0.Completion(); !c.Ok || !c.Complete {
		t.Errorf("Completion = %+v, want complete", c)
	}
	if err := p0.MarkNotComplete(); err != nil {
		t.Fatal(err)
	}
	if c := p0.Completion(); c.Complete {
		t.Errorf("Completion after MarkNotComplete = %+v", c)
	}
}
