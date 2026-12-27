package apfs

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math/rand/v2"
	"runtime"
	"testing"

	"github.com/blacktop/lzfse-cgo"
)

const testForkChunks = 5

// chunkedPlain is testForkChunks chunks, the last one short.
func chunkedPlain() []byte {
	plain := make([]byte, (testForkChunks-1)*readerChunkSize+1000)
	for i := range plain {
		plain[i] = byte(i % 251 * (i/70000 + 1))
	}
	return plain
}

func splitChunks(plain []byte, encode func([]byte) []byte) [][]byte {
	var chunks [][]byte
	for len(plain) > 0 {
		size := min(len(plain), readerChunkSize)
		chunks = append(chunks, encode(plain[:size]))
		plain = plain[size:]
	}
	return chunks
}

func encodeLZVN(plain []byte) []byte {
	out := make([]byte, 2*len(plain)+1024)
	return out[:lzfse.EncodeLZVNBuffer(plain, out)]
}

func encodeZlib(plain []byte) []byte {
	var out bytes.Buffer
	w := zlib.NewWriter(&out)
	w.Write(plain)
	w.Close()
	return out.Bytes()
}

func storeChunk(marker byte) func([]byte) []byte {
	return func(plain []byte) []byte { return append([]byte{marker}, plain...) }
}

// zlibFork lays chunks out as a type-4 resource fork, with gap unused bytes
// before each chunk.
func zlibFork(chunks [][]byte, gap int) []byte {
	resource := le.AppendUint32(nil, uint32(len(chunks)))
	pos := 4 + 8*len(chunks)
	for _, c := range chunks {
		pos += gap
		resource = le.AppendUint32(le.AppendUint32(resource, uint32(pos)), uint32(len(c)))
		pos += len(c)
	}
	for _, c := range chunks {
		resource = append(append(resource, make([]byte, gap)...), c...)
	}
	fork := make([]byte, 16)
	binary.BigEndian.PutUint32(fork, 16)
	binary.BigEndian.PutUint32(fork[8:], uint32(len(resource)+4))
	return append(binary.BigEndian.AppendUint32(fork, uint32(len(resource))), resource...)
}

type forkFixture struct {
	name   string
	method uint32
	fork   []byte
	reads  int // source reads for the whole file, after its table
}

func forkFixtures() []forkFixture {
	plain := chunkedPlain()
	split := func(encode func([]byte) []byte) [][]byte { return splitChunks(plain, encode) }
	return []forkFixture{
		{"LZVN", cmpRsrcLZVN, testFork(split(encodeLZVN)...), 1},
		{"LZFSE", cmpRsrcLZFSE, testFork(split(lzfse.EncodeBuffer)...), 1},
		{"stored LZBITMAP", cmpRsrcLZBitmap, testFork(split(storeChunk(0xff))...), 1},
		{"zlib", cmpRsrcZlib, zlibFork(split(encodeZlib), 0), 1},
		{"zlib with gaps", cmpRsrcZlib, zlibFork(split(encodeZlib), 3), testForkChunks},
	}
}

func openFork(t *testing.T, f forkFixture) (*File, *countingReaderAt) {
	t.Helper()
	source := &countingReaderAt{ReaderAt: bytes.NewReader(f.fork)}
	fork := &File{ReaderAt: source, Size: int64(len(f.fork))}
	file, err := newCompressedFile(fork, uint64(len(chunkedPlain())), f.method)
	if err != nil {
		t.Fatal(f.name, err)
	}
	source.reads = 0
	return file, source
}

// TestReaderChunkRuns checks that a large read covers adjacent chunks with one
// source read, for buffers that end at, just past and beyond the end.
func TestReaderChunkRuns(t *testing.T) {
	plain := chunkedPlain()
	for _, f := range forkFixtures() {
		for _, extra := range []int{0, 1, 100} {
			file, source := openFork(t, f)
			checkRead(t, file, plain, len(plain)+extra, 0)
			if source.reads != f.reads {
				t.Fatalf("%s: %d source reads, want %d", f.name, source.reads, f.reads)
			}
		}
	}
}

// TestReaderChunkRandomAccess compares reads at random offsets and of random
// sizes, on a file whose cache fills as they go, with the plain contents.
func TestReaderChunkRandomAccess(t *testing.T) {
	plain := chunkedPlain()
	random := rand.New(rand.NewPCG(3, 4))
	for _, f := range forkFixtures() {
		file, _ := openFork(t, f)
		for range 60 {
			off := random.IntN(len(plain))
			if random.IntN(2) == 0 {
				off -= off % readerChunkSize
			}
			checkRead(t, file, plain, 1+random.IntN(len(plain)+100), off)
		}
	}
}

// TestReaderChunkRunCached checks that a run stops at a chunk that a small
// read has already decoded, instead of decoding it again.
func TestReaderChunkRunCached(t *testing.T) {
	plain := chunkedPlain()
	file, source := openFork(t, forkFixtures()[0])
	checkRead(t, file, plain, 10, 2*readerChunkSize+5)
	source.reads = 0
	checkRead(t, file, plain, len(plain), 0)
	if source.reads != 2 {
		t.Fatalf("%d source reads around a cached chunk, want 2", source.reads)
	}
}

// TestReaderChunkRunErrors checks that a run reports the chunks before a bad
// one as read, and fails there.
func TestReaderChunkRunErrors(t *testing.T) {
	plain := chunkedPlain()
	chunks := splitChunks(plain, encodeLZVN)
	good := testFork(chunks...)
	third := len(good) - len(chunks[4]) - len(chunks[3]) - len(chunks[2])
	// A chunk that decodes to one byte more than its size.
	long := encodeLZVN(append(bytes.Clone(plain[2*readerChunkSize:3*readerChunkSize]), 1))
	failed := errors.New("source failed")
	for _, tc := range []struct {
		name   string
		fork   []byte
		source func(fork []byte) io.ReaderAt
		want   error
	}{
		{"long chunk", testFork(chunks[0], chunks[1], long, chunks[3], chunks[4]), nil, nil},
		{"failing source", good, func(fork []byte) io.ReaderAt {
			return &failingReaderAt{fork, int64(third + 1), failed}
		}, failed},
		{"short source", good, func(fork []byte) io.ReaderAt {
			return &failingReaderAt{fork, int64(third + 1), nil}
		}, io.ErrUnexpectedEOF},
	} {
		source := &File{ReaderAt: bytes.NewReader(tc.fork), Size: int64(len(tc.fork))}
		file, err := newCompressedFile(source, uint64(len(plain)), cmpRsrcLZVN)
		if err != nil {
			t.Fatal(tc.name, err)
		}
		if tc.source != nil {
			source.ReaderAt = tc.source(tc.fork)
		}
		got := make([]byte, len(plain))
		n, err := file.ReadAt(got, 0)
		checkPartial(t, tc.name, got[:n], plain[:2*readerChunkSize])
		if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Fatalf("%s: error = %v, want %v", tc.name, err, tc.want)
		}
	}
}

// TestReaderChunkEmptyZlib checks that a zlib chunk without any output is not
// reported as the end of the file, which it would cut short.
func TestReaderChunkEmptyZlib(t *testing.T) {
	plain := chunkedPlain()
	chunks := splitChunks(plain, encodeZlib)
	chunks[2] = encodeZlib(nil)
	fork := zlibFork(chunks, 0)
	source := &File{ReaderAt: bytes.NewReader(fork), Size: int64(len(fork))}
	file, err := newCompressedFile(source, uint64(len(plain)), cmpRsrcZlib)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(plain))
	n, err := file.ReadAt(got, 0)
	checkPartial(t, "run", got[:n], plain[:2*readerChunkSize])
	if errors.Is(err, io.EOF) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("run: error = %v, want an unexpected EOF", err)
	}
	_, err = file.ReadAt(got[:1], 2*readerChunkSize)
	if errors.Is(err, io.EOF) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("single chunk: error = %v, want an unexpected EOF", err)
	}
}

// TestReaderChunkRunStructBuffer checks that a run fills a buffer inside a
// struct that also holds a Go pointer, which cgo refuses to pass to C.
func TestReaderChunkRunStructBuffer(t *testing.T) {
	plain := chunkedPlain()
	for _, f := range forkFixtures() {
		type page struct {
			next *page
			data [2 * readerChunkSize]byte
		}
		file, _ := openFork(t, f)
		p := &page{next: &page{}}
		n, err := file.ReadAt(p.data[:], 0)
		if err != nil || n != len(p.data) || !bytes.Equal(p.data[:], plain[:n]) {
			t.Fatalf("%s: read %d bytes, %v, or wrong data", f.name, n, err)
		}
		runtime.KeepAlive(p.next)
	}
}

// TestDecodeToCallerLZBitmap does the same for a compressed LZBITMAP chunk,
// for which there is no encoder to build a run with.
func TestDecodeToCallerLZBitmap(t *testing.T) {
	encoded, err := hex.DecodeString(lzbitmapFixture)
	if err != nil {
		t.Fatal(err)
	}
	type page struct {
		next *page
		data [512]byte
	}
	p := &page{next: &page{}}
	if err := decodeToCaller(p.data[:], encoded, cmpRsrcLZBitmap); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(p.data[:], compressedPlain) {
		t.Fatal("wrong data")
	}
	runtime.KeepAlive(p.next)
}

func checkPartial(t *testing.T, name string, got, want []byte) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Fatalf("%s: read %d bytes, want the first %d", name, len(got), len(want))
	}
}

// failingReaderAt reads data up to end and then returns err.
type failingReaderAt struct {
	data []byte
	end  int64
	err  error
}

func (r *failingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n := copy(p, r.data[min(off, r.end):r.end])
	if n < len(p) {
		return n, r.err
	}
	return n, nil
}

// TestDecodeBlockIntoSpare checks that a block fills a buffer with or without
// a spare byte after it, and that nothing past that byte changes.
func TestDecodeBlockIntoSpare(t *testing.T) {
	encoded := encodeLZVN(compressedPlain)
	size := len(compressedPlain)
	for _, spare := range []int{0, 1, 8} {
		buf := bytes.Repeat([]byte{0xcc}, size+8)
		err := decodeBlockInto(buf[:size:size+spare], encoded, cmpRsrcLZVN)
		if err != nil || !bytes.Equal(buf[:size], compressedPlain) {
			t.Fatalf("spare %d: %v", spare, err)
		}
		if !bytes.Equal(buf[size+min(spare, 1):], bytes.Repeat([]byte{0xcc}, 8-min(spare, 1))) {
			t.Fatalf("spare %d: wrote past the spare byte", spare)
		}
	}
}
