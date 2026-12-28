package apfs

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/apex/log"
	"github.com/blacktop/go-apfs/pkg/disk"
	"github.com/blacktop/go-apfs/types"
)

// fsNodeCacheSize bounds the LRU of decoded B-tree nodes attached to the FS
// omap root: 4096 nodes is 16 MiB of 4 KiB blocks, a ceiling chosen to be
// generous rather than measured.
const fsNodeCacheSize = 4096

// APFS apple file system object
type APFS struct {
	Container   *types.NxSuperblock
	Valid       *types.NxSuperblock
	Volume      *types.ApfsSuperblock
	FSRootBtree types.BTreeNodePhys

	nxsb            *types.Obj // Container
	checkPointDesc  []*types.Obj
	validCheckPoint *types.Obj
	volume          *types.Obj
	fsOMapBtree     *types.BTreeNodePhys

	dev    disk.Device
	r      io.ReaderAt
	closer io.Closer
}

// Open opens the named file using os.Open and prepares it for use as an APFS.
func Open(name string) (*APFS, error) {
	dev, err := disk.Open(name)
	if err != nil {
		return nil, err
	}
	ff, err := NewAPFS(dev)
	if err != nil {
		return nil, err
	}
	return ff, nil
}

// Close closes the APFS.
// If the APFS was created using NewFile directly instead of Open,
// Close has no effect.
func (a *APFS) Close() error {
	var err error
	if a.closer != nil {
		err = a.closer.Close()
		a.closer = nil
	}
	return err
}

func init() {
	types.BLOCK_SIZE = types.NX_DEFAULT_BLOCK_SIZE
}

// NewAPFS creates a new APFS for accessing a apple filesystem container or file in an underlying reader.
// The apfs is expected to start at position 0 in the ReaderAt.
func NewAPFS(dev disk.Device) (*APFS, error) {

	var err error

	a := new(APFS)
	a.dev = dev
	a.r = dev

	a.nxsb, err = types.ReadObj(a.r, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to read APFS container: %w", err)
	}

	if nxsb, ok := a.nxsb.Body.(types.NxSuperblock); ok {
		a.Container = &nxsb
	}

	if a.Container.BlockSize != types.NX_DEFAULT_BLOCK_SIZE {
		types.BLOCK_SIZE = uint64(a.Container.BlockSize)
		log.Warnf("found non-standard blocksize in APFS nx_superblock_t: %#x", types.BLOCK_SIZE)
	}

	log.WithFields(log.Fields{
		"checksum": fmt.Sprintf("%#x", a.nxsb.Hdr.Checksum()),
		"oid":      fmt.Sprintf("%#x", a.nxsb.Hdr.Oid),
		"xid":      fmt.Sprintf("%#x", a.nxsb.Hdr.Xid),
		"type":     a.nxsb.Hdr.GetType(),
		"sub_type": a.nxsb.Hdr.GetSubType(),
		"flag":     a.nxsb.Hdr.GetFlag(),
		"magic":    a.Container.Magic.String(),
	}).Debug("APFS Container")

	log.WithFields(log.Fields{
		"checksum": fmt.Sprintf("%#x", a.Container.OMap.Hdr.Checksum()),
		"type":     a.Container.OMap.Hdr.GetType(),
		"oid":      fmt.Sprintf("%#x", a.Container.OMap.Hdr.Oid),
		"xid":      fmt.Sprintf("%#x", a.Container.OMap.Hdr.Xid),
		"sub_type": a.Container.OMap.Hdr.GetSubType(),
		"flag":     a.Container.OMap.Hdr.GetFlag(),
	}).Debug("Object Map")

	log.Debug("Parsing Checkpoint Description")
	if err := a.getValidCSB(); err != nil {
		return nil, fmt.Errorf("failed to find the container superblock that has the largest transaction identifier and isnʼt malformed: %v", err)
	}

	if len(a.Valid.OMap.Body.(types.OMap).Tree.Body.(types.BTreeNodePhys).Entries) == 1 { // TODO: could be more than 1 for non IPSW APFS volumes?
		if entry, ok := a.Valid.OMap.Body.(types.OMap).Tree.Body.(types.BTreeNodePhys).Entries[0].(types.OMapNodeEntry); ok {
			a.volume, err = types.ReadObj(a.r, uint64(entry.Val.Paddr))
			if err != nil {
				return nil, fmt.Errorf("failed to read APFS omap.tree.entry.omap (volume): %v", err)
			}
			if vol, ok := a.volume.Body.(types.ApfsSuperblock); ok {
				log.WithFields(log.Fields{
					"checksum": fmt.Sprintf("%#x", a.volume.Hdr.Checksum()),
					"type":     a.volume.Hdr.GetType(),
					"oid":      fmt.Sprintf("%#x", a.volume.Hdr.Oid),
					"xid":      fmt.Sprintf("%#x", a.volume.Hdr.Xid),
					"sub_type": a.volume.Hdr.GetSubType(),
					"flag":     a.volume.Hdr.GetFlag(),
				}).Debug(fmt.Sprintf("APFS Volume (%s)", string(vol.VolumeName[:])))

				a.Volume = &vol
			}
		}
	}

	log.Debugf("File System OMap Btree: %s", a.Volume.OMap.Body.(types.OMap).Tree)

	if ombtree, ok := a.Volume.OMap.Body.(types.OMap).Tree.Body.(types.BTreeNodePhys); ok {
		a.fsOMapBtree = &ombtree
		if err := a.fsOMapBtree.EnableNodeCache(fsNodeCacheSize); err != nil {
			return nil, fmt.Errorf("failed to enable fs omap node cache: %w", err)
		}
	}

	fsRootEntry, err := a.fsOMapBtree.GetOMapEntry(a.r, a.Volume.RootTreeOid, a.volume.Hdr.Xid)
	if err != nil {
		return nil, fmt.Errorf("failed to get root entry: %v", err)
	}

	log.Debugf("File System Root Entry: %s", fsRootEntry)

	fsRootBtreeObj, err := types.ReadFSTreeNode(a.r, fsRootEntry.Val.Paddr, a.Volume.IncompatibleFeatures&types.APFS_INCOMPAT_SEALED_VOLUME != 0)
	if err != nil {
		return nil, fmt.Errorf("failed to read root btree: %v", err)
	}

	if root, ok := fsRootBtreeObj.Body.(types.BTreeNodePhys); ok {
		root.RootOid = a.Volume.RootTreeOid
		a.FSRootBtree = root
	}

	return a, nil
}

// getValidCSB returns the container superblock that has the largest transaction identifier and isnʼt malformed
func (a *APFS) getValidCSB() error {

	nxsb := a.nxsb.Body.(types.NxSuperblock)

	if (nxsb.XpDescBlocks >> 31) != 0 {
		return fmt.Errorf("unable to parse non-contiguous checkpoint descriptor area")
	}
	xpDescBlocks := nxsb.XpDescBlocks & ^(uint32(1) << 31)

	for i := range xpDescBlocks {
		o, err := types.ReadObj(a.r, nxsb.XpDescBase+uint64(i))
		if err != nil {
			if errors.Is(err, types.ErrBadBlockChecksum) {
				log.Debug(fmt.Sprintf("checkpoint block at index %d failed checksum validation. Skipping...", i))
				continue
			}
			return fmt.Errorf("failed to read XpDescBlock: %v", err)
		}
		a.checkPointDesc = append(a.checkPointDesc, o)
	}

	a.validCheckPoint = a.checkPointDesc[len(a.checkPointDesc)-1]

	if nxsb, ok := a.validCheckPoint.Body.(types.NxSuperblock); ok {
		a.Valid = &nxsb
	}

	if a.Valid.XpDescIndex+a.Valid.XpDescLen <= xpDescBlocks { // TODO: remove this
		log.Debug("contiguous")
	} else {
		log.Warn("shizzzz")
	}

	return nil
}

func (a *APFS) OidInfo(oid uint64) error {

	sr := a.r

	fsRecords, err := a.fsOMapBtree.GetFSRecordsForOid(sr, a.FSRootBtree, types.OidT(oid), types.XidT(^uint64(0)))
	if err != nil {
		return fmt.Errorf("failed to get FS records for oid %#x: %v", types.OidT(oid), err)
	}

	for _, rec := range fsRecords {
		switch rec.Hdr.GetType() {
		case types.APFS_TYPE_XATTR:
			switch rec.Key.(types.JXattrKeyT).Name {
			case types.XATTR_RESOURCEFORK_EA_NAME:
				if rec.Val.(types.JXattrValT).Flags.DataEmbedded() {
					fmt.Println(rec)
				} else if rec.Val.(types.JXattrValT).Flags.DataStream() {
					fmt.Println(rec)
					fsRecords, err = a.fsOMapBtree.GetFSRecordsForOid(sr, a.FSRootBtree, types.OidT(rec.Val.(types.JXattrValT).Data.(types.JXattrDstreamT).XattrObjID), types.XidT(^uint64(0)))
					if err != nil {
						return fmt.Errorf("failed to get fs records for dstream oid %#x: %v", types.OidT(rec.Val.(types.JXattrValT).Data.(types.JXattrDstreamT).XattrObjID), err)
					}
					for _, rec := range fsRecords {
						fmt.Printf("\t%s\n", rec)
					}
				}
			case types.XATTR_SYMLINK_EA_NAME:
				fmt.Println(rec)
				fmt.Printf("\tsymlink=%s\n", types.NameColor(string(rec.Val.(types.JXattrValT).Data.([]byte)[:])))
			}
		case types.APFS_TYPE_DIR_REC:
			fmt.Printf("\t%s\n", rec)
		default:
			fmt.Println(rec)
		}
	}

	return nil
}

// Cat prints a file at a given path to stdout
func (a *APFS) Cat(path string) error {
	var fsRecords types.FSRecords
	var decmpfsHdr *types.DecmpfsDiskHeader

	sr := a.r

	files, err := a.find(path)
	if err != nil {
		return fmt.Errorf("failed to find %s: %v", path, err)
	}

	for _, rec := range files {

		fsRecords, err = a.fsOMapBtree.GetFSRecordsForOid(sr, a.FSRootBtree, types.OidT(rec.Val.(types.JDrecVal).FileID), types.XidT(^uint64(0)))
		if err != nil {
			return fmt.Errorf("failed to get fs records for %s: %v", path, err)
		}

		var symlink string
		var fileName string
		// var uncompressedSize uint64
		var fileSize uint64
		var privateID uint64
		var fexts []types.FileExtent
		var rsrcFexts []types.FileExtent

		compressed := false

		for _, rec := range fsRecords {
			switch rec.Hdr.GetType() {
			case types.APFS_TYPE_INODE:
				privateID = rec.Val.(types.JInodeVal).PrivateID
				if rec.Val.(types.JInodeVal).InternalFlags&types.INODE_HAS_UNCOMPRESSED_SIZE != 0 {
					compressed = true
				}
				for _, xf := range rec.Val.(types.JInodeVal).Xfields {
					switch xf.XType {
					case types.INO_EXT_TYPE_NAME:
						fileName = xf.Field.(string)
					case types.INO_EXT_TYPE_DSTREAM:
						fileSize = xf.Field.(types.JDstreamT).Size
					}
				}
			case types.APFS_TYPE_FILE_EXTENT:
				fexts = append(fexts, types.FileExtent{
					Address: rec.Key.(types.JFileExtentKeyT).LogicalAddr,
					Block:   rec.Val.(types.JFileExtentValT).PhysBlockNum,
					Length:  rec.Val.(types.JFileExtentValT).Length(),
				})
			case types.APFS_TYPE_XATTR:
				switch rec.Key.(types.JXattrKeyT).Name {
				case types.XATTR_RESOURCEFORK_EA_NAME:
					if rec.Val.(types.JXattrValT).Flags.DataEmbedded() {
						binary.Read(bytes.NewReader(rec.Val.(types.JXattrValT).Data.([]byte)), binary.LittleEndian, &decmpfsHdr)
					} else if rec.Val.(types.JXattrValT).Flags.DataStream() {
						xattrOid := types.OidT(rec.Val.(types.JXattrValT).Data.(types.JXattrDstreamT).XattrObjID)
						rsrcFexts, err = a.resourceForkExtents(xattrOid)
						if err != nil {
							return fmt.Errorf("failed to get resource fork extents for oid %#x: %v", xattrOid, err)
						}
					}
				case types.XATTR_DECMPFS_EA_NAME:
					decmpfsHdr, err = types.GetDecmpfsHeader(rec)
					if err != nil {
						return fmt.Errorf("failed to get decmpfs header: %v", err)
					}
				case types.XATTR_SYMLINK_EA_NAME:
					symlink = string(rec.Val.(types.JXattrValT).Data.([]byte)[:])
					fmt.Println(symlink)
				}
			}
		}

		if !compressed && len(fexts) == 0 && fileSize > 0 {
			if fexts, err = a.fextExtents(privateID); err != nil {
				return fmt.Errorf("failed to get file-extent tree records for private id %#x: %v", privateID, err)
			}
		}

		if compressed {
			w := bufio.NewWriter(os.Stdout)
			if err := decmpfsHdr.DecompressFile(a.r, w, rsrcFexts, true); err != nil {
				return fmt.Errorf("failed to decompress %s: %v", fileName, err)
			}
			w.Flush()
		} else {
			w := bufio.NewWriter(os.Stdout)
			remaining := int64(fileSize)
			for _, fext := range fexts {
				if remaining <= 0 {
					break
				}
				extentBytes := min(int64(fext.Length), remaining)
				if err := a.dev.ReadFile(w, int64(fext.Block*types.BLOCK_SIZE), extentBytes); err != nil {
					return fmt.Errorf("failed to write file data from device: %v", err)
				}
				remaining -= extentBytes
			}
			if err := w.Flush(); err != nil {
				return fmt.Errorf("failed to flush file data: %w", err)
			}
		}
	}

	return nil
}

// List lists files at a given path
func (a *APFS) List(path string) error {

	sr := a.r

	fsRecords, err := a.fsOMapBtree.GetFSRecordsForOid(sr, a.FSRootBtree, types.OidT(types.FSROOT_OID), types.XidT(^uint64(0)))
	if err != nil {
		return fmt.Errorf("failed to get FS records for FSROOT_OID: %v", err)
	}

	parts := strings.FieldsFunc(path, func(c rune) bool {
		return c == filepath.Separator
	})

	for idx, part := range parts {
		if len(part) > 0 {
			for _, rec := range fsRecords {
				switch rec.Hdr.GetType() {
				case types.APFS_TYPE_DIR_REC:
					if rec.Key.(types.JDrecHashedKeyT).Name == part {
						fsRecords, err = a.fsOMapBtree.GetFSRecordsForOid(sr, a.FSRootBtree, types.OidT(rec.Val.(types.JDrecVal).FileID), types.XidT(^uint64(0)))
						if err != nil {
							return fmt.Errorf("failed to get FS records for oid %#x: %v", types.OidT(rec.Val.(types.JDrecVal).FileID), err)
						}
						if idx == len(parts)-1 { // last part
							switch rec.Val.(types.JDrecVal).Flags {
							case types.DT_REG:
								var rFile types.RegFile
								for _, regRec := range fsRecords {
									switch regRec.Hdr.GetType() {
									case types.APFS_TYPE_INODE:
										rFile.Owner = regRec.Val.(types.JInodeVal).Owner
										rFile.Group = regRec.Val.(types.JInodeVal).Group
										rFile.Mode = regRec.Val.(types.JInodeVal).Mode
										rFile.CreateTime = regRec.Val.(types.JInodeVal).CreateTime

										for _, xf := range regRec.Val.(types.JInodeVal).Xfields {
											switch xf.XType {
											case types.INO_EXT_TYPE_NAME:
												rFile.Name = xf.Field.(string)
											case types.INO_EXT_TYPE_DSTREAM:
												rFile.Size = xf.Field.(types.JDstreamT).Size
											}
										}

										if regRec.Val.(types.JInodeVal).InternalFlags&types.INODE_HAS_UNCOMPRESSED_SIZE != 0 {
											rFile.Size = regRec.Val.(types.JInodeVal).UncompressedSize
										}
									}
								}
								fmt.Println(rFile)
								return nil
							case types.DT_LNK:
								var rFile types.RegFile
								for _, lnkRec := range fsRecords {
									switch lnkRec.Hdr.GetType() {
									case types.APFS_TYPE_INODE:
										for _, regRec := range fsRecords {
											switch regRec.Hdr.GetType() {
											case types.APFS_TYPE_INODE:
												rFile.Owner = regRec.Val.(types.JInodeVal).Owner
												rFile.Group = regRec.Val.(types.JInodeVal).Group
												rFile.Mode = regRec.Val.(types.JInodeVal).Mode
												rFile.CreateTime = regRec.Val.(types.JInodeVal).CreateTime

												for _, xf := range regRec.Val.(types.JInodeVal).Xfields {
													switch xf.XType {
													case types.INO_EXT_TYPE_NAME:
														rFile.Name = types.DirColor(xf.Field.(string)) // TODO: should this always be dir colored?
													case types.INO_EXT_TYPE_DSTREAM:
														rFile.Size = xf.Field.(types.JDstreamT).Size
													}
												}

												if regRec.Val.(types.JInodeVal).InternalFlags&types.INODE_HAS_UNCOMPRESSED_SIZE != 0 {
													rFile.Size = regRec.Val.(types.JInodeVal).UncompressedSize
												}
											}
										}
									case types.APFS_TYPE_XATTR:
										switch lnkRec.Key.(types.JXattrKeyT).Name {
										case types.XATTR_SYMLINK_EA_NAME:
											fmt.Printf("%s -> %s\n", rFile, string(lnkRec.Val.(types.JXattrValT).Data.([]byte)[:]))
										}
									}
								}
							}
						}
					}
					// default:
					// 	log.Warnf("found fs record type %s", rec.Hdr.GetType())
				}
			}
		}
	}

	fmt.Print(fsRecords)

	return nil
}

// Tree list contents of directories in a tree-like format. TODO: finish this
func (a *APFS) Tree(path string) error {

	sr := a.r

	fsRecords, err := a.fsOMapBtree.GetFSRecordsForOid(sr, a.FSRootBtree, types.OidT(types.FSROOT_OID), types.XidT(^uint64(0)))
	if err != nil {
		return err
	}

	fstree := types.NewFSTree("/")

	for part := range strings.SplitSeq(path, string(filepath.Separator)) {
		if len(part) > 0 {
			for _, rec := range fsRecords {
				switch rec.Hdr.GetType() {
				case types.APFS_TYPE_DIR_REC:
					if rec.Key.(types.JDrecHashedKeyT).Name == part {
						fsRecords, err = a.fsOMapBtree.GetFSRecordsForOid(sr, a.FSRootBtree, types.OidT(rec.Val.(types.JDrecVal).FileID), types.XidT(^uint64(0)))
						if err != nil {
							return err
						}
						fstree.AddTree(fsRecords.Tree())
					} else {
						fstree.Add(rec.Key.(types.JDrecHashedKeyT).Name)
					}
				default:
					log.Warnf("found fs record type %s", rec.Hdr.GetType())
				}
			}
		}
	}

	fmt.Println(fstree.Print())

	return nil
}

// Copy copies the contents of the src file to the dest file TODO: finish this
func (a *APFS) Copy(src, dest string) (err error) {
	entries, err := a.find(src)
	if err != nil {
		return fmt.Errorf("failed to find %s: %v", src, err)
	}
	// dest is always a directory: a file is extracted into it under its own name.
	if err := os.MkdirAll(dest, 0755); err != nil {
		return fmt.Errorf("failed to create destination %s: %w", dest, err)
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		return fmt.Errorf("failed to open destination %s: %w", dest, err)
	}
	defer root.Close()

	return a.copyEntries(root, entries, ".", make(map[uint64]struct{}))
}

// safeJoinPath accepts one record name. Filesystem operations must still use
// os.Root to prevent symlinks from escaping the extraction destination.
func safeJoinPath(dest, name string) (string, bool) {
	if !filepath.IsLocal(name) || name == "." || strings.ContainsAny(name, "/\\\x00") {
		return "", false
	}
	return filepath.Join(dest, name), true
}

// copyEntries extracts directory records into dest, a path relative to root.
// active holds the IDs of the directories being copied, from the source down.
func (a *APFS) copyEntries(
	root *os.Root, entries []types.NodeEntry, dest string, active map[uint64]struct{},
) error {
	for _, entry := range entries {
		if entry.Hdr.GetType() != types.APFS_TYPE_DIR_REC {
			continue
		}
		if entry.Val.(types.JDrecVal).Flags == types.DT_DIR {
			if err := a.copyDir(root, entry, dest, active); err != nil {
				return err
			}
			continue
		}
		name := entry.Key.(types.JDrecHashedKeyT).Name
		if _, ok := safeJoinPath(dest, name); !ok {
			return fmt.Errorf("unsafe file record name %q in %s", name, dest)
		}
		if err := a.copyFile(root, entry, dest); err != nil {
			return err
		}
	}
	return nil
}

// copyDir extracts the directory entry names into dest. It recurses by FileID,
// so each directory is listed with one lookup instead of re-resolving its full
// path from the volume root. A directory inside itself is an error.
func (a *APFS) copyDir(
	root *os.Root, entry types.NodeEntry, dest string, active map[uint64]struct{},
) error {
	name := entry.Key.(types.JDrecHashedKeyT).Name
	path, ok := safeJoinPath(dest, name)
	if !ok {
		return fmt.Errorf("unsafe directory record name %q in %s", name, dest)
	}
	// A directory record is keyed by the ID of the directory that holds it.
	parentID, fileID := entry.Hdr.GetID(), entry.Val.(types.JDrecVal).FileID
	active[parentID] = struct{}{}
	defer delete(active, parentID)
	if _, cyclic := active[fileID]; cyclic {
		return fmt.Errorf("directory %s (oid %#x) contains itself: cyclic tree", path, fileID)
	}
	if err := root.MkdirAll(path, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %v", path, err)
	}
	children, err := a.fsOMapBtree.GetFSRecordsForOid(
		a.r, a.FSRootBtree, types.OidT(fileID), types.XidT(^uint64(0)))
	if err != nil {
		return fmt.Errorf("failed to get fs records for oid %#x: %v", types.OidT(fileID), err)
	}
	return a.copyEntries(root, children, path, active)
}

func (a *APFS) copyFile(root *os.Root, rec types.NodeEntry, dest string) error {
	fsRecords, err := a.fsOMapBtree.GetFSRecordsForOid(a.r, a.FSRootBtree, types.OidT(rec.Val.(types.JDrecVal).FileID), types.XidT(^uint64(0)))
	if err != nil {
		return fmt.Errorf("failed to get fs records: %v", err)
	}

	var decmpfsHdr *types.DecmpfsDiskHeader
	var symlink string
	var uncompressedSize uint64
	var fileSize uint64
	var privateID uint64
	var fexts []types.FileExtent
	var rsrcFexts []types.FileExtent
	var foundInode bool

	compressed := false

	for _, rec := range fsRecords {
		switch rec.Hdr.GetType() {
		case types.APFS_TYPE_INODE:
			foundInode = true
			privateID = rec.Val.(types.JInodeVal).PrivateID
			if rec.Val.(types.JInodeVal).InternalFlags&types.INODE_HAS_UNCOMPRESSED_SIZE != 0 {
				compressed = true
				uncompressedSize = rec.Val.(types.JInodeVal).UncompressedSize
			}
			for _, xf := range rec.Val.(types.JInodeVal).Xfields {
				switch xf.XType {
				case types.INO_EXT_TYPE_DSTREAM:
					fileSize = xf.Field.(types.JDstreamT).Size
				}
			}
		case types.APFS_TYPE_FILE_EXTENT:
			fexts = append(fexts, types.FileExtent{
				Address: rec.Key.(types.JFileExtentKeyT).LogicalAddr,
				Block:   rec.Val.(types.JFileExtentValT).PhysBlockNum,
				Length:  rec.Val.(types.JFileExtentValT).Length(),
			})
		case types.APFS_TYPE_XATTR:
			switch rec.Key.(types.JXattrKeyT).Name {
			case types.XATTR_RESOURCEFORK_EA_NAME:
				if rec.Val.(types.JXattrValT).Flags.DataEmbedded() {
					decmpfsHdr = &types.DecmpfsDiskHeader{}
					if err := binary.Read(bytes.NewReader(rec.Val.(types.JXattrValT).Data.([]byte)), binary.LittleEndian, decmpfsHdr); err != nil {
						return fmt.Errorf("failed to read embedded decmpfs header: %v", err)
					}
				} else if rec.Val.(types.JXattrValT).Flags.DataStream() {
					xattrOid := types.OidT(rec.Val.(types.JXattrValT).Data.(types.JXattrDstreamT).XattrObjID)
					rsrcFexts, err = a.resourceForkExtents(xattrOid)
					if err != nil {
						return fmt.Errorf("failed to get resource fork extents for oid %#x: %v", xattrOid, err)
					}
				}
			case types.XATTR_DECMPFS_EA_NAME:
				decmpfsHdr, err = types.GetDecmpfsHeader(rec)
				if err != nil {
					return fmt.Errorf("failed to get decmpfs header: %v", err)
				}
			case types.XATTR_SYMLINK_EA_NAME:
				symlink = strings.TrimRight(string(rec.Val.(types.JXattrValT).Data.([]byte)[:]), "\x00")
			}
		}
	}

	if !foundInode {
		return fmt.Errorf("missing inode for file oid %#x", rec.Val.(types.JDrecVal).FileID)
	}
	fileName := rec.Key.(types.JDrecHashedKeyT).Name

	if !compressed && len(fexts) == 0 && fileSize > 0 {
		fexts, err = a.fextExtents(privateID)
		if err != nil {
			return fmt.Errorf("failed to get file-extent tree records for private id %#x: %v", privateID, err)
		}
	}

	outPath, ok := safeJoinPath(dest, fileName)
	if !ok {
		return fmt.Errorf("unsafe file record name %q in %s", fileName, dest)
	}
	if symlink != "" {
		if err := root.Symlink(symlink, outPath); err != nil {
			return fmt.Errorf("failed to create symlink %s -> %s: %v", outPath, symlink, err)
		}
		return nil
	}
	fo, err := root.Create(outPath)
	if err != nil {
		return fmt.Errorf("failed to create %s: %v", outPath, err)
	}
	defer fo.Close()

	expectedSize := fileSize
	if compressed && decmpfsHdr == nil {
		return fmt.Errorf("missing decmpfs header for compressed file %s", outPath)
	}
	w := bufio.NewWriter(fo)
	if compressed {
		if err := decmpfsHdr.DecompressFile(a.r, w, rsrcFexts, false); err != nil {
			return fmt.Errorf("failed to decompress and write %s: %v", outPath, err)
		}
		expectedSize = uncompressedSize
	} else {
		remaining := int64(fileSize)
		for _, fext := range fexts {
			if remaining <= 0 {
				break
			}
			extentBytes := min(int64(fext.Length), remaining)
			if err := a.dev.ReadFile(w, int64(fext.Block*types.BLOCK_SIZE), extentBytes); err != nil {
				return fmt.Errorf("failed to write file data from device: %v", err)
			}
			remaining -= extentBytes
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("failed to flush %s: %w", outPath, err)
	}
	info, err := fo.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat %s: %w", outPath, err)
	}
	if info.Size() != int64(expectedSize) {
		return fmt.Errorf("%s: wrote %d bytes, expected %d", outPath, info.Size(), expectedSize)
	}
	if err := fo.Close(); err != nil {
		return fmt.Errorf("failed to close %s: %w", outPath, err)
	}
	log.Debugf("Created %s", outPath)

	return nil
}

func (a *APFS) fextExtents(privateID uint64) ([]types.FileExtent, error) {
	if a.Volume == nil || a.Volume.FextTree == nil {
		return nil, nil
	}
	fextRoot, ok := a.Volume.FextTree.Body.(types.BTreeNodePhys)
	if !ok {
		return nil, fmt.Errorf("file-extent tree object is %T, not a B-tree node", a.Volume.FextTree.Body)
	}
	entries, err := fextRoot.GetFextRecordsForPrivateID(a.r, privateID)
	if err != nil {
		return nil, err
	}
	fexts := make([]types.FileExtent, 0, len(entries))
	for _, e := range entries {
		fexts = append(fexts, types.FileExtent{
			Address: e.Key.LogicalAddr,
			Block:   e.Val.PhysBlockNum,
			Length:  e.Val.Length(),
		})
	}
	return fexts, nil
}

func (a *APFS) resourceForkExtents(xattrOid types.OidT) ([]types.FileExtent, error) {
	records, lookupErr := a.fsOMapBtree.GetFSRecordsForOid(a.r, a.FSRootBtree, xattrOid, types.XidT(^uint64(0)))
	var fexts []types.FileExtent
	for _, rec := range records {
		if rec.Hdr.GetType() == types.APFS_TYPE_FILE_EXTENT {
			fexts = append(fexts, types.FileExtent{
				Address: rec.Key.(types.JFileExtentKeyT).LogicalAddr,
				Block:   rec.Val.(types.JFileExtentValT).PhysBlockNum,
				Length:  rec.Val.(types.JFileExtentValT).Length(),
			})
		}
	}
	if len(fexts) > 0 {
		return fexts, nil
	}
	fexts, err := a.fextExtents(uint64(xattrOid))
	if err != nil {
		return nil, err
	}
	if len(fexts) == 0 && lookupErr != nil {
		return nil, lookupErr
	}
	return fexts, nil
}

// find resolves path to its directory records. A file or symlink resolves to
// its own record; a directory resolves to the records of its children.
func (a *APFS) find(path string) ([]types.NodeEntry, error) {
	fsRecords, err := a.fsOMapBtree.GetFSRecordsForOid(a.r, a.FSRootBtree, types.OidT(types.FSROOT_OID), types.XidT(^uint64(0)))
	if err != nil {
		return nil, fmt.Errorf("failed to get fs records for FSROOT_OID: %v", err)
	}

	parts := strings.FieldsFunc(path, func(c rune) bool {
		return c == filepath.Separator
	})

	for idx, part := range parts {
		match, ok := findDirRec(fsRecords, part)
		if !ok {
			return nil, fmt.Errorf("did not find file %s", path)
		}
		val := match.Val.(types.JDrecVal)
		switch val.Flags {
		case types.DT_DIR:
			fsRecords, err = a.fsOMapBtree.GetFSRecordsForOid(a.r, a.FSRootBtree, types.OidT(val.FileID), types.XidT(^uint64(0)))
			if err != nil {
				return nil, fmt.Errorf("failed to get fs records for oid %#x: %v", types.OidT(val.FileID), err)
			}
		case types.DT_REG, types.DT_LNK:
			if idx < len(parts)-1 {
				return nil, fmt.Errorf("%s is not a directory", part)
			}
			return []types.NodeEntry{match}, nil
		default:
			return nil, fmt.Errorf("%s has unsupported type %s", part, val.Flags)
		}
	}

	var children []types.NodeEntry
	for _, rec := range fsRecords {
		if rec.Hdr.GetType() == types.APFS_TYPE_DIR_REC {
			children = append(children, rec)
		}
	}
	return children, nil
}

func findDirRec(records []types.NodeEntry, name string) (types.NodeEntry, bool) {
	for _, rec := range records {
		if rec.Hdr.GetType() != types.APFS_TYPE_DIR_REC {
			continue
		}
		if rec.Key.(types.JDrecHashedKeyT).Name == name {
			return rec, true
		}
	}
	return types.NodeEntry{}, false
}
