package dmg

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/blacktop/go-plist"
	lzfse "github.com/blacktop/lzfse-cgo"
	"github.com/ulikunitz/xz"
	"github.com/ulikunitz/xz/lzma"
	boundedxz "github.com/xi2/xz"
	"hash/crc32"
	"io"
	"math"
	"runtime"
	"strings"
	"testing"
)

func compressTestData(t *testing.T, kind string, data []byte) []byte {
	t.Helper()
	if kind == "lzfse" {
		return lzfse.EncodeBuffer(data)
	}
	if kind == "adc" {
		var encoded []byte
		for len(data) > 0 {
			n := min(len(data), 128)
			encoded = append(encoded, 0x80|byte(n-1))
			encoded = append(encoded, data[:n]...)
			data = data[n:]
		}
		return encoded
	}
	var out bytes.Buffer
	var w io.WriteCloser
	var err error
	switch kind {
	case "zlib":
		w = zlib.NewWriter(&out)
	case "xz":
		w, err = xz.NewWriter(&out)
	case "lzma":
		w, err = lzma.NewWriter(&out)
	default:
		t.Fatalf("unknown encoder %s", kind)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestBoundedChunkDecoders(t *testing.T) {
	for _, codec := range []struct {
		name string
		typ  udifBlockChunkType
	}{
		{"zlib", COMPRESS_ZLIB}, {"xz", COMPRESSS_LZMA}, {"lzma", COMPRESSS_LZMA}, {"lzfse", COMPRESSS_LZFSE}, {"adc", COMPRESS_ADC}, {"bzip2", COMPRESSS_BZ2},
	} {
		t.Run(codec.name, func(t *testing.T) {
			plain := bytes.Repeat([]byte("bounded!"), 128)
			var encoded []byte
			if codec.name == "bzip2" {
				plain = []byte("hello bounded bzip2")
				var err error
				encoded, err = base64.StdEncoding.DecodeString("QlpoOTFBWSZTWV2KRWIAAASZgEAAEAAWZcIQIAAiAANCAaAMfWKde6EcE4BfF3JFOFCQXYpFYg==")
				if err != nil {
					t.Fatal(err)
				}
			} else {
				encoded = compressTestData(t, codec.name, plain)
			}
			for _, tc := range []struct {
				name    string
				length  int
				wantErr bool
			}{
				{"exact", len(plain), false}, {"short", len(plain) + 1, true}, {"excess", len(plain) / 2, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					chunk := udifBlockChunk{Type: codec.typ, DiskLength: uint64(tc.length), CompressedLength: uint64(len(encoded))}
					var out bytes.Buffer
					_, err := chunk.DecompressChunk(io.NewSectionReader(bytes.NewReader(encoded), 0, int64(len(encoded))), make([]byte, len(encoded)), &out)
					if (err != nil) != tc.wantErr {
						t.Fatalf("error=%v, wantErr=%v", err, tc.wantErr)
					}
					if tc.name == "short" && !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatalf("short output: %v", err)
					}
					if out.Len() > tc.length+1 {
						t.Fatalf("decoder produced %d bytes; limit %d", out.Len(), tc.length+1)
					}
					if !tc.wantErr && !bytes.Equal(out.Bytes(), plain) {
						t.Fatal("decoded bytes differ")
					}
				})
			}
		})
	}
}

func TestChunkBombAndMarkers(t *testing.T) {
	encoded := compressTestData(t, "zlib", bytes.Repeat([]byte{'x'}, 1<<20))
	chunk := udifBlockChunk{Type: COMPRESS_ZLIB, DiskLength: 512, CompressedLength: uint64(len(encoded))}
	var out bytes.Buffer
	_, err := chunk.DecompressChunk(io.NewSectionReader(bytes.NewReader(encoded), 0, int64(len(encoded))), make([]byte, len(encoded)), &out)
	if err == nil || !strings.Contains(err.Error(), "exceeds declared") || out.Len() != 513 {
		t.Fatalf("bomb: length=%d error=%v", out.Len(), err)
	}
	for _, kind := range []udifBlockChunkType{COMMENT, LAST_BLOCK} {
		out.Reset()
		chunk = udifBlockChunk{Type: kind, DiskLength: math.MaxUint64, CompressedLength: math.MaxUint64}
		if _, err := chunk.DecompressChunk(nil, nil, &out); err != nil || out.Len() != 0 {
			t.Fatalf("marker: length=%d error=%v", out.Len(), err)
		}
	}
	for _, kind := range []udifBlockChunkType{ZERO_FILL, IGNORED} {
		out.Reset()
		chunk = udifBlockChunk{Type: kind, DiskLength: zeroBlockSize + 7}
		if _, err := chunk.DecompressChunk(nil, nil, &out); err != nil || !bytes.Equal(out.Bytes(), make([]byte, zeroBlockSize+7)) {
			t.Fatalf("zero fill: %v", err)
		}
	}
}

type countingReader struct {
	data  []byte
	reads int
}

func (r *countingReader) ReadAt(p []byte, off int64) (int, error) {
	r.reads++
	return bytes.NewReader(r.data).ReadAt(p, off)
}

func testPartition(t *testing.T) (*DMG, *countingReader, []byte) {
	t.Helper()
	data := append(bytes.Repeat([]byte{'A'}, 128), bytes.Repeat([]byte{'B'}, 128)...)
	r := &countingReader{data: data}
	sr := io.NewSectionReader(r, 0, int64(len(data)))
	blocks := udifBlockData{StartSector: 1, SectorCount: 1}
	b := Partition{udifBlockData: blocks, CacheBytes: 128, sr: sr, Chunks: []udifBlockChunk{
		{Type: UNCOMPRESSED, DiskOffset: 512, DiskLength: 128, CompressedLength: 128},
		{Type: UNCOMPRESSED, DiskOffset: 640, DiskLength: 128, CompressedOffset: 128, CompressedLength: 128},
		{Type: ZERO_FILL, DiskOffset: 768, DiskLength: 256},
	}}
	d := &DMG{Footer: UDIFResourceFile{SectorCount: 2}, Partitions: []Partition{b}, sr: sr}
	d.Partitions[0].cache = newChunkCache(128)
	return d, r, append(append([]byte(nil), data...), make([]byte, 256)...)
}

func TestReadAtBoundariesAndCache(t *testing.T) {
	for _, mode := range []string{"partition", "cached", "uncached"} {
		t.Run(mode, func(t *testing.T) {
			d, r, want := testPartition(t)
			var reader io.ReaderAt = d
			if mode == "partition" {
				reader = &d.Partitions[0]
			}
			if mode == "uncached" {
				d.config.DisableCache = true
			}
			for i := range 2 {
				p := make([]byte, 8)
				n, err := reader.ReadAt(p, 3)
				if n != 8 || err != nil || !bytes.Equal(p, want[3:11]) {
					t.Fatalf("repeated read %d: n=%d err=%v data=%q", i, n, err, p)
				}
			}
			expectedReads := 1
			if mode == "uncached" {
				expectedReads = 2
			}
			if r.reads != expectedReads {
				t.Fatalf("cache reads=%d want=%d", r.reads, expectedReads)
			}
			p := make([]byte, 1)
			if _, err := reader.ReadAt(p, 128); err != nil {
				t.Fatal(err)
			}
			if _, err := reader.ReadAt(p, 0); err != nil {
				t.Fatal(err)
			}
			if r.reads != expectedReads+2 {
				t.Fatalf("eviction reads=%d want=%d", r.reads, expectedReads+2)
			}
			for _, tc := range []struct {
				name   string
				off    int64
				length int
				n      int
				err    error
			}{
				{"within", 11, 12, 12, nil}, {"boundary", 128, 128, 128, nil}, {"all", 0, 512, 512, nil}, {"across", 120, 160, 160, nil}, {"short", 500, 20, 12, io.EOF}, {"end", 512, 1, 0, io.EOF}, {"beyond", 513, 1, 0, io.EOF}, {"empty end", 512, 0, 0, nil}, {"empty beyond", math.MaxInt64, 0, 0, nil},
			} {
				t.Run(tc.name, func(t *testing.T) {
					p := bytes.Repeat([]byte{0xcc}, tc.length)
					n, err := reader.ReadAt(p, tc.off)
					if n != tc.n || !errors.Is(err, tc.err) {
						t.Fatalf("n=%d err=%v, want %d %v", n, err, tc.n, tc.err)
					}
					if n > 0 && !bytes.Equal(p[:n], want[int(tc.off):int(tc.off)+n]) {
						t.Fatalf("wrong bytes: %x", p[:n])
					}
				})
			}
			if n, err := reader.ReadAt(make([]byte, 1), -1); n != 0 || err == nil || !strings.Contains(err.Error(), "negative") {
				t.Fatalf("negative offset: %d %v", n, err)
			}
		})
	}
}

func TestSharedCallersRejectInvalidChunks(t *testing.T) {
	for _, bad := range []struct {
		name string
		edit func(*Partition)
	}{
		{"huge logical length", func(b *Partition) { b.Chunks[0].DiskLength = 1 << 62 }},
		{"huge zero-fill length", func(b *Partition) { b.Chunks[0].Type = ZERO_FILL; b.Chunks[0].DiskLength = 1 << 62 }},
		{"overflow logical end", func(b *Partition) { b.Chunks[0].DiskOffset = math.MaxUint64; b.Chunks[0].DiskLength = 2 }},
		{"overflow partition", func(b *Partition) { b.StartSector = math.MaxUint64 }},
		{"outside input", func(b *Partition) { b.Chunks[0].CompressedOffset = math.MaxUint64 }},
		{"overflow input length", func(b *Partition) { b.Chunks[0].CompressedLength = math.MaxUint64 }},
		{"raw length mismatch", func(b *Partition) { b.Chunks[0].CompressedLength-- }},
		{"chunk allocation ceiling", func(b *Partition) {
			b.SectorCount = maxDecodedChunkSize/sectorSize + 1
			b.Chunks[0].Type = COMPRESS_ZLIB
			b.Chunks[0].DiskLength = maxDecodedChunkSize + 1
		}},
	} {
		for _, caller := range []string{"DMG.ReadAt", "ReadFile", "Partition.ReadAt", "Write", "Load"} {
			t.Run(bad.name+"/"+caller, func(t *testing.T) {
				d, _, _ := testPartition(t)
				b := &d.Partitions[0]
				bad.edit(b)
				var output bytes.Buffer
				var err error
				switch caller {
				case "DMG.ReadAt":
					_, err = d.ReadAt(make([]byte, 16), 0)
				case "ReadFile":
					err = d.ReadFile(bufio.NewWriter(&output), 0, 16)
				case "Partition.ReadAt":
					_, err = b.ReadAt(make([]byte, 16), 0)
				case "Write":
					err = b.Write(bufio.NewWriter(&output))
				case "Load":
					b.Name = "Primary GPT Header"
					err = d.Load()
				}
				if err == nil {
					t.Fatal("malformed metadata succeeded")
				}
			})
		}
	}
}

func TestReadFileAndPartitionWrite(t *testing.T) {
	d, _, want := testPartition(t)
	var out bytes.Buffer
	if err := d.ReadFile(bufio.NewWriter(&out), 120, 300); err != nil || !bytes.Equal(out.Bytes(), want[120:420]) {
		t.Fatalf("ReadFile: %v bytes=%x", err, out.Bytes())
	}
	out.Reset()
	if err := d.Partitions[0].Write(bufio.NewWriter(&out)); err != nil || !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("Write: %v", err)
	}
	for _, r := range [][2]int64{{-1, 1}, {0, -1}, {math.MaxInt64, 1}, {500, 20}} {
		out.Reset()
		err := d.ReadFile(bufio.NewWriter(&out), r[0], r[1])
		if err == nil {
			t.Fatalf("ReadFile accepted %v", r)
		}
	}
	d.Partitions[0].Chunks = d.Partitions[0].Chunks[:1]
	if n, err := d.ReadAt(make([]byte, 200), 0); n != 128 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("gap: n=%d err=%v", n, err)
	}
}

func syntheticDMG(t *testing.T, change func(*UDIFResourceFile, *udifBlockData, *udifBlockChunk)) *io.SectionReader {
	t.Helper()
	data := bytes.Repeat([]byte{'P'}, 512)
	return syntheticImage(t, "test", bytes.NewReader(data), int64(len(data)), change)
}

// imageReader serves zeros before the data fork, data up to dataEnd, then tail.
type imageReader struct {
	data    io.ReaderAt
	dataEnd int64
	tail    []byte
}

func (r imageReader) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) {
		pos := off + int64(n)
		got := 0
		switch {
		case pos < 28:
			got = len(p[n:min(len(p), n+int(28-pos))])
			clear(p[n : n+got])
		case pos < r.dataEnd:
			got, _ = r.data.ReadAt(p[n:min(len(p), n+int(r.dataEnd-pos))], pos-28)
		case pos-r.dataEnd < int64(len(r.tail)):
			got = copy(p[n:], r.tail[pos-r.dataEnd:])
		}
		if got == 0 {
			return n, io.EOF
		}
		n += got
	}
	return n, nil
}

// syntheticImage builds a one-block image: 28 bytes, dataLen bytes read from data, then the plist and footer.
func syntheticImage(t *testing.T, name string, data io.ReaderAt, dataLen int64, change func(*UDIFResourceFile, *udifBlockData, *udifBlockChunk)) *io.SectionReader {
	t.Helper()
	footer := UDIFResourceFile{Signature: udifSignature{'k', 'o', 'l', 'y'}, SectorCount: 4, DataForkOffset: 17, DataForkLength: 523}
	header := udifBlockData{Signature: udifSignature{'m', 'i', 's', 'h'}, StartSector: 1, SectorCount: 1, DataOffset: 11, ChunkCount: 1}
	chunk := udifBlockChunk{Type: UNCOMPRESSED, DiskLength: 1, CompressedLength: 512}
	if change != nil {
		change(&footer, &header, &chunk)
	}
	var blk bytes.Buffer
	if err := binary.Write(&blk, binary.BigEndian, header); err != nil {
		t.Fatal(err)
	}
	if err := binary.Write(&blk, binary.BigEndian, chunk); err != nil {
		t.Fatal(err)
	}
	p, err := plist.Marshal(resourceFork{ResourceFork: map[string][]block{"blkx": {{Name: name, Data: blk.Bytes()}}}}, plist.XMLFormat)
	if err != nil {
		t.Fatal(err)
	}
	var tail bytes.Buffer
	footer.PlistOffset = uint64(28 + dataLen)
	footer.PlistLength = uint64(len(p))
	tail.Write(p)
	if err := binary.Write(&tail, binary.BigEndian, footer); err != nil {
		t.Fatal(err)
	}
	r := imageReader{data: data, dataEnd: 28 + dataLen, tail: tail.Bytes()}
	return io.NewSectionReader(r, 0, r.dataEnd+int64(tail.Len()))
}

func TestNewDMGChecksSectorArithmetic(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(*UDIFResourceFile, *udifBlockData, *udifBlockChunk)
		contains string
	}{
		{"image overflow", func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) { f.SectorCount = math.MaxUint64 }, "image sector count"},
		{"partition overflow", func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) { b.StartSector = math.MaxUint64 }, "partition sector range"},
		{"partition outside image", func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) { b.SectorCount = 4 }, "outside image"},
		{"chunk offset overflow", func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) { c.DiskOffset = math.MaxUint64 }, "chunk sector range"},
		{"chunk length overflow", func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) { c.DiskLength = 1 << 62 }, "chunk sector range"},
		{"compressed overflow", func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) { c.CompressedOffset = math.MaxUint64 }, "compressed range"},
		{"compressed outside fork", func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) { c.CompressedLength = 513 }, "compressed range"},
		{"fork overflow", func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) { f.DataForkOffset = math.MaxUint64 }, "data fork range"},
		{"partition data overflow", func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) { b.DataOffset = math.MaxUint64 }, "data offset"},
		{"truncated chunk table", func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) { b.ChunkCount = 2 }, "truncated chunk table"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewDMG(syntheticDMG(t, tc.change))
			if err == nil || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error=%v want %q", err, tc.contains)
			}
		})
	}
}

func TestCompressedOffsetCoordinates(t *testing.T) {
	d, err := NewDMG(syntheticDMG(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	b := &d.Partitions[0]
	if b.Chunks[0].CompressedOffset != 28 || b.Chunks[0].DiskOffset != 512 {
		t.Fatalf("offsets: %+v", b.Chunks[0])
	}
	p := make([]byte, 512)
	if n, err := b.ReadAt(p, 0); n != 512 || err != nil || !bytes.Equal(p, bytes.Repeat([]byte{'P'}, 512)) {
		t.Fatalf("partition offset: n=%d err=%v", n, err)
	}
	if n, err := d.ReadAt(p, 0); n != 512 || err != nil || !bytes.Equal(p, bytes.Repeat([]byte{'P'}, 512)) {
		t.Fatalf("DMG offset: n=%d err=%v", n, err)
	}
}

func TestLZMADictionaryLimit(t *testing.T) {
	encoded := compressTestData(t, "lzma", []byte("small"))
	binary.LittleEndian.PutUint32(encoded[1:5], maxLZMADictionary+1)
	_, err := newLZMAReader(encoded)
	if _, ok := errors.AsType[*lzma.ErrDictSize](err); !ok {
		t.Fatalf("oversized dictionary: %v", err)
	}
}

func TestFixtureReadAt(t *testing.T) {
	for _, name := range []string{"test", "secure"} {
		t.Run(name, func(t *testing.T) {
			if name == "secure" && runtime.GOOS != "darwin" {
				t.Skip("needs diskutil")
			}
			cfg := &Config{}
			if name == "secure" {
				cfg.Password = "password"
			}
			d, err := Open(fmt.Sprintf("../../../testdata/%s.dmg", name), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { d.Close() })
			for _, reader := range []io.ReaderAt{d, &d.Partitions[d.firstAPFSPartition]} {
				magic := make([]byte, 4)
				if n, err := reader.ReadAt(magic, 32); n != 4 || err != nil || string(magic) != "NXSB" {
					t.Fatalf("APFS magic=%q n=%d error=%v", magic, n, err)
				}
			}
		})
	}
}

type rejectingWriter struct {
	called bool
	length int
}

func (w *rejectingWriter) Write(p []byte) (int, error) {
	w.called = true
	w.length = len(p)
	return 0, io.ErrClosedPipe
}

func TestLargeSparseChunkStaysBounded(t *testing.T) {
	const size = uint64(1) << 40
	b := Partition{udifBlockData: udifBlockData{SectorCount: size / sectorSize}, Chunks: []udifBlockChunk{{Type: ZERO_FILL, DiskLength: size}}}
	p := bytes.Repeat([]byte{'X'}, 13)
	if n, err := b.ReadAt(p, int64(size)-13); n != 13 || err != nil || !bytes.Equal(p, make([]byte, 13)) {
		t.Fatalf("sparse read n=%d err=%v bytes=%x", n, err, p)
	}
	w := new(rejectingWriter)
	if err := b.Write(bufio.NewWriter(w)); !errors.Is(err, io.ErrClosedPipe) || !w.called || w.length > zeroBlockSize {
		t.Fatalf("sparse write: err=%v first write=%d", err, w.length)
	}
}

func TestMarkerMetadataIsNotData(t *testing.T) {
	for _, kind := range []udifBlockChunkType{COMMENT, LAST_BLOCK} {
		d, err := NewDMG(syntheticDMG(t, func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) {
			*c = udifBlockChunk{Type: kind, DiskOffset: math.MaxUint64, DiskLength: math.MaxUint64, CompressedOffset: math.MaxUint64, CompressedLength: math.MaxUint64}
		}))
		if err != nil {
			t.Fatalf("marker %s: %v", kind, err)
		}
		if len(d.Partitions[0].Chunks) != 0 {
			t.Fatal("marker became a data chunk")
		}
	}
}

func TestXZDictionaryLimit(t *testing.T) {
	encoded := compressTestData(t, "xz", []byte("small"))
	const headerStart = xz.HeaderLen
	headerLength := (int(encoded[headerStart]) + 1) * 4
	header := encoded[headerStart : headerStart+headerLength]
	if header[1] != 0 || header[2] != 0x21 || header[3] != 1 {
		t.Fatalf("unexpected generated XZ block header: %x", header)
	}
	header[4] = lzma.EncodeDictCap(int64(maxLZMADictionary) + 1)
	binary.LittleEndian.PutUint32(header[len(header)-4:], crc32.ChecksumIEEE(header[:len(header)-4]))
	for _, prefix := range [][]byte{nil, compressTestData(t, "xz", []byte("first stream"))} {
		stream := append(append([]byte(nil), prefix...), encoded...)
		reader, err := newLZMAReader(stream)
		if err == nil {
			_, err = io.Copy(io.Discard, reader)
		}
		if !errors.Is(err, boundedxz.ErrMemlimit) {
			t.Fatalf("oversized XZ dictionary: %v", err)
		}
	}
}

// patternReader returns byte (off*31) at every offset, so large images need no backing memory.
type patternReader struct{}

func (patternReader) ReadAt(p []byte, off int64) (int, error) {
	for i := range p {
		p[i] = byte((off + int64(i)) * 31)
	}
	return len(p), nil
}

type largestWrite struct {
	sum     uint32
	largest int
}

func (w *largestWrite) Write(p []byte) (int, error) {
	w.sum = crc32.Update(w.sum, crc32.IEEETable, p)
	w.largest = max(w.largest, len(p))
	return len(p), nil
}

func TestLargeRawChunkIsStreamed(t *testing.T) {
	// One sector over the decode ceiling, as raw chunks of real OS images are (e.g. 84 MiB in iPadOS 17.7.11).
	const size = maxDecodedChunkSize + sectorSize
	const base = 4096
	newPartition := func(kind udifBlockChunkType) *Partition {
		return &Partition{
			udifBlockData: udifBlockData{SectorCount: size / sectorSize, BuffersNeeded: 1},
			sr:            io.NewSectionReader(patternReader{}, 0, base+size),
			Chunks:        []udifBlockChunk{{Type: kind, DiskLength: size, CompressedOffset: base, CompressedLength: size}},
		}
	}
	want := func(off, length int64) []byte {
		p := make([]byte, length)
		patternReader{}.ReadAt(p, base+off)
		return p
	}

	b := newPartition(UNCOMPRESSED)
	w := new(largestWrite)
	if err := b.Write(bufio.NewWriter(w)); err != nil {
		t.Fatalf("write: %v", err)
	}
	var sum uint32
	for off := int64(0); off < size; off += 1 << 20 {
		sum = crc32.Update(sum, crc32.IEEETable, want(off, min(1<<20, size-off)))
	}
	if w.sum != sum || w.largest > 64<<10 {
		t.Fatalf("write: crc %#x want %#x, largest write %d", w.sum, sum, w.largest)
	}

	for _, r := range [][2]int64{{0, 13}, {size/2 - 7, 4096}, {size - 13, 13}} {
		p := make([]byte, r[1])
		if n, err := b.ReadAt(p, r[0]); n != int(r[1]) || err != nil || !bytes.Equal(p, want(r[0], r[1])) {
			t.Fatalf("read %v: n=%d err=%v", r, n, err)
		}
	}
	if b.cache.Len() != 0 {
		t.Fatalf("a raw chunk over the ceiling was cached")
	}

	if err := newPartition(COMPRESS_ZLIB).Write(bufio.NewWriter(io.Discard)); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("compressed chunk over the ceiling: %v", err)
	}
}

// gptBomb is an image whose GPT table is chunks chunk records of length zeros.
func gptBomb(chunks, length uint64) *DMG {
	block := Partition{Name: "Primary GPT Table"}
	block.SectorCount = chunks * length / sectorSize
	for i := range chunks {
		block.Chunks = append(block.Chunks,
			udifBlockChunk{Type: ZERO_FILL, DiskOffset: i * length, DiskLength: length})
	}
	d := &DMG{Partitions: []Partition{block}}
	d.Footer.SectorCount = block.SectorCount
	return d
}

// TestDecodePartitionStops checks that only the chunks that are needed of a
// partition are decoded, since a few records can describe far more zeros.
func TestDecodePartitionStops(t *testing.T) {
	const length = 1 << 20
	d := gptBomb(100, length)
	for _, size := range []int{1, sectorSize, length, length + 1} {
		data, err := d.decodePartition(&d.Partitions[0], size)
		if err != nil || len(data) < size || len(data) > size+length {
			t.Fatalf("decoded %d bytes for %d: %v", len(data), size, err)
		}
	}
}

func TestGPTEntryLimit(t *testing.T) {
	d := gptBomb(100, 1<<20)
	if partitions, err := d.gptPartitions(128); err != nil || len(partitions) != 128 {
		t.Fatalf("read %d entries: %v", len(partitions), err)
	}
	_, err := d.gptPartitions(maxGPTEntries + 1)
	if err == nil || !strings.Contains(err.Error(), "more than the limit") {
		t.Fatalf("error = %v, want the entry limit", err)
	}
}

func TestLoadRefusesLargeRawGPTChunk(t *testing.T) {
	// Load buffers the GPT chunks, so a raw one over the ceiling must fail before allocating it.
	const size = maxDecodedChunkSize + sectorSize
	d, err := NewDMG(syntheticImage(t, "Primary GPT Header", patternReader{}, size, func(f *UDIFResourceFile, b *udifBlockData, c *udifBlockChunk) {
		f.SectorCount = size/sectorSize + 1
		f.DataForkLength = 11 + size
		b.SectorCount = size / sectorSize
		c.DiskLength = size / sectorSize
		c.CompressedLength = size
	}))
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err = d.Load()
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("load: %v", err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("load allocated %d bytes before refusing the chunk", allocated)
	}
}

func TestRawChunkWriteDetectsTruncatedSource(t *testing.T) {
	sr := syntheticDMG(t, nil)
	d, err := NewDMG(sr)
	if err != nil {
		t.Fatal(err)
	}
	image, err := io.ReadAll(io.NewSectionReader(sr, 0, sr.Size()))
	if err != nil {
		t.Fatal(err)
	}
	// Keep 7 of the chunk's 512 bytes, at offset 28, but still declare the full size.
	b := &d.Partitions[0]
	b.sr = io.NewSectionReader(bytes.NewReader(image[:35]), 0, sr.Size())
	var out bytes.Buffer
	if err := b.Write(bufio.NewWriter(&out)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated write: %v, wrote %d bytes", err, out.Len())
	}
}

func TestDecompressChunkExactSizingAndCodecs(t *testing.T) {
	bzip2Plain := []byte("hello bounded bzip2")
	bzip2Encoded, err := base64.StdEncoding.DecodeString("QlpoOTFBWSZTWV2KRWIAAASZgEAAEAAWZcIQIAAiAANCAaAMfWKde6EcE4BfF3JFOFCQXYpFYg==")
	if err != nil {
		t.Fatal(err)
	}
	for _, codec := range []struct {
		name string
		typ  udifBlockChunkType
	}{
		{"raw", UNCOMPRESSED},
		{"zero", ZERO_FILL},
		{"ignored", IGNORED},
		{"zlib", COMPRESS_ZLIB},
		{"xz", COMPRESSS_LZMA},
		{"lzma", COMPRESSS_LZMA},
		{"lzfse", COMPRESSS_LZFSE},
		{"adc", COMPRESS_ADC},
		{"bzip2", COMPRESSS_BZ2},
	} {
		t.Run(codec.name, func(t *testing.T) {
			plain := bytes.Repeat([]byte("exact-chunk-64k!"), 4096) // 64 KiB power-of-two
			var encoded []byte
			switch codec.name {
			case "raw":
				encoded = plain
			case "zero", "ignored":
				plain = make([]byte, 64<<10)
			case "bzip2":
				plain = bzip2Plain
				encoded = bzip2Encoded
			default:
				encoded = compressTestData(t, codec.name, plain)
			}
			part := Partition{
				udifBlockData: udifBlockData{SectorCount: uint64(len(plain))/sectorSize + 2},
				sr:            io.NewSectionReader(bytes.NewReader(encoded), 0, int64(len(encoded))),
			}
			chunk := udifBlockChunk{Type: codec.typ, DiskLength: uint64(len(plain)), CompressedLength: uint64(len(encoded))}
			got, err := part.decompressChunk(chunk)
			if err != nil {
				t.Fatalf("exact: %v", err)
			}
			if !bytes.Equal(got, plain) {
				t.Fatalf("exact: decoded bytes differ")
			}
			if len(got) != len(plain) || cap(got) != len(plain) {
				t.Fatalf("exact: len=%d cap=%d want %d", len(got), cap(got), len(plain))
			}

			if codec.typ == UNCOMPRESSED || codec.typ == ZERO_FILL || codec.typ == IGNORED {
				return
			}
			shortChunk := chunk
			shortChunk.DiskLength++
			if _, err := part.decompressChunk(shortChunk); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("short: err=%v want io.ErrUnexpectedEOF", err)
			}
			excessChunk := chunk
			excessChunk.DiskLength = uint64(len(plain) / 2)
			if _, err := part.decompressChunk(excessChunk); err == nil {
				t.Fatal("excess: expected error")
			}
		})
	}

	t.Run("zlib_corrupt_trailer", func(t *testing.T) {
		plain := bytes.Repeat([]byte("checksum"), 128)
		encoded := compressTestData(t, "zlib", plain)
		encoded[len(encoded)-1] ^= 0xff
		part := Partition{
			udifBlockData: udifBlockData{SectorCount: 4},
			sr:            io.NewSectionReader(bytes.NewReader(encoded), 0, int64(len(encoded))),
		}
		chunk := udifBlockChunk{Type: COMPRESS_ZLIB, DiskLength: uint64(len(plain)), CompressedLength: uint64(len(encoded))}
		if _, err := part.decompressChunk(chunk); !errors.Is(err, zlib.ErrChecksum) {
			t.Fatalf("corrupt trailer: err=%v want zlib.ErrChecksum", err)
		}
	})

	t.Run("zero_length_chunks", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			typ     udifBlockChunkType
			encoded []byte
		}{
			{"raw", UNCOMPRESSED, nil},
			{"zero", ZERO_FILL, nil},
			{"zlib", COMPRESS_ZLIB, compressTestData(t, "zlib", nil)},
			{"adc", COMPRESS_ADC, nil},
			{"lzfse", COMPRESSS_LZFSE, compressTestData(t, "lzfse", nil)},
		} {
			part := Partition{
				udifBlockData: udifBlockData{SectorCount: 1},
				sr:            io.NewSectionReader(bytes.NewReader(tc.encoded), 0, int64(len(tc.encoded))),
			}
			chunk := udifBlockChunk{Type: tc.typ, DiskLength: 0, CompressedLength: uint64(len(tc.encoded))}
			got, err := part.decompressChunk(chunk)
			if err != nil || len(got) != 0 {
				t.Fatalf("%s: len=%d err=%v", tc.name, len(got), err)
			}
		}
	})
}

func TestDecompressChunkSingleOutputAlloc(t *testing.T) {
	const size = 2 << 20 // 2 MiB: a second copy or buffer doubling exceeds 3 MiB
	plain := bytes.Repeat([]byte("single-alloc-dmg"), size/16)
	for _, tc := range []struct {
		name    string
		typ     udifBlockChunkType
		encoded []byte
	}{
		{"raw", UNCOMPRESSED, plain},
		{"lzfse", COMPRESSS_LZFSE, compressTestData(t, "lzfse", plain)},
		{"zlib", COMPRESS_ZLIB, compressTestData(t, "zlib", plain)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			part := Partition{
				udifBlockData: udifBlockData{SectorCount: size / sectorSize},
				sr:            io.NewSectionReader(bytes.NewReader(tc.encoded), 0, int64(len(tc.encoded))),
			}
			chunk := udifBlockChunk{Type: tc.typ, DiskLength: size, CompressedLength: uint64(len(tc.encoded))}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			got, err := part.decompressChunk(chunk)
			runtime.ReadMemStats(&after)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != size || cap(got) != size {
				t.Fatalf("len=%d cap=%d want %d", len(got), cap(got), size)
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= 3<<20 {
				t.Fatalf("allocated %d bytes for a %d-byte chunk (expected single output buffer)", allocated, size)
			}
		})
	}
}

func TestDecompressChunkRejectsBadHeadersWithoutLargeAlloc(t *testing.T) {
	garbage := bytes.Repeat([]byte{0xff}, 16)
	for _, tc := range []struct {
		name string
		typ  udifBlockChunkType
		data []byte
		sr   *io.SectionReader
	}{
		{"corrupt_zlib", COMPRESS_ZLIB, garbage, io.NewSectionReader(bytes.NewReader(garbage), 0, int64(len(garbage)))},
		{"corrupt_lzma", COMPRESSS_LZMA, garbage, io.NewSectionReader(bytes.NewReader(garbage), 0, int64(len(garbage)))},
		{"unsupported_codec", udifBlockChunkType(0x80000099), garbage, io.NewSectionReader(bytes.NewReader(garbage), 0, int64(len(garbage)))},
		{"empty_adc", COMPRESS_ADC, nil, io.NewSectionReader(bytes.NewReader(nil), 0, 0)},
		{"empty_lzfse", COMPRESSS_LZFSE, nil, io.NewSectionReader(bytes.NewReader(nil), 0, 0)},
		{"truncated_source", COMPRESS_ZLIB, garbage, io.NewSectionReader(bytes.NewReader(garbage[:4]), 0, int64(len(garbage)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			part := Partition{
				udifBlockData: udifBlockData{SectorCount: maxDecodedChunkSize / sectorSize},
				sr:            tc.sr,
			}
			chunk := udifBlockChunk{
				Type:             tc.typ,
				DiskLength:       maxDecodedChunkSize,
				CompressedLength: uint64(len(tc.data)),
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, err := part.decompressChunk(chunk)
			runtime.ReadMemStats(&after)
			if err == nil {
				t.Fatal("expected error for malformed chunk")
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
				t.Fatalf("decompressChunk allocated %d bytes before failing", allocated)
			}

			var out bytes.Buffer
			runtime.ReadMemStats(&before)
			_, err = chunk.DecompressChunk(tc.sr, make([]byte, len(tc.data)), &out)
			runtime.ReadMemStats(&after)
			if err == nil {
				t.Fatal("expected DecompressChunk error for malformed chunk")
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
				t.Fatalf("DecompressChunk allocated %d bytes before failing", allocated)
			}
		})
	}
}

func TestDecompressChunkBufferBoundaryNoDoubling(t *testing.T) {
	t.Run("power_of_two_exact", func(t *testing.T) {
		const size = 64 << 10
		plain := bytes.Repeat([]byte("boundary"), size/8)
		encoded := compressTestData(t, "zlib", plain)
		chunk := udifBlockChunk{Type: COMPRESS_ZLIB, DiskLength: size, CompressedLength: uint64(len(encoded))}
		var out bytes.Buffer
		if _, err := chunk.DecompressChunk(io.NewSectionReader(bytes.NewReader(encoded), 0, int64(len(encoded))), make([]byte, len(encoded)), &out); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(out.Bytes(), plain) {
			t.Fatal("decoded bytes differ")
		}
		if out.Cap() >= 2*size {
			t.Fatalf("buffer doubled: cap=%d for %d-byte chunk", out.Cap(), size)
		}
	})

	t.Run("exact_page_boundary_overflow", func(t *testing.T) {
		// 65024 + bytes.MinRead (512) == 65536 (exact 64 KiB page boundary).
		// Without +1 headroom in Grow, reading the overflow byte would double out to 128 KiB.
		const declared = 65536 - bytes.MinRead
		encoded := compressTestData(t, "zlib", bytes.Repeat([]byte{'x'}, declared+1024))
		chunk := udifBlockChunk{Type: COMPRESS_ZLIB, DiskLength: declared, CompressedLength: uint64(len(encoded))}
		var out bytes.Buffer
		_, err := chunk.DecompressChunk(io.NewSectionReader(bytes.NewReader(encoded), 0, int64(len(encoded))), make([]byte, len(encoded)), &out)
		if err == nil || !strings.Contains(err.Error(), "exceeds declared") {
			t.Fatalf("expected overflow error, got %v", err)
		}
		if out.Len() != declared+1 {
			t.Fatalf("len=%d want %d", out.Len(), declared+1)
		}
		if out.Cap() >= 2*65536 {
			t.Fatalf("buffer doubled on boundary overflow: cap=%d", out.Cap())
		}
	})
}
