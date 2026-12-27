package dmg

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"github.com/apex/log"
	"github.com/blacktop/go-apfs/pkg/adc"
	"github.com/blacktop/go-apfs/pkg/disk/gpt"
	"github.com/blacktop/go-apfs/types"
	"github.com/blacktop/go-plist"
	lzfse "github.com/blacktop/lzfse-cgo"
	"github.com/ulikunitz/xz/lzma"
	"github.com/vbauerster/mpb/v7"
	"github.com/vbauerster/mpb/v7/decor"
	"github.com/xi2/xz"
)

// xzMagic is the 6-byte header for XZ streams (\xFD7zXZ\x00).
// DMG block maps label both raw LZMA1 and XZ/LZMA2 as type 0x80000008,
// so we sniff the magic to pick the right decompressor.
var xzMagic = []byte{0xFD, 0x37, 0x7A, 0x58, 0x5A, 0x00}

// newLZMAReader caps the decoder dictionary so a crafted header cannot force
// a multi-gigabyte allocation before any data is read. XZ streams go through
// xi2/xz because ulikunitz/xz treats DictCap as a limit only for raw LZMA1;
// for LZMA2 blocks it grows the capacity to whatever the block header declares.
func newLZMAReader(data []byte) (io.Reader, error) {
	if len(data) >= 6 && bytes.Equal(data[:6], xzMagic) {
		return xz.NewReader(bytes.NewReader(data), maxLZMADictionary)
	}
	return (lzma.ReaderConfig{DictCap: maxLZMADictionary}).NewReader(bytes.NewReader(data))
}

const (
	sectorSize    = 0x200
	zeroBlockSize = 32 << 10
	// Compressed chunks are decoded into memory in full, so this ceiling bounds
	// the allocation per chunk. Raising it requires streaming decode. Raw chunks
	// are copied from the image in pieces and are bounded by the image size only.
	maxDecodedChunkSize    = 64 << 20
	maxCompressedChunkSize = 64 << 20
	maxLZMADictionary      = xz.DefaultDictMax
	// maxGPTEntries bounds the GPT table that Load holds in memory, to 8 MiB.
	// It is 512 times the 128 entries of testdata/test.dmg, which hdiutil made
	// and which has the largest table measured.
	maxGPTEntries = 1 << 16
)

var ErrEncrypted = errors.New("DMG is encrypted")

// Config is the DMG config
type Config struct {
	Password     string
	Key          string
	DisableCache bool
}

// DMG apple disk image object
type DMG struct {
	Footer     UDIFResourceFile
	Plist      resourceFork
	Nsiz       nsiz
	Partitions []Partition

	firstAPFSPartition int

	config Config

	decrypted string

	sr     *io.SectionReader
	closer io.Closer
}

type block struct {
	Attributes string
	Data       []byte
	ID         string
	Name       string
	CFName     string `plist:"CFName,omitempty"`
}

type resourceFork struct {
	ResourceFork map[string][]block `plist:"resource-fork,omitempty"`
}

type volAndUUID struct {
	Name string `plist:"name,omitempty"`
	UUID string `plist:"uuid,omitempty"`
}

type nsiz struct {
	Sha1Digest          []byte       `plist:"SHA-1-digest,omitempty"`
	Sha256Digest        []byte       `plist:"SHA-256-digest,omitempty"`
	VolumeNamesAndUUIDs []volAndUUID `plist:"Volume names and UUIDs,omitempty"`
	BlockChecksum2      int          `plist:"block-checksum-2,omitempty"`
	PartNum             int          `plist:"part-num,omitempty"`
	Version             int          `plist:"version,omitempty"`
}

type udifSignature [4]byte

func (s udifSignature) String() string {
	return string(s[:])
}

type udifChecksumType uint32

const (
	NONE_TYPE  udifChecksumType = 0
	CRC32_TYPE udifChecksumType = 2
)

// UDIFChecksum object
type UDIFChecksum struct {
	Type udifChecksumType
	Size uint32
	Data [32]uint32
}

const (
	udifRFSignature = "koly"
	udifRFVersion   = 4
	udifSectorSize  = 512
)

type udifResourceFileFlag uint32

const (
	Flattened       udifResourceFileFlag = 0x00000001
	InternetEnabled udifResourceFileFlag = 0x00000004
)

// UDIFResourceFile - Universal Disk Image Format (UDIF) DMG Footer
type UDIFResourceFile struct {
	Signature             udifSignature // magic 'koly'
	Version               uint32        // 4 (as of 2013)
	HeaderSize            uint32        // sizeof(this) =  512 (as of 2013)
	Flags                 udifResourceFileFlag
	RunningDataForkOffset uint64
	DataForkOffset        uint64 // usually 0, beginning of file
	DataForkLength        uint64
	RsrcForkOffset        uint64 // resource fork offset and length
	RsrcForkLength        uint64
	SegmentNumber         uint32 // Usually 1, can be 0
	SegmentCount          uint32 // Usually 1, can be 0
	SegmentID             types.UUID

	DataChecksum UDIFChecksum

	PlistOffset uint64 // Offset and length of the blkx plist.
	PlistLength uint64

	Reserved1 [64]byte

	CodeSignatureOffset uint64
	CodeSignatureLength uint64

	Reserved2 [40]byte

	MasterChecksum UDIFChecksum

	ImageVariant uint32 // Unknown, commonly 1
	SectorCount  uint64

	Reserved3 uint32
	Reserved4 uint32
	Reserved5 uint32
}

const (
	udifBDSignature = "mish"
	udifBDVersion   = 1
)

// UDIFBlockData object (a partition)
type udifBlockData struct {
	Signature        udifSignature // magic 'mish'
	Version          uint32
	StartSector      uint64 // Logical block offset and length, in sectors.
	SectorCount      uint64
	DataOffset       uint64
	BuffersNeeded    uint32 // decompression buffer size, in sectors
	BlockDescriptors uint32
	Reserved         [6]uint32
	Checksum         UDIFChecksum
	ChunkCount       uint32
}

// Partition object
type Partition struct {
	udifBlockData

	Name   string
	Chunks []udifBlockChunk

	// CacheBytes is the most bytes of decoded chunks that ReadAt keeps. Zero
	// selects DefaultCacheBytes. A chunk larger than this is not kept, so each
	// read of it decodes it again.
	//
	// It is read once: by DMG.Load for the partition that DMG.ReadAt reads, and
	// by the first ReadAt for any other. To set it for DMG.ReadAt, set it on
	// &d.Partitions[i], since DMG.Partition returns a copy, between NewDMG and
	// DMG.Load. Open calls Load itself.
	CacheBytes int64

	sr    *io.SectionReader
	cache *chunkCache
}

type udifBlockChunkType uint32

const (
	ZERO_FILL       udifBlockChunkType = 0x00000000
	UNCOMPRESSED    udifBlockChunkType = 0x00000001
	IGNORED         udifBlockChunkType = 0x00000002 // Sparse (used for Apple_Free)
	COMPRESS_ADC    udifBlockChunkType = 0x80000004
	COMPRESS_ZLIB   udifBlockChunkType = 0x80000005
	COMPRESSS_BZ2   udifBlockChunkType = 0x80000006
	COMPRESSS_LZFSE udifBlockChunkType = 0x80000007
	COMPRESSS_LZMA  udifBlockChunkType = 0x80000008
	COMMENT         udifBlockChunkType = 0x7ffffffe
	LAST_BLOCK      udifBlockChunkType = 0xffffffff
)

func (t udifBlockChunkType) String() string {
	switch t {
	case ZERO_FILL:
		return "ZERO_FILL"
	case UNCOMPRESSED:
		return "UNCOMPRESSED"
	case IGNORED:
		return "IGNORED"
	case COMPRESS_ADC:
		return "COMPRESS_ADC"
	case COMPRESS_ZLIB:
		return "COMPRESS_ZLIB"
	case COMPRESSS_BZ2:
		return "COMPRESSS_BZ2"
	case COMPRESSS_LZFSE:
		return "COMPRESSS_LZFSE"
	case COMPRESSS_LZMA:
		return "COMPRESSS_LZMA"
	case COMMENT:
		return "COMMENT"
	case LAST_BLOCK:
		return "LAST_BLOCK"
	default:
		return fmt.Sprintf("UNKNOWN (%#x)", uint32(t))
	}
}

type udifBlockChunk struct {
	Type             udifBlockChunkType
	Comment          uint32
	DiskOffset       uint64 // Logical chunk offset and length, in sectors. (sector number)
	DiskLength       uint64 // (sector count)
	CompressedOffset uint64 // Compressed offset and length, in bytes.
	CompressedLength uint64
}

func (b *Partition) WriteWithProgress(w *bufio.Writer) error {
	log.Infof("Decompressing DMG block %s", b.Name)

	// initialize progress bar
	p := mpb.New(mpb.WithWidth(80))
	// adding a single bar, which will inherit container's width
	bar := p.Add(int64(len(b.Chunks)),
		// progress bar filler with customized style
		mpb.NewBarFiller(mpb.BarStyle().Lbound("[").Filler("=").Tip(">").Padding("-").Rbound("|")),
		mpb.PrependDecorators(
			decor.Name("     ", decor.WC{W: len("     ") + 1, C: decor.DidentRight}),
			// replace ETA decorator with "done" message, OnComplete event
			decor.OnComplete(
				decor.AverageETA(decor.ET_STYLE_GO, decor.WC{W: 4}), "✅ ",
			),
		),
		mpb.AppendDecorators(decor.Percentage()),
	)

	return b.Write(w, bar)
}

// Write decompresses the chunks for a given block and writes them to supplied bufio.Writer
func (b *Partition) Write(w *bufio.Writer, bar ...*mpb.Bar) error {
	for idx, chunk := range b.Chunks {
		if err := b.validateChunkRange(chunk); err != nil {
			return fmt.Errorf("chunk %d: %w", idx, err)
		}
		if chunk.Type == ZERO_FILL || chunk.Type == IGNORED {
			if err := writeZeros(w, chunk.DiskLength); err != nil {
				return err
			}
		} else if chunk.Type == UNCOMPRESSED {
			if _, err := io.CopyN(w, io.NewSectionReader(b.sr, int64(chunk.CompressedOffset), int64(chunk.CompressedLength)), int64(chunk.CompressedLength)); err != nil {
				if err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				return fmt.Errorf("chunk %d: %w", idx, err)
			}
		} else {
			data, err := b.decompressChunk(chunk)
			if err != nil {
				return fmt.Errorf("chunk %d: %w", idx, err)
			}
			if _, err := w.Write(data); err != nil {
				return err
			}
		}
		if len(bar) > 0 {
			bar[0].Increment()
		}
	}
	if len(bar) > 0 {
		bar[0].Wait()
	}
	return w.Flush()
}

var _ io.ReaderAt = (*Partition)(nil)

// findChunkIndex uses binary search to find the chunk containing the given offset
func (b *Partition) findChunkIndex(off int64) int {
	beg := 0
	end := len(b.Chunks) - 1

	for beg <= end {
		mid := (beg + end) / 2
		chk := b.Chunks[mid]
		if off >= int64(chk.DiskOffset) && uint64(off)-chk.DiskOffset < chk.DiskLength {
			return mid
		} else if off < int64(chk.DiskOffset) {
			end = mid - 1
		} else {
			beg = mid + 1
		}
	}
	return -1
}

func (b *Partition) ReadAt(p []byte, off int64) (int, error) {
	if b.cache == nil {
		b.cache = newChunkCache(b.CacheBytes)
	}
	return b.readAt(p, off, b.cache)
}

// readAt shares validation and EOF behavior with DMG.ReadAt. A nil cache disables caching.
func (b *Partition) readAt(p []byte, off int64, cache *chunkCache) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative read offset: %d", off)
	}
	if len(p) == 0 {
		return 0, nil
	}
	start, size, err := b.logicalRange()
	if err != nil {
		return 0, err
	}
	if uint64(off) >= size {
		return 0, io.EOF
	}
	want := p[:min(uint64(len(p)), size-uint64(off))]
	n, err := b.readRange(want, start+uint64(off), cache)
	if err != nil {
		return n, err
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// readRange fills p from consecutive chunks, starting at the absolute offset.
func (b *Partition) readRange(p []byte, absolute uint64, cache *chunkCache) (int, error) {
	index := b.findChunkIndex(int64(absolute))
	if index < 0 {
		return 0, fmt.Errorf("no chunk at offset %d: %w", absolute, io.ErrUnexpectedEOF)
	}
	n := 0
	for ; n < len(p) && index < len(b.Chunks); index++ {
		count, err := b.readChunk(p[n:], absolute+uint64(n), index, cache)
		n += count
		if err != nil {
			return n, err
		}
	}
	if n < len(p) {
		return n, io.ErrUnexpectedEOF
	}
	return n, nil
}

// readChunk reads from the absolute offset up to the end of one chunk. A
// marker chunk holds no data.
func (b *Partition) readChunk(
	p []byte, absolute uint64, index int, cache *chunkCache,
) (int, error) {
	chunk := b.Chunks[index]
	if chunk.Type == COMMENT || chunk.Type == LAST_BLOCK {
		return 0, nil
	}
	if err := b.validateChunkRange(chunk); err != nil {
		return 0, err
	}
	if absolute < chunk.DiskOffset || absolute-chunk.DiskOffset >= chunk.DiskLength {
		return 0, fmt.Errorf("chunk gap at offset %d: %w", absolute, io.ErrUnexpectedEOF)
	}
	within := absolute - chunk.DiskOffset
	p = p[:min(uint64(len(p)), chunk.DiskLength-within)]
	if chunk.Type == ZERO_FILL || chunk.Type == IGNORED {
		clear(p)
		return len(p), nil
	}
	return b.readChunkData(p, within, index, cache)
}

// readChunkData fills p from the offset within into a chunk that has data.
func (b *Partition) readChunkData(
	p []byte, within uint64, index int, cache *chunkCache,
) (int, error) {
	chunk := b.Chunks[index]
	if chunk.Type == UNCOMPRESSED &&
		(chunk.DiskLength > maxDecodedChunkSize || !cache.fits(chunk.DiskLength)) {
		// Too large to copy into the cache: read the requested range from the image.
		n, err := b.readRaw(p, int64(chunk.CompressedOffset+within))
		if err != nil {
			return n, fmt.Errorf("chunk %d: %w", index, err)
		}
		return n, nil
	}
	data, found := cache.get(index)
	if !found {
		var err error
		if data, err = b.decompressChunk(chunk); err != nil {
			return 0, fmt.Errorf("chunk %d: %w", index, err)
		}
		cache.add(index, data)
	}
	return copy(p, data[within:]), nil
}

// readRaw fills p from the image offset off. A full read may end in io.EOF. If
// it ends in any other error, none of its bytes count as read.
func (b *Partition) readRaw(p []byte, off int64) (int, error) {
	n, err := b.sr.ReadAt(p, off)
	if n < len(p) {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return n, err
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	return n, nil
}

var _ io.Reader = (*Partition)(nil)

func (b *Partition) Read(p []byte) (n int, err error) {

	return n, err
}

func checkDecodedLength(got, expected uint64) error {
	if got > expected {
		return fmt.Errorf("chunk output exceeds declared length %d", expected)
	}
	if got < expected {
		return fmt.Errorf("chunk output length %d, expected %d: %w", got, expected, io.ErrUnexpectedEOF)
	}
	return nil
}

func (chunk udifBlockChunk) decodeBlock(in []byte) ([]byte, error) {
	if len(in) == 0 && chunk.DiskLength > 0 {
		return nil, fmt.Errorf("chunk output length 0, expected %d: %w", chunk.DiskLength, io.ErrUnexpectedEOF)
	}
	decoded := make([]byte, int(chunk.DiskLength)+1)
	var n int
	var err error
	if chunk.Type == COMPRESS_ADC {
		n, err = adc.DecompressADCInto(in, decoded)
	} else {
		n = lzfse.DecodeBufferInto(in, decoded)
	}
	if err != nil {
		return nil, err
	}
	return decoded[:n], nil
}

func (chunk udifBlockChunk) newStreamReader(in []byte) (io.Reader, io.Closer, error) {
	switch chunk.Type {
	case COMPRESS_ZLIB:
		zr, err := zlib.NewReader(bytes.NewReader(in))
		if err != nil {
			return nil, nil, err
		}
		return zr, zr, nil
	case COMPRESSS_BZ2:
		return bzip2.NewReader(bytes.NewReader(in)), nil, nil
	case COMPRESSS_LZMA:
		r, err := newLZMAReader(in)
		if err != nil {
			return nil, nil, err
		}
		return r, nil, nil
	default:
		return nil, nil, fmt.Errorf("chunk has unsupported compression type: %#x", chunk.Type)
	}
}

func readExactChunk(r io.Reader, expected uint64) ([]byte, error) {
	out := make([]byte, expected)
	if expected > 0 {
		n, err := io.ReadFull(r, out)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, fmt.Errorf("chunk output length %d, expected %d: %w", n, expected, io.ErrUnexpectedEOF)
			}
			return nil, err
		}
	}
	// Probe for one byte beyond expected to detect overflow and surface
	// trailing stream errors (e.g. zlib/xz end-of-stream checksum checks).
	var extra [1]byte
	if n, err := io.ReadFull(r, extra[:]); n > 0 {
		return nil, fmt.Errorf("chunk output exceeds declared length %d", expected)
	} else if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return out, nil
}

// DecompressChunk writes at most the declared output length plus one detection byte.
func (chunk *udifBlockChunk) DecompressChunk(r *io.SectionReader, in []byte, out *bytes.Buffer) (int, error) {
	if chunk.Type == COMMENT || chunk.Type == LAST_BLOCK {
		return 0, nil
	}
	if err := chunk.validateInput(r); err != nil {
		return 0, err
	}
	if chunk.DiskLength > maxDecodedChunkSize {
		return 0, fmt.Errorf("chunk output length %d out of range", chunk.DiskLength)
	}
	if chunk.Type == ZERO_FILL || chunk.Type == IGNORED {
		out.Grow(int(chunk.DiskLength))
		return 0, writeZeros(out, chunk.DiskLength)
	}
	if chunk.Type == UNCOMPRESSED && chunk.CompressedLength != chunk.DiskLength {
		return 0, fmt.Errorf("raw chunk length %d does not match %d", chunk.CompressedLength, chunk.DiskLength)
	}
	if uint64(cap(in)) < chunk.CompressedLength {
		return 0, fmt.Errorf("compressed input buffer is too small")
	}
	in = in[:chunk.CompressedLength]
	if n, err := r.ReadAt(in, int64(chunk.CompressedOffset)); err != nil && !(errors.Is(err, io.EOF) && n == len(in)) {
		return 0, err
	}
	switch chunk.Type {
	case UNCOMPRESSED:
		_, _ = out.Write(in)
		return int(chunk.CompressedLength), nil
	case COMPRESS_ADC, COMPRESSS_LZFSE:
		decoded, err := chunk.decodeBlock(in)
		if err != nil {
			return 0, err
		}
		_, _ = out.Write(decoded)
		if err := checkDecodedLength(uint64(len(decoded)), chunk.DiskLength); err != nil {
			return 0, err
		}
		return int(chunk.CompressedLength), nil
	default:
		reader, closer, err := chunk.newStreamReader(in)
		if err != nil {
			return 0, err
		}
		if closer != nil {
			defer closer.Close()
		}
		// Room for the +1 overflow detection byte and ReadFrom's MinRead probe,
		// so ReadFrom never doubles the buffer (even on an overflowing chunk).
		out.Grow(int(chunk.DiskLength) + 1 + bytes.MinRead)
		n, err := io.Copy(out, io.LimitReader(reader, int64(chunk.DiskLength)+1))
		if err != nil {
			return 0, err
		}
		if err := checkDecodedLength(uint64(n), chunk.DiskLength); err != nil {
			return 0, err
		}
		return int(chunk.CompressedLength), nil
	}
}

func writeZeros(w io.Writer, length uint64) error {
	var zeros [zeroBlockSize]byte
	for length > 0 {
		count := min(length, uint64(len(zeros)))
		n, err := w.Write(zeros[:count])
		if err != nil {
			return err
		}
		if uint64(n) != count {
			return io.ErrShortWrite
		}
		length -= count
	}
	return nil
}

func (chunk udifBlockChunk) validateInput(r *io.SectionReader) error {
	if chunk.Type == COMMENT || chunk.Type == LAST_BLOCK || chunk.Type == ZERO_FILL || chunk.Type == IGNORED {
		return nil
	}
	if r == nil || r.Size() < 0 || chunk.CompressedOffset > uint64(r.Size()) || chunk.CompressedLength > uint64(r.Size())-chunk.CompressedOffset ||
		(chunk.Type != UNCOMPRESSED && chunk.CompressedLength > maxCompressedChunkSize) {
		return fmt.Errorf("chunk compressed range %d+%d out of bounds", chunk.CompressedOffset, chunk.CompressedLength)
	}
	return nil
}

func (b *Partition) logicalRange() (start, size uint64, err error) {
	if b.StartSector > math.MaxInt64/sectorSize || b.SectorCount > math.MaxInt64/sectorSize-b.StartSector {
		return 0, 0, fmt.Errorf("partition sector range %d+%d out of bounds", b.StartSector, b.SectorCount)
	}
	return b.StartSector * sectorSize, b.SectorCount * sectorSize, nil
}

func (b *Partition) validateChunkRange(chunk udifBlockChunk) error {
	if chunk.Type == COMMENT || chunk.Type == LAST_BLOCK {
		return nil
	}
	start, size, err := b.logicalRange()
	if err != nil {
		return err
	}
	if chunk.DiskOffset < start || chunk.DiskOffset-start > size || chunk.DiskLength > size-(chunk.DiskOffset-start) {
		return fmt.Errorf("chunk logical range %d+%d outside partition", chunk.DiskOffset, chunk.DiskLength)
	}
	if chunk.Type == UNCOMPRESSED && chunk.CompressedLength != chunk.DiskLength {
		return fmt.Errorf("raw chunk length %d does not match %d", chunk.CompressedLength, chunk.DiskLength)
	}
	if chunk.Type != ZERO_FILL && chunk.Type != IGNORED && chunk.Type != UNCOMPRESSED && chunk.DiskLength > maxDecodedChunkSize {
		return fmt.Errorf("chunk output length %d out of range", chunk.DiskLength)
	}
	return chunk.validateInput(b.sr)
}

func (b *Partition) decompressChunk(chunk udifBlockChunk) ([]byte, error) {
	if err := b.validateChunkRange(chunk); err != nil {
		return nil, err
	}
	if chunk.Type == COMMENT || chunk.Type == LAST_BLOCK {
		return nil, nil
	}
	// The whole chunk is buffered here, so raw chunks keep the ceiling too.
	// Write and readAt stream raw chunks above it without calling this.
	if chunk.DiskLength > maxDecodedChunkSize {
		return nil, fmt.Errorf("chunk output length %d out of range", chunk.DiskLength)
	}
	if chunk.Type == ZERO_FILL || chunk.Type == IGNORED {
		return make([]byte, chunk.DiskLength), nil
	}
	in := make([]byte, chunk.CompressedLength)
	if n, err := b.sr.ReadAt(in, int64(chunk.CompressedOffset)); err != nil && !(errors.Is(err, io.EOF) && n == len(in)) {
		return nil, err
	}
	switch chunk.Type {
	case UNCOMPRESSED:
		return in, nil
	case COMPRESS_ADC, COMPRESSS_LZFSE:
		decoded, err := chunk.decodeBlock(in)
		if err != nil {
			return nil, err
		}
		if err := checkDecodedLength(uint64(len(decoded)), chunk.DiskLength); err != nil {
			return nil, err
		}
		return decoded[:chunk.DiskLength:chunk.DiskLength], nil
	default:
		reader, closer, err := chunk.newStreamReader(in)
		if err != nil {
			return nil, err
		}
		if closer != nil {
			defer closer.Close()
		}
		return readExactChunk(reader, chunk.DiskLength)
	}
}

// Open opens the named file using os.Open and prepares it for use as a dmg.
func Open(name string, c *Config) (*DMG, error) {
	if c == nil {
		c = &Config{}
	}
	var decrypted string
	defer func() {
		if decrypted != "" {
			_ = os.Remove(decrypted)
		}
	}()
	if len(c.Password) > 0 || len(c.Key) > 0 {
		if len(c.Password) > 0 {
			var err error
			decrypted, err = DecryptDMGWithPassword(name, c.Password)
			if err != nil {
				return nil, err
			}
		} else if len(c.Key) > 0 {
			var err error
			decrypted, err = DecryptDMGWithKey(name, c.Key)
			if err != nil {
				return nil, err
			}
		}
	}
	var f *os.File
	if len(decrypted) > 0 {
		var err error
		f, err = os.Open(decrypted)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		f, err = os.Open(name)
		if err != nil {
			return nil, err
		}
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	ff, err := NewDMG(io.NewSectionReader(f, 0, fi.Size()))
	if err != nil {
		f.Close()
		return nil, err
	}
	ff.config = *c
	if err := ff.Load(); err != nil {
		f.Close()
		return nil, err
	}
	ff.closer = f
	ff.decrypted = decrypted
	decrypted = "" // Close now owns the temporary file.
	return ff, nil
}

// Close closes the DMG.
// If the DMG was created using NewFile directly instead of Open,
// Close has no effect.
func (d *DMG) Close() error {
	var err error
	if d.closer != nil {
		err = d.closer.Close()
		d.closer = nil
	}
	if d.decrypted != "" {
		// remove temp decrypted file
		err = os.Remove(d.decrypted)
		d.decrypted = ""
	}
	return err
}

func (d *DMG) DecryptedTemp() string {
	return d.decrypted
}

// NewDMG creates a new DMG for accessing a dmg in an underlying reader.
// The dmg is expected to start at position 0 in the ReaderAt.
func NewDMG(sr *io.SectionReader) (*DMG, error) {

	d := new(DMG)
	d.sr = sr

	var encHeader EncryptionHeader
	if err := binary.Read(d.sr, binary.BigEndian, &encHeader); err != nil {
		return nil, fmt.Errorf("failed to read DMG encrypted header: %v", err)
	}

	if string(encHeader.Magic[:]) == EncryptedMagic {
		return nil, ErrEncrypted
	}

	if _, err := d.sr.Seek(int64(-binary.Size(UDIFResourceFile{})), io.SeekEnd); err != nil {
		return nil, fmt.Errorf("failed to seek to DMG footer: %v", err)
	}

	if err := binary.Read(d.sr, binary.BigEndian, &d.Footer); err != nil {
		return nil, fmt.Errorf("failed to read DMG footer: %v", err)
	}

	if d.Footer.Signature.String() != udifRFSignature {
		return nil, fmt.Errorf("found unexpected UDIFResourceFile signure: %s, expected: %s", d.Footer.Signature.String(), udifRFSignature)
	}

	if d.Footer.SectorCount > math.MaxInt64/sectorSize {
		return nil, fmt.Errorf("image sector count %d out of range", d.Footer.SectorCount)
	}
	if d.Footer.DataForkOffset > uint64(sr.Size()) || d.Footer.DataForkLength > uint64(sr.Size())-d.Footer.DataForkOffset {
		return nil, fmt.Errorf("data fork range out of bounds")
	}

	// TODO: parse Code Signnature

	// parse 'plist' data if it exists
	if d.Footer.PlistOffset > 0 && d.Footer.PlistLength > 0 {
		if d.Footer.PlistOffset > uint64(sr.Size()) || d.Footer.PlistLength > uint64(sr.Size())-d.Footer.PlistOffset {
			return nil, fmt.Errorf("plist range out of bounds")
		}
		pr := io.NewSectionReader(sr, int64(d.Footer.PlistOffset), int64(d.Footer.PlistLength))
		if err := plist.NewDecoder(pr).Decode(&d.Plist); err != nil {
			return nil, fmt.Errorf("failed to parse DMG plist data: %w", err)
		}
	} else if d.Footer.RsrcForkOffset > 0 && d.Footer.RsrcForkLength > 0 {
		return nil, fmt.Errorf("DMG resource fork parsing is not supported")
	}

	if nsiz, ok := d.Plist.ResourceFork["nsiz"]; ok {
		if err := plist.NewDecoder(bytes.NewReader(nsiz[0].Data)).Decode(&d.Nsiz); err != nil {
			return nil, fmt.Errorf("failed to parse nsiz plist data: %v\n%s", err, string(nsiz[0].Data[:]))
		}
	}

	d.sr.Seek(0, io.SeekStart)

	if blkx, ok := d.Plist.ResourceFork["blkx"]; ok {
		for _, block := range blkx {
			log.Debugf("'blkx' data for block: '%s'", block.Name)
			r := bytes.NewReader(block.Data)

			bdata := Partition{
				Name: block.Name,
			}

			if err := binary.Read(r, binary.BigEndian, &bdata.udifBlockData); err != nil {
				return nil, fmt.Errorf("failed to read UDIFBlockData in block %s: %v", block.Name, err)
			}

			if bdata.udifBlockData.Signature.String() != udifBDSignature {
				return nil, fmt.Errorf("found unexpected UDIFBlockData signure: %s, expected: %s", bdata.udifBlockData.Signature.String(), udifBDSignature)
			}

			if err := d.validatePartition(&bdata); err != nil {
				return nil, fmt.Errorf("block %s: %w", block.Name, err)
			}
			if uint64(bdata.ChunkCount) > uint64(r.Len()/binary.Size(udifBlockChunk{})) {
				return nil, fmt.Errorf("truncated chunk table in block %s: %w", block.Name, io.ErrUnexpectedEOF)
			}
			if bdata.DataOffset > d.Footer.DataForkLength {
				return nil, fmt.Errorf("block %s data offset out of bounds", block.Name)
			}
			bdata.sr = d.sr
			var previousEnd uint64
			for range bdata.ChunkCount {
				var chunk udifBlockChunk
				if err := binary.Read(r, binary.BigEndian, &chunk); err != nil {
					return nil, fmt.Errorf("failed to read chunk in block %s: %w", block.Name, err)
				}
				if chunk.Type == COMMENT || chunk.Type == LAST_BLOCK {
					// Markers carry no logical data, regardless of their other fields.
					continue
				}
				if chunk.DiskOffset > bdata.SectorCount || chunk.DiskLength > bdata.SectorCount-chunk.DiskOffset {
					return nil, fmt.Errorf("chunk sector range outside block %s", block.Name)
				}
				chunk.DiskOffset = (bdata.StartSector + chunk.DiskOffset) * sectorSize
				chunk.DiskLength *= sectorSize
				if chunk.DiskOffset < previousEnd {
					return nil, fmt.Errorf("unordered chunks in block %s", block.Name)
				}
				previousEnd = chunk.DiskOffset + chunk.DiskLength
				if chunk.Type != ZERO_FILL && chunk.Type != IGNORED {
					forkRemaining := d.Footer.DataForkLength - bdata.DataOffset
					if chunk.CompressedOffset > forkRemaining || chunk.CompressedLength > forkRemaining-chunk.CompressedOffset {
						return nil, fmt.Errorf("chunk compressed range outside data fork in block %s", block.Name)
					}
					// Normalize compressed offsets once so all callers use the same reader.
					chunk.CompressedOffset += d.Footer.DataForkOffset + bdata.DataOffset
				}
				if err := bdata.validateChunkRange(chunk); err != nil {
					return nil, fmt.Errorf("block %s: %w", block.Name, err)
				}
				bdata.Chunks = append(bdata.Chunks, chunk)
			}

			d.Partitions = append(d.Partitions, bdata)
		}
	}

	if plstBlocks, ok := d.Plist.ResourceFork["plst"]; ok {
		// TODO: parse plst data (find sample data)
		for _, plst := range plstBlocks {
			log.Debugf("'plst' data for block: '%s'", plst.Name)
		}
	}

	if checksumBlocks, ok := d.Plist.ResourceFork["cSum"]; ok {
		// TODO: parse checksum data (find sample data)
		for _, checksum := range checksumBlocks {
			log.Debugf("'cSum' data for block: '%s'", checksum.Name)
		}
	}

	if sizeBlocks, ok := d.Plist.ResourceFork["size"]; ok {
		// TODO: parse size data (find sample data)
		for _, size := range sizeBlocks {
			log.Debugf("'size' data for block: '%s'", size.Name)
		}
	}

	return d, nil
}

// GetSize returns the size of the DMG data
func (d *DMG) GetSize() uint64 {
	return d.Footer.SectorCount * sectorSize
}

// Partition returns a partition by name
func (d *DMG) Partition(name string) (*Partition, error) {
	for _, block := range d.Partitions {
		if strings.Contains(block.Name, name) {
			return &block, nil
		}
	}
	return nil, fmt.Errorf("block %s not found", name)
}

// Load parses and verifies the GPT
func (d *DMG) Load() error {
	block, err := d.Partition("Primary GPT Header")
	if err != nil {
		log.Debugf("failed to load and verify GPT: %v", err)
		return nil
	}
	var header gpt.Header
	data, err := d.decodePartition(block, binary.Size(header))
	if err != nil {
		return err
	}
	if err := binary.Read(bytes.NewReader(data), binary.LittleEndian, &header); err != nil {
		return fmt.Errorf("failed to read %T: %w", header, err)
	}
	if err := header.Verify(); err != nil {
		return fmt.Errorf("failed to verify GPT header: %w", err)
	}
	partitions, err := d.gptPartitions(header.EntriesCount)
	if err != nil {
		return err
	}
	return d.selectPartition(partitions)
}

// decodePartition returns the contents of a partition up to the end of the
// chunk that completes the first size bytes. It leaves the rest, since a few
// chunk records can describe more zeros than memory holds.
func (d *DMG) decodePartition(block *Partition, size int) ([]byte, error) {
	if err := d.validatePartition(block); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	for i, chunk := range block.Chunks {
		if out.Len() >= size {
			break
		}
		data, err := block.decompressChunk(chunk)
		if err != nil {
			return nil, fmt.Errorf("failed to decompress chunk %d in block %s: %w",
				i, block.Name, err)
		}
		out.Write(data)
	}
	return out.Bytes(), nil
}

// gptPartitions reads count entries of the primary GPT table.
func (d *DMG) gptPartitions(count uint32) ([]gpt.Partition, error) {
	if count > maxGPTEntries {
		return nil, fmt.Errorf("GPT has %d entries, more than the limit of %d",
			count, maxGPTEntries)
	}
	block, err := d.Partition("Primary GPT Table")
	if err != nil {
		return nil, fmt.Errorf("failed to load and verify GPT: %w", err)
	}
	size := int(count) * binary.Size(gpt.Partition{})
	data, err := d.decodePartition(block, size)
	if err != nil {
		return nil, err
	}
	if len(data) < size {
		return nil, fmt.Errorf("GPT entries exceed table length: %w", io.ErrUnexpectedEOF)
	}
	partitions := make([]gpt.Partition, count)
	if err := binary.Read(bytes.NewReader(data), binary.LittleEndian, &partitions); err != nil {
		return nil, fmt.Errorf("failed to load and verify GPT: %w", err)
	}
	return partitions, nil
}

// selectPartition makes ReadAt read the last APFS or HFS+ partition of the GPT
// that has a block map.
func (d *DMG) selectPartition(partitions []gpt.Partition) error {
	found := false
	for _, part := range partitions {
		switch part.Type.String() {
		case gpt.None:
		case gpt.HFSPlus, gpt.Apple_APFS:
			matched, err := d.matchPartition(part)
			if err != nil {
				return err
			}
			found = found || matched
		default:
			log.Debugf("skipping partition: %s", part.Name())
		}
	}
	if !found {
		return fmt.Errorf("failed to find Apple_APFS partition in DMG")
	}
	return nil
}

// matchPartition selects the block map that starts where a GPT partition does,
// and reports whether there is one.
func (d *DMG) matchPartition(part gpt.Partition) (bool, error) {
	if part.StartingLBA > part.EndingLBA || part.EndingLBA >= d.Footer.SectorCount {
		return false, fmt.Errorf("GPT partition range out of bounds")
	}
	found := false
	for i := range d.Partitions {
		block := &d.Partitions[i]
		if block.StartSector != part.StartingLBA {
			continue
		}
		if err := d.validatePartition(block); err != nil {
			return false, err
		}
		if block.SectorCount != part.EndingLBA-part.StartingLBA+1 {
			return false, fmt.Errorf("GPT partition size does not match block map")
		}
		found = true
		d.firstAPFSPartition = i
		block.cache = newChunkCache(block.CacheBytes)
	}
	return found, nil
}

// ReadAt reads relative to the selected APFS partition.
func (d *DMG) ReadAt(buf []byte, off int64) (int, error) {
	if d.firstAPFSPartition < 0 || d.firstAPFSPartition >= len(d.Partitions) {
		return 0, fmt.Errorf("no APFS partition loaded")
	}
	b := &d.Partitions[d.firstAPFSPartition]
	if err := d.validatePartition(b); err != nil {
		return 0, err
	}
	cache := b.cache
	if d.config.DisableCache {
		cache = nil
	}
	return b.readAt(buf, off, cache)
}

func (d *DMG) validatePartition(b *Partition) error {
	if _, _, err := b.logicalRange(); err != nil {
		return err
	}
	if d.Footer.SectorCount > math.MaxInt64/sectorSize || b.StartSector > d.Footer.SectorCount || b.SectorCount > d.Footer.SectorCount-b.StartSector {
		return fmt.Errorf("partition sector range %d+%d outside image", b.StartSector, b.SectorCount)
	}
	return nil
}

// ReadFile extracts a file from the DMG.
func (d *DMG) ReadFile(w *bufio.Writer, off, length int64) error {
	if off < 0 || length < 0 || off > math.MaxInt64-length {
		return fmt.Errorf("invalid file range %d+%d", off, length)
	}
	if _, err := io.CopyN(w, io.NewSectionReader(d, off, length), length); err != nil {
		return err
	}
	return w.Flush()
}
