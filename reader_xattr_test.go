package apfs

import (
	"bytes"
	"errors"
	"io"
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
	build := func(size uint64) []byte {
		image := rangedFixture()
		extents := testBlock(image, 8)
		clear(extents)
		key := le.AppendUint64(le.AppendUint64(nil, 6), 0)
		value := le.AppendUint64(le.AppendUint64(nil, 2*readerMaxXattr), 0)
		writeTestNode(extents, nodeRoot|nodeLeaf, 0, []testRecord{{key, value}})
		sealTestBlock(extents)
		// The size follows the value's 4-byte header and the stream's ID.
		setFixtureValue(image, 5, kindXattr, 12, size)
		return image
	}
	checkXattr(t, openTestReader(t, build(readerMaxXattr)), 5, types.XATTR_DECMPFS_EA_NAME, make([]byte, readerMaxXattr))

	// An oversized stream must be refused from its descriptor without reading
	// the extent tree (block 8).
	image := build(readerMaxXattr + 1)
	clear(testBlock(image, 8))
	source := &countingReaderAt{ReaderAt: bytes.NewReader(image)}
	r, err := OpenReader(source, int64(len(image)))
	if err != nil {
		t.Fatal(err)
	}
	before := source.reads
	value, ok, err := r.Xattr(5, types.XATTR_DECMPFS_EA_NAME)
	checkErrorKind(t, "oversized attribute", err, ErrUnsupported)
	if value != nil || ok {
		t.Fatalf("oversized attribute = %d bytes, %v", len(value), ok)
	}
	// Only the file-system tree root (6) and leaf (7) should be read, not the
	// extent tree (8), which would also fail its checksum if touched.
	if reads := source.reads - before; reads > 2 {
		t.Fatalf("oversized attribute read %d blocks, want at most 2", reads)
	}
}

// TestReaderXattrParse checks APFS xattr record parsing edge cases: xdata_len
// is ignored for stream-backed attributes, truncated stream descriptors fail,
// and embedded/stream storage flags are mutually exclusive.
func TestReaderXattrParse(t *testing.T) {
	makeRec := func(name string, flags, dataLen uint16, payload []byte) record {
		k := testKey(5, kindXattr, 10+len(name)+1)
		le.PutUint16(k[8:], uint16(len(name)+1))
		copy(k[10:], name)
		v := le.AppendUint16(le.AppendUint16(nil, flags), dataLen)
		return record{k, append(v, payload...)}
	}
	streamPayload := make([]byte, 48)
	le.PutUint64(streamPayload, 6)
	le.PutUint64(streamPayload[8:], 10)

	// Stream-backed attributes ignore xdata_len (0, 48, or inconsistent).
	for _, dataLen := range []uint16{0, 48, 0xffff} {
		name, x, err := parseXattr(makeRec("stream", xattrStream|uint16(types.XATTR_FILE_SYSTEM_OWNED), dataLen, streamPayload))
		if err != nil || name != "stream" || len(x.data) != 48 {
			t.Fatalf("dataLen %d: got %q, %v, %v", dataLen, name, x, err)
		}
	}

	// Genuinely truncated stream descriptor must still fail with ErrUnexpectedEOF.
	if _, _, err := parseXattr(makeRec("short", xattrStream, 48, make([]byte, 47))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated stream descriptor: err = %v, want io.ErrUnexpectedEOF", err)
	}

	// Embedded attribute with independent flags succeeds, and respects limit.
	if name, x, err := parseXattr(makeRec("emb", xattrEmbedded|uint16(types.XATTR_FILE_SYSTEM_OWNED), 3, []byte("abc"))); err != nil || name != "emb" || string(x.data) != "abc" {
		t.Fatalf("embedded with fs-owned: got %q, %v, %v", name, x, err)
	}
	r := openTestReader(t, rangedFixture())
	_, err := r.xattrValue(&xattr{xattrEmbedded, []byte("abc")}, 2)
	checkErrorKind(t, "oversized embedded attribute", err, ErrUnsupported)

	// Contradictory (both set) or absent (neither set) storage flags must fail
	// as malformed input, not ErrUnsupported.
	for _, flags := range []uint16{
		0,
		uint16(types.XATTR_FILE_SYSTEM_OWNED),
		xattrEmbedded | xattrStream,
		xattrEmbedded | xattrStream | uint16(types.XATTR_FILE_SYSTEM_OWNED),
	} {
		_, _, err := parseXattr(makeRec("bad", flags, 48, streamPayload))
		checkErrorKind(t, "parseXattr bad flags", err, nil)

		_, err = r.xattrValue(&xattr{flags, streamPayload}, readerMaxXattr)
		checkErrorKind(t, "xattrValue bad flags", err, nil)

		_, err = r.resourceFork(&xattr{flags, streamPayload})
		checkErrorKind(t, "resourceFork bad flags", err, nil)
	}
}

// TestReaderXattrReads checks that Xattr seeks directly to the object's
// extended-attribute records without scanning a multi-leaf directory's entries.
func TestReaderXattrReads(t *testing.T) {
	const attrName = types.XATTR_ROOTLESS_EA_NAME
	const attrVal = "MobileAsset"
	k := testKey(types.ROOT_DIR_INO_NUM, kindXattr, 10+len(attrName)+1)
	le.PutUint16(k[8:], uint16(len(attrName)+1))
	copy(k[10:], attrName)
	v := le.AppendUint16(le.AppendUint16(nil, xattrEmbedded), uint16(len(attrVal)))
	v = append(v, attrVal...)

	names := dirFixtureNames(4000)
	leaves := len(names) / dirFixtureFanout
	for _, volume := range dirFixtureVolumes {
		image := dirFixture{
			incompat:   volume.incompat,
			names:      names,
			rootXattrs: []testRecord{{k, v}},
		}.build()
		source := &countingReaderAt{ReaderAt: bytes.NewReader(image)}
		r, err := OpenReader(source, int64(len(image)))
		if err != nil {
			t.Fatal(err)
		}
		before := source.reads
		checkXattr(t, r, types.ROOT_DIR_INO_NUM, attrName, []byte(attrVal))
		if got := source.reads - before; got >= 10 {
			t.Fatalf("%s: present Xattr read %d blocks of a directory in %d leaves", volume.name, got, leaves)
		}

		// Re-open with a cold cache to verify an absent lookup also avoids scanning.
		source = &countingReaderAt{ReaderAt: bytes.NewReader(image)}
		r, err = OpenReader(source, int64(len(image)))
		if err != nil {
			t.Fatal(err)
		}
		before = source.reads
		if val, ok, err := r.Xattr(types.ROOT_DIR_INO_NUM, "com.example.missing"); val != nil || ok || err != nil {
			t.Fatalf("%s: absent Xattr = %q, %v, %v", volume.name, val, ok, err)
		}
		if got := source.reads - before; got >= 10 {
			t.Fatalf("%s: absent Xattr read %d blocks of a directory in %d leaves", volume.name, got, leaves)
		}
	}
}
