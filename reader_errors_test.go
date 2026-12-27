package apfs

import (
	"bytes"
	"errors"
	"testing"

	"github.com/blacktop/go-apfs/types"
)

// TestReaderOpenErrorKinds checks that a caller can tell an image that Reader
// does not support from a damaged one.
func TestReaderOpenErrorKinds(t *testing.T) {
	block := func(index int, change func(b []byte)) func([]byte) {
		return func(image []byte) {
			change(testBlock(image, index))
			sealTestBlock(testBlock(image, index))
		}
	}
	for _, tc := range []struct {
		name   string
		change func(image []byte)
		want   error // nil for damage
	}{
		{"two volumes", block(0, func(b []byte) { le.PutUint64(b[192:], 101) }), ErrUnsupported},
		{"no volume", block(0, func(b []byte) { le.PutUint64(b[184:], 0) }), ErrUnsupported},
		{"checkpoint tree", block(0, func(b []byte) { le.PutUint32(b[104:], 1<<31|1) }),
			ErrUnsupported},
		{"8 KiB blocks", func(image []byte) {
			le.PutUint32(image[36:], 8192)
			sealTestBlock(image[:8192])
		}, ErrUnsupported},
		{"HFS+", func(image []byte) {
			clear(image[:readerBlockSize])
			copy(image[1024:], "H+")
		}, ErrUnsupported},
		{"encrypted tree root", block(5, func(b []byte) {
			// The value of the map's first record, which is the last one.
			le.PutUint32(b[readerBlockSize-40-16:], uint32(types.OMAP_VAL_ENCRYPTED))
		}), ErrEncrypted},
		{"8 KiB blocks and a bad checksum",
			block(0, func(b []byte) { le.PutUint32(b[36:], 8192) }), nil},
		{"invalid block size", block(0, func(b []byte) { le.PutUint32(b[36:], 5000) }), nil},
		{"no superblock", func(image []byte) { clear(image[:readerBlockSize]) }, nil},
		{"corrupt superblock", func(image []byte) { image[2000] ^= 1 }, nil},
		{"checkpoints outside the image",
			block(0, func(b []byte) { le.PutUint32(b[104:], 1000) }), nil},
	} {
		image := rangedFixture()
		tc.change(image)
		_, err := OpenReader(bytes.NewReader(image), int64(len(image)))
		checkErrorKind(t, tc.name, err, tc.want)
	}
}

// checkErrorKind checks that err wraps want or, if want is nil, that it is an
// error of a damaged image.
func checkErrorKind(t *testing.T, name string, err, want error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: no error", name)
	}
	if want == nil && errors.Is(err, ErrUnsupported) {
		t.Fatalf("%s: damage reported as unsupported: %v", name, err)
	}
	if want != nil && !(errors.Is(err, want) && errors.Is(err, ErrUnsupported)) {
		t.Fatalf("%s: error = %v, want %v", name, err, want)
	}
}

func TestReaderCompressionErrorKinds(t *testing.T) {
	r := openTestReader(t, rangedFixture())
	header := func(method uint32) *xattr {
		data := le.AppendUint32(le.AppendUint32(nil, decmpfsMagic), method)
		return &xattr{xattrEmbedded, le.AppendUint64(data, 1)}
	}
	embedded := &xattr{xattrEmbedded, []byte("fork")}
	for _, tc := range []struct {
		name                  string
		compression, resource *xattr
		want                  error
	}{
		{"uncompressed type 1", header(1), nil, ErrUnsupported},
		{"dataless type 5", header(5), nil, ErrUnsupported},
		{"embedded fork", header(cmpRsrcLZVN), embedded, ErrUnsupported},
		{"missing fork", header(cmpRsrcLZVN), nil, nil},
		{"bad magic", &xattr{xattrEmbedded, make([]byte, 16)}, nil, nil},
	} {
		_, err := r.openCompressed(tc.compression, tc.resource)
		checkErrorKind(t, tc.name, err, tc.want)
	}
}

// TestReaderEncryptedExtent checks that ciphertext is refused, but neither a
// hole nor plain data on a volume that is merely not marked unencrypted.
func TestReaderEncryptedExtent(t *testing.T) {
	extent := func(physical, crypto uint64) record {
		value := le.AppendUint64(le.AppendUint64(nil, readerBlockSize), physical)
		return record{make([]byte, 16), le.AppendUint64(value, crypto)}
	}
	for _, tc := range []struct {
		encrypted        bool
		physical, crypto uint64
		want             error
	}{
		{true, 1, 7, ErrEncrypted},
		{true, 1, 0, nil},
		{true, 0, 7, nil},
		{false, 1, 7, nil},
	} {
		r := &Reader{encrypted: tc.encrypted}
		if _, err := r.parseExtent(extent(tc.physical, tc.crypto)); !errors.Is(err, tc.want) {
			t.Fatalf("%+v: error = %v", tc, err)
		}
	}
	// A real volume made by macOS sets the flag, so its offset is right.
	if openTestDMG(t).encrypted {
		t.Fatal("testdata/test.dmg read as an encrypted volume")
	}
}
