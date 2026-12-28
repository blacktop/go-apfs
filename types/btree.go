package types

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	lru "github.com/hashicorp/golang-lru/v2"
)

const (
	/** B-Tree Table of Contents Constants **/
	BTREE_TOC_ENTRY_INCREMENT  = 8
	BTREE_TOC_ENTRY_MAX_UNUSED = (2 * BTREE_TOC_ENTRY_INCREMENT)

	/** B-Tree Node Constants **/
	BTREE_NODE_SIZE_DEFAULT    = 4096 // = 4 Ki
	BTREE_NODE_MIN_ENTRY_COUNT = 4
)

type btreeInfoFixedFlags uint32

const (
	/** B-Tree Flags **/
	BTREE_UINT64_KEYS       btreeInfoFixedFlags = 0x00000001 // Code that works with the B-tree should enable optimizations to make comparison of keys fast.
	BTREE_SEQUENTIAL_INSERT btreeInfoFixedFlags = 0x00000002 // Code that works with the B-tree should enable optimizations to keep the B-tree compact during sequential insertion of entries.
	BTREE_ALLOW_GHOSTS      btreeInfoFixedFlags = 0x00000004 // The table of contents is allowed to contain keys that have no corresponding value.
	BTREE_EPHEMERAL         btreeInfoFixedFlags = 0x00000008 // The nodes in the B-tree use ephemeral object identifiers to link to child nodes.
	BTREE_PHYSICAL          btreeInfoFixedFlags = 0x00000010 // The nodes in the B-tree use physical object identifiers to link to child nodes.
	BTREE_NONPERSISTENT     btreeInfoFixedFlags = 0x00000020 // The B-tree isnʼt persisted across unmounting.
	BTREE_KV_NONALIGNED     btreeInfoFixedFlags = 0x00000040 // The keys and values in the B-tree arenʼt required to be aligned to eight-byte boundaries.
	BTREE_HASHED            btreeInfoFixedFlags = 0x00000080 // The nonleaf nodes of this B-tree store a hash of their child nodes.
	BTREE_NOHEADER          btreeInfoFixedFlags = 0x00000100 // The nodes of this B-tree are stored without object headers.
)

type btreeNodeFlag uint16

const (
	/** B-Tree Node Flags **/
	BTNODE_ROOT btreeNodeFlag = 0x0001
	BTNODE_LEAF btreeNodeFlag = 0x0002

	BTNODE_FIXED_KV_SIZE btreeNodeFlag = 0x0004
	BTNODE_HASHED        btreeNodeFlag = 0x0008
	BTNODE_NOHEADER      btreeNodeFlag = 0x0010

	BTNODE_CHECK_KOFF_INVAL btreeNodeFlag = 0x8000
)

type nloc_t struct {
	Off uint16
	Len uint16
}

// KVLocT is a kvloc_t struct
type KVLocT struct {
	Key nloc_t
	Val nloc_t
}

// KVOffT is a kvoff_t struct
type KVOffT struct {
	Key uint16
	Val uint16
}

// BTreeInfoFixedT is a btree_info_fixed_t struct
type BTreeInfoFixedT struct {
	Flags    btreeInfoFixedFlags
	NodeSize uint32
	KeySize  uint32
	ValSize  uint32
}

// BTreeInfoT is a btree_info_t struct
type BTreeInfoT struct {
	Fixed      BTreeInfoFixedT
	LongestKey uint32
	LongestVal uint32
	KeyCount   uint64
	NodeCount  uint64
}

const BTREE_NODE_HASH_SIZE_MAX = 64

// BTreeNodeIndexNodeValT is a btn_index_node_val_t
type BTreeNodeIndexNodeValT struct {
	ChildOid  OidT
	ChildHash [32]byte //BTREE_NODE_HASH_SIZE_MAX=64 acc to spec, but in reality appears to be max size of hash type used! 32 seen // FIXME: what?
	// ChildHash [BTREE_NODE_HASH_SIZE_MAX]byte
}

func (v BTreeNodeIndexNodeValT) String() string {
	return fmt.Sprintf("child_oid=%#x, child_hash=%s", v.ChildOid, hex.EncodeToString(v.ChildHash[:]))
}

// OMapEntry is a omap_entry_t struct
// Custom data structure used to store the key and value of an object map entry
// together.
type OMapEntry struct {
	Key OMapKey
	Val OMapVal
}

/**
 * Custom data structure used to store a full file-system record (i.e. a single
 * key–value pair from a file-system root tree) alongside each other for easier
 * data access and manipulation.
 *
 * One can make use of an instance of this datatype by determining the strctures
 * contained within its `data` field by appealing to the `obj_id_and_type` field
 * of the `j_key_t` structure for the record, which is guaranteed to exist and
 * start at `data[0]`. That is, a pointer to this instance of `j_key_t` can be
 * obtained with `j_key_t* record_header = record->data`, where `record` is an
 * instance of this type, `j_rec_t`.
 *
 * key_len: Length of the file-system record's key-part, in bytes.
 *
 * val_len: Length of the file-system record's value-part, in bytes.
 *
 * data:    Array of `key_len + val_len` bytes of data, of which,
 *          index `0` through `key_len - 1` (inclusive) contain the
 *          key-part data, and index `key_len` through `key_len + val_len - 1`
 *          (inclusive) contain the value-part data.
 */
type JRecT struct {
	KeyLen uint16
	ValLen uint16
	Data   []byte
}

// BTreeNodePhysT is a btree_node_phys_t struct
type BTreeNodePhysT struct {
	// Obj         ObjPhysT
	Flags       btreeNodeFlag
	Level       uint16
	Nkeys       uint32
	TableSpace  nloc_t
	FreeSpace   nloc_t
	KeyFreeList nloc_t
	ValFreeList nloc_t
	// Data        []uint64
}

type block struct {
	Addr uint64
	Size uint64
	Data []byte

	r *bytes.Reader
}

// BTreeNodePhys is a btree_node_phys_t struct with data array
type BTreeNodePhys struct {
	BTreeNodePhysT
	Entries []any
	Parent  *BTreeNodePhys
	Info    *BTreeInfoT

	subtype objType
	sealed  bool

	RootOid OidT

	// nodeCache caches decoded child nodes by physical block address so
	// repeated traversals skip re-reading, re-verifying, and re-decoding
	// the same nodes. nil disables caching. It belongs to the root node it
	// was enabled on; copies of the root made elsewhere do not share it.
	// Cached nodes are never mutated, so concurrent readers are safe.
	// Assumes the backing device is immutable.
	nodeCache *lru.Cache[uint64, BTreeNodePhys]

	block
}

func (n *BTreeNodePhys) IsRoot() bool {
	return (n.Flags & BTNODE_ROOT) != 0
}

func (n *BTreeNodePhys) IsLeaf() bool {
	return (n.Flags & BTNODE_LEAF) != 0
}

func (n *BTreeNodePhys) FixedKvSize() bool {
	return (n.Flags & BTNODE_FIXED_KV_SIZE) != 0
}
func (n *BTreeNodePhys) Hashed() bool {
	return (n.Flags & BTNODE_HASHED) != 0
}

func (n *BTreeNodePhys) treeHashed() bool {
	return n.Info != nil && n.Info.Fixed.Flags&BTREE_HASHED != 0
}

// ReadFextNodeEntry reads a fext node entry from reader
func (n *BTreeNodePhys) ReadFextNodeEntry(r *bytes.Reader) error {
	var fent FextNodeEntry
	var keyOffset uint16
	var valOffset uint16

	if n.FixedKvSize() {
		var off KVOffT
		if err := binary.Read(r, binary.LittleEndian, &off); err != nil {
			return fmt.Errorf("failed to read offsets: %v", err)
		}
		keyOffset = off.Key
		valOffset = off.Val
		fent.Offset = off
	} else {
		var off KVLocT
		if err := binary.Read(r, binary.LittleEndian, &off); err != nil {
			return fmt.Errorf("failed to read offsets: %v", err)
		}
		keyOffset = off.Key.Off
		valOffset = off.Val.Off
		fent.Offset = off
	}

	pos, _ := r.Seek(0, io.SeekCurrent)

	r.Seek(int64(keyOffset+n.TableSpace.Len+56), io.SeekStart) // key

	if err := binary.Read(r, binary.LittleEndian, &fent.Key); err != nil {
		return fmt.Errorf("failed to read %T: %v", fent.Key, err)
	}

	if valOffset != 0xFFFF {
		r.Seek(int64(BLOCK_SIZE-uint64(valOffset)-40*uint64(n.Flags&1)), io.SeekStart) // val
		if err := binary.Read(r, binary.LittleEndian, &fent.Val); err != nil {
			return fmt.Errorf("failed to read %T: %v", fent.Val, err)
		}
	}

	n.Entries = append(n.Entries, fent)

	r.Seek(pos, io.SeekStart) // reset reader to right after we read the offsets

	return nil
}

// ReadSpacemanFreeQueueNodeEntry reads a spaceman free queue node entry from reader
func (n *BTreeNodePhys) ReadSpacemanFreeQueueNodeEntry(r *bytes.Reader) error {
	var sent SpacemanFreeQueueNodeEntry
	var keyOffset uint16
	var valOffset uint16

	if n.FixedKvSize() {
		var off KVOffT
		if err := binary.Read(r, binary.LittleEndian, &off); err != nil {
			return fmt.Errorf("failed to read offsets: %v", err)
		}
		keyOffset = off.Key
		valOffset = off.Val
		sent.Offset = off
	} else {
		var off KVLocT
		if err := binary.Read(r, binary.LittleEndian, &off); err != nil {
			return fmt.Errorf("failed to read offsets: %v", err)
		}
		keyOffset = off.Key.Off
		valOffset = off.Val.Off
		sent.Offset = off
	}

	pos, _ := r.Seek(0, io.SeekCurrent)

	r.Seek(int64(keyOffset+n.TableSpace.Len+56), io.SeekStart) // key

	if err := binary.Read(r, binary.LittleEndian, &sent.Key); err != nil {
		return fmt.Errorf("failed to read %T: %v", sent.Key, err)
	}

	if valOffset != 0xFFFF {
		r.Seek(int64(BLOCK_SIZE-uint64(valOffset)-40*uint64(n.Flags&1)), io.SeekStart) // val
		if err := binary.Read(r, binary.LittleEndian, &sent.Val); err != nil {
			return fmt.Errorf("failed to read %T: %v", sent.Val, err)
		}
	}

	n.Entries = append(n.Entries, sent)

	r.Seek(pos, io.SeekStart) // reset reader to right after we read the offsets

	return nil
}

// ReadOMapNodeEntry reads a omap node entry from reader
func (n *BTreeNodePhys) ReadOMapNodeEntry(r *bytes.Reader) error {
	var oent OMapNodeEntry
	var keyOffset uint16
	var valOffset uint16

	if n.FixedKvSize() {
		var off KVOffT
		if err := binary.Read(r, binary.LittleEndian, &off); err != nil {
			return fmt.Errorf("failed to read offsets: %v", err)
		}
		keyOffset = off.Key
		valOffset = off.Val
		oent.Offset = off
	} else {
		var off KVLocT
		if err := binary.Read(r, binary.LittleEndian, &off); err != nil {
			return fmt.Errorf("failed to read offsets: %v", err)
		}
		keyOffset = off.Key.Off
		valOffset = off.Val.Off
		oent.Offset = off
	}

	pos, _ := r.Seek(0, io.SeekCurrent)

	r.Seek(int64(keyOffset+n.TableSpace.Len+56), io.SeekStart) // key

	if err := binary.Read(r, binary.LittleEndian, &oent.Key); err != nil {
		return fmt.Errorf("failed to read omap_key_t: %v", err)
	}

	r.Seek(int64(BLOCK_SIZE-uint64(valOffset)-40*uint64(n.Flags&1)), io.SeekStart) // val

	if n.Level > 0 {
		if err := binary.Read(r, binary.LittleEndian, &oent.PAddr); err != nil {
			return fmt.Errorf("failed to read paddr_t: %v", err)
		}
	} else {
		if err := binary.Read(r, binary.LittleEndian, &oent.Val); err != nil {
			return fmt.Errorf("failed to read omap_key_t: %v", err)
		}
	}

	n.Entries = append(n.Entries, oent)

	r.Seek(pos, io.SeekStart) // reset reader to right after we read the offsets

	return nil
}

// ReadNodeEntry reads a node entry from reader
func (n *BTreeNodePhys) ReadNodeEntry(r *bytes.Reader) error {

	var nent NodeEntry
	var keyOffset uint16
	var valOffset uint16

	if n.FixedKvSize() {
		var off KVOffT
		if err := binary.Read(r, binary.LittleEndian, &off); err != nil {
			return fmt.Errorf("failed to read offsets: %v", err)
		}
		keyOffset = off.Key
		valOffset = off.Val
		nent.Offset = off
	} else {
		var off KVLocT
		if err := binary.Read(r, binary.LittleEndian, &off); err != nil {
			return fmt.Errorf("failed to read offsets: %v", err)
		}
		keyOffset = off.Key.Off
		valOffset = off.Val.Off
		nent.Offset = off
	}

	pos, _ := r.Seek(0, io.SeekCurrent)

	r.Seek(int64(keyOffset+n.TableSpace.Len+56), io.SeekStart) // key

	if err := binary.Read(r, binary.LittleEndian, &nent.Hdr); err != nil {
		return fmt.Errorf("failed to read j_key_t: %v", err)
	}

	switch nent.Hdr.GetType() {
	case APFS_TYPE_SNAP_METADATA:
	case APFS_TYPE_EXTENT:
	case APFS_TYPE_INODE:
	case APFS_TYPE_XATTR:
		var k JXattrKeyT
		if err := binary.Read(r, binary.LittleEndian, &k.NameLen); err != nil {
			return fmt.Errorf("failed to read %T: %v", k, err)
		}
		n := make([]byte, k.NameLen)
		if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
			return fmt.Errorf("failed to read %T: %v", k, err)
		}
		k.Name = strings.Trim(string(n[:]), "\x00")
		nent.Key = k
	case APFS_TYPE_SIBLING_LINK:
		var k SiblingKeyT
		if err := binary.Read(r, binary.LittleEndian, &k); err != nil {
			return fmt.Errorf("failed to read %T: %v", k, err)
		}
		nent.Key = k
	case APFS_TYPE_DSTREAM_ID:
	case APFS_TYPE_CRYPTO_STATE:
	case APFS_TYPE_FILE_EXTENT:
		var k JFileExtentKeyT
		if err := binary.Read(r, binary.LittleEndian, &k); err != nil {
			return fmt.Errorf("failed to read %T: %v", k, err)
		}
		nent.Key = k
	case APFS_TYPE_DIR_REC:
		var k JDrecHashedKeyT
		if err := binary.Read(r, binary.LittleEndian, &k.NameLenAndHash); err != nil {
			return fmt.Errorf("failed to read %T: %v", k, err)
		}
		n := make([]byte, k.Length())
		if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
			return fmt.Errorf("failed to read %T: %v", k, err)
		}
		k.Name = strings.Trim(string(n[:]), "\x00")
		nent.Key = k
	case APFS_TYPE_DIR_STATS:
	case APFS_TYPE_SNAP_NAME:
		var k j_snap_name_key_t
		if err := binary.Read(r, binary.LittleEndian, &k.NameLen); err != nil {
			return fmt.Errorf("failed to read %T: %v", k, err)
		}
		n := make([]byte, k.NameLen)
		if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
			return fmt.Errorf("failed to read %T: %v", k, err)
		}
		k.Name = strings.Trim(string(n[:]), "\x00")
		nent.Key = k
	case APFS_TYPE_SIBLING_MAP:
	case APFS_TYPE_FILE_INFO:
		var k j_file_info_key_t
		if err := binary.Read(r, binary.LittleEndian, &k); err != nil {
			return fmt.Errorf("failed to read %T: %v", k, err)
		}
		nent.Key = k
	default:
		return fmt.Errorf("got unsupported APFS type %s", nent.Hdr.GetType())
	}

	r.Seek(int64(BLOCK_SIZE-uint64(valOffset)-40*uint64(n.Flags&1)), io.SeekStart) // val

	if n.Level > 0 {
		switch nent.Hdr.GetType() {
		case APFS_TYPE_SNAP_METADATA:
		case APFS_TYPE_SNAP_NAME:
		case APFS_TYPE_EXTENT:
			if err := binary.Read(r, binary.LittleEndian, &nent.PAddr); err != nil {
				return fmt.Errorf("failed to read paddr_t: %v", err)
			}
			// TODO: make sure to read Obj for paddr later
		case APFS_TYPE_INODE:
			fallthrough
		case APFS_TYPE_XATTR:
			fallthrough
		case APFS_TYPE_SIBLING_LINK:
			fallthrough
		case APFS_TYPE_DSTREAM_ID:
			fallthrough
		case APFS_TYPE_CRYPTO_STATE:
			fallthrough
		case APFS_TYPE_FILE_EXTENT:
			fallthrough
		case APFS_TYPE_DIR_REC:
			fallthrough
		case APFS_TYPE_DIR_STATS:
			fallthrough
		case APFS_TYPE_SIBLING_MAP:
			fallthrough
		case APFS_TYPE_FILE_INFO:
			if n.Hashed() {
				var v BTreeNodeIndexNodeValT
				if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
					return fmt.Errorf("failed to read paddr_t: %v", err)
				}
				nent.Val = v
			} else {
				var v uint64
				if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
					return fmt.Errorf("failed to read uint64: %v", err)
				}
				nent.Val = v
			}
		default:
			return fmt.Errorf("got unsupported APFS type %s", nent.Hdr.GetType())
		}
	} else {
		switch nent.Hdr.GetType() {
		case APFS_TYPE_SNAP_METADATA:
			var v j_snap_metadata_val
			if err := binary.Read(r, binary.LittleEndian, &v.j_snap_metadata_val_t); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			n := make([]byte, v.NameLen)
			if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			v.Name = strings.Trim(string(n[:]), "\x00")
			nent.Val = v
		case APFS_TYPE_EXTENT:
			var v j_phys_ext_val_t
			if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			nent.Val = v
		case APFS_TYPE_INODE:
			var v JInodeVal
			if err := binary.Read(r, binary.LittleEndian, &v.j_inode_val_t); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			if nent.Offset.(KVLocT).Val.Len != uint16(binary.Size(j_inode_val_t{})) {
				if err := binary.Read(r, binary.LittleEndian, &v.blob.xf_blob_t); err != nil {
					return fmt.Errorf("failed to read %T: %v", v.blob, err)
				}
				hdrs := make([]x_field_t, v.blob.XfNumExts)
				if err := binary.Read(r, binary.LittleEndian, &hdrs); err != nil {
					return fmt.Errorf("failed to read %T: %v", hdrs, err)
				}
				for _, hdr := range hdrs {
					switch hdr.XType {
					case INO_EXT_TYPE_SNAP_XID:
						var snapXID XidT
						if err := binary.Read(r, binary.LittleEndian, &snapXID); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", snapXID, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     snapXID,
						})
					case INO_EXT_TYPE_DELTA_TREE_OID:
						var dtreeOID OidT
						if err := binary.Read(r, binary.LittleEndian, &dtreeOID); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", dtreeOID, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     dtreeOID,
						})
					case INO_EXT_TYPE_DOCUMENT_ID:
						var docID uint32
						if err := binary.Read(r, binary.LittleEndian, &docID); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", docID, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     docID,
						})
					case INO_EXT_TYPE_NAME:
						n := make([]byte, hdr.XSize)
						if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", n, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     strings.Trim(string(n[:]), "\x00"),
						})
					case INO_EXT_TYPE_PREV_FSIZE:
						var size uint64
						if err := binary.Read(r, binary.LittleEndian, &size); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", size, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     size,
						})
					case INO_EXT_TYPE_DSTREAM:
						var dstream JDstreamT
						if err := binary.Read(r, binary.LittleEndian, &dstream); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", dstream, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     dstream,
						})
					case INO_EXT_TYPE_DIR_STATS_KEY:
						var dirStats j_dir_stats_val_t
						if err := binary.Read(r, binary.LittleEndian, &dirStats); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", dirStats, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     dirStats,
						})
					case INO_EXT_TYPE_FS_UUID:
						var uuid UUID
						if err := binary.Read(r, binary.LittleEndian, &uuid); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", uuid, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     uuid,
						})
					case INO_EXT_TYPE_SPARSE_BYTES:
						var bs uint64
						if err := binary.Read(r, binary.LittleEndian, &bs); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", bs, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     bs,
						})
					case INO_EXT_TYPE_RDEV:
						var rdev uint32
						if err := binary.Read(r, binary.LittleEndian, &rdev); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", rdev, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     rdev,
						})
					case INO_EXT_TYPE_ORIG_SYNC_ROOT_ID:
						var inodeNum uint64
						if err := binary.Read(r, binary.LittleEndian, &inodeNum); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", inodeNum, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     inodeNum,
						})
					case INO_EXT_TYPE_RESERVED_6:
						fallthrough
					case INO_EXT_TYPE_RESERVED_9:
						fallthrough
					case INO_EXT_TYPE_RESERVED_12:
						fallthrough
					case INO_EXT_TYPE_FINDER_INFO:
						fallthrough
					case INO_EXT_TYPE_PURGEABLE_FLAGS:
						fallthrough
					default:
						dat := make([]byte, hdr.XSize)
						if err := binary.Read(r, binary.LittleEndian, &dat); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", n, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     dat,
						})
					}
					if ((8 - hdr.XSize) % 8) > 0 {
						r.Seek(int64((8-hdr.XSize)%8), io.SeekCurrent) // 8 byte align
					}
				}
			}
			nent.Val = v
		case APFS_TYPE_XATTR:
			var v JXattrValT
			if err := binary.Read(r, binary.LittleEndian, &v.Flags); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			if err := binary.Read(r, binary.LittleEndian, &v.DataLen); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			if v.Flags.DataEmbedded() {
				dat := make([]byte, v.DataLen)
				if err := binary.Read(r, binary.LittleEndian, &dat); err != nil {
					return fmt.Errorf("failed to read %T: %v", v, err)
				}
				v.Data = dat
			} else {
				var val JXattrDstreamT
				if err := binary.Read(r, binary.LittleEndian, &val); err != nil {
					return fmt.Errorf("failed to read %T: %v", v, err)
				}
				v.Data = val
			}
			nent.Val = v
		case APFS_TYPE_SIBLING_LINK:
			var v SiblingValT
			if err := binary.Read(r, binary.LittleEndian, &v.ParentID); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			if err := binary.Read(r, binary.LittleEndian, &v.NameLen); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			n := make([]byte, v.NameLen)
			if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			v.Name = strings.Trim(string(n[:]), "\x00")
			nent.Val = v
		case APFS_TYPE_DSTREAM_ID:
			var v j_dstream_id_val_t
			if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			nent.Val = v
		case APFS_TYPE_CRYPTO_STATE:
			var v j_crypto_val_t
			if err := binary.Read(r, binary.LittleEndian, &v.RefCount); err != nil {
				return fmt.Errorf("failed to read %T RefCount: %v", v, err)
			}
			if err := binary.Read(r, binary.LittleEndian, &v.State.wrapped_crypto_state_t); err != nil {
				return fmt.Errorf("failed to read %T wrapped_crypto_state_t: %v", v, err)
			}
			v.State.PersistentKey = make([]byte, v.State.KeyLen)
			if err := binary.Read(r, binary.LittleEndian, &v.State.PersistentKey); err != nil {
				return fmt.Errorf("failed to read %T PersistentKey: %v", v, err)
			}
			nent.Val = v
		case APFS_TYPE_FILE_EXTENT:
			var v JFileExtentValT
			if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			nent.Val = v
		case APFS_TYPE_DIR_REC:
			var v JDrecVal
			if err := binary.Read(r, binary.LittleEndian, &v.j_drec_val_t); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			if nent.Offset.(KVLocT).Val.Len != uint16(binary.Size(j_drec_val_t{})) {
				if err := binary.Read(r, binary.LittleEndian, &v.blob.xf_blob_t); err != nil {
					return fmt.Errorf("failed to read %T: %v", v.blob, err)
				}
				hdrs := make([]x_field_t, v.blob.XfNumExts)
				if err := binary.Read(r, binary.LittleEndian, &hdrs); err != nil {
					return fmt.Errorf("failed to read %T: %v", hdrs, err)
				}
				for _, hdr := range hdrs {
					switch hdr.XType {
					case INO_EXT_TYPE_SNAP_XID:
						var snapXID XidT
						if err := binary.Read(r, binary.LittleEndian, &snapXID); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", snapXID, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     snapXID,
						})
					case INO_EXT_TYPE_DELTA_TREE_OID:
						var dtreeOID OidT
						if err := binary.Read(r, binary.LittleEndian, &dtreeOID); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", dtreeOID, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     dtreeOID,
						})
					case INO_EXT_TYPE_DOCUMENT_ID:
						var docID uint32
						if err := binary.Read(r, binary.LittleEndian, &docID); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", docID, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     docID,
						})
					case INO_EXT_TYPE_NAME:
						n := make([]byte, hdr.XSize)
						if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", n, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     strings.Trim(string(n[:]), "\x00"),
						})
					case INO_EXT_TYPE_PREV_FSIZE:
						var size uint64
						if err := binary.Read(r, binary.LittleEndian, &size); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", size, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     size,
						})
					case INO_EXT_TYPE_DSTREAM:
						var dstream JDstreamT
						if err := binary.Read(r, binary.LittleEndian, &dstream); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", dstream, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     dstream,
						})
					case INO_EXT_TYPE_DIR_STATS_KEY:
						var dirStats j_dir_stats_val_t
						if err := binary.Read(r, binary.LittleEndian, &dirStats); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", dirStats, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     dirStats,
						})
					case INO_EXT_TYPE_FS_UUID:
						var uuid UUID
						if err := binary.Read(r, binary.LittleEndian, &uuid); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", uuid, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     uuid,
						})
					case INO_EXT_TYPE_SPARSE_BYTES:
						var bs uint64
						if err := binary.Read(r, binary.LittleEndian, &bs); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", bs, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     bs,
						})
					case INO_EXT_TYPE_RDEV:
						var rdev uint32
						if err := binary.Read(r, binary.LittleEndian, &rdev); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", rdev, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     rdev,
						})
					case INO_EXT_TYPE_ORIG_SYNC_ROOT_ID:
						var inodeNum uint64
						if err := binary.Read(r, binary.LittleEndian, &inodeNum); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", inodeNum, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     inodeNum,
						})
					case INO_EXT_TYPE_RESERVED_6:
						fallthrough
					case INO_EXT_TYPE_RESERVED_9:
						fallthrough
					case INO_EXT_TYPE_RESERVED_12:
						fallthrough
					case INO_EXT_TYPE_FINDER_INFO:
						fallthrough
					case INO_EXT_TYPE_PURGEABLE_FLAGS:
						fallthrough
					default:
						dat := make([]byte, hdr.XSize)
						if err := binary.Read(r, binary.LittleEndian, &dat); err != nil {
							return fmt.Errorf("failed to read xfield %T: %v", n, err)
						}
						v.Xfields = append(v.Xfields, Xfield{
							x_field_t: hdr,
							Field:     dat,
						})
					}
					if ((8 - hdr.XSize) % 8) > 0 {
						r.Seek(int64((8-hdr.XSize)%8), io.SeekCurrent) // 8 byte align
					}
				}
			}
			nent.Val = v
		case APFS_TYPE_DIR_STATS:
			var v j_dir_stats_val_t
			if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			nent.Val = v
		case APFS_TYPE_SNAP_NAME:
			var v j_snap_name_val_t
			if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			nent.Val = v
		case APFS_TYPE_SIBLING_MAP:
			var v SiblingMapValT
			if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			nent.Val = v
		case APFS_TYPE_FILE_INFO:
			var v j_file_info_val_t
			if err := binary.Read(r, binary.LittleEndian, &v); err != nil {
				return fmt.Errorf("failed to read %T: %v", v, err)
			}
			nent.Val = v
		default:
			return fmt.Errorf("got unsupported APFS type %s", nent.Hdr.GetType())
		}
	}

	n.Entries = append(n.Entries, nent)

	r.Seek(pos, io.SeekStart) // reset reader to right after we read the offsets

	return nil
}

// readNodeCached returns the verified B-tree node at blockAddr, consulting
// the node cache when one is enabled.
func (n *BTreeNodePhys) readNodeCached(r io.ReaderAt, blockAddr uint64, subtype objType, sealed bool) (BTreeNodePhys, error) {
	if n.nodeCache != nil {
		if node, ok := n.nodeCache.Get(blockAddr); ok {
			return node, nil
		}
	}
	o, err := readTreeNode(r, blockAddr, subtype, sealed)
	if err != nil {
		return BTreeNodePhys{}, fmt.Errorf("failed to read B-tree node at %#x: %w", blockAddr, err)
	}
	node, ok := o.Body.(BTreeNodePhys)
	if !ok {
		return BTreeNodePhys{}, fmt.Errorf("object at %#x is %T, not a B-tree node", blockAddr, o.Body)
	}
	if n.nodeCache != nil {
		n.nodeCache.Add(blockAddr, node)
	}
	return node, nil
}

// EnableNodeCache attaches a bounded LRU cache of decoded B-tree nodes keyed by
// physical block address to this node. GetFSRecordsForOid and GetOMapEntry
// consult it on every level of their traversal. Call it once on the FS omap
// root after mounting. size must be positive.
func (n *BTreeNodePhys) EnableNodeCache(size int) error {
	c, err := lru.New[uint64, BTreeNodePhys](size)
	if err != nil {
		return err
	}
	n.nodeCache = c
	return nil
}

// GetOMapEntry returns the omap entry for a given oid
func (n *BTreeNodePhys) GetOMapEntry(r io.ReaderAt, oid OidT, maxXid XidT) (*OMapNodeEntry, error) {

	var pathBuf [8]uint64 // keeps the path of ordinary trees off the heap
	path := pathBuf[:0]
	node := n

	for {
		if err := node.checkLevel(); err != nil {
			return nil, fmt.Errorf("malformed omap node: %w", err)
		}
		entry, err := node.floorOMapEntry(oid, maxXid)
		if err != nil {
			return nil, err
		}
		if node.IsLeaf() {
			if entry.Key.Oid != oid {
				return nil, errNoOMapRecord
			}
			return &entry, nil
		}
		addr := uint64(entry.PAddr)
		if slices.Contains(path, addr) {
			return nil, fmt.Errorf("omap node %#x links back to itself: cyclic tree", addr)
		}
		path = append(path, addr)
		child, err := n.readOMapChild(r, addr, node.Level)
		if err != nil {
			return nil, err
		}
		node = &child
	}
}

func (n *BTreeNodePhys) readOMapChild(
	r io.ReaderAt, addr uint64, parentLevel uint16,
) (BTreeNodePhys, error) {
	child, err := n.readNodeCached(r, addr, n.subtype, false)
	if err != nil {
		return BTreeNodePhys{}, fmt.Errorf("failed to read omap child: %w", err)
	}
	if child.Level >= parentLevel {
		return BTreeNodePhys{}, fmt.Errorf("omap node %#x has level %d, not below its parent's level %d",
			addr, child.Level, parentLevel)
	}
	return child, nil
}

var errNoOMapRecord = errors.New("no matching records exist in this B-tree")

// floorOMapEntry returns the last entry of an omap node whose key is not above
// (oid, maxXid).
func (n *BTreeNodePhys) floorOMapEntry(oid OidT, maxXid XidT) (OMapNodeEntry, error) {
	var floor OMapNodeEntry
	found := false
	for _, entry := range n.Entries {
		omapEntry, ok := entry.(OMapNodeEntry)
		if !ok {
			return floor, fmt.Errorf("omap node holds a %T, not an omap entry", entry)
		}
		key := omapEntry.Key
		if key.Oid > oid || (key.Oid == oid && key.Xid > maxXid) {
			break
		}
		floor, found = omapEntry, true
	}
	if !found {
		return floor, errNoOMapRecord
	}
	return floor, nil
}

func childOidFromIndexValue(val any, rootOid OidT, hashed bool) (OidT, error) {
	var childOid OidT
	switch v := val.(type) {
	case uint64:
		childOid = OidT(v)
	case BTreeNodeIndexNodeValT:
		childOid = v.ChildOid
	default:
		return 0, fmt.Errorf("index entry value is %T, not a child oid", val)
	}
	if hashed {
		childOid += rootOid
	}
	return childOid, nil
}

// readChildNode resolves an FS-tree index entry (whose value is a virtual
// OID) through the omap and returns the decoded child node.
func (n *BTreeNodePhys) readChildNode(r io.ReaderAt, entry NodeEntry, maxXid XidT, rootOid OidT, hashed bool, subtype objType, sealed bool) (BTreeNodePhys, error) {
	childOid, err := childOidFromIndexValue(entry.Val, rootOid, hashed)
	if err != nil {
		return BTreeNodePhys{}, err
	}
	omapEntry, err := n.GetOMapEntry(r, childOid, maxXid)
	if err != nil {
		return BTreeNodePhys{}, fmt.Errorf("failed to get omap entry for oid %#x: %w", childOid, err)
	}
	child, err := n.readNodeCached(r, omapEntry.Val.Paddr, subtype, sealed)
	if err != nil {
		return BTreeNodePhys{}, fmt.Errorf("failed to read child of oid %#x: %w", childOid, err)
	}
	return child, nil
}

// checkLevel checks that the leaf flag agrees with the level. Entries are decoded
// by level, but a search stops by flag.
func (n *BTreeNodePhys) checkLevel() error {
	if n.IsLeaf() != (n.Level == 0) {
		return fmt.Errorf("node level %d disagrees with its leaf flag (%t)", n.Level, n.IsLeaf())
	}
	return nil
}

func (n *BTreeNodePhys) checkSearchNode() error {
	if err := n.checkLevel(); err != nil {
		return err
	}
	if uint32(len(n.Entries)) != n.Nkeys {
		return fmt.Errorf("node has %d entries but %d keys", len(n.Entries), n.Nkeys)
	}
	if !n.IsLeaf() && n.Nkeys == 0 {
		return fmt.Errorf("index node is empty")
	}
	return nil
}

func fsRecordKey(entry any, leaf bool) (uint64, error) {
	rec, ok := entry.(NodeEntry)
	if !ok {
		return 0, fmt.Errorf("fs tree node holds a %T, not a record", entry)
	}
	return rec.Hdr.GetID(), nil
}

func fextRecordKey(entry any, leaf bool) (uint64, error) {
	if leaf {
		rec, ok := entry.(FextNodeEntry)
		if !ok {
			return 0, fmt.Errorf("fext tree leaf node holds a %T, not a file-extent record", entry)
		}
		return rec.Key.PrivateID, nil
	}
	idx, ok := entry.(OMapNodeEntry)
	if !ok {
		return 0, fmt.Errorf("fext tree index node holds a %T, not an index entry", entry)
	}
	return uint64(idx.Key.Oid), nil
}

// searchTree returns every leaf entry of the tree under root whose key is target. key extracts the key of an
// entry and rejects entries of the wrong type, readChild returns the child node an index entry points to.
// An absent target yields no entries and no error.
func searchTree(root BTreeNodePhys, target uint64, key func(entry any, leaf bool) (uint64, error), readChild func(entry any) (BTreeNodePhys, error)) ([]any, error) {

	var records []any
	var tocEntry any
	var err error

	if root.Level == math.MaxUint16 {
		return nil, fmt.Errorf("tree level %d is too deep", root.Level)
	}
	if err := root.checkSearchNode(); err != nil {
		return nil, fmt.Errorf("malformed tree root: %w", err)
	}

	treeHeight := root.Level + 1
	descPath := make([]uint32, treeHeight)

	node := root

	for i := range treeHeight {
		for idx, entry := range node.Entries {

			var id uint64
			if id, err = key(entry, node.IsLeaf()); err != nil {
				return nil, err
			}
			tocEntry = entry

			if node.IsLeaf() {
				if id == target {
					/**
					 * This is the first matching record, and `desc_path`
					 * now describes the path to it in the tree.
					 */
					break
				}
				if id > target {
					/**
					 * If a record with the desired key existed, we would've
					 * encountered it by now, so no such records exist.
					 */
					return nil, nil
				}
				descPath[i]++
				continue
			}

			if id >= target {
				if descPath[i] != 0 {
					/**
					 * We've encountered the first entry in this non-leaf node
					 * whose key is greater than or equal to the desired key.
					 * Thus, if this *isn't* the first entry in this node, we
					 * descend the previous entry, as a record with the desired
					 * key may exist in that sub-tree.
					 */
					descPath[i]--
					idx--
					tocEntry = node.Entries[idx]
					break
				}

				if id == target {
					/**
					 * However, if this *is* the first entry in this node, we only
					 * descend it if its key matches the desired key; else it
					 * exceeds the desired key, and thus no records with the
					 * desired key exist *in the whole tree*.
					 */
					break
				}

				return nil, nil
			}

			descPath[i]++
		}

		/**
		 * One of the following is now true about `toc_entry`:
		 *
		 * (a) it points directly after the last TOC entry, in which case:
		 *      (i)  if this is a leaf node, we're looking at it because the
		 *              first record in the *next* leaf node has the desired
		 *              key, or no records with the desired key exist in the
		 *              whole tree. We just break from the descent loop, and the
		 *              walk loop will handle the current value of `desc_path`
		 *              correctly.
		 *      (ii) if this is a non-leaf node, we should descend the last
		 *              entry.
		 * (b) it points to the correct entry to descend.
		 */

		/**
		 * If this is a leaf node, then we have finished descending the tree,
		 * and `desc_path` describes the path to the first record with the
		 * desired key. We break from this while-loop (the descent loop) and
		 * enter the next while-loop (the walk loop), which should behave
		 * correctly based on the vale of `desc_path`.
		 *
		 * This handles case (a)(i) above, and also case (b) when we're looking
		 * at a leaf node.
		 */
		if node.IsLeaf() {
			break
		}

		/** Convert case (a)(ii) to case (b) */
		if descPath[i] >= node.Nkeys {
			descPath[i] = node.Nkeys - 1
		}

		if node, err = readChild(tocEntry); err != nil {
			return nil, err
		}
		if err := node.checkSearchNode(); err != nil {
			return nil, fmt.Errorf("malformed child node: %w", err)
		}
	}

descent:
	for {

		node = root

		for i := range treeHeight {

			/**
			 * If `desc_path[i]` isn't a valid entry index in this node, that
			 * means we've already looked at all the entries in this node, and
			 * should look at the next node on this level.
			 */
			if descPath[i] >= node.Nkeys {
				/**
				 * If this is a root node, then there are no other nodes on this
				 * level; we've gone through the whole tree, return the results.
				 */
				if i == 0 || node.IsRoot() {
					return records, nil
				}

				/**
				 * Else, we adjust the value of `desc_path` so that it refers
				 * to the leftmost descendant of the next node on this level.
				 * We then continue the walk loop, which will result in us making
				 * a new descent from the root based on the new value of
				 * `desc_path`.
				 */
				descPath[i-1]++
				for j := uint16(i); j < treeHeight; j++ {
					descPath[j] = 0
				}
				continue descent
			}

			/**
			 * Handle leaf nodes:
			 * The entry we're looking at is the next record, so add it to the
			 * records array, then adjust `desc_path` and loop.
			 */
			if node.IsLeaf() {
				for idx := descPath[i]; idx < node.Nkeys; idx++ {

					id, err := key(node.Entries[idx], true)
					if err != nil {
						return nil, err
					}

					if id != target {
						// This record doesn't have the right key, so we must have
						// found all of the relevant records; return the results
						return records, nil
					}

					records = append(records, node.Entries[idx])
					descPath[i]++
				}
				/**
				 * We've run off the end of this leaf node, and `desc_path` now
				 * refers to the first record of the next leaf node.
				 * Loop so that we correctly make a new descent to that record
				 * from the root node.
				 */
				continue descent
			}

			if node, err = readChild(node.Entries[descPath[i]]); err != nil {
				return nil, err
			}
			if err := node.checkSearchNode(); err != nil {
				return nil, fmt.Errorf("malformed child node: %w", err)
			}
		}
		return nil, fmt.Errorf("tree has no leaf within its root level %d", root.Level)
	}
}

// GetFSRecordsForOid returns an array of all the file-system records with a given Virtual OID from a given file-system root tree; an absent OID yields no records and no error.
func (n *BTreeNodePhys) GetFSRecordsForOid(r io.ReaderAt, volFsRootNode BTreeNodePhys, oid OidT, maxXid XidT) (FSRecords, error) {
	entries, err := searchTree(volFsRootNode, uint64(oid), fsRecordKey, func(entry any) (BTreeNodePhys, error) {
		rec, ok := entry.(NodeEntry)
		if !ok {
			return BTreeNodePhys{}, fmt.Errorf("fs tree index node holds a %T, not a record", entry)
		}
		return n.readChildNode(r, rec, maxXid, volFsRootNode.RootOid, volFsRootNode.treeHashed(), volFsRootNode.subtype, volFsRootNode.sealed)
	})
	if err != nil {
		return nil, err
	}
	records := make(FSRecords, len(entries))
	for i, entry := range entries {
		records[i] = entry.(NodeEntry)
	}
	return records, nil
}

// GetFextRecordsForPrivateID returns the file-extent records of privateID; an absent ID yields no records and no error
func (fextRoot *BTreeNodePhys) GetFextRecordsForPrivateID(r io.ReaderAt, privateID uint64) ([]FextNodeEntry, error) {
	entries, err := searchTree(*fextRoot, privateID, fextRecordKey, func(entry any) (BTreeNodePhys, error) {
		idx, ok := entry.(OMapNodeEntry)
		if !ok {
			return BTreeNodePhys{}, fmt.Errorf("fext tree index node holds a %T, not an index entry", entry)
		}
		return fextRoot.readNodeCached(r, idx.PAddr, fextRoot.subtype, fextRoot.sealed)
	})
	if err != nil {
		return nil, err
	}
	records := make([]FextNodeEntry, len(entries))
	for i, entry := range entries {
		records[i] = entry.(FextNodeEntry)
	}
	return records, nil
}
