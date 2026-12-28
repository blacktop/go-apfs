package apfs

import (
	"bytes"
	"testing"

	"github.com/blacktop/go-apfs/types"
)

// checkXattr checks that an inode has an extended attribute with value want,
// and returns the value.
func checkXattr(t *testing.T, r *Reader, id uint64, name string, want []byte) []byte {
	t.Helper()
	value, ok, err := r.Xattr(id, name)
	if err != nil || !ok || value == nil || !bytes.Equal(value, want) {
		t.Fatalf("%s of inode %d = %q, %v, %v, want %q", name, id, value, ok, err, want)
	}
	return value
}

func TestReaderXattr(t *testing.T) {
	r := openTestReader(t, rangedFixture())
	header := le.AppendUint32(le.AppendUint32(nil, decmpfsMagic), cmpAttrUncompressed)
	header = append(le.AppendUint64(header, 5), "\xcchello"...)
	checkXattr(t, r, 5, types.XATTR_DECMPFS_EA_NAME, header) // in a data stream
	checkXattr(t, r, 3, types.XATTR_RESOURCEFORK_EA_NAME, []byte("fork"))
	checkXattr(t, r, 3, "com.example.empty", nil)

	for _, id := range []uint64{3, 5, 999} { // no inode has number 999
		if value, ok, err := r.Xattr(id, "com.example.missing"); value != nil || ok || err != nil {
			t.Fatalf("missing attribute of inode %d = %q, %v, %v", id, value, ok, err)
		}
	}
}

// TestReaderXattrCopy checks that a caller that modifies an embedded value
// does not change the cached block it came from.
func TestReaderXattrCopy(t *testing.T) {
	r := openTestReader(t, rangedFixture())
	want := []byte("fixture.loctable\x00")
	clear(checkXattr(t, r, 4, types.XATTR_SYMLINK_EA_NAME, want))
	checkXattr(t, r, 4, types.XATTR_SYMLINK_EA_NAME, want)
	if target, err := r.Readlink(4); err != nil || target != "fixture.loctable" {
		t.Fatal(target, err)
	}
}

// TestReaderXattrLimit reads the stream-stored attribute of inode 5 with its
// stream replaced by a hole, at the size limit and one byte past it.
func TestReaderXattrLimit(t *testing.T) {
	open := func(size uint64) *Reader {
		image := rangedFixture()
		extents := testBlock(image, 8)
		clear(extents)
		key := le.AppendUint64(le.AppendUint64(nil, 6), 0)
		value := le.AppendUint64(le.AppendUint64(nil, 2*readerMaxXattr), 0)
		writeTestNode(extents, nodeRoot|nodeLeaf, 0, []testRecord{{key, value}})
		sealTestBlock(extents)
		// The size follows the value's 4-byte header and the stream's ID.
		setFixtureValue(image, 5, kindXattr, 12, size)
		return openTestReader(t, image)
	}
	checkXattr(t, open(readerMaxXattr), 5, types.XATTR_DECMPFS_EA_NAME, make([]byte, readerMaxXattr))

	value, ok, err := open(readerMaxXattr+1).Xattr(5, types.XATTR_DECMPFS_EA_NAME)
	checkErrorKind(t, "oversized attribute", err, ErrUnsupported)
	if value != nil || ok {
		t.Fatalf("oversized attribute = %d bytes, %v", len(value), ok)
	}
}
