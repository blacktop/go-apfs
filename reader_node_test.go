package apfs

import (
	"bytes"
	"math/rand/v2"
	"runtime"
	"testing"

	"github.com/blacktop/go-apfs/types"
	lru "github.com/hashicorp/golang-lru/v2"
)

// mapFixture returns a Reader over one object-map leaf in block 0 that holds
// the given (object, transaction) keys, each mapped to 1 + its index.
func mapFixture(keys [][2]uint64) *Reader {
	image := make([]byte, readerBlockSize)
	var records []testRecord
	for i, k := range keys {
		records = append(records, testRecord{
			le.AppendUint64(le.AppendUint64(nil, k[0]), k[1]),
			le.AppendUint64(make([]byte, 8), uint64(i+1)),
		})
	}
	writeTestNode(image, nodeRoot|nodeLeaf, 0, records)
	sealTestBlock(image)
	return bareReader(image)
}

// bareReader returns a Reader over blocks without a container around them,
// whose file-system tree root is block 0.
func bareReader(image []byte) *Reader {
	cache, _ := lru.New[uint64, *readerBlock](readerBlockCache)
	return &Reader{source: bytes.NewReader(image), size: int64(len(image)), cache: cache}
}

// TestReaderMapping compares the search of an object map with a linear scan,
// for objects with several transactions and gaps between them.
func TestReaderMapping(t *testing.T) {
	keys := [][2]uint64{{3, 2}, {3, 5}, {3, 9}, {4, 1}, {7, 4}, {7, 6}}
	r := mapFixture(keys)
	for object := uint64(0); object < 10; object++ {
		for transaction := uint64(0); transaction < 12; transaction++ {
			want := uint64(0)
			for i, k := range keys {
				if k[0] == object && k[1] <= transaction {
					want = uint64(i + 1)
				}
			}
			got, err := r.mapping(0, object, transaction)
			if got != want || (err == nil) != (want != 0) {
				t.Fatalf("mapping(%d, %d) = %d, %v; want %d", object, transaction, got, err, want)
			}
		}
	}
}

// TestReaderNodeOrder checks that a node whose keys are out of order, which a
// binary search would misread, is an error.
func TestReaderNodeOrder(t *testing.T) {
	r := mapFixture([][2]uint64{{4, 1}, {3, 1}, {5, 1}})
	if _, err := r.mapping(0, 5, 1); !errContains(err, "out of order") {
		t.Fatalf("object map: error = %v, want keys out of order", err)
	}
	image := make([]byte, readerBlockSize)
	writeTestNode(image, nodeRoot|nodeLeaf, 0, []testRecord{
		{testKey(5, kindXattr, 8), nil}, {testKey(5, kindInode, 8), nil},
	})
	sealTestBlock(image)
	r = bareReader(image)
	if _, err := r.StatID(5); !errContains(err, "out of order") {
		t.Fatalf("file-system tree: error = %v, want keys out of order", err)
	}
}

// TestReaderNodeShortHashedKey checks that a directory key too short to hold a
// hash is an error, and does not hide that the keys around it are out of order.
func TestReaderNodeShortHashedKey(t *testing.T) {
	key := func(hash uint32) testRecord {
		k := testKey(types.ROOT_DIR_INO_NUM, kindDirRec, 14)
		le.PutUint32(k[8:], hash<<types.J_DREC_HASH_SHIFT|2)
		return testRecord{k, make([]byte, 18)}
	}
	hash, _ := dirNameHash("a", true)
	hash >>= types.J_DREC_HASH_SHIFT
	short := testRecord{testKey(types.ROOT_DIR_INO_NUM, kindDirRec, 8), nil}
	image := make([]byte, readerBlockSize)
	writeTestNode(image, nodeRoot|nodeLeaf, 0, []testRecord{key(hash + 1), short, key(hash)})
	sealTestBlock(image)
	r := bareReader(image)
	r.hashedNames, r.foldNames = true, true
	if _, err := r.Lookup("/a"); !errContains(err, "short APFS directory record") {
		t.Fatalf("error = %v, want a short directory record", err)
	}
}

// TestReaderShortMapping checks that an object map with a value too short to
// hold an address is an error, even if a search would select another record.
func TestReaderShortMapping(t *testing.T) {
	key := func(object uint64) []byte {
		return le.AppendUint64(le.AppendUint64(nil, object), 1)
	}
	volume := testRecord{key(100), le.AppendUint64(make([]byte, 8), 3)}
	image := rangedFixture()
	for _, tc := range []struct {
		size  int
		valid bool
	}{{4, false}, {7, false}, {8, true}} {
		omap := testBlock(image, 2)
		clear(omap)
		writeTestNode(omap, nodeRoot|nodeLeaf, 0, []testRecord{
			{key(99), make([]byte, tc.size)}, volume,
		})
		sealTestBlock(omap)
		_, err := OpenReader(bytes.NewReader(image), int64(len(image)))
		if tc.valid && err != nil || !tc.valid && !errContains(err, "short APFS mapping") {
			t.Fatalf("%d-byte value: error = %v, want valid = %t", tc.size, err, tc.valid)
		}
	}
}

// TestReaderNodeCached checks that repeated walks reuse the validated nodes
// of the block cache instead of parsing them again.
func TestReaderNodeCached(t *testing.T) {
	image := dirFixture{
		incompat: uint64(types.APFS_INCOMPAT_CASE_INSENSITIVE),
		names:    dirFixtureNames(2000),
	}.build()
	r := openTestReader(t, image)
	if _, err := r.StatID(dirFixtureSub); err != nil {
		t.Fatal(err)
	}
	block, _ := r.cache.Peek(r.root)
	node := block.node
	const runs = 100
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		if _, err := r.StatID(dirFixtureSub); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	if block.node != node || node == nil {
		t.Fatal("a walk replaced the cached node")
	}
	// Materializing the records of one node alone takes 48 bytes for each.
	if perStat := (after.TotalAlloc - before.TotalAlloc) / runs; perStat >= 48*dirFixtureFanout {
		t.Fatalf("a warm StatID allocates %d bytes", perStat)
	}
}

// TestReaderNodeSearch compares range searches of random leaves, with runs of
// equal keys, against a scan of all their records.
func TestReaderNodeSearch(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	for range 200 {
		var records []testRecord
		counts := map[uint64]int{}
		object := uint64(1)
		for range random.IntN(60) {
			object += uint64(random.IntN(3))
			records = append(records, testRecord{testKey(object, kindInode, 8), nil})
			counts[object]++
		}
		image := make([]byte, readerBlockSize)
		writeTestNode(image, nodeRoot|nodeLeaf, 0, records)
		sealTestBlock(image)
		r := bareReader(image)
		for want := range object + 2 {
			got, err := r.records(want, false)
			if err != nil || len(got) != counts[want] {
				t.Fatalf("object %d: %d records, %v; want %d", want, len(got), err, counts[want])
			}
		}
	}
}
