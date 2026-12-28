package apfs

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/blacktop/go-apfs/types"
)

// sparseFixture is the sealed fixture with inode 3 laid out as extents, given
// as (physical block, length in blocks) pairs, and a logical size in bytes.
// Physical block 0 marks a hole.
func sparseFixture(size uint64, extents ...[2]uint64) []byte {
	image := rangedFixture()
	var records []testRecord
	logical := uint64(0)
	for _, e := range extents {
		length := e[1] * readerBlockSize
		key := le.AppendUint64(le.AppendUint64(nil, 3), logical)
		value := le.AppendUint64(le.AppendUint64(nil, length), e[0])
		records = append(records, testRecord{key, value})
		logical += length
	}
	node := testBlock(image, 8)
	clear(node)
	writeTestNode(node, nodeRoot|nodeLeaf, 0, records)
	sealTestBlock(node)
	setFixtureSize(image, 3, size)
	return image
}

// setFixtureSize changes the size of an inode of the sealed fixture.
func setFixtureSize(image []byte, id, size uint64) {
	setFixtureValue(image, id, kindInode, 84, size)
}

// setFixtureValue stores v at offset in the value of each record of the sealed
// fixture with that object and kind, and updates the hash its parent node
// holds. It reads the layout writeTestNode writes, not Reader's node type, so
// that this file also builds on older code.
func setFixtureValue(image []byte, id, kind uint64, offset int, v uint64) {
	leaf := testBlock(image, 7)
	key := le.Uint64(testKey(id, kind, 8))
	keys := 56 + int(le.Uint16(leaf[42:]))
	for i := range int(le.Uint32(leaf[36:])) {
		entry := leaf[56+i*8:]
		if le.Uint64(leaf[keys+int(le.Uint16(entry)):]) == key {
			value := readerBlockSize - int(le.Uint16(entry[4:]))
			le.PutUint64(leaf[value+offset:], v)
		}
	}
	digest, _ := sealHash(uint32(types.APFS_HASH_SHA256))
	root := testBlock(image, 6)
	value := readerBlockSize - 40 - int(le.Uint16(root[56+4:]))
	copy(root[value+8:], digest(leaf))
	sealTestBlock(root)
}

// TestReaderSparseFile checks that a hole, an extent at physical block 0,
// reads as zeros and not as the container superblock stored there.
func TestReaderSparseFile(t *testing.T) {
	data := func(image []byte) []byte { return testBlock(image, 10) }
	hole := make([]byte, readerBlockSize)
	for _, tc := range []struct {
		name    string
		extents [][2]uint64
		blocks  func(image []byte) [][]byte
	}{
		{"start", [][2]uint64{{0, 1}, {10, 1}},
			func(i []byte) [][]byte { return [][]byte{hole, data(i)} }},
		{"middle", [][2]uint64{{10, 1}, {0, 2}, {10, 1}},
			func(i []byte) [][]byte { return [][]byte{data(i), hole, hole, data(i)} }},
		{"end", [][2]uint64{{10, 1}, {0, 1}},
			func(i []byte) [][]byte { return [][]byte{data(i), hole} }},
		{"larger than the container", [][2]uint64{{0, 40}, {10, 1}},
			func(i []byte) [][]byte { return append(slices.Repeat([][]byte{hole}, 40), data(i)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			size := len(tc.blocks(rangedFixture()))*readerBlockSize - 100
			image := sparseFixture(uint64(size), tc.extents...)
			want := bytes.Join(tc.blocks(image), nil)[:size]
			file, err := openTestReader(t, image).OpenFileID(3)
			if err != nil {
				t.Fatal(err)
			}
			checkReads(t, file, want)
		})
	}
}

// checkReads compares reads of several sizes at offsets around each block
// boundary with want. The buffers start dirty, so that bytes a read claims
// but does not write are caught.
func checkReads(t *testing.T, file *File, want []byte) {
	t.Helper()
	if file.Size != int64(len(want)) {
		t.Fatalf("size = %d, want %d", file.Size, len(want))
	}
	for _, length := range []int{1, 100, readerBlockSize, len(want), len(want) + 1} {
		for off := 0; off < len(want); off += readerBlockSize / 2 {
			checkRead(t, file, want, length, off)
		}
	}
}

func checkRead(t *testing.T, file *File, want []byte, length, off int) {
	t.Helper()
	expected := want[off:min(off+length, len(want))]
	got := bytes.Repeat([]byte{0xcc}, length)
	n, err := file.ReadAt(got, int64(off))
	if n != len(expected) || !bytes.Equal(got[:n], expected) {
		t.Fatalf("read of %d at %d: %d bytes, %v, or wrong data", length, off, n, err)
	}
	if short := n < length; short != errors.Is(err, io.EOF) || (!short && err != nil) {
		t.Fatalf("read of %d at %d: error = %v", length, off, err)
	}
}
