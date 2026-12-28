package hfsplus

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

const (
	testBlockSize    = 512
	testNodeSize     = 1024
	testCatalogBlock = 4

	// privateDataName is the root folder TN1150 reserves for hard link contents.
	privateDataName = "\x00\x00\x00\x00HFS+ Private Data"
)

var be = binary.BigEndian

func testKey(parent CatalogNodeID, name string) []byte {
	units := utf16.Encode([]rune(name))
	key := be.AppendUint16(nil, uint16(6+2*len(units)))
	key = be.AppendUint32(key, uint32(parent))
	key = be.AppendUint16(key, uint16(len(units)))
	for _, unit := range units {
		key = be.AppendUint16(key, unit)
	}
	return key
}

func testRecord(t *testing.T, key []byte, body any) []byte {
	t.Helper()
	record, err := binary.Append(key, be, body)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func testFolder(t *testing.T, parent, id CatalogNodeID, name string) []byte {
	t.Helper()
	return testRecord(t, testKey(parent, name),
		HFSPlusCatalogFolder{RecordType: HFSPlusFolderRecord, FolderID: id})
}

func testFile(t *testing.T, parent CatalogNodeID, name string) []byte {
	t.Helper()
	return testRecord(t, testKey(parent, name),
		HFSPlusCatalogFile{RecordType: HFSPlusFileRecord, FileID: 99})
}

func testIndex(link uint32) []byte {
	return be.AppendUint32(testKey(1, ""), link)
}

func testNode(kind BTreeNodeKind, height uint8, records ...[]byte) []byte {
	node := make([]byte, testNodeSize)
	node[8], node[9] = byte(kind), height
	be.PutUint16(node[10:], uint16(len(records)))
	offset := nodeDescriptorSize
	for i, record := range records { // callers keep a node's records within its size
		be.PutUint16(node[testNodeSize-2*(i+1):], uint16(offset))
		offset += copy(node[offset:], record)
	}
	return node
}

// testImage builds a volume whose catalog holds nodes, starting at node 1, the root.
func testImage(t *testing.T, nodes ...[]byte) []byte {
	t.Helper()
	count := uint32(len(nodes) + 1)
	hdr := VolumeHeader{Signature: HFSPlusSigWord, BlockSize: testBlockSize}
	hdr.CatalogFile.LogicalSize = uint64(count) * testNodeSize
	hdr.CatalogFile.Extents[0] = ExtentDescriptor{StartBlock: testCatalogBlock, BlockCount: 2 * count}
	image := make([]byte, testCatalogBlock*testBlockSize)
	if _, err := binary.Encode(image[1024:], be, hdr); err != nil {
		t.Fatal(err)
	}
	header := make([]byte, testNodeSize)
	header[8] = byte(BTHeaderNodeKind)
	rec := BTHeaderRec{RootNode: 1, NodeSize: testNodeSize, TotalNodes: count}
	if _, err := binary.Encode(header[nodeDescriptorSize:], be, rec); err != nil {
		t.Fatal(err)
	}
	return slices.Concat(append([][]byte{image, header}, nodes...)...)
}

func listPaths(image []byte) ([]string, error) {
	fs, err := New(bytes.NewReader(image))
	if err != nil {
		return nil, err
	}
	files, err := fs.Files()
	var paths []string
	for _, file := range files {
		paths = append(paths, file.Path())
	}
	return paths, err
}

func checkError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func TestFilesRejectsUnsafeNames(t *testing.T) {
	for _, name := range []string{"", ".", ".."} {
		t.Run(fmt.Sprintf("file %q", name), func(t *testing.T) {
			_, err := listPaths(testImage(t, testNode(BTLeafNodeKind, 1, testFile(t, 2, name))))
			checkError(t, err, fmt.Sprintf("unsafe catalog name %q", name))
		})
		t.Run(fmt.Sprintf("nested folder %q", name), func(t *testing.T) {
			_, err := listPaths(testImage(t, testNode(BTLeafNodeKind, 1,
				testFolder(t, 2, 20, "ok"), testFolder(t, 20, 21, name))))
			checkError(t, err, fmt.Sprintf("unsafe catalog name %q", name))
		})
	}
}

// TestFilesMapsNamesLikeMacOS checks that separators and NULs in a catalog name
// cannot add path components.
func TestFilesMapsNamesLikeMacOS(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("the mapped names are not valid on this host")
	}
	for name, want := range map[string]string{
		"../../up":       "..:..:up",
		"/abs":           ":abs",
		"App//Prove.3pm": "App::Prove.3pm",
		`a\..\b`:         `a\..\b`,
		"nul\x00":        "nul␀",
		"\x00/../\x00":   "␀:..:␀",
		privateDataName:  "␀␀␀␀HFS+ Private Data",
		"é 日本 😀 a:b..c.": "é 日本 😀 a:b..c.",
	} {
		got, err := listPaths(testImage(t, testNode(BTLeafNodeKind, 1,
			testFolder(t, 2, 20, name), testFile(t, 20, name), testFile(t, 2, name))))
		if err != nil || !slices.Equal(got, []string{"/" + want, "/" + want + "/" + want}) {
			t.Errorf("%q: paths = %q, %v, want name %q", name, got, err, want)
		}
	}
}

func TestFilesKeepsValidNames(t *testing.T) {
	// The volume name is the root folder's key and is not part of any path.
	got, err := listPaths(testImage(t,
		testNode(BTIndexNodeKind, 2, testIndex(2), testIndex(3)),
		testNode(BTLeafNodeKind, 1, testFolder(t, 1, 2, "Vol/ume"), testFile(t, 2, "...")),
		testNode(BTLeafNodeKind, 1, testFolder(t, 2, 20, "é 日本 😀"), testFolder(t, 2, 21, privateDataName),
			testFile(t, 20, "a:b..c")),
		testNode(BTLeafNodeKind, 1),
	))
	want := []string{"/...", "/é 日本 😀/a:b..c"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("paths = %q, %v, want %q", got, err, want)
	}
}

func TestFilesRejectsFolderCycles(t *testing.T) {
	for name, records := range map[string][][]byte{
		"self": {testFolder(t, 2, 20, "a"), testFolder(t, 20, 20, "b")},
		"through parent": {testFolder(t, 2, 20, "a"), testFolder(t, 20, 21, "b"),
			testFolder(t, 21, 20, "c")},
		"root":     {testFolder(t, 2, 2, "a")},
		"repeated": {testFolder(t, 2, 20, "a"), testFolder(t, 2, 20, "b")},
	} {
		t.Run(name, func(t *testing.T) {
			var nodes, index [][]byte
			for i, record := range records {
				nodes = append(nodes, testNode(BTLeafNodeKind, 1, record))
				index = append(index, testIndex(uint32(i+2)))
			}
			root := testNode(BTIndexNodeKind, 2, index...)
			_, err := listPaths(testImage(t, append([][]byte{root}, nodes...)...))
			checkError(t, err, "cyclic or repeated folder ID")
		})
	}
}

func TestFilesDeepTrees(t *testing.T) {
	const depth = 200
	var nodes [][]byte
	for i := range depth { // index nodes 1 to depth form a chain of falling heights
		nodes = append(nodes, testNode(BTIndexNodeKind, uint8(depth+1-i),
			testIndex(uint32(depth+1+i)), testIndex(uint32(i+2))))
	}
	// The last index node links to the first leaf, which its parent also reaches.
	nodes[depth-1] = testNode(BTIndexNodeKind, 2, testIndex(2*depth))
	want := ""
	for i := range depth {
		parent := CatalogNodeID(100 + i)
		if i == 0 {
			parent = HFSRootFolderID
		}
		nodes = append(nodes,
			testNode(BTLeafNodeKind, 1, testFolder(t, parent, CatalogNodeID(101+i), "d")))
		want += "/d"
	}
	nodes[len(nodes)-1] = testNode(BTLeafNodeKind, 1, testFile(t, 100+depth-1, "f"))
	want = strings.TrimSuffix(want, "d") + "f"
	got, err := listPaths(testImage(t, nodes...))
	if err != nil || !slices.Equal(got, []string{want}) {
		t.Fatalf("paths = %q, %v, want %q", got, err, want)
	}
}

func TestNewRejectsMalformedCatalogs(t *testing.T) {
	leaf := testNode(BTLeafNodeKind, 1)
	badOffset := testNode(BTLeafNodeKind, 1, testFile(t, 2, "f"))
	be.PutUint16(badOffset[testNodeSize-2:], testNodeSize-1)
	manyRecords := testNode(BTLeafNodeKind, 1)
	be.PutUint16(manyRecords[10:], 0xFFFF)
	for _, tc := range []struct {
		name  string
		nodes [][]byte
		want  string
	}{
		{"node links to itself", [][]byte{testNode(BTIndexNodeKind, 2, testIndex(1))},
			"node 1 was already visited"},
		{"child repeated", [][]byte{testNode(BTIndexNodeKind, 2, testIndex(2), testIndex(2)), leaf},
			"node 2 was already visited"},
		{"height does not fall",
			[][]byte{testNode(BTIndexNodeKind, 2, testIndex(2)), testNode(BTIndexNodeKind, 2, testIndex(1))},
			"not below its parent's height 2"},
		{"node outside fork", [][]byte{testNode(BTIndexNodeKind, 2, testIndex(3)), leaf},
			"outside the 3-node fork"},
		{"record outside node", [][]byte{badOffset}, "is outside the node's"},
		{"too many records", [][]byte{manyRecords}, "65535 records do not fit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(bytes.NewReader(testImage(t, tc.nodes...)))
			checkError(t, err, tc.want)
		})
	}
	const nodeSizeOffset = testCatalogBlock*testBlockSize + nodeDescriptorSize + 18
	for _, size := range []uint16{0, 255, 1000} {
		image := testImage(t, leaf)
		be.PutUint16(image[nodeSizeOffset:], size)
		_, err := New(bytes.NewReader(image))
		checkError(t, err, fmt.Sprintf("invalid B-tree node size %d", size))
	}
	image := testImage(t, leaf)
	be.PutUint32(image[1024+40:], 0)
	_, err := New(bytes.NewReader(image))
	checkError(t, err, "invalid volume block size 0")
}

func TestForkReaderCrossesExtents(t *testing.T) {
	device := bytes.NewReader([]byte("..ccaa..bb"))
	fork := &forkReader{device: device, blockSize: 2, extents: ExtentRecord{{2, 1}, {4, 1}, {1, 1}}}
	got := make([]byte, 5)
	if _, err := fork.ReadAt(got, 1); err != nil || string(got) != "abbcc" {
		t.Fatalf("ReadAt = %q, %v", got, err)
	}
	if n, err := fork.ReadAt(got, 4); err == nil || n != 2 {
		t.Fatalf("ReadAt past the last extent = %d, %v", n, err)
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

func TestForkReaderKeepsReadErrors(t *testing.T) {
	errDevice := errors.New("device error")
	for _, size := range []int{1, 2, 3, 4} { // within, at and past an extent boundary
		for _, tc := range []struct{ fault, want error }{{errDevice, errDevice}, {io.EOF, nil}} {
			fork := &forkReader{
				device:    errReaderAt{bytes.NewReader([]byte("..bbaa")), tc.fault},
				blockSize: 2, extents: ExtentRecord{{2, 1}, {1, 1}},
			}
			if _, err := fork.ReadAt(make([]byte, size), 0); !errors.Is(err, tc.want) {
				t.Errorf("%d bytes with read error %v: got %v, want %v", size, tc.fault, err, tc.want)
			}
		}
	}
}
