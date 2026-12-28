package hfsplus

// reference: https://developer.apple.com/library/archive/technotes/tn/tn1150.html

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
)

const (
	nodeDescriptorSize = 14
	minNodeSize        = 512   // TN1150: node sizes are powers of two in this range
	maxNodeSize        = 32768 // TN1150
)

// HFSPlus represents a mounted HFS+ filesystem
type HFSPlus struct {
	volumeHdr VolumeHeader

	device io.ReaderAt
	closer io.Closer

	catalogBTree *BTree
}

// Open creates a new HFSPlus instance from a file path
func Open(filename string) (*HFSPlus, error) {
	f, err := os.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("failed to open file %s: %v", filename, err)
	}
	// Create new HFSPlus instance
	fs, err := New(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	fs.closer = f
	return fs, nil
}

// Close releases any resources associated with the filesystem
func (fs *HFSPlus) Close() error {
	if fs.closer != nil {
		return fs.closer.Close()
	}
	return nil
}

// New creates a new HFSPlus instance from a device
func New(device io.ReaderAt) (*HFSPlus, error) {
	fs := &HFSPlus{
		device: device,
	}

	// Read volume header
	if err := binary.Read(io.NewSectionReader(device, 1024, int64(binary.Size(fs.volumeHdr))), binary.BigEndian, &fs.volumeHdr); err != nil {
		return nil, fmt.Errorf("failed to read volume header: %v", err)
	}

	// Verify signature
	if fs.volumeHdr.Signature != HFSPlusSigWord && fs.volumeHdr.Signature != HFSXSigWord {
		return nil, fmt.Errorf("invalid HFS+ signature: %x", fs.volumeHdr.Signature)
	}

	// Only the catalog tree is parsed. The extents overflow, attributes and
	// startup trees are skipped because nothing in this package reads them.
	catalog, err := fs.readBTree(fs.volumeHdr.CatalogFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read catalog B-tree: %v", err)
	}
	fs.catalogBTree = catalog

	return fs, nil
}

func (fs *HFSPlus) Files() ([]*FileRecord, error) {
	if fs.catalogBTree == nil {
		return nil, fmt.Errorf("catalog B-tree not initialized")
	}

	// Collect all records in one pass through the tree
	allFiles := make(map[CatalogNodeID][]*FileRecord)
	allFolders := make(map[CatalogNodeID][]*FolderRecord)

	fs.collectAllRecords(fs.catalogBTree.Root, allFiles, allFolders)

	walk := catalogWalk{
		fs:      fs,
		files:   allFiles,
		folders: allFolders,
		visited: map[CatalogNodeID]struct{}{HFSRootFolderID: {}},
	}
	if err := walk.addFolder(HFSRootFolderID, ""); err != nil {
		return nil, fmt.Errorf("failed to build file list: %w", err)
	}

	return walk.found, nil
}

// collectAllRecords traverses the B-tree once and collects all file and folder records
func (fs *HFSPlus) collectAllRecords(
	node *BTNode,
	allFiles map[CatalogNodeID][]*FileRecord,
	allFolders map[CatalogNodeID][]*FolderRecord,
) {
	switch node.Descriptor.Kind {
	case BTIndexNodeKind:
		// Index children were already read and stored in Child during mount
		// (readRecord populates CatalogRecord.Child). Reuse them
		// instead of re-reading every node from disk.
		for _, record := range node.Records {
			if catalogRecord, ok := record.(*CatalogRecord); ok {
				fs.collectAllRecords(&catalogRecord.Child, allFiles, allFolders)
			}
		}

	case BTLeafNodeKind:
		// For leaf nodes, collect all file and folder records
		for _, record := range node.Records {
			switch r := record.(type) {
			case *FileRecord:
				parentID := r.Key.ParentID
				allFiles[parentID] = append(allFiles[parentID], r)
			case *FolderRecord:
				parentID := r.Key.ParentID
				allFolders[parentID] = append(allFolders[parentID], r)
			}
		}
	}
}

// catalogWalk lists the files below a folder and gives each its full path.
type catalogWalk struct {
	fs      *HFSPlus
	files   map[CatalogNodeID][]*FileRecord
	folders map[CatalogNodeID][]*FolderRecord
	visited map[CatalogNodeID]struct{}
	found   []*FileRecord
}

// addFolder adds the files of a folder, then those of its subfolders. A folder
// ID belongs to one catalog record, so meeting one again is a cycle or damage.
func (w *catalogWalk) addFolder(folderID CatalogNodeID, folderPath string) error {
	if err := w.addFiles(folderID, folderPath); err != nil {
		return err
	}
	for _, folder := range w.folders[folderID] {
		subFolderID := folder.FolderInfo.FolderID
		name, err := pathComponent(&folder.Key.NodeName)
		if err != nil {
			return fmt.Errorf("folder %d in folder %d: %w", subFolderID, folderID, err)
		}
		if _, seen := w.visited[subFolderID]; seen {
			return fmt.Errorf("folder %d in folder %d was already visited: cyclic or repeated folder ID",
				subFolderID, folderID)
		}
		w.visited[subFolderID] = struct{}{}
		if err := w.addFolder(subFolderID, folderPath+"/"+name); err != nil {
			return err
		}
	}
	return nil
}

func (w *catalogWalk) addFiles(folderID CatalogNodeID, folderPath string) error {
	for _, file := range w.files[folderID] {
		name, err := pathComponent(&file.Key.NodeName)
		if err != nil {
			return fmt.Errorf("file %d in folder %d: %w", file.FileInfo.FileID, folderID, err)
		}
		file.path = folderPath + "/" + name
		file.r = &w.fs.device
		file.blkSize = w.fs.volumeHdr.BlockSize
		w.found = append(w.found, file)
	}
	return nil
}

// posixName maps the characters HFS+ allows in names but POSIX does not, the way
// macOS does: a '/' on disk is a ':' in a path, and a NUL shows as U+2400.
var posixName = strings.NewReplacer("/", ":", "\x00", "\u2400")

// pathComponent returns a catalog name as one path component that is safe on this
// host. Windows, for one, gives '\\' and ':' a meaning in paths.
func pathComponent(node *UniStr255) (string, error) {
	name := posixName.Replace(node.String())
	if name == "." || !filepath.IsLocal(name) || strings.ContainsRune(name, filepath.Separator) {
		return "", fmt.Errorf("unsafe catalog name %q", name)
	}
	return name, nil
}

// forkReader reads a fork through the extents its descriptor holds.
type forkReader struct {
	device    io.ReaderAt
	blockSize int64
	extents   ExtentRecord
}

// ReadAt implements io.ReaderAt with offsets relative to the start of the fork.
func (f *forkReader) ReadAt(p []byte, off int64) (int, error) {
	var n int
	for _, extent := range f.extents {
		size := int64(extent.BlockCount) * f.blockSize
		if off >= size {
			off -= size
			continue
		}
		want := min(int64(len(p)-n), size-off)
		start := int64(extent.StartBlock) * f.blockSize
		if start > math.MaxInt64-size {
			return n, fmt.Errorf("fork extent at block %d overflows the volume", extent.StartBlock)
		}
		read, err := f.device.ReadAt(p[n:n+int(want)], start+off)
		n += read
		// A full read can still carry an error. Only EOF is harmless then.
		if int64(read) < want || err != nil && !errors.Is(err, io.EOF) {
			return n, err
		}
		if n == len(p) {
			return n, nil
		}
		off = 0
	}
	return n, fmt.Errorf("fork offset is past its last mapped extent: %w", io.ErrUnexpectedEOF)
}

// btreeReader reads the nodes of one B-tree, each at most once.
type btreeReader struct {
	fork      io.ReaderAt
	nodeSize  int
	nodeCount uint64
	visited   map[uint32]struct{}
}

// readBTree reads an HFS+ B-tree from the fork data following TN1150.
func (fs *HFSPlus) readBTree(forkData ForkData) (*BTree, error) {
	if bits.OnesCount32(fs.volumeHdr.BlockSize) != 1 { // TN1150
		return nil, fmt.Errorf("invalid volume block size %d: not a power of two",
			fs.volumeHdr.BlockSize)
	}
	fork := &forkReader{
		device:    fs.device,
		blockSize: int64(fs.volumeHdr.BlockSize),
		extents:   forkData.Extents,
	}
	btree := &BTree{}
	if err := btree.read(io.NewSectionReader(fork, 0, maxNodeSize)); err != nil {
		return nil, err
	}

	nodeSize := btree.Header.NodeSize
	reader := &btreeReader{
		fork:      fork,
		nodeSize:  int(nodeSize),
		nodeCount: forkData.LogicalSize / uint64(nodeSize),
		visited:   make(map[uint32]struct{}),
	}
	// Node heights fit in a byte, so every root is below this parent height.
	root, err := reader.readNode(btree.Header.RootNode, 1<<8)
	if err != nil {
		return nil, fmt.Errorf("failed to read root node: %w", err)
	}
	btree.Root = root

	return btree, nil
}

// read parses the header node, which is node 0 of the tree.
func (hdr *BTHeaderNode) read(r io.Reader) error {
	if err := binary.Read(r, binary.BigEndian, &hdr.Descriptor); err != nil {
		return fmt.Errorf("failed to read header node descriptor: %w", err)
	}
	if hdr.Descriptor.Kind != BTHeaderNodeKind {
		return fmt.Errorf("invalid header node kind: %s", hdr.Descriptor.Kind)
	}
	if err := binary.Read(r, binary.BigEndian, &hdr.Header); err != nil {
		return fmt.Errorf("failed to read header record: %w", err)
	}
	return hdr.readSizedRecords(r)
}

// readSizedRecords parses the end of the header node, whose layout depends on
// the node size.
func (hdr *BTHeaderNode) readSizedRecords(r io.Reader) error {
	size := hdr.Header.NodeSize
	if size < minNodeSize || size > maxNodeSize || bits.OnesCount16(size) != 1 {
		return fmt.Errorf("invalid B-tree node size %d: want a power of two from %d to %d",
			size, minNodeSize, maxNodeSize)
	}
	hdr.Map = make([]uint8, size-256)
	for _, field := range []any{&hdr.UserDataRecord, hdr.Map, &hdr.Offsets} {
		if err := binary.Read(r, binary.BigEndian, field); err != nil {
			return fmt.Errorf("failed to read header node records: %w", err)
		}
	}
	return nil
}

// readNode reads a node and everything below it. parentHeight is the height of
// the index node that links to it.
func (t *btreeReader) readNode(link uint32, parentHeight int) (*BTNode, error) {
	if uint64(link) >= t.nodeCount {
		return nil, fmt.Errorf("node %d is outside the %d-node fork", link, t.nodeCount)
	}
	if _, seen := t.visited[link]; seen {
		return nil, fmt.Errorf("node %d was already visited: cyclic or repeated link", link)
	}
	t.visited[link] = struct{}{}

	data := make([]byte, t.nodeSize)
	if _, err := t.fork.ReadAt(data, int64(link)*int64(t.nodeSize)); err != nil {
		return nil, fmt.Errorf("failed to read node %d: %w", link, err)
	}
	node := &BTNode{NodeSize: t.nodeSize}
	if _, err := binary.Decode(data, binary.BigEndian, &node.Descriptor); err != nil {
		return nil, fmt.Errorf("failed to read descriptor of node %d: %w", link, err)
	}
	if int(node.Descriptor.Height) >= parentHeight {
		return nil, fmt.Errorf("node %d has height %d, not below its parent's height %d",
			link, node.Descriptor.Height, parentHeight)
	}
	if node.Descriptor.Kind == BTHeaderNodeKind {
		return node, nil // header nodes do not contain records.
	}
	if err := t.readRecords(node, data); err != nil {
		return nil, fmt.Errorf("node %d: %w", link, err)
	}
	return node, nil
}

// readRecords parses the records of node, whose raw bytes are data.
func (t *btreeReader) readRecords(node *BTNode, data []byte) error {
	// Record offsets are stored in reverse order at the end of the node.
	table := len(data) - 2*int(node.Descriptor.NumRecords)
	if table < nodeDescriptorSize {
		return fmt.Errorf("%d records do not fit in %d bytes", node.Descriptor.NumRecords, len(data))
	}
	for end := len(data); end > table; end -= 2 {
		offset := int(binary.BigEndian.Uint16(data[end-2 : end]))
		if offset < nodeDescriptorSize || offset >= table {
			return fmt.Errorf("record offset %d is outside the node's %d record bytes", offset, table)
		}
		record, err := t.readRecord(node.Descriptor, data[offset:table])
		if err != nil {
			return err
		}
		node.Records = append(node.Records, record)
	}
	return nil
}

// readRecord parses the record at the start of data, reading the child node of
// an index record.
func (t *btreeReader) readRecord(desc BTNodeDescriptor, data []byte) (BTRecord, error) {
	switch desc.Kind {
	case BTIndexNodeKind:
		record := &CatalogRecord{}
		if err := record.Unmarshal(bytes.NewReader(data)); err != nil {
			return nil, fmt.Errorf("failed to read record: %w", err)
		}
		child, err := t.readNode(record.Link, int(desc.Height))
		if err != nil {
			return nil, fmt.Errorf("failed to read child node: %w", err)
		}
		record.Child = *child
		return record, nil
	case BTLeafNodeKind:
		return readLeafRecord(data)
	default:
		return nil, fmt.Errorf("unsupported node kind: %s", desc.Kind)
	}
}

func readLeafRecord(data []byte) (BTRecord, error) {
	// The record type follows the key, whose length does not count itself.
	if len(data) < 2 {
		return nil, fmt.Errorf("failed to read key length: %w", io.ErrUnexpectedEOF)
	}
	typeOffset := 2 + int(binary.BigEndian.Uint16(data))
	if len(data) < typeOffset+2 {
		return nil, fmt.Errorf("failed to read record type: %w", io.ErrUnexpectedEOF)
	}

	var record BTRecord
	switch recordType := RecordType(binary.BigEndian.Uint16(data[typeOffset:])); recordType {
	case HFSPlusFolderRecord:
		record = &FolderRecord{}
	case HFSPlusFileRecord:
		record = &FileRecord{}
	case HFSPlusFolderThreadRecord, HFSPlusFileThreadRecord:
		record = &ThreadRecord{}
	default:
		return nil, fmt.Errorf("unsupported record type: %s", recordType)
	}
	if err := record.Unmarshal(bytes.NewReader(data)); err != nil {
		return nil, fmt.Errorf("failed to read record: %w", err)
	}
	return record, nil
}
