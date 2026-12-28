package types

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"

	lzfse "github.com/blacktop/lzfse-cgo"
)

func patterned(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7) ^ seed ^ byte(i>>8)
	}
	return b
}

func header(ct compMethod, size uint64, attr []byte) *DecmpfsDiskHeader {
	return &DecmpfsDiskHeader{decmpfsDiskHeader: decmpfsDiskHeader{CompressionType: ct, UncompressedSize: size}, AttrBytes: attr}
}

func chunkedFork(chunks ...[]byte) []byte {
	table := make([]uint32, len(chunks)+1)
	table[0] = uint32(4 * len(table))
	for i, c := range chunks {
		table[i+1] = table[i] + uint32(len(c))
	}
	var fork bytes.Buffer
	binary.Write(&fork, binary.LittleEndian, table)
	for _, c := range chunks {
		fork.Write(c)
	}
	return fork.Bytes()
}

func TestDecompressLZBitmap(t *testing.T) {
	plain := patterned(decmpfsChunkSize+100, 1)
	first, second := plain[:decmpfsChunkSize], plain[decmpfsChunkSize:]
	small := patterned(3000, 2)

	for _, tt := range []struct {
		name string
		h    *DecmpfsDiskHeader
		fork []byte
		want []byte
		err  bool
	}{
		{"stored chunks, two blocks", header(CMP_RSRC_LZBITMAP, uint64(len(plain)), nil),
			chunkedFork(append([]byte{0xFF}, first...), append([]byte{0x06}, second...)), plain, false},
		{"stored attribute", header(CMP_ATTR_LZBITMAP, uint64(len(small)), append([]byte{0xFF}, small...)), nil, small, false},

		{"empty offset table", header(CMP_RSRC_LZBITMAP, 10, nil), []byte{0, 0, 0, 0}, nil, true},
		{"decreasing offsets", header(CMP_RSRC_LZBITMAP, 10, nil), append([]byte{12, 0, 0, 0, 20, 0, 0, 0, 16, 0, 0, 0}, make([]byte, 8)...), nil, true},
		{"block past the fork", header(CMP_RSRC_LZBITMAP, 10, nil), append([]byte{8, 0, 0, 0, 0xff, 0xff, 0, 0}, make([]byte, 8)...), nil, true},
		{"too few blocks for the size", header(CMP_RSRC_LZBITMAP, 2*decmpfsChunkSize, nil), chunkedFork(append([]byte{0xFF}, small[:8]...)), nil, true},
		{"stored block shorter than the size", header(CMP_RSRC_LZBITMAP, 100, nil), chunkedFork(append([]byte{0xFF}, small[:50]...)), nil, true},
		{"empty attribute", header(CMP_ATTR_LZBITMAP, 100, nil), nil, nil, true},
		{"attribute larger than one chunk", header(CMP_ATTR_LZBITMAP, decmpfsChunkSize+1, append([]byte{0xFF}, small...)), nil, nil, true},
		{"stored attribute length mismatch", header(CMP_ATTR_LZBITMAP, 99, append([]byte{0xFF}, small[:100]...)), nil, nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			w := bufio.NewWriter(&out)
			err := tt.h.DecompressFile(bytes.NewReader(tt.fork), w, []FileExtent{{Block: 0, Length: uint64(len(tt.fork))}}, true)
			if err == nil {
				err = w.Flush()
			}
			if (err != nil) != tt.err || (!tt.err && !bytes.Equal(out.Bytes(), tt.want)) {
				t.Fatalf("got (%d bytes, %v), want (%d bytes, error=%v)", out.Len(), err, len(tt.want), tt.err)
			}
		})
	}
}

const lzbitmapChunkHex = "5a424d097000000004004d000051000051000061706673207365616c656420766f6c756d206170667320343b424950575e656c7a81888f969da4abb2b9c0c7ced5dce3eaf1f8ff060d141b222930373e4513394c137786f3ef457797833338ffffff01007c034f3fff00f4100000000000000000060000000000"

func lzbitmapChunkPlain() []byte {
	const unit = "apfs sealed volume "
	plain := make([]byte, 1024)
	for i := range plain {
		plain[i] = unit[i%len(unit)]
	}
	for i := 300; i < 340; i++ {
		plain[i] = byte(i * 7)
	}
	return plain
}

func TestDecompressLZBitmapCompressedChunk(t *testing.T) {
	compressed, err := hex.DecodeString(lzbitmapChunkHex)
	if err != nil {
		t.Fatal(err)
	}
	plain := lzbitmapChunkPlain()
	for _, tt := range []struct {
		name string
		h    *DecmpfsDiskHeader
		fork []byte
	}{
		{"resource fork", header(CMP_RSRC_LZBITMAP, uint64(len(plain)), nil), chunkedFork(compressed)},
		{"attribute", header(CMP_ATTR_LZBITMAP, uint64(len(plain)), compressed), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			w := bufio.NewWriter(&out)
			if err := tt.h.DecompressFile(bytes.NewReader(tt.fork), w, []FileExtent{{Block: 0, Length: uint64(len(tt.fork))}}, true); err != nil {
				t.Fatal(err)
			}
			if err := w.Flush(); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out.Bytes(), plain) {
				t.Fatalf("decoded %d bytes that differ from the %d-byte plaintext", out.Len(), len(plain))
			}
		})
	}
}

func TestDecompressLZBitmapRejectsShortDecode(t *testing.T) {
	compressed, err := hex.DecodeString(lzbitmapChunkHex)
	if err != nil {
		t.Fatal(err)
	}
	size := uint64(len(lzbitmapChunkPlain()) + 100)
	fork := chunkedFork(compressed)
	for _, tt := range []struct {
		name string
		h    *DecmpfsDiskHeader
		fork []byte
	}{
		{"resource fork", header(CMP_RSRC_LZBITMAP, size, nil), fork},
		{"attribute", header(CMP_ATTR_LZBITMAP, size, compressed), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := bufio.NewWriter(&bytes.Buffer{})
			err := tt.h.DecompressFile(bytes.NewReader(tt.fork), w, []FileExtent{{Block: 0, Length: uint64(len(tt.fork))}}, true)
			if err == nil || !strings.Contains(err.Error(), "decoded 1024 bytes, want 1124") {
				t.Fatalf("DecompressFile error = %v, want a short-decode error", err)
			}
		})
	}
}

const (
	testStoredZlib  = 0xFF
	testStoredLZ    = 0x06
	testStoredLZFSE = 0xFF
	testStoredPlain = 0xCC
)

func deflated(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// unsummed drops the Adler-32 trailer, as Apple's compressor does.
func unsummed(t *testing.T, data []byte) []byte {
	t.Helper()
	stream := deflated(t, data)
	return stream[:len(stream)-4]
}

func lzvnEncoded(data []byte) []byte {
	dst := make([]byte, 2*len(data)+1024)
	return dst[:lzfse.EncodeLZVNBuffer(data, dst)]
}

func stored(marker byte, data []byte) []byte { return append([]byte{marker}, data...) }

// zlibFork builds a CMP_RSRC_ZLIB fork with a 16-byte header.
func zlibFork(chunks ...[]byte) []byte {
	fork := binary.BigEndian.AppendUint32(nil, 16)
	fork = append(fork, make([]byte, 16)...)
	fork = binary.LittleEndian.AppendUint32(fork, uint32(len(chunks)))
	offset := uint32(4 + 8*len(chunks))
	for _, chunk := range chunks {
		fork = binary.LittleEndian.AppendUint32(fork, offset)
		fork = binary.LittleEndian.AppendUint32(fork, uint32(len(chunk)))
		offset += uint32(len(chunk))
	}
	return append(fork, bytes.Join(chunks, nil)...)
}

func decompress(h *DecmpfsDiskHeader, fork []byte) ([]byte, error) {
	var out bytes.Buffer
	w := bufio.NewWriter(&out)
	err := h.DecompressFile(bytes.NewReader(fork), w, []FileExtent{{Length: uint64(len(fork))}}, true)
	err = errors.Join(err, w.Flush()) // also show what a failed decode wrote
	return out.Bytes(), err
}

// checkDecompress wants the output want, or an error that contains wantErr.
func checkDecompress(t *testing.T, h *DecmpfsDiskHeader, fork []byte, want, wantErr string) {
	t.Helper()
	got, err := decompress(h, fork)
	if wantErr != "" {
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Fatalf("got (%d bytes, %v), want error %q", len(got), err, wantErr)
		}
		if uint64(len(got)) > h.UncompressedSize {
			t.Fatalf("wrote %d bytes of a %d-byte file", len(got), h.UncompressedSize)
		}
	} else if err != nil || string(got) != want {
		t.Fatalf("got (%d bytes, %v), want %d bytes", len(got), err, len(want))
	}
}

func TestDecompressFile(t *testing.T) {
	plain := bytes.Repeat([]byte("apfs decmpfs block "), 8000)[:2*decmpfsChunkSize+777]
	a, b, c := plain[:decmpfsChunkSize], plain[decmpfsChunkSize:2*decmpfsChunkSize],
		plain[2*decmpfsChunkSize:]
	size := uint64(len(plain))
	offsets := chunkedFork(lzvnEncoded(a), stored(testStoredLZ, b), lzvnEncoded(c))
	for _, tt := range []struct {
		name string
		h    *DecmpfsDiskHeader
		fork []byte
		want []byte
	}{
		{"zlib fork", header(CMP_RSRC_ZLIB, size, nil),
			zlibFork(deflated(t, a), stored(testStoredZlib, b), deflated(t, c)), plain},
		{"zlib fork without checksums", header(CMP_RSRC_ZLIB, size, nil),
			zlibFork(unsummed(t, a), unsummed(t, b), unsummed(t, c)), plain},
		{"zlib fork in one block", header(CMP_RSRC_ZLIB, size, nil), zlibFork(deflated(t, plain)), plain},
		{"lzvn fork", header(CMP_RSRC_LZVN, size, nil), offsets, plain},
		{"lzvn fork padded to a block", header(CMP_RSRC_LZVN, size, nil),
			append(bytes.Clone(offsets), make([]byte, 500)...), plain},
		{"lzvn fork without an end offset", header(CMP_RSRC_LZVN, 300, nil),
			append([]byte{4, 0, 0, 0}, stored(testStoredLZ, a[:300])...), a[:300]},
		{"lzfse fork", header(CMP_RSRC_LZFSE, size, nil),
			chunkedFork(lzfse.EncodeBuffer(a), stored(testStoredLZ, b), lzfse.EncodeBuffer(c)), plain},
		{"lzfse fork with the marker of macOS", header(CMP_RSRC_LZFSE, size, nil),
			chunkedFork(lzfse.EncodeBuffer(a), stored(testStoredLZFSE, b), stored(testStoredLZFSE, c)),
			plain},
		{"stored lzfse attr", header(CMP_ATTR_LZFSE, 9, stored(testStoredLZFSE, a[:9])), nil, a[:9]},
		{"uncompressed fork", header(CMP_RSRC_UNCOMPRESSED, size, nil),
			chunkedFork(stored(testStoredPlain, a), stored(testStoredPlain, b), stored(testStoredPlain, c)),
			plain},
		{"zlib attr", header(CMP_ATTR_ZLIB, size, deflated(t, plain)), nil, plain},
		{"zlib attr without a checksum", header(CMP_ATTR_ZLIB, size, unsummed(t, plain)), nil, plain},
		{"stored zlib attr", header(CMP_ATTR_ZLIB, 9, stored(testStoredZlib, a[:9])), nil, a[:9]},
		{"lzvn attr over one chunk", header(CMP_ATTR_LZVN, size, lzvnEncoded(plain)), nil, plain},
		{"lzfse attr over one chunk", header(CMP_ATTR_LZFSE, size, lzfse.EncodeBuffer(plain)), nil,
			plain},
		{"empty stored lzvn attr", header(CMP_ATTR_LZVN, 0, []byte{testStoredLZ}), nil, nil},
		{"type 1 has no marker", header(CMP_TYPE1, 9, a[:9]), nil, a[:9]},
		{"uncompressed attr", header(CMP_ATTR_UNCOMPRESSED, 9, stored(testStoredPlain, a[:9])), nil,
			a[:9]},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decompress(tt.h, tt.fork)
			if err != nil || !bytes.Equal(got, tt.want) {
				t.Fatalf("got (%d bytes, %v), want %d bytes", len(got), err, len(tt.want))
			}
		})
	}
}

func TestDecompressFileRejectsMalformedData(t *testing.T) {
	le32 := func(values ...uint32) (b []byte) {
		for _, v := range values {
			b = binary.LittleEndian.AppendUint32(b, v)
		}
		return b
	}
	zeros := make([]byte, 100_000)
	block := stored(testStoredLZ, zeros[:50])
	hugeTable := zlibFork(deflated(t, zeros[:50]))
	binary.LittleEndian.PutUint32(hugeTable[20:], math.MaxUint32)
	outside := zlibFork(deflated(t, zeros[:50]))
	binary.LittleEndian.PutUint32(outside[24:], math.MaxUint32)
	badSum := deflated(t, zeros[:50])
	badSum[len(badSum)-1] ^= 1
	for _, tt := range []struct {
		name string
		h    *DecmpfsDiskHeader
		fork []byte
		want string
	}{
		{"zlib table past fork", header(CMP_RSRC_ZLIB, 50, nil), hugeTable, "outside the"},
		{"zlib block past fork", header(CMP_RSRC_ZLIB, 50, nil), outside, "outside the"},
		{"zlib header past fork", header(CMP_RSRC_ZLIB, 50, nil), bytes.Repeat([]byte{0xFF}, 64),
			"outside the"},
		{"zlib empty block", header(CMP_RSRC_ZLIB, 50, nil), zlibFork(nil), "no compressed data"},
		{"zlib bomb", header(CMP_RSRC_ZLIB, 50, nil), zlibFork(deflated(t, zeros)),
			"exceeds the 50 bytes left"},
		{"zlib too short", header(CMP_RSRC_ZLIB, 51, nil), zlibFork(deflated(t, zeros[:50])),
			"hold 50 bytes, want 51"},
		{"zlib checksum", header(CMP_RSRC_ZLIB, 50, nil), zlibFork(badSum), "checksum"},
		{"zlib partial checksum", header(CMP_RSRC_ZLIB, 50, nil), zlibFork(badSum[:len(badSum)-1]),
			"checksum"},
		{"zlib cut data", header(CMP_RSRC_ZLIB, 50, nil), zlibFork(badSum[:len(badSum)-5]),
			"unexpected EOF"},
		{"zlib header only", header(CMP_RSRC_ZLIB, 50, nil), zlibFork([]byte{0x78}), "invalid header"},
		{"zlib unknown marker", header(CMP_RSRC_ZLIB, 50, nil), zlibFork([]byte{1, 2}),
			"unknown zlib block type"},
		{"empty fork", header(CMP_RSRC_LZVN, 50, nil), nil, "outside the 0x0-byte"},
		{"zero first offset", header(CMP_RSRC_LZVN, 50, nil), le32(0, 0), "invalid offset table size"},
		{"unaligned first offset", header(CMP_RSRC_LZFSE, 50, nil), le32(7, 0),
			"invalid offset table size"},
		{"offset table past fork", header(CMP_RSRC_LZFSE, 50, nil), le32(0xFFFFFFFC, 0), "outside the"},
		{"decreasing offsets", header(CMP_RSRC_LZVN, 50, nil), append(le32(12, 40, 20), zeros[:50]...),
			"is below"},
		{"offset past fork", header(CMP_RSRC_LZVN, 50, nil), append(le32(8, 900), zeros[:50]...),
			"outside the"},
		{"empty lz block", header(CMP_RSRC_LZVN, 50, nil), chunkedFork(nil, block), "no compressed data"},
		{"blocks run out", header(CMP_RSRC_LZVN, 500, nil), append(chunkedFork(block), testStoredLZ),
			"hold 50 bytes, want 500"},
		{"stored block too long", header(CMP_RSRC_LZFSE, 49, nil), chunkedFork(block),
			"exceed the 49 bytes left"},
		{"lzbitmap table past fork", header(CMP_RSRC_LZBITMAP, 50, nil), le32(0xFFFFFFFC), "outside the"},
		{"uncompressed size past fork", header(CMP_RSRC_UNCOMPRESSED, math.MaxUint64, nil),
			append(chunkedFork(block), testStoredPlain), "hold 50 bytes, want 18446744073709551615"},
		{"huge lzvn attr size", header(CMP_ATTR_LZVN, math.MaxUint64, lzvnEncoded(zeros)), nil,
			"holds 100000 bytes"},
		{"undecodable lzfse attr", header(CMP_ATTR_LZFSE, 50, []byte{1, 2, 3, 4}), nil,
			"failed to decode"},
		{"zlib attr bomb", header(CMP_ATTR_ZLIB, 50, deflated(t, zeros)), nil,
			"exceeds the 50 bytes left"},
		{"type 1 too long", header(CMP_TYPE1, 5, zeros[:9]), nil, "exceed the 5 bytes left"},
		{"empty zlib attr", header(CMP_ATTR_ZLIB, 5, nil), nil, "no compressed data"},
		{"empty lzvn attr", header(CMP_ATTR_LZVN, 5, nil), nil, "no compressed data"},
		{"empty lzfse attr", header(CMP_ATTR_LZFSE, 5, nil), nil, "no compressed data"},
		{"empty uncompressed attr", header(CMP_ATTR_UNCOMPRESSED, 5, nil), nil, "no compressed data"},
		{"empty type 1 attr", header(CMP_TYPE1, 5, nil), nil, "holds 0 bytes, want 5"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := decompress(tt.h, tt.fork)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got error %v, want %q", err, tt.want)
			}
			if uint64(len(got)) > tt.h.UncompressedSize {
				t.Fatalf("wrote %d bytes of a %d-byte file", len(got), tt.h.UncompressedSize)
			}
		})
	}
}

func TestResourceForkExtents(t *testing.T) {
	BLOCK_SIZE = NX_DEFAULT_BLOCK_SIZE
	device := make([]byte, 3*NX_DEFAULT_BLOCK_SIZE)
	copy(device[2*NX_DEFAULT_BLOCK_SIZE:], "abc")
	copy(device[NX_DEFAULT_BLOCK_SIZE:], "defg")
	r := bytes.NewReader(device)
	fork, err := newResourceFork(r, []FileExtent{{Block: 2, Length: 3}, {}, {Block: 1, Length: 4}})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := fork.read(1, 5); err != nil || string(got) != "bcdef" {
		t.Fatalf("read = %q, %v", got, err)
	}
	for name, exts := range map[string][]FileExtent{
		"block":  {{Block: math.MaxUint64, Length: 1}},
		"length": {{Block: 1, Length: math.MaxInt64}},
		"total":  {{Length: math.MaxInt64}, {Length: 1}},
	} {
		if _, err := newResourceFork(r, exts); err == nil {
			t.Errorf("%s overflow: no error", name)
		}
	}
	// An extent can claim more than the container holds.
	claimed, err := newResourceFork(r, []FileExtent{{Length: 1 << 40}})
	if err != nil {
		t.Fatal(err)
	}
	err = claimed.copyTo(io.Discard, forkRange{size: 1 << 40})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error = %v, want unexpected EOF", err)
	}
}

func TestDecompressRejectsSurplusLZOutput(t *testing.T) {
	plain := bytes.Repeat([]byte("abcdefgh"), 128)
	for _, tt := range []struct {
		name       string
		attr, rsrc compMethod
		stream     []byte
	}{
		{"lzvn", CMP_ATTR_LZVN, CMP_RSRC_LZVN, lzvnEncoded(plain)},
		{"lzfse", CMP_ATTR_LZFSE, CMP_RSRC_LZFSE, lzfse.EncodeBuffer(plain)},
	} {
		for size, wantErr := range map[uint64]string{
			0: "exceeds the 0 bytes left", 17: "exceeds the 17 bytes left",
			1023: "exceeds the 1023 bytes left", 1024: "",
		} {
			t.Run(fmt.Sprintf("%s size %d", tt.name, size), func(t *testing.T) {
				checkDecompress(t, header(tt.attr, size, tt.stream), nil, string(plain), wantErr)
				checkDecompress(t, header(tt.rsrc, size, nil), chunkedFork(tt.stream), string(plain),
					wantErr)
			})
		}
	}
}

// TestDecompressLZChunkBoundary covers output that just fills the decode buffer.
func TestDecompressLZChunkBoundary(t *testing.T) {
	for _, size := range []int{decmpfsChunkSize - 1, decmpfsChunkSize, decmpfsChunkSize + 1,
		2*decmpfsChunkSize + 2} {
		plain := bytes.Repeat([]byte("abcdefgh"), size/8+1)[:size]
		for ct, stream := range map[compMethod][]byte{
			CMP_ATTR_LZVN: lzvnEncoded(plain), CMP_ATTR_LZFSE: lzfse.EncodeBuffer(plain),
		} {
			got, err := decompress(header(ct, uint64(size), stream), nil)
			if err != nil || !bytes.Equal(got, plain) {
				t.Errorf("%s size %d: got (%d bytes, %v)", ct, size, len(got), err)
			}
			if _, err := decompress(header(ct, uint64(size-1), stream), nil); err == nil {
				t.Errorf("%s size %d declared as %d: no error", ct, size, size-1)
			}
		}
	}
}

// TestDecompressLimitsLZBlocks covers blocks of a fork, which hold up to 64 KiB each.
func TestDecompressLimitsLZBlocks(t *testing.T) {
	plain := bytes.Repeat([]byte("abcdefgh"), decmpfsChunkSize/8+1)[:decmpfsChunkSize+1]
	for ct, encode := range map[compMethod]func([]byte) []byte{
		CMP_RSRC_LZVN: lzvnEncoded, CMP_RSRC_LZFSE: lzfse.EncodeBuffer,
	} {
		last := stored(testStoredLZ, plain[decmpfsChunkSize:])
		h := header(ct, uint64(len(plain)), nil)
		checkDecompress(t, h, chunkedFork(encode(plain[:decmpfsChunkSize]), last), string(plain), "")
		for _, block := range [][]byte{encode(plain), stored(testStoredLZ, plain)} {
			checkDecompress(t, h, chunkedFork(block), "", "the 65536 bytes left for the block")
		}
	}
}

func TestZlibBlockRanges(t *testing.T) {
	const tableEnd = 4 + 2*8 // offsets count from the block count
	type entry struct{ offset, size uint32 }
	for _, tt := range []struct {
		name          string
		blocks        [2]entry
		want, wantErr string
	}{
		{"in order", [2]entry{{tableEnd, 2}, {22, 2}}, "AB", ""},
		{"gap", [2]entry{{tableEnd, 2}, {24, 2}}, "AC", ""},
		{"zeroed last entry", [2]entry{{tableEnd, 3}, {0, 0}}, "A\xFF", ""},
		{"duplicate", [2]entry{{20, 2}, {20, 2}}, "", "overlaps"},
		{"partial overlap", [2]entry{{20, 2}, {21, 2}}, "", "overlaps"},
		{"backwards", [2]entry{{22, 2}, {20, 2}}, "", "overlaps"},
		{"block in the table", [2]entry{{tableEnd - 1, 2}, {22, 2}}, "", "overlaps"},
		{"block at the count", [2]entry{{0, 2}, {22, 2}}, "", "overlaps"},
		{"end past the fork", [2]entry{{20, 2}, {22, math.MaxUint32}}, "", "outside the"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fork := append(zlibFork([]byte{0xFF, 'A'}, []byte{0xFF, 'B'}), 0xFF, 'C')
			for i, blk := range tt.blocks {
				binary.LittleEndian.PutUint32(fork[24+8*i:], blk.offset)
				binary.LittleEndian.PutUint32(fork[28+8*i:], blk.size)
			}
			checkDecompress(t, header(CMP_RSRC_ZLIB, 2, nil), fork, tt.want, tt.wantErr)
		})
	}
}

func TestDecompressBlocksAfterEndOfData(t *testing.T) {
	a, b := []byte{0xFF, 'A'}, []byte{0xFF, 'B'}
	const surplus = "exceed the 0 bytes left"
	lzA, lzB := []byte{testStoredLZ, 'A'}, []byte{testStoredLZ, 'B'}
	for _, tt := range []struct {
		name string
		ct   compMethod
		size uint64
		fork []byte

		want, wantErr string
	}{
		{"extra zlib block", CMP_RSRC_ZLIB, 1, zlibFork(a, b), "", surplus},
		{"zlib block in an empty file", CMP_RSRC_ZLIB, 0, zlibFork(a), "", surplus},
		{"empty zlib end entry", CMP_RSRC_ZLIB, 1, zlibFork(a, nil), "A", ""},
		{"padded zlib fork", CMP_RSRC_ZLIB, 1, append(zlibFork(a), 0, 0, 0), "A", ""},
		{"no zlib blocks", CMP_RSRC_ZLIB, 0, zlibFork(), "", ""},
		{"extra lzvn block", CMP_RSRC_LZVN, 1, chunkedFork(lzA, lzB), "", surplus},
		{"padded lzvn fork", CMP_RSRC_LZVN, 1, append(chunkedFork(lzA), 0, 0, 0), "A", ""},
		{"empty padded lzvn fork", CMP_RSRC_LZVN, 0, append(chunkedFork(), 0, 0, 0), "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkDecompress(t, header(tt.ct, tt.size, nil), tt.fork, tt.want, tt.wantErr)
		})
	}
}

// errReaderAt returns err along with every read, however complete.
type errReaderAt struct {
	io.ReaderAt
	err error
}

func (r errReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	return n, errors.Join(r.err, err)
}

func TestResourceForkKeepsReadErrors(t *testing.T) {
	fork := zlibFork([]byte{0xFF, 'A'})
	errDevice := errors.New("device error")
	for _, tt := range []struct{ fault, want error }{{errDevice, errDevice}, {io.EOF, nil}} {
		var out bytes.Buffer
		w := bufio.NewWriter(&out)
		r := errReaderAt{bytes.NewReader(fork), tt.fault}
		exts := []FileExtent{{Length: uint64(len(fork))}}
		err := header(CMP_RSRC_ZLIB, 1, nil).DecompressFile(r, w, exts, true)
		if !errors.Is(err, tt.want) {
			t.Errorf("read error %v: got %v, want %v", tt.fault, err, tt.want)
		}
	}
}
