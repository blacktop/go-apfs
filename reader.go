package apfs

import (
	"bytes"
	"cmp"
	"compress/zlib"
	"crypto/sha256"
	"crypto/sha3"
	"crypto/sha512"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/blacktop/go-apfs/types"
	"github.com/blacktop/lzfse-cgo"
	lru "github.com/hashicorp/golang-lru/v2"
)

const (
	readerBlockSize      = types.NX_DEFAULT_BLOCK_SIZE // only 4 KiB-block containers are supported
	readerBlockCache     = 4096                        // blocks cached per Reader
	readerMaxCheckpoints = 4096                        // checkpoint descriptor blocks scanned at open
	readerMaxNodes       = 4096                        // nodes visited per record lookup
	readerMaxNodeRecords = 1024                        // records in one B-tree node
	readerMaxRecords     = 1 << 20                     // records returned by one lookup
	readerMaxDepth       = 32                          // B-tree levels
	readerChunkSize      = 65536                       // decmpfs resource chunk
	readerChunkCache     = 128                         // decoded chunks cached per compressed File
	readerRunChunks      = 64                          // chunks decoded per source read (4 MiB)
	readerMaxDecoded     = 64 << 20                    // inline or single-chunk decoded size
	readerMaxCompressed  = 64 << 30                    // decoded size of a resource-compressed file
	readerMaxLink        = 4096                        // symbolic link target
	readerMaxXattr       = 1 << 20                     // extended attribute returned by Xattr

	// decmpfsMagic is the decmpfs FourCC "cmpf", stored on disk as the bytes
	// "fpmc" and read here as a little-endian uint32.
	decmpfsMagic = 0x636d7066

	// Newer SystemOS images declare SHA3-256 over 4 KiB tree nodes.
	sealedHashSHA3_256 = 0x106
)

// Builtin-typed views of the constants in package types, whose named types
// are unexported and so cannot be used for fields or parameters here.
const (
	nodeRoot     = uint16(types.BTNODE_ROOT)
	nodeLeaf     = uint16(types.BTNODE_LEAF)
	nodeFixedKV  = uint16(types.BTNODE_FIXED_KV_SIZE)
	nodeHashed   = uint16(types.BTNODE_HASHED)
	nodeNoHeader = uint16(types.BTNODE_NOHEADER)

	kindInode      = uint64(types.APFS_TYPE_INODE)
	kindXattr      = uint64(types.APFS_TYPE_XATTR)
	kindFileExtent = uint64(types.APFS_TYPE_FILE_EXTENT)
	kindDirRec     = uint64(types.APFS_TYPE_DIR_REC)

	xattrStream   = uint16(types.XATTR_DATA_STREAM)
	xattrEmbedded = uint16(types.XATTR_DATA_EMBEDDED)

	cmpAttrZlib         = uint32(types.CMP_ATTR_ZLIB)
	cmpRsrcZlib         = uint32(types.CMP_RSRC_ZLIB)
	cmpAttrLZVN         = uint32(types.CMP_ATTR_LZVN)
	cmpRsrcLZVN         = uint32(types.CMP_RSRC_LZVN)
	cmpAttrUncompressed = uint32(types.CMP_ATTR_UNCOMPRESSED)
	cmpAttrLZFSE        = uint32(types.CMP_ATTR_LZFSE)
	cmpRsrcLZFSE        = uint32(types.CMP_RSRC_LZFSE)
	cmpAttrLZBitmap     = uint32(types.CMP_ATTR_LZBITMAP)
	cmpRsrcLZBitmap     = uint32(types.CMP_RSRC_LZBITMAP)
)

var le = binary.LittleEndian

// Reader reads a single-volume, 4 KiB-block APFS container, such as the sealed
// system volume of a restore image, from an io.ReaderAt without mounting it.
//
// Every block must pass its object checksum. The one exception is a header-less
// node of the file-system or file-extent tree on a volume that declares
// APFS_INCOMPAT_SEALED_VOLUME. Children of a hashed file-system tree node are
// also checked with the volume's declared hash algorithm against the digest
// their parent holds. The volume seal itself is not verified.
//
// Memory use is bounded by fixed-size caches. A Reader is not safe for
// concurrent use and never closes its source.
type Reader struct {
	source      io.ReaderAt
	size        int64
	omap        uint64
	transaction uint64
	rootOID     uint64
	root        uint64
	extentRoot  uint64
	sealed      bool // the volume sets APFS_INCOMPAT_SEALED_VOLUME
	encrypted   bool // the volume does not set APFS_FS_UNENCRYPTED
	sealSum     func([]byte) []byte
	sealSize    int
	hashedNames bool // directory keys hold a name hash: the volume is case- or normalization-insensitive
	foldNames   bool // ASCII names fold case, in hashes and lookups: the volume is case-insensitive
	cache       *lru.Cache[uint64, *readerBlock]
}

// readerBlock is a cached block. headerless records whether it has the form of
// a header-less node, and checksummed whether the object checksum of any other
// block verified, so a header-less node cached for a sealed tree is never
// handed to a caller that requires a checksum. sum is its digest using the
// volume's hash algorithm once a sealed parent has asked for it, and node its
// validated B-tree node once a tree walk has.
type readerBlock struct {
	data        []byte
	headerless  bool
	checksummed bool
	sum         []byte
	node        *readerNode
}

func newReaderBlock(data []byte) *readerBlock {
	headerless := [32]byte(data[:32]) == [32]byte{} && le.Uint16(data[32:])&nodeNoHeader != 0
	return &readerBlock{
		data:       data,
		headerless: headerless,
		// The zero checksum field of a header-less node never verifies.
		checksummed: !headerless && types.VerifyChecksum(data),
	}
}

type record struct{ key, value []byte }

func (r record) object() uint64 { return le.Uint64(r.key) & types.OBJ_ID_MASK }
func (r record) kind() uint64   { return le.Uint64(r.key) >> types.OBJ_TYPE_SHIFT }

// nameHash is the hash in a hashed directory record's key of at least 12 bytes.
func (r record) nameHash() uint32 { return le.Uint32(r.key[8:]) & types.J_DREC_HASH_MASK }

// treeID is the object a record sorts under: the whole first key word in the
// file-extent tree, the masked object ID in the file-system tree.
func (r record) treeID(tree readerTree) uint64 {
	if tree == treeExtent {
		return le.Uint64(r.key)
	}
	return r.object()
}

// readerTree is the kind of a B-tree, which decides how its keys sort.
type readerTree int

const (
	treeOmap       readerTree = iota // by object and transaction
	treeFileSystem                   // by object, kind and, for hashed directory records, hash
	treeExtent                       // by the whole first key word
)

// readerNode is a B-tree node whose record bounds parseReaderNode has checked,
// so that record can slice them out of data without checking again.
type readerNode struct {
	data              []byte
	flags, level      uint16
	count             int
	table             int // offset of the table of contents
	keyBase, valueEnd int
	tree              readerTree // the order Reader.node has checked the keys for
}

// location returns the offset and size of record i's key, from keyBase, and of
// its value, back from valueEnd.
func (n *readerNode) location(i int) (ko, ks, vo, vs int) {
	if n.flags&nodeFixedKV != 0 {
		loc := n.data[n.table+i*4:]
		vs = 16
		if n.level > 0 {
			vs = 8
		}
		return int(le.Uint16(loc)), 16, int(le.Uint16(loc[2:])), vs
	}
	loc := n.data[n.table+i*8:]
	return int(le.Uint16(loc)), int(le.Uint16(loc[2:])),
		int(le.Uint16(loc[4:])), int(le.Uint16(loc[6:]))
}

// record returns record i, whose slices alias the node's block.
func (n *readerNode) record(i int) record {
	ko, ks, vo, vs := n.location(i)
	key, value := n.keyBase+ko, n.valueEnd-vo
	return record{n.data[key : key+ks], n.data[value : value+vs]}
}

// Entry is a directory entry. ID is the inode number to pass to ReadDirID or
// OpenFileID, and Type is a Unix d_type value such as types.DT_DIR.
type Entry struct {
	Name string
	ID   uint64
	Type uint16
}

// Info is the mode, owner, flags and times of an inode, as its inode record
// holds them. Mode is the type and permission bits, including setuid, setgid
// and sticky, as an fs.FileMode; RawMode is the same mode_t as stored on disk,
// such as 0o041777 for a sticky world-writable directory. UID and GID are the
// owner.
//
// Flags is the inode's BSD flags (st_flags), such as SF_RESTRICTED. Created,
// Modified, Changed and Accessed are its four times, in nanoseconds since
// the Unix epoch.
type Info struct {
	Mode    fs.FileMode
	RawMode uint16
	UID     uint32
	GID     uint32
	Flags   uint32

	Created, Modified, Changed, Accessed int64
}

// EntryInfo is a directory entry together with the Info of the inode it names.
type EntryInfo struct {
	Entry
	Info
}

// File reads the logical contents of a file, decompressing as needed. Size is
// its length in bytes; reads that reach it return io.EOF. Its Info, the
// inode's mode, owner, flags and times, is set on files returned by OpenFileID.
type File struct {
	io.ReaderAt
	Size int64
	Info
}

// OpenReader opens the container held in the first size bytes of source, using
// its most recent valid checkpoint; size may exceed the container, whose own
// block count bounds every address. It returns an error unless the container
// has 4 KiB blocks and exactly one volume. The error wraps ErrUnsupported if
// the image may be valid but is not one a Reader reads.
func OpenReader(source io.ReaderAt, size int64) (*Reader, error) {
	if size < readerBlockSize {
		return nil, io.ErrUnexpectedEOF
	}
	cache, _ := lru.New[uint64, *readerBlock](readerBlockCache)
	r := &Reader{source: source, size: size, cache: cache}
	first, err := r.superblock()
	if err != nil {
		return nil, err
	}
	container, err := r.latestCheckpoint(first)
	if err != nil {
		return nil, err
	}
	// size may only be an upper bound, so the container's own block count
	// bounds every later address.
	blocks := uint64(size / readerBlockSize)
	total := le.Uint64(container[40:])
	if total == 0 || total > blocks {
		return nil, fmt.Errorf("APFS container of %d blocks in an image of %d", total, blocks)
	}
	r.size = int64(total) * readerBlockSize
	volume, err := r.volume(container)
	if err != nil {
		return nil, err
	}
	if err := r.openVolume(volume); err != nil {
		return nil, err
	}
	return r, nil
}

// superblock returns the container superblock in block 0.
func (r *Reader) superblock() ([]byte, error) {
	head := make([]byte, readerBlockSize)
	if err := readFull(r.source, head, 0); err != nil {
		return nil, err
	}
	if string(head[32:36]) != types.NX_MAGIC {
		if signature := string(head[1024:1026]); signature == "H+" || signature == "HX" {
			return nil, fmt.Errorf("%w: HFS+ volume", ErrUnsupported)
		}
		return nil, fmt.Errorf("no APFS container superblock")
	}
	if size := le.Uint32(head[36:]); size != readerBlockSize {
		return nil, r.otherBlockSize(size)
	}
	if !types.VerifyChecksum(head) {
		return nil, fmt.Errorf("APFS superblock checksum mismatch")
	}
	return head, nil
}

// otherBlockSize tells a container with larger blocks from one whose block
// size is damaged: APFS block sizes are powers of two in a fixed range, and
// the superblock's checksum covers one whole block.
func (r *Reader) otherBlockSize(size uint32) error {
	if size < types.NX_MINIMUM_BLOCK_SIZE || size > types.NX_MAXIMUM_BLOCK_SIZE ||
		size&(size-1) != 0 {
		return fmt.Errorf("invalid APFS block size %d", size)
	}
	if int64(size) > r.size {
		return io.ErrUnexpectedEOF
	}
	block := make([]byte, size)
	if err := readFull(r.source, block, 0); err != nil {
		return err
	}
	if !types.VerifyChecksum(block) {
		return fmt.Errorf("APFS superblock checksum mismatch")
	}
	return fmt.Errorf("%w: container with %d-byte blocks", ErrUnsupported, size)
}

// latestCheckpoint returns the valid superblock with the highest transaction
// among first, the one in block 0, and the checkpoint descriptor area.
func (r *Reader) latestCheckpoint(first []byte) ([]byte, error) {
	count := uint64(le.Uint32(first[104:]))
	base := le.Uint64(first[112:])
	blocks := uint64(r.size / readerBlockSize)
	// The count's top bit marks an area that is not contiguous.
	if count > readerMaxCheckpoints {
		return nil, fmt.Errorf("%w: checkpoint area of %#x blocks exceeds %d",
			ErrUnsupported, count, readerMaxCheckpoints)
	}
	if base > blocks || count > blocks-base {
		return nil, fmt.Errorf("APFS checkpoint area %d+%d outside an image of %d blocks",
			base, count, blocks)
	}
	latest := first
	candidate := make([]byte, readerBlockSize)
	for i := range count {
		if err := readFull(r.source, candidate, int64(base+i)*readerBlockSize); err != nil {
			return nil, err
		}
		if newerCheckpoint(candidate, latest) {
			latest, candidate = candidate, make([]byte, readerBlockSize)
		}
	}
	return latest, nil
}

// newerCheckpoint reports whether candidate is a valid container superblock
// of a later transaction than latest.
func newerCheckpoint(candidate, latest []byte) bool {
	return string(candidate[32:36]) == types.NX_MAGIC &&
		le.Uint64(candidate[16:]) > le.Uint64(latest[16:]) &&
		types.VerifyChecksum(candidate)
}

// onlyVolume returns the object ID of the container's only volume.
func onlyVolume(container []byte) (uint64, error) {
	oid := le.Uint64(container[184:])
	volumes := 0
	for i := range types.NX_MAX_FILE_SYSTEMS {
		if le.Uint64(container[184+i*8:]) != 0 {
			volumes++
		}
	}
	if oid == 0 || volumes != 1 {
		return 0, fmt.Errorf("%w: expected a single volume, found %d", ErrUnsupported, volumes)
	}
	return oid, nil
}

// volume returns the superblock of the container's only volume.
func (r *Reader) volume(container []byte) ([]byte, error) {
	oid, err := onlyVolume(container)
	if err != nil {
		return nil, err
	}
	omap, err := r.block(le.Uint64(container[160:]))
	if err != nil {
		return nil, err
	}
	address, err := r.mapping(le.Uint64(omap[48:]), oid, le.Uint64(container[16:]))
	if err != nil {
		return nil, err
	}
	volume, err := r.block(address)
	if err != nil {
		return nil, err
	}
	if string(volume[32:36]) != types.APFS_MAGIC {
		return nil, fmt.Errorf("invalid APFS volume")
	}
	return volume, nil
}

// openVolume sets the fields that describe the volume and locates its trees.
func (r *Reader) openVolume(volume []byte) error {
	omap, err := r.block(le.Uint64(volume[128:]))
	if err != nil {
		return err
	}
	r.omap = le.Uint64(omap[48:])
	r.transaction = le.Uint64(omap[16:])
	r.rootOID = le.Uint64(volume[136:])
	r.extentRoot = le.Uint64(volume[1032:])
	flags := le.Uint64(volume[264:]) // apfs_fs_flags
	r.encrypted = flags&uint64(types.APFS_FS_UNENCRYPTED) == 0
	incompat := le.Uint64(volume[56:])
	r.sealed = incompat&uint64(types.APFS_INCOMPAT_SEALED_VOLUME) != 0
	r.sealSum, r.sealSize = sealHash(uint32(types.APFS_HASH_DEFAULT))
	if r.sealed {
		// apfs_integrity_meta_oid
		if err := r.openSeal(le.Uint64(volume[1024:])); err != nil {
			return err
		}
	}
	r.foldNames = incompat&uint64(types.APFS_INCOMPAT_CASE_INSENSITIVE) != 0
	r.hashedNames = r.foldNames || incompat&uint64(types.APFS_INCOMPAT_NORMALIZATION_INSENSITIVE) != 0
	r.root, err = r.mapping(r.omap, r.rootOID, r.transaction)
	return err
}

// openSeal reads the hash algorithm out of a sealed volume's integrity
// metadata.
func (r *Reader) openSeal(integrityOID uint64) error {
	address, err := r.mapping(r.omap, integrityOID, r.transaction)
	if err != nil {
		return fmt.Errorf("APFS integrity metadata mapping: %w", err)
	}
	meta, err := r.block(address)
	if err != nil {
		return fmt.Errorf("APFS integrity metadata: %w", err)
	}
	if le.Uint32(meta[24:])&types.OBJECT_TYPE_MASK != uint32(types.OBJECT_TYPE_INTEGRITY_META) ||
		le.Uint32(meta[32:]) < types.INTEGRITY_META_VERSION_1 {
		return fmt.Errorf("invalid APFS integrity metadata object")
	}
	hashType := le.Uint32(meta[40:]) // im_hash_type
	r.sealSum, r.sealSize = sealHash(hashType)
	if r.sealSum == nil {
		return fmt.Errorf("%w: seal hash type %#x", ErrUnsupported, hashType)
	}
	return nil
}

// sealHash returns the hash function and digest size for a sealed volume's
// declared apfs_hash_type_t, or nil and 0 if unsupported.
func sealHash(hashType uint32) (func([]byte) []byte, int) {
	switch hashType {
	case uint32(types.APFS_HASH_SHA256):
		return func(b []byte) []byte { s := sha256.Sum256(b); return s[:] }, sha256.Size
	case uint32(types.APFS_HASH_SHA512_256):
		return func(b []byte) []byte { s := sha512.Sum512_256(b); return s[:] }, sha512.Size256
	case uint32(types.APFS_HASH_SHA384):
		return func(b []byte) []byte { s := sha512.Sum384(b); return s[:] }, sha512.Size384
	case uint32(types.APFS_HASH_SHA512):
		return func(b []byte) []byte { s := sha512.Sum512(b); return s[:] }, sha512.Size
	case sealedHashSHA3_256:
		return func(b []byte) []byte { s := sha3.Sum256(b); return s[:] }, 32
	default:
		return nil, 0
	}
}

// readFull fills p from source at off. io.ReaderAt allows a read that ends at
// the end of its input to return io.EOF along with all the bytes, so only a
// short read is an error.
func readFull(source io.ReaderAt, p []byte, off int64) error {
	_, err := readCount(source, p, off)
	return err
}

// readCount is readFull for a caller that uses the bytes of a short read.
func readCount(source io.ReaderAt, p []byte, off int64) (int, error) {
	n, err := source.ReadAt(p, off)
	if n == len(p) {
		return n, nil
	}
	return n, cmp.Or(err, io.ErrUnexpectedEOF)
}

// block returns the block at address, which must pass its object checksum.
func (r *Reader) block(address uint64) ([]byte, error) {
	block, err := r.load(address, false)
	if err != nil {
		return nil, err
	}
	return block.data, nil
}

// treeBlock returns a file-system or file-extent tree node. On a sealed volume
// the node may be header-less instead of checksummed, and a non-empty hash
// must match the digest for the volume's declared hash algorithm.
func (r *Reader) treeBlock(address uint64, hash []byte) (*readerBlock, error) {
	block, err := r.load(address, r.sealed)
	if err != nil {
		return nil, err
	}
	if len(hash) > 0 {
		if block.sum == nil {
			block.sum = r.sealSum(block.data)
		}
		if !bytes.Equal(hash, block.sum) {
			return nil, fmt.Errorf("APFS child hash mismatch")
		}
	}
	return block, nil
}

// load returns the block at address from the cache or the source. It must pass
// its object checksum unless headerless is set and it is a header-less B-tree
// node: one flagged BTNODE_NOHEADER whose whole 32-byte object header is zero.
func (r *Reader) load(address uint64, headerless bool) (*readerBlock, error) {
	if address >= uint64(r.size/readerBlockSize) {
		return nil, fmt.Errorf("APFS block outside image")
	}
	block, cached := r.cache.Get(address)
	if !cached {
		data := make([]byte, readerBlockSize)
		if err := readFull(r.source, data, int64(address)*readerBlockSize); err != nil {
			return nil, err
		}
		block = newReaderBlock(data)
	}
	if !block.checksummed && !(headerless && block.headerless) {
		return nil, fmt.Errorf("APFS block checksum mismatch at %#x", address)
	}
	if !cached {
		r.cache.Add(address, block)
	}
	return block, nil
}

// node returns the B-tree node in block, validating it and the order of its
// keys on its first use as a node of that kind of tree.
func (r *Reader) node(block *readerBlock, tree readerTree) (*readerNode, error) {
	if block.node != nil && block.node.tree == tree {
		return block.node, nil
	}
	node, err := parseReaderNode(block.data)
	if err != nil {
		return nil, err
	}
	if err := r.checkKeys(node, tree); err != nil {
		return nil, err
	}
	node.tree = tree
	block.node = node
	return node, nil
}

// parseReaderNode validates a B-tree node's header and the bounds of its
// records.
func parseReaderNode(data []byte) (*readerNode, error) {
	if len(data) != readerBlockSize {
		return nil, fmt.Errorf("invalid APFS node size")
	}
	node := &readerNode{
		data:     data,
		flags:    le.Uint16(data[32:]),
		level:    le.Uint16(data[34:]),
		table:    56 + int(le.Uint16(data[40:])),
		keyBase:  56 + int(le.Uint16(data[42:])),
		valueEnd: readerBlockSize,
	}
	if node.flags&nodeRoot != 0 {
		node.valueEnd -= 40
	}
	records := le.Uint32(data[36:])
	if records > readerMaxNodeRecords {
		return nil, fmt.Errorf("invalid APFS node table")
	}
	node.count = int(records)
	if err := node.checkHeader(); err != nil {
		return nil, err
	}
	if err := node.checkRecords(); err != nil {
		return nil, err
	}
	return node, nil
}

// checkHeader checks a node's level, and that its table of contents lies
// before its keys.
func (n *readerNode) checkHeader() error {
	if (n.level == 0) != (n.flags&nodeLeaf != 0) {
		return fmt.Errorf("APFS node level %d disagrees with its leaf flag", n.level)
	}
	if n.level > 0 && n.count == 0 {
		return fmt.Errorf("empty APFS index node")
	}
	stride := 8
	if n.flags&nodeFixedKV != 0 {
		stride = 4
	}
	if n.level >= readerMaxDepth || n.table+n.count*stride > n.keyBase || n.keyBase > n.valueEnd {
		return fmt.Errorf("invalid APFS node table")
	}
	return nil
}

// checkRecords checks that every key and value lies between the table of
// contents and the end of the values.
func (n *readerNode) checkRecords() error {
	size := n.valueEnd - n.keyBase
	for i := range n.count {
		ko, ks, vo, vs := n.location(i)
		if ks < 8 || ko+ks > size || vo > size || vs > vo {
			return fmt.Errorf("invalid APFS record bounds")
		}
	}
	return nil
}

// checkKeys checks that a node's records hold the fields that searches of its
// tree read, and that their keys are in the order that searches rely on.
func (r *Reader) checkKeys(node *readerNode, tree readerTree) error {
	var previous record
	for i := range node.count {
		rec := node.record(i)
		if err := r.checkRecordSize(rec, tree); err != nil {
			return err
		}
		if i > 0 && r.compareKeys(previous, rec, tree) > 0 {
			return fmt.Errorf("APFS node keys out of order")
		}
		previous = rec
	}
	return nil
}

// checkRecordSize checks that a key holds the fields that compareKeys reads. A
// key without them has no place in the order, so it could hide keys around it.
// An object map's value must also hold at least a child's address.
func (r *Reader) checkRecordSize(rec record, tree readerTree) error {
	if tree == treeOmap && (len(rec.key) < 16 || len(rec.value) < 8) {
		return fmt.Errorf("short APFS mapping")
	}
	hashed := tree == treeFileSystem && r.hashedNames && rec.kind() == kindDirRec
	if hashed && len(rec.key) < 12 {
		return fmt.Errorf("short APFS directory record")
	}
	return nil
}

// compareKeys orders two keys of a tree as far as searches tell them apart.
func (r *Reader) compareKeys(a, b record, tree readerTree) int {
	switch tree {
	case treeOmap:
		return compareMapping(a.key, le.Uint64(b.key), le.Uint64(b.key[8:]))
	case treeExtent:
		return cmp.Compare(a.treeID(tree), b.treeID(tree))
	}
	if c := kindOrder(a, b.object(), b.kind()); c != 0 || !r.hashedNames || a.kind() != kindDirRec {
		return c
	}
	return cmp.Compare(a.nameHash(), b.nameHash())
}

// compareMapping orders an object-map key against an object and transaction.
func compareMapping(key []byte, object, transaction uint64) int {
	return cmp.Or(cmp.Compare(le.Uint64(key), object), cmp.Compare(le.Uint64(key[8:]), transaction))
}

func (r *Reader) mapping(root, object, transaction uint64) (uint64, error) {
	for range readerMaxDepth {
		block, err := r.load(root, false)
		if err != nil {
			return 0, err
		}
		node, err := r.node(block, treeOmap)
		if err != nil {
			return 0, err
		}
		// The mapping, or the child that holds it, is the last one at or
		// before the object and transaction.
		after := sort.Search(node.count, func(i int) bool {
			return compareMapping(node.record(i).key, object, transaction) > 0
		})
		if after == 0 {
			return 0, fmt.Errorf("missing APFS mapping %#x", object)
		}
		rec := node.record(after - 1)
		if node.level == 0 {
			return mappedAddress(rec, object)
		}
		root = le.Uint64(rec.value)
	}
	return 0, fmt.Errorf("APFS map depth exceeded")
}

// mappedAddress returns the block address in an object map's leaf record.
func mappedAddress(rec record, object uint64) (uint64, error) {
	if len(rec.value) < 16 || le.Uint64(rec.key) != object ||
		le.Uint32(rec.value)&uint32(types.OMAP_VAL_DELETED) != 0 {
		return 0, fmt.Errorf("deleted or missing APFS mapping")
	}
	if le.Uint32(rec.value)&uint32(types.OMAP_VAL_ENCRYPTED) != 0 {
		return 0, fmt.Errorf("%w in APFS object %#x", ErrEncrypted, object)
	}
	return le.Uint64(rec.value[8:]), nil
}

func (r *Reader) records(object uint64, physical bool) ([]record, error) {
	root, tree := r.root, treeFileSystem
	if physical {
		root, tree = r.extentRoot, treeExtent
	}
	return r.collect(root, tree, func(rec record) int {
		return cmp.Compare(rec.treeID(tree), object)
	})
}

// kindOrder orders a file-system key against the records of object of one
// kind, since file-system keys sort by object and then kind.
func kindOrder(rec record, object, kind uint64) int {
	return cmp.Or(cmp.Compare(rec.object(), object), cmp.Compare(rec.kind(), kind))
}

// treeWalk is one descent of a file-system or file-extent tree.
type treeWalk struct {
	reader  *Reader
	tree    readerTree
	match   func(record) int
	visited map[uint64]bool
	result  []record
}

// collect returns the records of the tree at root for which match returns 0.
// match orders a key against the wanted range: negative if the key sorts
// before it, positive if after. A range with no records yields none, without
// an error.
func (r *Reader) collect(root uint64, tree readerTree, match func(record) int) ([]record, error) {
	walk := treeWalk{reader: r, tree: tree, match: match, visited: map[uint64]bool{}}
	if err := walk.descend(root, nil, 0); err != nil {
		return nil, err
	}
	return walk.result, nil
}

// descend adds the matching records under the node at address, which must have
// the digest hash if that is not empty.
func (w *treeWalk) descend(address uint64, hash []byte, depth int) error {
	node, err := w.enter(address, hash, depth)
	if err != nil {
		return err
	}
	first := sort.Search(node.count, func(i int) bool { return w.match(node.record(i)) >= 0 })
	if node.level == 0 {
		return w.addLeaf(node, first)
	}
	// An index record's key is the first key of its child, so the child before
	// the first key in or past the range may hold the start of the range.
	for i := max(first-1, 0); i < node.count; i++ {
		rec := node.record(i)
		if w.match(rec) > 0 {
			break
		}
		child, childHash, err := w.child(node, rec)
		if err != nil {
			return err
		}
		if err := w.descend(child, childHash, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// enter returns the node at address, once per walk.
func (w *treeWalk) enter(address uint64, hash []byte, depth int) (*readerNode, error) {
	if depth >= readerMaxDepth || w.visited[address] {
		return nil, fmt.Errorf("APFS tree cycle")
	}
	if len(w.visited) >= readerMaxNodes {
		return nil, fmt.Errorf("%w: tree range exceeds %d nodes", ErrUnsupported, readerMaxNodes)
	}
	w.visited[address] = true
	block, err := w.reader.treeBlock(address, hash)
	if err != nil {
		return nil, err
	}
	return w.reader.node(block, w.tree)
}

// addLeaf adds the matching records of a leaf, starting at record first.
func (w *treeWalk) addLeaf(node *readerNode, first int) error {
	for i := first; i < node.count; i++ {
		rec := node.record(i)
		if w.match(rec) != 0 {
			break
		}
		w.result = append(w.result, rec)
	}
	if len(w.result) > readerMaxRecords {
		return fmt.Errorf("%w: tree range exceeds %d records", ErrUnsupported, readerMaxRecords)
	}
	return nil
}

// child returns the address of the child that an index record refers to, and
// the digest a sealed parent holds for it. The extent tree refers to children
// by address, the file-system tree by object.
func (w *treeWalk) child(node *readerNode, rec record) (address uint64, hash []byte, err error) {
	if len(rec.value) < 8 {
		return 0, nil, fmt.Errorf("short APFS child")
	}
	child := le.Uint64(rec.value)
	if w.tree == treeExtent {
		return child, nil, nil
	}
	r := w.reader
	if node.flags&nodeHashed != 0 {
		if len(rec.value) < 8+r.sealSize || child > ^uint64(0)-r.rootOID {
			return 0, nil, fmt.Errorf("invalid sealed child")
		}
		child += r.rootOID
		hash = rec.value[8 : 8+r.sealSize]
	}
	address, err = r.mapping(r.omap, child, r.transaction)
	return address, hash, err
}

// scanDirRecords validates every entry among a directory's records and passes
// each to visit in on-disk order. The name aliases a cached block and is only
// valid in visit.
func scanDirRecords(records []record, visit func(name []byte, id uint64, kind uint16)) error {
	for _, rec := range records {
		if rec.kind() != kindDirRec {
			continue
		}
		if len(rec.key) < 12 || len(rec.value) < 18 {
			return fmt.Errorf("short APFS directory record")
		}
		length := int(le.Uint32(rec.key[8:]) & types.J_DREC_LEN_MASK)
		if length > len(rec.key)-12 {
			return io.ErrUnexpectedEOF
		}
		name := bytes.TrimSuffix(rec.key[12:12+length], []byte{0})
		if len(name) == 0 || string(name) == "." || string(name) == ".." || bytes.ContainsAny(name, "/\x00") {
			return fmt.Errorf("unsafe APFS name %q", name)
		}
		visit(name, le.Uint64(rec.value), le.Uint16(rec.value[16:])&uint16(types.DREC_TYPE_MASK))
	}
	return nil
}

// dirNameHash returns the hash that a hashed directory key (j_drec_hashed_key_t)
// stores for name, in place in its name_len_and_hash field: the low 22 bits of
// the CRC-32C, seeded with all ones and not complemented at the end, of the
// name's normalized and, on a case-insensitive volume, case-folded UTF-32LE
// code points. It reports false for a name that is not ASCII, since only ASCII
// normalizes and folds without Unicode tables, and for one longer than an
// APFS name can be.
func dirNameHash(name string, fold bool) (uint32, bool) {
	var units [4 * 255]byte
	if len(name) > len(units)/4 {
		return 0, false
	}
	for i := range len(name) {
		c := name[i]
		if c >= 0x80 {
			return 0, false
		}
		if fold {
			c = asciiLower(c)
		}
		units[4*i] = c
	}
	crc := crc32.Checksum(units[:4*len(name)], castagnoli)
	return ^crc << types.J_DREC_HASH_SHIFT & types.J_DREC_HASH_MASK, true
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// asciiFoldEqual reports whether two ASCII names are one name on a
// case-insensitive volume, differing at most in the case of their letters, as
// dirNameHash folds them. It returns false if either name contains a non-ASCII
// byte, since folding non-ASCII names needs Unicode tables.
func asciiFoldEqual(a []byte, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		if a[i] >= 0x80 || b[i] >= 0x80 || asciiLower(a[i]) != asciiLower(b[i]) {
			return false
		}
	}
	return true
}

func asciiLower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// dirRecords returns the directory records of dir that can be named name. On a
// volume with hashed directory keys, those are the records whose hash matches,
// and the rest of the directory is left unread; otherwise, or when name cannot
// be hashed, they are all of the directory's records.
func (r *Reader) dirRecords(dir uint64, name string) ([]record, error) {
	hash, hashed := dirNameHash(name, r.foldNames)
	hashed = hashed && r.hashedNames
	// A hashed directory record sorts next by hash and name. Reader.node has
	// checked that its key holds a hash.
	match := func(rec record) int {
		if c := kindOrder(rec, dir, kindDirRec); c != 0 || !hashed {
			return c
		}
		return cmp.Compare(rec.nameHash(), hash)
	}
	return r.collect(r.root, treeFileSystem, match)
}

// ReadDirID returns the entries of the directory with inode number id, sorted
// by name. The root directory is types.ROOT_DIR_INO_NUM. An id with no directory
// records, including one that does not exist, yields no entries and no error.
func (r *Reader) ReadDirID(id uint64) ([]Entry, error) {
	records, err := r.records(id, false)
	if err != nil {
		return nil, err
	}
	return sortedEntries(records)
}

// sortedEntries returns the entries among a directory's records, sorted by name.
func sortedEntries(records []record) ([]Entry, error) {
	var entries []Entry
	err := scanDirRecords(records, func(name []byte, id uint64, kind uint16) {
		entries = append(entries, Entry{string(name), id, kind})
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(entries, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
	return entries, nil
}

// Lookup resolves a slash-separated path from the root directory to its entry,
// which has the name the directory holds. Symbolic links are not followed; use
// Readlink to resolve one.
//
// On a case-insensitive volume an ASCII name matches whatever the case of its
// letters; any other name is matched exactly. On a volume with hashed
// directory keys, an ASCII name is found by its key alone, without reading the
// rest of its directory; any other name by reading the directory's records.
func (r *Reader) Lookup(path string) (Entry, error) {
	entry := Entry{Name: "/", ID: types.ROOT_DIR_INO_NUM, Type: uint16(types.DT_DIR)}
	for _, name := range strings.FieldsFunc(path, func(c rune) bool { return c == '/' }) {
		var child *Entry
		var exact bool
		records, err := r.dirRecords(entry.ID, name)
		if err == nil {
			err = scanDirRecords(records, func(n []byte, id uint64, kind uint16) {
				if !exact && string(n) == name {
					child, exact = &Entry{name, id, kind}, true
				} else if child == nil && r.foldNames && asciiFoldEqual(n, name) {
					child = &Entry{string(n), id, kind}
				}
			})
		}
		if err != nil {
			return entry, err
		}
		if child == nil {
			return entry, fmt.Errorf("APFS path component missing: %s", name)
		}
		entry = *child
	}
	return entry, nil
}

// inodeInfo decodes the times, flags, owner and mode of an inode record's
// value, which is at least 92 bytes; a nil value stands for a missing record.
func inodeInfo(inode []byte) (Info, error) {
	if len(inode) < 92 {
		return Info{}, fmt.Errorf("APFS inode record is missing or short")
	}
	raw := le.Uint16(inode[80:])
	return Info{
		Created:  int64(le.Uint64(inode[16:])),
		Modified: int64(le.Uint64(inode[24:])),
		Changed:  int64(le.Uint64(inode[32:])),
		Accessed: int64(le.Uint64(inode[40:])),
		Flags:    le.Uint32(inode[68:]),
		UID:      le.Uint32(inode[72:]),
		GID:      le.Uint32(inode[76:]),
		Mode:     fileMode(raw),
		RawMode:  raw,
	}, nil
}

// recordsInfo returns the Info of the inode record among an object's records.
func recordsInfo(id uint64, records []record) (Info, error) {
	for _, rec := range records {
		if rec.kind() == kindInode {
			return inodeInfo(rec.value)
		}
	}
	return Info{}, fmt.Errorf("APFS inode %d has no inode record", id)
}

// StatID returns the Info of the inode with number id, whatever its
// type: a file, a directory (the root directory is types.ROOT_DIR_INO_NUM), a
// symbolic link or a special file. An id without an inode record is an error.
// It seeks to the inode record alone, without reading the rest of the object's
// records, however many leaves a large directory or file spans.
func (r *Reader) StatID(id uint64) (Info, error) {
	match := func(rec record) int { return kindOrder(rec, id, kindInode) }
	records, err := r.collect(r.root, treeFileSystem, match)
	if err != nil {
		return Info{}, err
	}
	return recordsInfo(id, records)
}

// Stat resolves path as Lookup does, without following symbolic links, and
// returns its entry with the Info of its inode. "/" and "" name the
// root directory.
func (r *Reader) Stat(path string) (EntryInfo, error) {
	entry, err := r.Lookup(path)
	if err != nil {
		return EntryInfo{Entry: entry}, err
	}
	info, err := r.StatID(entry.ID)
	return EntryInfo{entry, info}, err
}

// ReadDirInfoID returns the Info of the directory with inode number id, and
// its entries sorted by name, each with the Info of its own inode. The directory's Info comes from the same records as its entries; each
// child costs one descent to its inode record, since a directory record holds
// only the child's inode number and type. Unlike ReadDirID, an id without an inode
// record is an error, as is an entry whose inode is missing.
func (r *Reader) ReadDirInfoID(id uint64) (Info, []EntryInfo, error) {
	records, err := r.records(id, false)
	if err != nil {
		return Info{}, nil, err
	}
	dir, err := recordsInfo(id, records)
	if err != nil {
		return Info{}, nil, err
	}
	entries, err := sortedEntries(records)
	if err != nil {
		return Info{}, nil, err
	}
	children := make([]EntryInfo, len(entries))
	for i, entry := range entries {
		info, err := r.StatID(entry.ID)
		if err != nil {
			return Info{}, nil, fmt.Errorf("%s: %w", entry.Name, err)
		}
		children[i] = EntryInfo{entry, info}
	}
	return dir, children, nil
}

// readerExtent maps length bytes of a file at logical to the block physical. A
// physical block of 0, which always holds a container superblock, is a hole.
type readerExtent struct{ logical, physical, length uint64 }

// parseExtent decodes a file-extent record; the file-system tree and the
// physical extent tree share this layout, up to the encryption key or tweak
// that ends the former's value.
func (r *Reader) parseExtent(rec record) (readerExtent, error) {
	if len(rec.key) < 16 || len(rec.value) < 16 {
		return readerExtent{}, io.ErrUnexpectedEOF
	}
	extent := readerExtent{
		logical:  le.Uint64(rec.key[8:]),
		physical: le.Uint64(rec.value[8:]),
		length:   le.Uint64(rec.value) & types.J_FILE_EXTENT_LEN_MASK,
	}
	if r.encrypted && extent.physical != 0 &&
		len(rec.value) >= 24 && le.Uint64(rec.value[16:]) != 0 {
		return readerExtent{}, fmt.Errorf("%w in APFS file extent", ErrEncrypted)
	}
	return extent, nil
}

func (r *Reader) extents(id uint64) ([]readerExtent, error) {
	physical := r.extentRoot != 0
	records, err := r.records(id, physical)
	if err != nil {
		return nil, err
	}
	var extents []readerExtent
	for _, rec := range records {
		if !physical && rec.kind() != kindFileExtent {
			continue
		}
		extent, err := r.parseExtent(rec)
		if err != nil {
			return nil, err
		}
		extents = append(extents, extent)
	}
	return extents, nil
}

func (r *Reader) extentFile(extents []readerExtent, size uint64) (*File, error) {
	slices.SortFunc(extents, func(a, b readerExtent) int { return cmp.Compare(a.logical, b.logical) })
	position := uint64(0)
	sparse := false
	for _, e := range extents {
		if err := r.checkExtent(e, position); err != nil {
			return nil, err
		}
		sparse = sparse || e.physical == 0
		position += e.length
	}
	// Only a file with holes can be larger than its container.
	limit := uint64(r.size)
	if sparse {
		limit = math.MaxInt64
	}
	if size > min(position, limit) {
		return nil, fmt.Errorf("incomplete APFS extents")
	}
	return &File{ReaderAt: &extentReader{r.source, extents, int64(size)}, Size: int64(size)}, nil
}

// checkExtent checks that an extent continues its file at position, and that
// it is a hole or lies in the container.
func (r *Reader) checkExtent(e readerExtent, position uint64) error {
	if e.logical != position || e.length == 0 || e.length > ^uint64(0)-position {
		return fmt.Errorf("invalid APFS extent %d+%d at offset %d",
			e.logical, e.length, position)
	}
	if e.physical > uint64(r.size/readerBlockSize) ||
		(e.physical != 0 && e.length > uint64(r.size)-e.physical*readerBlockSize) {
		return fmt.Errorf("APFS extent of %d bytes at block %#x outside image",
			e.length, e.physical)
	}
	return nil
}

// extentReader reads a file through extents that extentFile has sorted and
// checked to be contiguous from logical offset zero.
type extentReader struct {
	source  io.ReaderAt
	extents []readerExtent
	size    int64
}

func (r *extentReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative APFS offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.size {
		return 0, io.EOF
	}
	want := p[:min(int64(len(p)), r.size-off)]
	n := 0
	first := sort.Search(len(r.extents), func(i int) bool {
		return r.extents[i].logical+r.extents[i].length > uint64(off)
	})
	for _, e := range r.extents[first:] {
		if n == len(want) {
			break
		}
		count, err := r.readExtent(want[n:], e, uint64(off)+uint64(n)-e.logical)
		n += count
		if err != nil {
			return n, err
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// readExtent reads from the offset within into an extent, up to its end.
func (r *extentReader) readExtent(p []byte, e readerExtent, within uint64) (int, error) {
	p = p[:min(uint64(len(p)), e.length-within)]
	if e.physical == 0 {
		clear(p)
		return len(p), nil
	}
	return readCount(r.source, p, int64(e.physical*readerBlockSize+within))
}

// xattr is the payload of an extended-attribute record. Its flags say whether
// data is the value itself or a reference to a data stream that holds it.
type xattr struct {
	flags uint16
	data  []byte
}

// parseXattr decodes an extended-attribute record into its name and payload.
func parseXattr(rec record) (string, *xattr, error) {
	if len(rec.key) < 10 || len(rec.value) < 4 {
		return "", nil, io.ErrUnexpectedEOF
	}
	length := int(le.Uint16(rec.key[8:]))
	if length > len(rec.key)-10 {
		return "", nil, io.ErrUnexpectedEOF
	}
	flags := le.Uint16(rec.value)
	data := rec.value[4:]
	switch flags & (xattrEmbedded | xattrStream) {
	case xattrEmbedded:
		size := int(le.Uint16(rec.value[2:]))
		if size > len(data) {
			return "", nil, io.ErrUnexpectedEOF
		}
		data = data[:size]
	case xattrStream:
		// APFS ignores xdata_len for stream-backed attributes; the payload is a
		// 48-byte j_xattr_dstream_t.
		if len(data) < 48 {
			return "", nil, io.ErrUnexpectedEOF
		}
	default:
		return "", nil, fmt.Errorf("invalid APFS extended attribute flags %#x", flags)
	}
	name := strings.TrimSuffix(string(rec.key[10:10+length]), "\x00")
	return name, &xattr{flags, data}, nil
}

// streamFile opens the data stream that a stream-stored extended attribute
// refers to.
func (r *Reader) streamFile(x *xattr) (*File, error) {
	if len(x.data) < 48 {
		return nil, io.ErrUnexpectedEOF
	}
	extents, err := r.extents(le.Uint64(x.data))
	if err != nil {
		return nil, err
	}
	return r.extentFile(extents, le.Uint64(x.data[8:]))
}

// xattrValue returns an extended attribute's value of at most limit bytes,
// reading it from its data stream when it is not embedded in the record. The
// value is the caller's own: an embedded one is copied out of the cached block.
func (r *Reader) xattrValue(x *xattr, limit uint64) ([]byte, error) {
	switch x.flags & (xattrEmbedded | xattrStream) {
	case xattrEmbedded:
		if uint64(len(x.data)) > limit {
			return nil, fmt.Errorf("%w: extended attribute of %d bytes exceeds %d",
				ErrUnsupported, len(x.data), limit)
		}
		return bytes.Clone(x.data), nil
	case xattrStream:
	default:
		return nil, fmt.Errorf("invalid APFS extended attribute flags %#x", x.flags)
	}
	if len(x.data) < 48 {
		return nil, io.ErrUnexpectedEOF
	}
	if size := le.Uint64(x.data[8:]); size > limit {
		return nil, fmt.Errorf("%w: extended attribute of %d bytes exceeds %d",
			ErrUnsupported, size, limit)
	}
	stream, err := r.streamFile(x)
	if err != nil {
		return nil, err
	}
	value := make([]byte, stream.Size)
	if err := readFull(stream, value, 0); err != nil {
		return nil, err
	}
	return value, nil
}

// Xattr returns the value of the extended attribute name of the inode with
// number id, and whether the inode has one of that name. An id with no extended
// attributes, including one that does not exist, yields false and no error. The
// error wraps ErrUnsupported for a value of more than 1 MiB. It seeks to the
// extended-attribute records alone, without reading the rest of the object's
// records. The caller may modify the value.
func (r *Reader) Xattr(id uint64, name string) ([]byte, bool, error) {
	match := func(rec record) int { return kindOrder(rec, id, kindXattr) }
	records, err := r.collect(r.root, treeFileSystem, match)
	if err != nil {
		return nil, false, err
	}
	for _, rec := range records {
		got, x, err := parseXattr(rec)
		if err != nil {
			return nil, false, err
		}
		if got != name {
			continue
		}
		value, err := r.xattrValue(x, readerMaxXattr)
		if err != nil {
			return nil, false, err
		}
		return value, true, nil
	}
	return nil, false, nil
}

// Readlink returns the target of the symbolic link with inode number id.
func (r *Reader) Readlink(id uint64) (string, error) {
	records, err := r.records(id, false)
	if err != nil {
		return "", err
	}
	for _, rec := range records {
		if rec.kind() != kindXattr {
			continue
		}
		name, link, err := parseXattr(rec)
		if err != nil {
			return "", err
		}
		if name != types.XATTR_SYMLINK_EA_NAME {
			continue
		}
		target, err := r.xattrValue(link, readerMaxLink)
		if err != nil {
			return "", err
		}
		return string(bytes.TrimSuffix(target, []byte{0})), nil
	}
	return "", fmt.Errorf("APFS inode %d is not a symbolic link", id)
}

// dstreamSize returns the logical size of an inode of at least 92 bytes,
// preferring the data-stream extended field over the fixed field.
func dstreamSize(inode []byte) (uint64, error) {
	size := le.Uint64(inode[84:])
	if len(inode) == 92 {
		return size, nil
	}
	if len(inode) < 96 {
		return 0, io.ErrUnexpectedEOF
	}
	count := int(le.Uint16(inode[92:]))
	position := 96 + count*4
	if position > len(inode) {
		return 0, io.ErrUnexpectedEOF
	}
	for i := range count {
		length := int(le.Uint16(inode[98+i*4:]))
		if length > len(inode)-position {
			return 0, io.ErrUnexpectedEOF
		}
		if inode[96+i*4] == byte(types.INO_EXT_TYPE_DSTREAM) {
			if length < 40 {
				return 0, io.ErrUnexpectedEOF
			}
			size = le.Uint64(inode[position:])
		}
		position += (length + 7) &^ 7
	}
	return size, nil
}

// fileMode converts the Unix mode_t of an inode.
func fileMode(raw uint16) fs.FileMode {
	mode := fs.FileMode(raw & 0777)
	if raw&04000 != 0 {
		mode |= fs.ModeSetuid
	}
	if raw&02000 != 0 {
		mode |= fs.ModeSetgid
	}
	if raw&01000 != 0 {
		mode |= fs.ModeSticky
	}
	switch raw & uint16(types.S_IFMT) {
	case uint16(types.REG):
	case uint16(types.DIR):
		mode |= fs.ModeDir
	case uint16(types.LNK):
		mode |= fs.ModeSymlink
	case uint16(types.FIFO):
		mode |= fs.ModeNamedPipe
	case uint16(types.SOCK):
		mode |= fs.ModeSocket
	case uint16(types.CHR):
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case uint16(types.BLK):
		mode |= fs.ModeDevice
	default:
		mode |= fs.ModeIrregular
	}
	return mode
}

// fileRecords holds the records of an object that its contents depend on.
type fileRecords struct {
	inode                 []byte
	compression, resource *xattr
	extents               []readerExtent
}

func (r *Reader) fileRecords(records []record) (fileRecords, error) {
	var file fileRecords
	for _, rec := range records {
		switch rec.kind() {
		case kindInode:
			file.inode = rec.value
		case kindXattr:
			if err := file.addXattr(rec); err != nil {
				return file, err
			}
		case kindFileExtent:
			extent, err := r.parseExtent(rec)
			if err != nil {
				return file, err
			}
			file.extents = append(file.extents, extent)
		}
	}
	return file, nil
}

func (f *fileRecords) addXattr(rec record) error {
	name, value, err := parseXattr(rec)
	if err != nil {
		return err
	}
	switch name {
	case types.XATTR_DECMPFS_EA_NAME:
		f.compression = value
	case types.XATTR_RESOURCEFORK_EA_NAME:
		f.resource = value
	}
	return nil
}

// OpenFileID opens the file with inode number id. It supports plain files,
// whose holes read as zeros, and decmpfs-compressed files (zlib, LZVN, LZFSE,
// LZBITMAP and uncompressed inline; zlib, LZVN, LZFSE and LZBITMAP in the
// resource fork). The error wraps ErrUnsupported for any other compression, and
// ErrEncrypted for encrypted data. An id without an inode record is an error.
func (r *Reader) OpenFileID(id uint64) (*File, error) {
	records, err := r.records(id, false)
	if err != nil {
		return nil, err
	}
	parts, err := r.fileRecords(records)
	if err != nil {
		return nil, err
	}
	info, err := inodeInfo(parts.inode)
	if err != nil {
		return nil, err
	}
	var file *File
	if parts.compression != nil {
		file, err = r.openCompressed(parts.compression, parts.resource)
	} else {
		file, err = r.openPlain(id, parts)
	}
	if err != nil {
		return nil, err
	}
	file.Info = info
	return file, nil
}

// openPlain opens the data stream of an uncompressed file.
func (r *Reader) openPlain(id uint64, parts fileRecords) (*File, error) {
	size, err := dstreamSize(parts.inode)
	if err != nil {
		return nil, err
	}
	extents := parts.extents
	// Extents are keyed by the data stream's private ID. The records found
	// under the inode number are that stream's only when the two are equal.
	if private := le.Uint64(parts.inode[8:]); size == 0 {
		extents = nil
	} else if private != id || (len(extents) == 0 && r.extentRoot != 0) {
		extents, err = r.extents(private)
		if err != nil {
			return nil, err
		}
	}
	return r.extentFile(extents, size)
}

// openCompressed opens a decmpfs file whose payload is either inline in the
// header attribute or chunked in the resource fork.
func (r *Reader) openCompressed(compression, resource *xattr) (*File, error) {
	// A stream-stored header carries an inline payload too large to embed.
	header, err := r.xattrValue(compression, 16+1+readerMaxDecoded)
	if err != nil {
		return nil, err
	}
	if len(header) < 16 || le.Uint32(header) != decmpfsMagic {
		return nil, fmt.Errorf("invalid decmpfs header")
	}
	method := le.Uint32(header[4:])
	size := le.Uint64(header[8:])
	switch method {
	case cmpAttrZlib, cmpAttrLZVN, cmpAttrUncompressed, cmpAttrLZFSE, cmpAttrLZBitmap:
		data, err := decodeInline(header[16:], size, method)
		if err != nil {
			return nil, err
		}
		return &File{ReaderAt: bytes.NewReader(data), Size: int64(len(data))}, nil
	case cmpRsrcZlib, cmpRsrcLZVN, cmpRsrcLZFSE, cmpRsrcLZBitmap:
		fork, err := r.resourceFork(resource)
		if err != nil {
			return nil, err
		}
		return newCompressedFile(fork, size, method)
	default:
		return nil, fmt.Errorf("%w: compression type %d", ErrUnsupported, method)
	}
}

// resourceFork opens the resource fork of a compressed file.
func (r *Reader) resourceFork(resource *xattr) (*File, error) {
	if resource == nil {
		return nil, fmt.Errorf("missing APFS resource stream")
	}
	switch resource.flags & (xattrEmbedded | xattrStream) {
	case xattrStream:
		return r.streamFile(resource)
	case xattrEmbedded:
		return nil, fmt.Errorf("%w: embedded resource fork", ErrUnsupported)
	default:
		return nil, fmt.Errorf("invalid APFS extended attribute flags %#x", resource.flags)
	}
}

func decodeInline(data []byte, size uint64, method uint32) ([]byte, error) {
	if size > readerMaxDecoded {
		return nil, fmt.Errorf("%w: inline file of %d bytes exceeds %d",
			ErrUnsupported, size, readerMaxDecoded)
	}
	// The codec attribute methods hold one block in the resource-chunk format.
	switch method {
	case cmpAttrLZVN:
		return decodeReaderBlock(data, int(size), cmpRsrcLZVN)
	case cmpAttrLZFSE:
		return decodeReaderBlock(data, int(size), cmpRsrcLZFSE)
	case cmpAttrLZBitmap:
		return decodeReaderBlock(data, int(size), cmpRsrcLZBitmap)
	case cmpAttrZlib, cmpAttrUncompressed:
		result, err := inlinePayload(data, int64(size), method)
		if err == nil && uint64(len(result)) != size {
			return nil, fmt.Errorf("inline decoded size mismatch")
		}
		return result, err
	default:
		return nil, fmt.Errorf("%w: inline compression type %d", ErrUnsupported, method)
	}
}

// inlinePayload decodes an uncompressed or zlib attribute, up to at most one
// byte more than size.
func inlinePayload(data []byte, size int64, method uint32) ([]byte, error) {
	if len(data) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	if method == cmpAttrUncompressed || storedBlock(data[0], cmpRsrcZlib) {
		return bytes.Clone(data[1:]), nil
	}
	zr, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	// The buffer grows with the output instead of trusting size.
	return io.ReadAll(io.LimitReader(zr, size+1))
}

// decodeReaderBlock decodes one resource-format block of size decoded bytes.
func decodeReaderBlock(data []byte, size int, method uint32) ([]byte, error) {
	if len(data) == 0 || size < 0 || size > readerMaxDecoded {
		return nil, fmt.Errorf("invalid APFS compressed block")
	}
	result := make([]byte, size, size+1)
	if err := decodeBlockInto(result, data, method); err != nil {
		return nil, err
	}
	return result, nil
}

// decodeBlockInto fills dst with one resource-format block, which is not empty
// and is either stored behind a one-byte marker or compressed with the
// method's codec. A block that does not decode to exactly len(dst) bytes is an
// error. If dst has spare capacity, the byte after it may be overwritten.
func decodeBlockInto(dst, data []byte, method uint32) error {
	if storedBlock(data[0], method) {
		if len(data)-1 != len(dst) {
			return fmt.Errorf("APFS decoded size mismatch")
		}
		copy(dst, data[1:])
		return nil
	}
	switch method {
	case cmpRsrcZlib:
		return inflateInto(dst, data)
	case cmpRsrcLZVN:
		return decodeProbed(dst, data, func(src, out []byte) int {
			return int(lzfse.DecodeLZVNBuffer(src, out))
		})
	case cmpRsrcLZFSE:
		return decodeProbed(dst, data, decodeLZFSE)
	case cmpRsrcLZBitmap:
		return decodeLZBitmap(dst, data)
	default:
		return fmt.Errorf("%w: resource compression type %d", ErrUnsupported, method)
	}
}

func decodeLZBitmap(dst, data []byte) error {
	status, n := lzfse.LzBitMapDecompressLen(data, dst)
	if status != 0 || n != len(dst) {
		return fmt.Errorf("LZBITMAP status %d, decoded %d of %d bytes", status, n, len(dst))
	}
	return nil
}

// storedBlock reports whether a block's first byte marks it as uncompressed.
func storedBlock(marker byte, method uint32) bool {
	switch method {
	case cmpRsrcZlib:
		return marker&15 == 15
	case cmpRsrcLZVN:
		return marker == 6
	case cmpRsrcLZFSE:
		return marker != 0x62
	case cmpRsrcLZBitmap:
		return marker == 0xff
	default:
		return false
	}
}

// inflateInto fills dst with a zlib stream, reading on to its end so that its
// checksum is verified.
func inflateInto(dst, data []byte) error {
	zr, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer zr.Close()
	if _, err := io.ReadFull(zr, dst); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF // io.EOF would tell ReadAt's caller that the file ends here
		}
		return fmt.Errorf("zlib block of %d bytes: %w", len(dst), err)
	}
	var extra [1]byte
	if n, err := io.ReadFull(zr, extra[:]); n != 0 {
		return fmt.Errorf("zlib block exceeds %d bytes", len(dst))
	} else if err != io.EOF {
		return err
	}
	return nil
}

// decodeProbed fills dst with a codec that stops without an error at the end
// of its output, offering it one byte more to detect a longer block.
func decodeProbed(dst, data []byte, decode func(src, out []byte) int) error {
	out := slices.Grow(dst, 1)[:len(dst)+1]
	if n := decode(data, out); n != len(dst) {
		return fmt.Errorf("APFS block decoded to %d bytes, want %d", n, len(dst))
	}
	copy(dst, out) // only needed if dst had no spare capacity
	return nil
}

var lzfseScratch = sync.Pool{New: func() any {
	scratch := make([]byte, lzfse.DecodeScratchSize())
	return &scratch
}}

func decodeLZFSE(src, out []byte) int {
	scratch := lzfseScratch.Get().(*[]byte)
	defer lzfseScratch.Put(scratch)
	return lzfse.DecodeBufferWithScratch(src, out, *scratch)
}

type resourceChunk struct {
	offset int64 // from the start of the fork
	length uint32
}

func (c resourceChunk) end() int64 { return c.offset + int64(c.length) }

type compressedReader struct {
	source *File
	chunks []resourceChunk
	size   int64
	method uint32
	cache  *lru.Cache[int, []byte]
}

func newCompressedFile(source *File, size uint64, method uint32) (*File, error) {
	if size == 0 || size > readerMaxCompressed {
		return nil, fmt.Errorf("%w: resource-compressed size %d is not in 1 to %d",
			ErrUnsupported, size, readerMaxCompressed)
	}
	// readerMaxCompressed bounds the table at 2^20 chunks.
	count := (size + readerChunkSize - 1) / readerChunkSize
	var chunks []resourceChunk
	var err error
	switch method {
	case cmpRsrcZlib:
		chunks, err = zlibResourceChunks(source, count)
	case cmpRsrcLZVN, cmpRsrcLZFSE, cmpRsrcLZBitmap:
		chunks, err = resourceChunks(source, count)
	default:
		return nil, fmt.Errorf("%w: resource compression type %d", ErrUnsupported, method)
	}
	if err != nil {
		return nil, err
	}
	cache, _ := lru.New[int, []byte](readerChunkCache)
	return &File{ReaderAt: &compressedReader{source, chunks, int64(size), method, cache}, Size: int64(size)}, nil
}

func resourceChunks(source *File, count uint64) ([]resourceChunk, error) {
	table := make([]byte, (count+1)*4)
	if err := readFull(source, table, 0); err != nil {
		return nil, err
	}
	start := le.Uint32(table)
	if start != uint32(len(table)) || int64(le.Uint32(table[len(table)-4:])) != source.Size {
		return nil, fmt.Errorf("invalid resource table")
	}
	chunks := make([]resourceChunk, count)
	for i := range chunks {
		end := le.Uint32(table[(i+1)*4:])
		if end <= start || end-start > readerChunkSize+1 {
			return nil, fmt.Errorf("invalid resource offsets")
		}
		chunks[i] = resourceChunk{int64(start), end - start}
		start = end
	}
	return chunks, nil
}

// A type-4 fork wraps the cmpf resource in a big-endian resource header.
// Chunk offsets are relative to the little-endian count following its length word.
func zlibResourceChunks(source *File, count uint64) ([]resourceChunk, error) {
	var header [16]byte
	if err := readFull(source, header[:], 0); err != nil {
		return nil, err
	}
	offset := int64(binary.BigEndian.Uint32(header[:]))
	length := int64(binary.BigEndian.Uint32(header[8:]))
	tableSize := int64(count) * 8
	if offset < int64(len(header)) || length < 8+tableSize || offset+length > source.Size {
		return nil, fmt.Errorf("invalid zlib resource data area")
	}
	prefix := make([]byte, 8+tableSize)
	if err := readFull(source, prefix, offset); err != nil {
		return nil, err
	}
	size := int64(binary.BigEndian.Uint32(prefix))
	if size > length-4 || uint64(le.Uint32(prefix[4:])) != count {
		return nil, fmt.Errorf("invalid zlib resource table")
	}
	chunks := make([]resourceChunk, count)
	previousEnd := 4 + tableSize
	for i := range chunks {
		entry := prefix[8+i*8:]
		start, blockLength := le.Uint32(entry), le.Uint32(entry[4:])
		end := int64(start) + int64(blockLength)
		if int64(start) < previousEnd || blockLength == 0 || blockLength > readerChunkSize+1 || end > size {
			return nil, fmt.Errorf("invalid zlib resource chunk %d", i)
		}
		chunks[i] = resourceChunk{offset + 4 + int64(start), blockLength}
		previousEnd = end
	}
	return chunks, nil
}

func (r *compressedReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative compressed offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := 0
	for n < len(p) && off < r.size {
		count, err := r.readChunks(p[n:], off)
		n += count
		off += int64(count)
		if err != nil {
			return n, err
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// readChunks reads either a run of whole chunks or the rest of the chunk that
// holds off, as far as p has room.
func (r *compressedReader) readChunks(p []byte, off int64) (int, error) {
	index, within := int(off/readerChunkSize), int(off%readerChunkSize)
	if within == 0 {
		// A single chunk goes through the cache, for repeated small reads.
		if run := r.wholeRun(index, len(p)); run > 1 {
			return r.decodeRun(p, index, run)
		}
	}
	data, err := r.chunk(index)
	if err != nil {
		return 0, err
	}
	return copy(p, data[within:]), nil
}

// chunkSize returns the decoded size of the chunk at index.
func (r *compressedReader) chunkSize(index int) int {
	return int(min(readerChunkSize, r.size-int64(index)*readerChunkSize))
}

// wholeRun counts the chunks from index on that one source read can cover and
// that fit whole in room bytes, stopping at one that is already decoded.
func (r *compressedReader) wholeRun(index, room int) int {
	run := 0
	for run < readerRunChunks && index+run < len(r.chunks) {
		next := index + run
		size := r.chunkSize(next)
		if size > room || r.cache.Contains(next) {
			break
		}
		if run > 0 && r.chunks[next].offset != r.chunks[next-1].end() {
			break
		}
		room -= size
		run++
	}
	return run
}

var encodedRuns = sync.Pool{New: func() any { return new([]byte) }}

// decodeRun decodes run chunks from index on into p with one source read. An
// error leaves the chunks before it decoded and counted.
func (r *compressedReader) decodeRun(p []byte, index, run int) (int, error) {
	chunks := r.chunks[index : index+run]
	start := chunks[0].offset
	size := int(chunks[run-1].end() - start)
	buffer := encodedRuns.Get().(*[]byte)
	defer encodedRuns.Put(buffer)
	encoded := slices.Grow((*buffer)[:0], size)[:size]
	*buffer = encoded
	got, readErr := readCount(r.source, encoded, start)
	n := 0
	for i, chunk := range chunks {
		begin, end := int(chunk.offset-start), int(chunk.end()-start)
		if end > got {
			return n, readErr
		}
		// The spare byte, if p has one, belongs to the next chunk to decode.
		next := n + r.chunkSize(index+i)
		dst := p[n:next:min(next+1, len(p))]
		if err := decodeToCaller(dst, encoded[begin:end], r.method); err != nil {
			return n, err
		}
		n = next
	}
	return n, nil
}

var decodedChunks = sync.Pool{New: func() any {
	chunk := make([]byte, readerChunkSize+1)
	return &chunk
}}

// decodeToCaller is decodeBlockInto for a dst of at most one chunk that belongs
// to the caller of ReadAt. The LZVN and LZBITMAP decoders take an untyped
// pointer, for which cgo checks the whole object around dst and panics if that
// holds a Go pointer, as a struct with a buffer in it may. They decode into a
// buffer of our own instead.
func decodeToCaller(dst, data []byte, method uint32) error {
	untyped := method == cmpRsrcLZVN || method == cmpRsrcLZBitmap
	if !untyped || storedBlock(data[0], method) {
		return decodeBlockInto(dst, data, method)
	}
	buffer := decodedChunks.Get().(*[]byte)
	defer decodedChunks.Put(buffer)
	decoded := (*buffer)[:len(dst)]
	if err := decodeBlockInto(decoded, data, method); err != nil {
		return err
	}
	copy(dst, decoded)
	return nil
}

// chunk returns the decoded chunk at index, decoding and caching it on a miss.
func (r *compressedReader) chunk(index int) ([]byte, error) {
	if data, ok := r.cache.Get(index); ok {
		return data, nil
	}
	chunk := r.chunks[index]
	encoded := make([]byte, chunk.length)
	if err := readFull(r.source, encoded, chunk.offset); err != nil {
		return nil, err
	}
	data, err := decodeReaderBlock(encoded, r.chunkSize(index), r.method)
	if err != nil {
		return nil, err
	}
	r.cache.Add(index, data)
	return data, nil
}
