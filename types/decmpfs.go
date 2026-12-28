package types

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/adler32"
	"io"
	"math"
	"math/bits"
	"slices"
	"sort"
	"strings"

	lzfse "github.com/blacktop/lzfse-cgo"
)

//go:generate stringer -type=compMethod -output decmpfs_string.go

type compMethod uint32

const (
	MAX_DECMPFS_XATTR_SIZE = 3802
	DECMPFS_MAGIC          = "cmpf" // 0x636d7066
	DECMPFS_XATTR_NAME     = "com.apple.decmpfs"
)

// https://opensource.apple.com/source/copyfile/copyfile-138/copyfile.c.auto.html
const (
	CMP_TYPE1     compMethod = 1 // Uncompressed data in xattr
	CMP_ATTR_ZLIB compMethod = 3
	CMP_RSRC_ZLIB compMethod = 4 // 64k blocks
	/*
	 *  case 5: specifies de-dup within the generation store. Don't copy decmpfs xattr.
	 *  case 6: unused
	 */
	CMP_ATTR_LZVN         compMethod = 7
	CMP_RSRC_LZVN         compMethod = 8  // 64k blocks
	CMP_ATTR_UNCOMPRESSED compMethod = 9  // uncompressed data in xattr (similar to but not identical to CMP_Type1)
	CMP_RSRC_UNCOMPRESSED compMethod = 10 // 64k chunked uncompressed data in resource fork
	CMP_ATTR_LZFSE        compMethod = 11
	CMP_RSRC_LZFSE        compMethod = 12 // 64k blocks
	CMP_ATTR_LZBITMAP     compMethod = 13
	CMP_RSRC_LZBITMAP     compMethod = 14 // 64k blocks

	/* additional types defined in AppleFSCompression project */

	CMP_MAX compMethod = 255 // Highest compression_type supported
)

// DecmpfsDiskHeader this structure represents the xattr on disk; the fields below are little-endian
type DecmpfsDiskHeader struct {
	decmpfsDiskHeader
	AttrBytes []byte
}

type decmpfsDiskHeader struct {
	Magic            magic
	CompressionType  compMethod
	UncompressedSize uint64
}

func (h DecmpfsDiskHeader) String() string {
	return fmt.Sprintf("magic=%s, compression_type=%s, uncompressed_size=%d",
		h.Magic,
		h.CompressionType,
		h.UncompressedSize,
	)
}

// DecmpfsHeader this structure represents the xattr in memory; the fields below are host-endian
type DecmpfsHeader struct {
	AttrSize         uint32
	Magic            magic
	CompressionType  uint32
	UncompressedSize uint64
	AttrBytes        [0]byte
}

// CmpfRsrcHead (fields are big-endian)
type CmpfRsrcHead struct {
	HeaderSize uint32
	TotalSize  uint32
	DataSize   uint32
	Flags      uint32
}

// cmpfRsrcBlock (1 x 64K block)
type cmpfRsrcBlock struct {
	Offset uint32
	Size   uint32
}

type CmpfRsrc struct {
	EntryCount uint32
	Entries    [32]cmpfRsrcBlock
}

type CmpfRsrcBlockHead struct {
	DataSize  uint32
	NumBlocks uint32
	Blocks    []cmpfRsrcBlock
}

type CmpfEnd struct {
	_     [24]byte
	Unk1  uint16
	Unk2  uint16
	Unk3  uint16
	Magic magic
	Flags uint32
	Size  uint64
	Unk4  uint32
}

// GetDecmpfsHeader parses the  decmpfs header from an xattr node entry
func GetDecmpfsHeader(ne NodeEntry) (*DecmpfsDiskHeader, error) {
	var hdr DecmpfsDiskHeader
	if ne.Hdr.GetType() == APFS_TYPE_XATTR {
		if ne.Key.(JXattrKeyT).Name == DECMPFS_XATTR_NAME {
			data, ok := ne.Val.(JXattrValT).Data.([]byte)
			if !ok {
				return nil, fmt.Errorf("%s xattr is not embedded", DECMPFS_XATTR_NAME)
			}
			r := bytes.NewReader(data)
			err := binary.Read(r, binary.LittleEndian, &hdr.decmpfsDiskHeader)
			if err != nil {
				return nil, err
			}
			hdr.AttrBytes, err = io.ReadAll(r)
			if err != nil {
				return nil, err
			}
			return &hdr, nil
		}
	}
	return nil, fmt.Errorf("type is not APFS_TYPE_XATTR")
}

// DecompressFile writes the h.UncompressedSize bytes of a decmpfs file to decomp.
// r holds the container and fexts maps the file's resource fork in it.
func (h *DecmpfsDiskHeader) DecompressFile(
	r io.ReaderAt, decomp *bufio.Writer, fexts []FileExtent, nobar bool,
) error {
	if h == nil {
		return errors.New("compressed file has no decmpfs header")
	}
	switch h.CompressionType {
	case CMP_TYPE1, CMP_ATTR_UNCOMPRESSED, CMP_ATTR_ZLIB, CMP_ATTR_LZVN, CMP_ATTR_LZFSE:
		return h.decompressAttr(decomp)
	case CMP_ATTR_LZBITMAP:
		return h.decompressLZBitmapAttr(decomp)
	case CMP_RSRC_ZLIB, CMP_RSRC_LZVN, CMP_RSRC_LZFSE, CMP_RSRC_UNCOMPRESSED, CMP_RSRC_LZBITMAP:
		fork, err := newResourceFork(r, fexts)
		if err != nil {
			return fmt.Errorf("%s: %w", h.CompressionType, err)
		}
		if err := h.decompressRsrc(fork, decomp, nobar); err != nil {
			return fmt.Errorf("%s: %w", h.CompressionType, err)
		}
		return nil
	default:
		return fmt.Errorf("unknown or unsupported compression type: %s", h.CompressionType)
	}
}

func (h *DecmpfsDiskHeader) decompressAttr(w io.Writer) error {
	n, err := newBlockDecoder(h.CompressionType)(w, h.AttrBytes, h.UncompressedSize)
	if err != nil {
		return fmt.Errorf("failed to decompress %s attr: %w", h.CompressionType, err)
	}
	if n != h.UncompressedSize {
		return fmt.Errorf("%s attr holds %d bytes, want %d", h.CompressionType, n, h.UncompressedSize)
	}
	return nil
}

func (h *DecmpfsDiskHeader) decompressRsrc(fork *resourceFork, w *bufio.Writer, nobar bool) error {
	var blocks []forkRange
	var err error
	switch h.CompressionType {
	case CMP_RSRC_LZBITMAP:
		var offsets []uint32
		if offsets, err = fork.readOffsets(); err != nil {
			return err
		}
		var data bytes.Buffer
		if err = fork.copyTo(&data, forkRange{size: uint64(offsets[len(offsets)-1])}); err != nil {
			return err
		}
		return decompressLZBitmapRsrc(bytes.NewReader(data.Bytes()), w, h.UncompressedSize, nobar)
	case CMP_RSRC_ZLIB:
		blocks, err = fork.readZlibBlocks()
	default:
		blocks, err = fork.readLZBlocks()
	}
	if err != nil {
		return err
	}
	return h.decompressBlocks(fork, blocks, w, nobar)
}

// decompressBlocks writes blocks in order. They must hold exactly the declared size.
func (h *DecmpfsDiskHeader) decompressBlocks(
	fork *resourceFork, blocks []forkRange, w io.Writer, nobar bool,
) error {
	decode := newBlockDecoder(h.CompressionType)
	p, bar := newRsrcProgress(len(blocks), nobar)
	defer finishRsrcProgress(p, bar)

	var src bytes.Buffer
	var total uint64
	for idx, blk := range blocks {
		if total == h.UncompressedSize && h.isPadding(blk, idx == len(blocks)-1) {
			continue
		}
		src.Reset()
		if err := fork.copyTo(&src, blk); err != nil {
			return fmt.Errorf("failed to read block %d: %w", idx, err)
		}
		n, err := decode(w, src.Bytes(), h.blockLimit(h.UncompressedSize-total))
		if err != nil {
			return fmt.Errorf("failed to decompress block %d: %w", idx, err)
		}
		total += n
		if bar != nil {
			bar.Increment()
		}
	}
	if total != h.UncompressedSize {
		return fmt.Errorf("%d blocks hold %d bytes, want %d", len(blocks), total, h.UncompressedSize)
	}
	return nil
}

// blockLimit returns the most bytes a block can decode to when left bytes of the
// file remain. An LZVN or LZFSE block decodes in memory, where a few hundred KB can
// grow to gigabytes, so it is held to the 64 KiB that the format gives each block.
func (h *DecmpfsDiskHeader) blockLimit(left uint64) uint64 {
	switch h.CompressionType {
	case CMP_RSRC_LZVN, CMP_RSRC_LZFSE:
		return min(left, decmpfsChunkSize)
	default:
		return left
	}
}

// isPadding reports whether a block after the end of the data can be skipped. The
// last offset of a fork other than a zlib one is normally the end of the data, so
// what follows it is padding.
func (h *DecmpfsDiskHeader) isPadding(blk forkRange, last bool) bool {
	return blk.size == 0 || last && h.CompressionType != CMP_RSRC_ZLIB
}

// resourceFork reads a resource fork through its extents.
type resourceFork struct {
	r       io.ReaderAt
	extents []FileExtent
	ends    []uint64 // ends[i] is the fork offset at which extents[i] ends
	size    uint64
}

// forkRange is a run of bytes in a resource fork.
type forkRange struct {
	offset uint64
	size   uint64
}

func newResourceFork(r io.ReaderAt, extents []FileExtent) (*resourceFork, error) {
	fork := &resourceFork{r: r, extents: extents, ends: make([]uint64, 0, len(extents))}
	for i, ext := range extents {
		hi, start := bits.Mul64(ext.Block, BLOCK_SIZE)
		if hi != 0 || start > math.MaxInt64 || ext.Length > math.MaxInt64-max(start, fork.size) {
			return nil, fmt.Errorf("resource fork extent %d (block %#x, %#x bytes) is out of range",
				i, ext.Block, ext.Length)
		}
		fork.size += ext.Length
		fork.ends = append(fork.ends, fork.size)
	}
	return fork, nil
}

// ReadAt implements io.ReaderAt with offsets relative to the start of the fork.
func (f *resourceFork) ReadAt(p []byte, off int64) (int, error) {
	pos, n := uint64(off), 0
	i := sort.Search(len(f.ends), func(i int) bool { return f.ends[i] > pos })
	for ; n < len(p) && i < len(f.ends); i++ {
		ext := f.extents[i]
		skip := pos - (f.ends[i] - ext.Length)
		want := int(min(uint64(len(p)-n), ext.Length-skip))
		read, err := f.r.ReadAt(p[n:n+want], int64(ext.Block*BLOCK_SIZE+skip))
		n += read
		pos += uint64(read)
		// A full read can still carry an error. Only EOF is harmless then.
		if read < want || err != nil && !errors.Is(err, io.EOF) {
			return n, err
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *resourceFork) checkRange(rng forkRange) error {
	if rng.offset > f.size || rng.size > f.size-rng.offset {
		return fmt.Errorf("%#x bytes at %#x are outside the %#x-byte resource fork",
			rng.size, rng.offset, f.size)
	}
	return nil
}

// copyTo writes a range of the fork to w. Nothing is allocated from the declared
// size: a buffer passed as w grows only as bytes arrive from the container.
func (f *resourceFork) copyTo(w io.Writer, rng forkRange) error {
	if err := f.checkRange(rng); err != nil {
		return err
	}
	size := int64(rng.size)
	if n, err := io.Copy(w, io.NewSectionReader(f, int64(rng.offset), size)); err != nil {
		return fmt.Errorf("failed to read %#x bytes at resource fork offset %#x: %w",
			size, rng.offset, err)
	} else if n != size {
		return fmt.Errorf("resource fork ends %#x bytes into the %#x bytes at %#x: %w",
			n, size, rng.offset, io.ErrUnexpectedEOF)
	}
	return nil
}

func (f *resourceFork) read(offset, size uint64) ([]byte, error) {
	var buf bytes.Buffer
	if err := f.copyTo(&buf, forkRange{offset: offset, size: size}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// readZlibBlocks reads the block table of a CMP_RSRC_ZLIB fork.
func (f *resourceFork) readZlibBlocks() ([]forkRange, error) {
	header, err := f.read(0, uint64(binary.Size(CmpfRsrcHead{})))
	if err != nil {
		return nil, fmt.Errorf("failed to read rsrc header: %w", err)
	}
	// The block data starts with its big-endian size. Block offsets count from
	// the little-endian block count that follows.
	base := uint64(binary.BigEndian.Uint32(header)) + 4
	count, err := f.read(base, 4)
	if err != nil {
		return nil, fmt.Errorf("failed to read rsrc block count: %w", err)
	}
	table, err := f.read(base+4, 8*uint64(binary.LittleEndian.Uint32(count)))
	if err != nil {
		return nil, fmt.Errorf("failed to read rsrc block table: %w", err)
	}
	blocks := make([]forkRange, 0, len(table)/8)
	previousEnd := base + 4 + uint64(len(table))
	for ; len(table) > 0; table = table[8:] {
		blk := forkRange{
			offset: base + uint64(binary.LittleEndian.Uint32(table)),
			size:   uint64(binary.LittleEndian.Uint32(table[4:])),
		}
		if err := f.checkRange(blk); err != nil {
			return nil, fmt.Errorf("block %d: %w", len(blocks), err)
		}
		if blk.size > 0 { // the offset of an empty entry has no meaning
			if blk.offset < previousEnd {
				return nil, fmt.Errorf("block %d at %#x overlaps the data before %#x",
					len(blocks), blk.offset, previousEnd)
			}
			previousEnd = blk.offset + blk.size
		}
		blocks = append(blocks, blk)
	}
	return blocks, nil
}

// readOffsets reads the offset table that starts every fork but a zlib one. The
// first block follows the table, so its offset is the table's size.
func (f *resourceFork) readOffsets() ([]uint32, error) {
	first, err := f.read(0, 4)
	if err != nil {
		return nil, fmt.Errorf("failed to read first offset: %w", err)
	}
	size := binary.LittleEndian.Uint32(first)
	if size == 0 || size%4 != 0 {
		return nil, fmt.Errorf("invalid offset table size %#x", size)
	}
	table, err := f.read(0, uint64(size))
	if err != nil {
		return nil, fmt.Errorf("failed to read offset table: %w", err)
	}
	offsets := make([]uint32, len(table)/4)
	previous := size
	for i := range offsets {
		offsets[i] = binary.LittleEndian.Uint32(table[4*i:])
		if offsets[i] < previous || uint64(offsets[i]) > f.size {
			return nil, fmt.Errorf("offset %d (%#x) is below %#x or outside the %#x-byte resource fork",
				i, offsets[i], previous, f.size)
		}
		previous = offsets[i]
	}
	return offsets, nil
}

// readLZBlocks returns the blocks of an LZVN, LZFSE or uncompressed fork. The last
// offset is normally the end of the data, but can start a block that runs to the
// fork's end.
func (f *resourceFork) readLZBlocks() ([]forkRange, error) {
	offsets, err := f.readOffsets()
	if err != nil {
		return nil, err
	}
	blocks := make([]forkRange, len(offsets))
	for i, offset := range offsets {
		end := f.size
		if i+1 < len(offsets) {
			end = uint64(offsets[i+1])
		}
		blocks[i] = forkRange{offset: uint64(offset), size: end - uint64(offset)}
	}
	return blocks, nil
}

// blockDecoder writes the decoded form of src to w and returns its size, which
// is at most limit.
type blockDecoder func(w io.Writer, src []byte, limit uint64) (uint64, error)

var errEmptyBlock = errors.New("no compressed data")

func newBlockDecoder(method compMethod) blockDecoder {
	switch method {
	case CMP_ATTR_ZLIB, CMP_RSRC_ZLIB:
		return decodeZlib
	case CMP_ATTR_LZVN, CMP_RSRC_LZVN:
		return newLZDecoder("\x06", func(src, dst []byte) int {
			return int(lzfse.DecodeLZVNBuffer(src, dst))
		})
	case CMP_ATTR_LZFSE, CMP_RSRC_LZFSE:
		scratch := make([]byte, lzfse.DecodeScratchSize())
		// xnu only accepts 0xFF. No LZFSE stream starts with 0x06 either.
		return newLZDecoder("\xFF\x06", func(src, dst []byte) int {
			return lzfse.DecodeBufferWithScratch(src, dst, scratch)
		})
	case CMP_ATTR_UNCOMPRESSED, CMP_RSRC_UNCOMPRESSED:
		return func(w io.Writer, src []byte, limit uint64) (uint64, error) {
			if len(src) == 0 {
				return 0, errEmptyBlock
			}
			return writeStored(w, src[1:], limit) // the first byte is a marker
		}
	default:
		return writeStored // xnu stores CMP_TYPE1 data without a marker
	}
}

func writeStored(w io.Writer, data []byte, limit uint64) (uint64, error) {
	if uint64(len(data)) > limit {
		return 0, fmt.Errorf("%d stored bytes exceed the %d bytes left for the block", len(data), limit)
	}
	n, err := w.Write(data)
	return uint64(n), err
}

func decodeZlib(w io.Writer, src []byte, limit uint64) (uint64, error) {
	if len(src) == 0 {
		return 0, errEmptyBlock
	}
	if src[0]&0x0F == 0x0F {
		return writeStored(w, src[1:], limit)
	}
	if src[0] != 0x78 {
		return 0, fmt.Errorf("unknown zlib block type %#x", src[0])
	}
	return inflate(w, src, limit)
}

// inflate decodes one zlib stream. Apple's compressor can leave out the Adler-32
// trailer, so the checksum is only checked when something follows the data.
func inflate(w io.Writer, stream []byte, limit uint64) (uint64, error) {
	const presetDict = 0x20
	if len(stream) < 2 || binary.BigEndian.Uint16(stream)%31 != 0 || stream[1]&presetDict != 0 {
		return 0, zlib.ErrHeader
	}
	body := bytes.NewReader(stream[2:]) // an io.ByteReader, so flate reads no further than it must
	fr := flate.NewReader(body)
	defer fr.Close()
	sum := adler32.New()
	n, err := io.Copy(io.MultiWriter(w, sum), io.LimitReader(fr, int64(min(limit, math.MaxInt64))))
	if err != nil {
		return uint64(n), fmt.Errorf("failed to inflate: %w", err)
	}
	// The end of the data shows that nothing exceeds limit.
	switch _, err := io.ReadFull(fr, make([]byte, 1)); err {
	case io.EOF:
		return uint64(n), checkTrailer(body, sum.Sum32())
	case nil:
		return uint64(n), fmt.Errorf("inflated data exceeds the %d bytes left in the file", limit)
	default:
		return uint64(n), fmt.Errorf("failed to inflate: %w", err)
	}
}

func checkTrailer(r *bytes.Reader, sum uint32) error {
	if r.Len() == 0 {
		return nil
	}
	var want uint32
	if err := binary.Read(r, binary.BigEndian, &want); err != nil {
		return fmt.Errorf("failed to read zlib checksum: %w", err)
	}
	if want != sum {
		return zlib.ErrChecksum
	}
	return nil
}

// newLZDecoder adapts a decoder that fills dst and returns the bytes written, or
// 0 on failure. A block that starts with one of the bytes in stored holds plain
// data. The output buffer grows with the decoded data, not from limit, and has room
// for one byte more than limit, which shows that a block decodes to too much.
func newLZDecoder(stored string, decode func(src, dst []byte) int) blockDecoder {
	var dst []byte
	return func(w io.Writer, src []byte, limit uint64) (uint64, error) {
		if len(src) == 0 {
			return 0, errEmptyBlock
		}
		if strings.IndexByte(stored, src[0]) >= 0 {
			return writeStored(w, src[1:], limit)
		}
		for size := max(len(dst), decmpfsChunkSize+1); ; size *= 2 {
			dst = slices.Grow(dst[:0], size)[:size]
			out := dst[:min(uint64(size), max(limit, limit+1))] // limit+1 can wrap to 0
			n := decode(src, out)
			if n == 0 && limit > 0 {
				return 0, errors.New("failed to decode compressed data")
			}
			if uint64(n) > limit {
				return 0, fmt.Errorf("decoded data exceeds the %d bytes left for the block", limit)
			}
			if n < size {
				return writeStored(w, out[:n], limit)
			}
		}
	}
}
