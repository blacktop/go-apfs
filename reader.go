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
	"slices"
	"sort"
	"strings"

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
	readerMaxDecoded     = 64 << 20                    // inline or single-chunk decoded size
	readerMaxCompressed  = 64 << 30                    // decoded size of a resource-compressed file
	readerMaxLink        = 4096                        // symbolic link target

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
	sealSum     func([]byte) []byte
	sealSize    int
	hashedNames bool // directory keys hold a name hash: the volume is case- or normalization-insensitive
	foldNames   bool // ASCII names fold case, in hashes and lookups: the volume is case-insensitive
	cache       *lru.Cache[uint64, *readerBlock]
}

// readerBlock is a cached block. checksummed records whether its object
// checksum verified, so a header-less node cached for a sealed tree is never
// handed to a caller that requires a checksum. sum is its digest using the
// volume's hash algorithm once a sealed parent has asked for it.
type readerBlock struct {
	data        []byte
	checksummed bool
	sum         []byte
}

type record struct{ key, value []byte }

func (r record) object() uint64 { return le.Uint64(r.key) & types.OBJ_ID_MASK }
func (r record) kind() uint64   { return le.Uint64(r.key) >> types.OBJ_TYPE_SHIFT }

// treeID is the object a record sorts under: the whole first key word in the
// physical extent tree, the masked object ID in the file-system tree.
func (r record) treeID(physical bool) uint64 {
	if physical {
		return le.Uint64(r.key)
	}
	return r.object()
}

type readerNode struct {
	flags, level uint16
	records      []record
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
// has 4 KiB blocks and exactly one volume.
func OpenReader(source io.ReaderAt, size int64) (*Reader, error) {
	if size < readerBlockSize {
		return nil, io.ErrUnexpectedEOF
	}
	cache, _ := lru.New[uint64, *readerBlock](readerBlockCache)
	r := &Reader{source: source, size: size, cache: cache}
	container, err := r.block(0)
	if err != nil {
		return nil, err
	}
	if string(container[32:36]) != types.NX_MAGIC || le.Uint32(container[36:]) != readerBlockSize {
		return nil, fmt.Errorf("unsupported APFS container")
	}
	count := uint64(le.Uint32(container[104:]))
	base := le.Uint64(container[112:])
	blocks := uint64(size / readerBlockSize)
	if count > readerMaxCheckpoints || base > blocks || count > blocks-base {
		return nil, fmt.Errorf("unsupported APFS checkpoint area")
	}
	latest := le.Uint64(container[16:])
	candidate := make([]byte, readerBlockSize)
	for i := range count {
		if err := readFull(source, candidate, int64(base+i)*readerBlockSize); err != nil {
			return nil, err
		}
		if xid := le.Uint64(candidate[16:]); string(candidate[32:36]) == types.NX_MAGIC && xid > latest && types.VerifyChecksum(candidate) {
			container, latest = candidate, xid
			candidate = make([]byte, readerBlockSize)
		}
	}
	// size may only be an upper bound, so the container's own block count
	// bounds every later address.
	total := le.Uint64(container[40:])
	if total == 0 || total > blocks {
		return nil, fmt.Errorf("APFS container of %d blocks in an image of %d", total, blocks)
	}
	r.size = int64(total) * readerBlockSize
	volumeOID := le.Uint64(container[184:])
	volumes := 0
	for i := range types.NX_MAX_FILE_SYSTEMS {
		if le.Uint64(container[184+i*8:]) != 0 {
			volumes++
		}
	}
	if volumeOID == 0 || volumes != 1 {
		return nil, fmt.Errorf("expected a single APFS volume, found %d", volumes)
	}
	cmap, err := r.block(le.Uint64(container[160:]))
	if err != nil {
		return nil, err
	}
	address, err := r.mapping(le.Uint64(cmap[48:]), volumeOID, latest)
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
	omap, err := r.block(le.Uint64(volume[128:]))
	if err != nil {
		return nil, err
	}
	r.omap = le.Uint64(omap[48:])
	r.transaction = le.Uint64(omap[16:])
	r.rootOID = le.Uint64(volume[136:])
	r.extentRoot = le.Uint64(volume[1032:])
	incompat := le.Uint64(volume[56:])
	r.sealed = incompat&uint64(types.APFS_INCOMPAT_SEALED_VOLUME) != 0
	r.sealSum, r.sealSize = sealHash(uint32(types.APFS_HASH_DEFAULT))
	if r.sealed {
		integrityOID := le.Uint64(volume[1024:]) // apfs_integrity_meta_oid
		metaAddress, err := r.mapping(r.omap, integrityOID, r.transaction)
		if err != nil {
			return nil, fmt.Errorf("APFS integrity metadata mapping: %w", err)
		}
		meta, err := r.block(metaAddress)
		if err != nil {
			return nil, fmt.Errorf("APFS integrity metadata: %w", err)
		}
		if le.Uint32(meta[24:])&types.OBJECT_TYPE_MASK != uint32(types.OBJECT_TYPE_INTEGRITY_META) ||
			le.Uint32(meta[32:]) < types.INTEGRITY_META_VERSION_1 {
			return nil, fmt.Errorf("invalid APFS integrity metadata object")
		}
		hashType := le.Uint32(meta[40:]) // im_hash_type
		r.sealSum, r.sealSize = sealHash(hashType)
		if r.sealSum == nil {
			return nil, fmt.Errorf("unsupported APFS seal hash type %#x", hashType)
		}
	}

	r.foldNames = incompat&uint64(types.APFS_INCOMPAT_CASE_INSENSITIVE) != 0
	r.hashedNames = r.foldNames || incompat&uint64(types.APFS_INCOMPAT_NORMALIZATION_INSENSITIVE) != 0
	r.root, err = r.mapping(r.omap, r.rootOID, r.transaction)
	if err != nil {
		return nil, err
	}
	return r, nil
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
	n, err := source.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return err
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
func (r *Reader) treeBlock(address uint64, hash []byte) ([]byte, error) {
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
	return block.data, nil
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
		block = &readerBlock{data: data, checksummed: types.VerifyChecksum(data)}
	}
	if !block.checksummed {
		if !headerless || [32]byte(block.data[:32]) != [32]byte{} || le.Uint16(block.data[32:])&nodeNoHeader == 0 {
			return nil, fmt.Errorf("APFS block checksum mismatch at %#x", address)
		}
	}
	if !cached {
		r.cache.Add(address, block)
	}
	return block, nil
}

func parseReaderNode(data []byte) (readerNode, error) {
	var node readerNode
	if len(data) != readerBlockSize {
		return node, fmt.Errorf("invalid APFS node size")
	}
	node.flags = le.Uint16(data[32:])
	node.level = le.Uint16(data[34:])
	records := le.Uint32(data[36:])
	if records > readerMaxNodeRecords {
		return node, fmt.Errorf("invalid APFS node table")
	}
	count := int(records)
	tableOffset := int(le.Uint16(data[40:]))
	tableSize := int(le.Uint16(data[42:]))
	fixed := node.flags&nodeFixedKV != 0
	stride := 8
	if fixed {
		stride = 4
	}
	keyBase := 56 + tableSize
	valueEnd := readerBlockSize
	if node.flags&nodeRoot != 0 {
		valueEnd -= 40
	}
	if (node.level == 0) != (node.flags&nodeLeaf != 0) {
		return node, fmt.Errorf("APFS node level %d disagrees with its leaf flag", node.level)
	}
	if node.level > 0 && count == 0 {
		return node, fmt.Errorf("empty APFS index node")
	}
	if node.level >= readerMaxDepth || tableOffset+count*stride > tableSize || keyBase > valueEnd {
		return node, fmt.Errorf("invalid APFS node table")
	}
	node.records = make([]record, 0, count)
	for i := range count {
		loc := 56 + tableOffset + i*stride
		ko := int(le.Uint16(data[loc:]))
		var ks, vo, vs int
		if fixed {
			ks = 16
			vo = int(le.Uint16(data[loc+2:]))
			vs = 16
			if node.level > 0 {
				vs = 8
			}
		} else {
			ks = int(le.Uint16(data[loc+2:]))
			vo = int(le.Uint16(data[loc+4:]))
			vs = int(le.Uint16(data[loc+6:]))
		}
		if ks < 8 || ko+ks > valueEnd-keyBase || vo > valueEnd-keyBase || vs > vo {
			return node, fmt.Errorf("invalid APFS record bounds")
		}
		node.records = append(node.records, record{data[keyBase+ko : keyBase+ko+ks], data[valueEnd-vo : valueEnd-vo+vs]})
	}
	return node, nil
}

func (r *Reader) mapping(root, object, transaction uint64) (uint64, error) {
	for range readerMaxDepth {
		data, err := r.block(root)
		if err != nil {
			return 0, err
		}
		node, err := parseReaderNode(data)
		if err != nil {
			return 0, err
		}
		selected := -1
		for i, rec := range node.records {
			if len(rec.key) < 16 || len(rec.value) < 8 {
				return 0, fmt.Errorf("short APFS mapping")
			}
			oid, xid := le.Uint64(rec.key), le.Uint64(rec.key[8:])
			if oid > object || (oid == object && xid > transaction) {
				break
			}
			selected = i
		}
		if selected < 0 {
			return 0, fmt.Errorf("missing APFS mapping %#x", object)
		}
		rec := node.records[selected]
		if node.level == 0 {
			if len(rec.value) < 16 || le.Uint64(rec.key) != object || le.Uint32(rec.value)&uint32(types.OMAP_VAL_DELETED) != 0 {
				return 0, fmt.Errorf("deleted or missing APFS mapping")
			}
			return le.Uint64(rec.value[8:]), nil
		}
		root = le.Uint64(rec.value)
	}
	return 0, fmt.Errorf("APFS map depth exceeded")
}

func (r *Reader) records(object uint64, physical bool) ([]record, error) {
	root := r.root
	if physical {
		root = r.extentRoot
	}
	return r.collect(nil, root, objectMatch(object, physical), physical, map[uint64]bool{}, 0, nil)
}

// objectMatch orders a key against the records of object for collect.
func objectMatch(object uint64, physical bool) func(record) int {
	return func(rec record) int { return cmp.Compare(rec.treeID(physical), object) }
}

// kindOrder orders a file-system key against the records of object of one
// kind, since file-system keys sort by object and then kind.
func kindOrder(rec record, object, kind uint64) int {
	return cmp.Or(cmp.Compare(rec.object(), object), cmp.Compare(rec.kind(), kind))
}

// collect appends the records under the node at address for which match
// returns 0 to result. match orders a key against the wanted range: negative
// if the key sorts before it, positive if after. It is the one descent for
// both the file-system tree and the file-extent tree; physical selects the
// extent tree's direct child addresses. A range with no records yields none,
// without an error.
func (r *Reader) collect(result []record, address uint64, match func(record) int, physical bool, visited map[uint64]bool, depth int, hash []byte) ([]record, error) {
	if depth >= readerMaxDepth || len(visited) >= readerMaxNodes || visited[address] {
		return nil, fmt.Errorf("APFS tree cycle or traversal limit")
	}
	visited[address] = true
	data, err := r.treeBlock(address, hash)
	if err != nil {
		return nil, err
	}
	node, err := parseReaderNode(data)
	if err != nil {
		return nil, err
	}
	if node.level == 0 {
		for _, rec := range node.records {
			if match(rec) == 0 {
				result = append(result, rec)
			}
		}
		if len(result) > readerMaxRecords {
			return nil, fmt.Errorf("APFS tree range exceeds the record limit")
		}
		return result, nil
	}
	// An index record's key is the first key of its child, so child i may
	// hold the range unless its key sorts after the range or the next key
	// sorts before it.
	order := match(node.records[0])
	for i, rec := range node.records {
		if order > 0 {
			break
		}
		next := 1 // past the range, as if a key followed the last
		if i+1 < len(node.records) {
			next = match(node.records[i+1])
		}
		if order = next; next < 0 {
			continue
		}
		if len(rec.value) < 8 {
			return nil, fmt.Errorf("short APFS child")
		}
		child := le.Uint64(rec.value)
		var childHash []byte
		if !physical {
			if node.flags&nodeHashed != 0 {
				if len(rec.value) < 8+r.sealSize || child > ^uint64(0)-r.rootOID {
					return nil, fmt.Errorf("invalid sealed child")
				}
				child += r.rootOID
				childHash = rec.value[8 : 8+r.sealSize]
			}
			child, err = r.mapping(r.omap, child, r.transaction)
			if err != nil {
				return nil, err
			}
		}
		result, err = r.collect(result, child, match, physical, visited, depth+1, childHash)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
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
	// A hashed directory record sorts next by hash and name. A record of dir
	// too short to hold a hash matches, so that scanDirRecords reports it.
	match := func(rec record) int {
		if c := kindOrder(rec, dir, kindDirRec); c != 0 || !hashed || len(rec.key) < 12 {
			return c
		}
		return cmp.Compare(le.Uint32(rec.key[8:])&types.J_DREC_HASH_MASK, hash)
	}
	return r.collect(nil, r.root, match, false, map[uint64]bool{}, 0, nil)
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
	records, err := r.collect(nil, r.root, match, false, map[uint64]bool{}, 0, nil)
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

type readerExtent struct{ logical, physical, length uint64 }

// parseExtent decodes a file-extent record; the file-system tree and the
// physical extent tree share this layout.
func parseExtent(rec record) (readerExtent, error) {
	if len(rec.key) < 16 || len(rec.value) < 16 {
		return readerExtent{}, io.ErrUnexpectedEOF
	}
	return readerExtent{le.Uint64(rec.key[8:]), le.Uint64(rec.value[8:]), le.Uint64(rec.value) & types.J_FILE_EXTENT_LEN_MASK}, nil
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
		extent, err := parseExtent(rec)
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
	for _, e := range extents {
		if e.logical != position || e.length == 0 || e.physical > uint64(r.size/readerBlockSize) || e.length > uint64(r.size)-e.physical*readerBlockSize || e.length > ^uint64(0)-position {
			return nil, fmt.Errorf("invalid or sparse APFS extent")
		}
		position += e.length
	}
	if size > position || size > uint64(r.size) {
		return nil, fmt.Errorf("incomplete APFS extents")
	}
	return &File{ReaderAt: &extentReader{r.source, extents, int64(size)}, Size: int64(size)}, nil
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
	want := min(int64(len(p)), r.size-off)
	var n int64
	first := sort.Search(len(r.extents), func(i int) bool {
		return r.extents[i].logical+r.extents[i].length > uint64(off)
	})
	for _, e := range r.extents[first:] {
		if n == want {
			break
		}
		within := uint64(off) - e.logical
		length := int64(min(uint64(want-n), e.length-within))
		count, err := r.source.ReadAt(p[n:n+length], int64(e.physical*readerBlockSize+within))
		n += int64(count)
		off += int64(count)
		if int64(count) < length {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return int(n), err
		}
	}
	if n < int64(len(p)) {
		return int(n), io.EOF
	}
	return int(n), nil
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
	size := int(le.Uint16(rec.value[2:]))
	if length > len(rec.key)-10 || size > len(rec.value)-4 {
		return "", nil, io.ErrUnexpectedEOF
	}
	name := strings.TrimSuffix(string(rec.key[10:10+length]), "\x00")
	return name, &xattr{le.Uint16(rec.value), rec.value[4 : 4+size]}, nil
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
// reading it from its data stream when it is not embedded in the record.
func (r *Reader) xattrValue(x *xattr, limit int64) ([]byte, error) {
	if x.flags&xattrEmbedded != 0 {
		return x.data, nil
	}
	if x.flags&xattrStream == 0 {
		return nil, fmt.Errorf("APFS extended attribute has no data")
	}
	stream, err := r.streamFile(x)
	if err != nil {
		return nil, err
	}
	if stream.Size > limit {
		return nil, fmt.Errorf("APFS extended attribute exceeds limit")
	}
	value := make([]byte, stream.Size)
	if err := readFull(stream, value, 0); err != nil {
		return nil, err
	}
	return value, nil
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

// OpenFileID opens the file with inode number id. It supports plain files and
// decmpfs-compressed files (zlib, LZVN, LZFSE, LZBITMAP and uncompressed inline;
// zlib, LZVN, LZFSE and LZBITMAP in the resource fork), and rejects sparse files. An
// id without an inode record is an error.
func (r *Reader) OpenFileID(id uint64) (*File, error) {
	records, err := r.records(id, false)
	if err != nil {
		return nil, err
	}
	var inode []byte
	var compression, resource *xattr
	var extents []readerExtent
	for _, rec := range records {
		switch rec.kind() {
		case kindInode:
			inode = rec.value
		case kindXattr:
			name, value, err := parseXattr(rec)
			if err != nil {
				return nil, err
			}
			switch name {
			case types.XATTR_DECMPFS_EA_NAME:
				compression = value
			case types.XATTR_RESOURCEFORK_EA_NAME:
				resource = value
			}
		case kindFileExtent:
			extent, err := parseExtent(rec)
			if err != nil {
				return nil, err
			}
			extents = append(extents, extent)
		}
	}
	info, err := inodeInfo(inode)
	if err != nil {
		return nil, err
	}
	var file *File
	if compression != nil {
		// A stream-stored header carries an inline payload too large to embed.
		header, err := r.xattrValue(compression, 16+1+readerMaxDecoded)
		if err != nil {
			return nil, err
		}
		file, err = r.openCompressed(header, resource)
		if err != nil {
			return nil, err
		}
	} else {
		size, err := dstreamSize(inode)
		if err != nil {
			return nil, err
		}
		// Extents are keyed by the data stream's private ID. The records found
		// under the inode number are that stream's only when the two are equal.
		if private := le.Uint64(inode[8:]); size == 0 {
			extents = nil
		} else if private != id || (len(extents) == 0 && r.extentRoot != 0) {
			extents, err = r.extents(private)
			if err != nil {
				return nil, err
			}
		}
		file, err = r.extentFile(extents, size)
		if err != nil {
			return nil, err
		}
	}
	file.Info = info
	return file, nil
}

// openCompressed opens a decmpfs file whose payload is either inline in the
// header attribute or chunked in the resource fork.
func (r *Reader) openCompressed(header []byte, resource *xattr) (*File, error) {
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
	}
	if resource != nil && resource.flags&xattrStream == 0 {
		return nil, fmt.Errorf("embedded resource fork unsupported")
	}
	if resource == nil || len(resource.data) < 48 {
		return nil, fmt.Errorf("missing APFS resource stream")
	}
	fork, err := r.streamFile(resource)
	if err != nil {
		return nil, err
	}
	return newCompressedFile(fork, size, method)
}

func decodeInline(data []byte, size uint64, method uint32) ([]byte, error) {
	if size > readerMaxDecoded {
		return nil, fmt.Errorf("inline APFS file exceeds limit")
	}
	// The codec attribute methods hold one block in the resource-chunk format.
	switch method {
	case cmpAttrLZVN:
		return decodeReaderBlock(data, int(size), cmpRsrcLZVN)
	case cmpAttrLZFSE:
		return decodeReaderBlock(data, int(size), cmpRsrcLZFSE)
	case cmpAttrLZBitmap:
		return decodeReaderBlock(data, int(size), cmpRsrcLZBitmap)
	}
	if len(data) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	var result []byte
	switch {
	case method == cmpAttrUncompressed, method == cmpAttrZlib && data[0]&15 == 15:
		result = bytes.Clone(data[1:])
	case method == cmpAttrZlib:
		zr, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		result, err = io.ReadAll(io.LimitReader(zr, int64(size)+1))
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported inline compression %d", method)
	}
	if uint64(len(result)) != size {
		return nil, fmt.Errorf("inline decoded size mismatch")
	}
	return result, nil
}

// decodeReaderBlock decodes one resource-format block, which is either stored
// behind a one-byte marker or compressed with the method's codec.
func decodeReaderBlock(data []byte, size int, method uint32) ([]byte, error) {
	if len(data) == 0 || size < 0 || size > readerMaxDecoded {
		return nil, fmt.Errorf("invalid APFS compressed block")
	}
	switch method {
	case cmpRsrcZlib:
		return decodeInline(data, uint64(size), cmpAttrZlib)
	case cmpRsrcLZVN:
		if data[0] == 6 {
			return storedBlock(data, size)
		}
		result := make([]byte, size+1)
		if n := lzfse.DecodeLZVNBuffer(data, result); n != uint(size) {
			return nil, fmt.Errorf("LZVN size mismatch")
		}
		return result[:size], nil
	case cmpRsrcLZFSE:
		if data[0] != 0x62 {
			return storedBlock(data, size)
		}
		result := make([]byte, size+1)
		if n := lzfse.DecodeBufferInto(data, result); n != size {
			return nil, fmt.Errorf("LZFSE size mismatch")
		}
		return result[:size], nil
	case cmpRsrcLZBitmap:
		if data[0] == 0xff {
			return storedBlock(data, size)
		}
		result := make([]byte, size)
		status, n := lzfse.LzBitMapDecompressLen(data, result)
		if status != 0 {
			return nil, fmt.Errorf("LZBITMAP status %d", status)
		}
		if n != size {
			return nil, fmt.Errorf("LZBITMAP size mismatch")
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unsupported APFS resource compression %d", method)
	}
}

// storedBlock returns the payload of an uncompressed block, minus its marker.
func storedBlock(data []byte, size int) ([]byte, error) {
	if len(data)-1 != size {
		return nil, fmt.Errorf("APFS decoded size mismatch")
	}
	return bytes.Clone(data[1:]), nil
}

type resourceChunk struct {
	offset int64 // from the start of the fork
	length uint32
}

type compressedReader struct {
	source *File
	chunks []resourceChunk
	size   int64
	method uint32
	cache  *lru.Cache[int, []byte]
}

func newCompressedFile(source *File, size uint64, method uint32) (*File, error) {
	if size == 0 || size > readerMaxCompressed {
		return nil, fmt.Errorf("resource-compressed size %d out of range", size)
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
		return nil, fmt.Errorf("unsupported resource compression %d", method)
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
		data, err := r.chunk(int(off / readerChunkSize))
		if err != nil {
			return n, err
		}
		count := copy(p[n:], data[off%readerChunkSize:])
		n += count
		off += int64(count)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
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
	size := min(int64(readerChunkSize), r.size-int64(index)*readerChunkSize)
	data, err := decodeReaderBlock(encoded, int(size), r.method)
	if err != nil {
		return nil, err
	}
	r.cache.Add(index, data)
	return data, nil
}
