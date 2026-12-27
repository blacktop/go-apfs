package dmg

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
)

func checkCache(t *testing.T, c *chunkCache, used int64, want ...int) {
	t.Helper()
	if keys := c.chunks.Keys(); c.used != used || !slices.Equal(keys, want) {
		t.Fatalf("cache holds %d bytes in chunks %v, want %d in %v", c.used, keys, used, want)
	}
}

func TestChunkCacheBudget(t *testing.T) {
	c := newChunkCache(100)
	for i := range 10 {
		c.add(i, make([]byte, 30))
	}
	checkCache(t, c, 90, 7, 8, 9)
	if _, ok := c.get(7); !ok { // now the most recently used
		t.Fatal("lost a chunk within the budget")
	}
	c.add(10, make([]byte, 30))
	checkCache(t, c, 90, 9, 7, 10)
	c.add(10, make([]byte, 30)) // as a concurrent read would
	checkCache(t, c, 90, 9, 7, 10)
	c.add(11, make([]byte, 1000)) // over the budget by itself
	checkCache(t, c, 90, 9, 7, 10)
	c.add(12, make([]byte, 100)) // exactly the budget
	checkCache(t, c, 100, 12)
}

// TestPartitionCacheIgnoresBuffersNeeded checks that the block map's buffer
// size, which counts sectors, neither sizes the cache nor lifts its budget.
func TestPartitionCacheIgnoresBuffersNeeded(t *testing.T) {
	const chunks, size = 8, 4 * sectorSize
	data := bytes.Repeat([]byte("go-apfs!"), chunks*size/8)
	for _, buffers := range []uint32{0, 1, 0x208, math.MaxUint32} {
		b := Partition{
			udifBlockData: udifBlockData{SectorCount: chunks * 4, BuffersNeeded: buffers},
			CacheBytes:    3 * size,
			sr:            io.NewSectionReader(bytes.NewReader(data), 0, int64(len(data))),
		}
		for i := range uint64(chunks) {
			b.Chunks = append(b.Chunks, udifBlockChunk{
				Type: UNCOMPRESSED, DiskOffset: i * size, DiskLength: size,
				CompressedOffset: i * size, CompressedLength: size,
			})
		}
		got := make([]byte, len(data))
		if _, err := b.ReadAt(got, 0); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%d buffers: %v", buffers, err)
		}
		if b.cache.Len() != 3 || b.cache.used != 3*size {
			t.Fatalf("%d buffers: cache holds %d bytes in %d chunks",
				buffers, b.cache.used, b.cache.Len())
		}
	}
}

// loadTestDMG loads the bundled image with a budget set on its partitions.
func loadTestDMG(t *testing.T, cacheBytes int64) *DMG {
	t.Helper()
	f, err := os.Open("../../../testdata/test.dmg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewDMG(io.NewSectionReader(f, 0, info.Size()))
	if err != nil {
		t.Fatal(err)
	}
	for i := range d.Partitions {
		d.Partitions[i].CacheBytes = cacheBytes
	}
	if err := d.Load(); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestLoadCacheBudget checks that Load gives DMG.ReadAt the budget set on the
// partition, or the default, whatever the image asks for.
func TestLoadCacheBudget(t *testing.T) {
	for configured, want := range map[int64]int64{0: DefaultCacheBytes, 1 << 20: 1 << 20} {
		d := loadTestDMG(t, configured)
		if got := d.Partitions[d.firstAPFSPartition].cache.budget; got != want {
			t.Errorf("CacheBytes %d: budget = %d, want %d", configured, got, want)
		}
	}
}

// TestReadAtChunkOverBudget checks that reads of a chunk larger than the
// budget return its bytes and keep none of them.
func TestReadAtChunkOverBudget(t *testing.T) {
	const budget = 512
	want := make([]byte, 4096)
	if _, err := loadTestDMG(t, 0).ReadAt(want, 0); err != nil {
		t.Fatal(err)
	}
	d := loadTestDMG(t, budget)
	partition := &d.Partitions[d.firstAPFSPartition]
	if size := partition.Chunks[0].DiskLength; size <= budget {
		t.Fatalf("the first chunk holds %d bytes, want more than %d", size, budget)
	}
	for name, reader := range map[string]io.ReaderAt{"DMG": d, "Partition": partition} {
		got := make([]byte, len(want))
		if _, err := reader.ReadAt(got, 0); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: wrong bytes, error = %v", name, err)
		}
		checkCache(t, partition.cache, 0)
	}
}

// longestReader records the length of the longest read of its data.
type longestReader struct {
	io.ReaderAt
	longest int
}

func (r *longestReader) ReadAt(p []byte, off int64) (int, error) {
	r.longest = max(r.longest, len(p))
	return r.ReaderAt.ReadAt(p, off)
}

// TestReadAtRawChunkOverBudget checks that a raw chunk that the cache would not
// keep is read in place, instead of being copied whole for each small read.
func TestReadAtRawChunkOverBudget(t *testing.T) {
	const size = 8 * sectorSize
	data := bytes.Repeat([]byte("go-apfs!"), size/8)
	source := &longestReader{ReaderAt: bytes.NewReader(data)}
	b := Partition{
		udifBlockData: udifBlockData{SectorCount: size / sectorSize},
		CacheBytes:    size - 1,
		sr:            io.NewSectionReader(source, 0, size),
		Chunks: []udifBlockChunk{
			{Type: UNCOMPRESSED, DiskLength: size, CompressedLength: size},
		},
	}
	got := make([]byte, 100)
	for _, off := range []int64{0, 1003, size - 100} {
		if _, err := b.ReadAt(got, off); err != nil || !bytes.Equal(got, data[off:off+100]) {
			t.Fatalf("read at %d: wrong bytes, error = %v", off, err)
		}
	}
	if source.longest != len(got) {
		t.Fatalf("read %d bytes of the image for %d", source.longest, len(got))
	}
}

var errSource = errors.New("source failure")

// faultReader ends each read at or after offset from with err, short bytes early.
type faultReader struct {
	io.ReaderAt
	from  int64
	short int
	err   error
}

func (r faultReader) ReadAt(p []byte, off int64) (int, error) {
	if off < r.from {
		return r.ReaderAt.ReadAt(p, off)
	}
	n, _ := r.ReaderAt.ReadAt(p[:len(p)-r.short], off)
	return n, r.err
}

type readAtFunc func(p []byte, off int64) (int, error)

// rawChunkReaders returns readers of a test partition whose first two chunks,
// both raw, come from source. A zero budget disables the cache.
func rawChunkReaders(t *testing.T, source io.ReaderAt, budget int64) map[string]readAtFunc {
	t.Helper()
	d, _, _ := testPartition(t)
	b := &d.Partitions[0]
	b.sr = io.NewSectionReader(source, 0, b.sr.Size())
	if budget == 0 {
		d.config.DisableCache = true
		return map[string]readAtFunc{
			"DMG":       d.ReadAt,
			"Partition": func(p []byte, off int64) (int, error) { return b.readAt(p, off, nil) },
		}
	}
	b.CacheBytes, b.cache = budget, newChunkCache(budget)
	return map[string]readAtFunc{"DMG": d.ReadAt, "Partition": b.ReadAt}
}

// checkSecondChunkRead reads from both chunks and from the second alone. It
// expects count bytes of the second chunk, and wantErr with the chunk's context.
func checkSecondChunkRead(
	t *testing.T, readAt readAtFunc, data []byte, count int, wantErr error,
) {
	t.Helper()
	size := len(data) / 2
	for _, off := range []int{0, size} {
		got := make([]byte, len(data)-off)
		n, err := readAt(got, int64(off))
		if end := size + count; off+n != end || !bytes.Equal(got[:n], data[off:end]) {
			t.Errorf("read at %d: %d bytes, want %d", off, n, end-off)
		}
		if !errors.Is(err, wantErr) {
			t.Errorf("read at %d: error = %v, want %v", off, err, wantErr)
		}
		if err != nil && !strings.HasPrefix(err.Error(), "chunk 1: ") {
			t.Errorf("read at %d: error without its chunk: %v", off, err)
		}
	}
}

// TestReadAtRawChunkSourceError checks that a read that fails in the source
// fails with and without room in the cache, whatever count the source returns.
func TestReadAtRawChunkSourceError(t *testing.T) {
	const size = 128 // of each raw chunk in the test partition
	_, _, data := testPartition(t)
	data = data[:2*size]
	for _, test := range []struct {
		name    string
		budget  int64
		short   int
		err     error
		count   int // bytes returned from the second chunk
		wantErr error
	}{
		{"no cache, full, error", 0, 0, errSource, 0, errSource},
		{"no cache, full, EOF", 0, 0, io.EOF, size, nil},
		{"no cache, short, error", 0, 100, errSource, size - 100, errSource},
		{"undersized, full, error", size - 1, 0, errSource, 0, errSource},
		{"undersized, full, EOF", size - 1, 0, io.EOF, size, nil},
		{"undersized, short, error", size - 1, 100, errSource, size - 100, errSource},
		{"exact fit, full, error", size, 0, errSource, 0, errSource},
		{"exact fit, full, EOF", size, 0, io.EOF, size, nil},
		{"exact fit, short, error", size, 100, errSource, 0, errSource},
	} {
		source := faultReader{bytes.NewReader(data), size, test.short, test.err}
		for name, readAt := range rawChunkReaders(t, source, test.budget) {
			t.Run(test.name+"/"+name, func(t *testing.T) {
				checkSecondChunkRead(t, readAt, data, test.count, test.wantErr)
			})
		}
	}
}
