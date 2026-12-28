package apfs

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/blacktop/go-apfs/pkg/disk/dmg"
	"github.com/blacktop/go-apfs/types"
)

// dirFixture describes a volume whose root directory holds names, for the
// directory lookup tests.
type dirFixture struct {
	incompat uint64 // volume incompatible features
	names    []string
	// extraHashes supplies on-disk hashes for non-ASCII fixture names that
	// dirNameHash intentionally declines to hash.
	extraHashes map[string]uint32
	// splitBefore starts a new leaf at each of these names, so that a range
	// of equal hashes can span two leaves.
	splitBefore map[string]bool
	// rootXattrs are extended-attribute records added to the root directory.
	rootXattrs []testRecord
}

const (
	dirFixtureFanout = 40 // records in one fixture node
	dirFixtureSub    = 9  // inode number of the subdirectory "sub"
)

// build lays out a container with one checksummed, unsealed volume. Its
// file-system tree has the root directory's inode and directory records, a
// subdirectory "sub" holding "inner", and a record of a later object, split
// into leaves under as many index levels as they need. Tree nodes have
// virtual object IDs equal to their block addresses. On a volume with hashed
// names the directory records sort by hash and then name; otherwise by name,
// with a zero hash.
func (f dirFixture) build() []byte {
	fold := f.incompat&uint64(types.APFS_INCOMPAT_CASE_INSENSITIVE) != 0
	hashed := fold || f.incompat&uint64(types.APFS_INCOMPAT_NORMALIZATION_INSENSITIVE) != 0
	type rec struct {
		testRecord
		split bool
	}
	type drec struct {
		name string
		hash uint32
		id   uint64
		kind uint16
	}
	dirrecs := func(parent uint64, entries []drec) []rec {
		for i := range entries {
			if hashed {
				if h, ok := f.extraHashes[entries[i].name]; ok {
					entries[i].hash = h
				} else if h, ok := dirNameHash(entries[i].name, fold); ok {
					entries[i].hash = h
				} else {
					panic("fixture name is not ASCII: " + entries[i].name)
				}
			}
		}
		slices.SortFunc(entries, func(a, b drec) int {
			return cmp.Or(cmp.Compare(a.hash, b.hash), cmp.Compare(a.name, b.name))
		})
		var records []rec
		for _, e := range entries {
			k := testKey(parent, kindDirRec, 12+len(e.name)+1)
			le.PutUint32(k[8:], e.hash|uint32(len(e.name)+1))
			copy(k[12:], e.name)
			v := make([]byte, 18)
			le.PutUint64(v, e.id)
			le.PutUint16(v[16:], e.kind)
			records = append(records, rec{testRecord{k, v}, f.splitBefore[e.name]})
		}
		return records
	}
	inode := func(id uint64) rec { return rec{testRecord: testRecord{testKey(id, kindInode, 8), make([]byte, 92)}} }

	var root []drec
	for i, name := range f.names {
		root = append(root, drec{name: name, id: uint64(100 + i), kind: uint16(types.DT_REG)})
	}
	root = append(root, drec{name: "sub", id: dirFixtureSub, kind: uint16(types.DT_DIR)})
	leaves := []rec{inode(types.ROOT_DIR_INO_NUM)}
	for _, x := range f.rootXattrs {
		leaves = append(leaves, rec{testRecord: x})
	}
	leaves = append(leaves, dirrecs(types.ROOT_DIR_INO_NUM, root)...)
	leaves = append(leaves, inode(dirFixtureSub))
	leaves = append(leaves, dirrecs(dirFixtureSub, []drec{{name: "inner", id: 10, kind: uint16(types.DT_REG)}})...)
	leaves = append(leaves, inode(10))

	var image [][]byte
	alloc := func() int {
		image = append(image, make([]byte, readerBlockSize))
		return len(image) - 1
	}
	for range 4 { // container, checkpoint map, container map, volume
		alloc()
	}
	writeNode := func(index int, flags, level uint16, records []rec) {
		plain := make([]testRecord, len(records))
		for i, r := range records {
			plain[i] = r.testRecord
		}
		writeTestNode(image[index], flags, level, plain)
	}
	// tree writes records as a B-tree and returns the root's block, with
	// each index record holding its child's block address.
	tree := func(records []rec) int {
		level := uint16(0)
		for {
			var chunks [][]rec
			for _, r := range records {
				if n := len(chunks); n == 0 || len(chunks[n-1]) == dirFixtureFanout || (level == 0 && r.split) {
					chunks = append(chunks, nil)
				}
				chunks[len(chunks)-1] = append(chunks[len(chunks)-1], r)
			}
			var parents []rec
			for _, chunk := range chunks {
				flags := uint16(0)
				if level == 0 {
					flags |= nodeLeaf
				}
				if len(chunks) == 1 {
					flags |= nodeRoot
				}
				index := alloc()
				writeNode(index, flags, level, chunk)
				if len(chunks) == 1 {
					return index
				}
				parents = append(parents, rec{testRecord: testRecord{chunk[0].k, le.AppendUint64(nil, uint64(index))}})
			}
			records, level = parents, level+1
		}
	}
	fsRoot := tree(leaves)
	var mappings []rec
	for index := 4; index < len(image); index++ {
		k := le.AppendUint64(le.AppendUint64(nil, uint64(index)), 1)
		mappings = append(mappings, rec{testRecord: testRecord{k, le.AppendUint64(make([]byte, 8), uint64(index))}})
	}
	volumeMap := alloc()
	volumeMapRoot := tree(mappings)
	containerMapRoot := alloc()
	writeTestNode(image[containerMapRoot], nodeRoot|nodeLeaf, 0, []testRecord{{le.AppendUint64(le.AppendUint64(nil, 1000), 1), le.AppendUint64(make([]byte, 8), 3)}})

	b := image[0]
	copy(b[32:], types.NX_MAGIC)
	le.PutUint32(b[36:], readerBlockSize)
	le.PutUint64(b[40:], uint64(len(image)))
	le.PutUint64(b[16:], 1)
	le.PutUint64(b[160:], 2)
	le.PutUint64(b[184:], 1000)
	le.PutUint64(image[2][48:], uint64(containerMapRoot))
	b = image[3]
	copy(b[32:], types.APFS_MAGIC)
	le.PutUint64(b[56:], f.incompat)
	le.PutUint64(b[128:], uint64(volumeMap))
	le.PutUint64(b[136:], uint64(fsRoot))
	le.PutUint64(image[volumeMap][16:], 1)
	le.PutUint64(image[volumeMap][48:], uint64(volumeMapRoot))
	out := bytes.Join(image, nil)
	for off := 0; off < len(out); off += readerBlockSize {
		sealTestBlock(out[off : off+readerBlockSize])
	}
	return out
}

var dirFixtureVolumes = []struct {
	name         string
	incompat     uint64
	hashed, fold bool
}{
	{"case-insensitive", uint64(types.APFS_INCOMPAT_CASE_INSENSITIVE), true, true},
	{"normalization-insensitive", uint64(types.APFS_INCOMPAT_NORMALIZATION_INSENSITIVE), true, false},
	{"unhashed", 0, false, false},
}

func dirFixtureNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("File%05d.dylib", i)
	}
	return names
}

// collidingNames returns two ASCII names with the same directory hash.
func collidingNames(t testing.TB, fold bool) (string, string) {
	t.Helper()
	seen := map[uint32]string{}
	for i := range 1 << 16 {
		name := fmt.Sprintf("c%d", i)
		h, _ := dirNameHash(name, fold)
		if other, ok := seen[h]; ok {
			return other, name
		}
		seen[h] = name
	}
	t.Fatal("no hash collision found")
	return "", ""
}

// countingReaderAt counts the reads that reach its source.
type countingReaderAt struct {
	io.ReaderAt
	reads int
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.reads++
	return c.ReaderAt.ReadAt(p, off)
}

func TestReaderLookupHashed(t *testing.T) {
	for _, volume := range dirFixtureVolumes {
		t.Run(volume.name, func(t *testing.T) {
			a, b := collidingNames(t, volume.fold)
			names := append(dirFixtureNames(2000), a, b, "MixedCase", "mixedcase0", "café")
			fixture := dirFixture{
				incompat:    volume.incompat,
				names:       names,
				extraHashes: map[string]uint32{"café": 0x12345400},
				splitBefore: map[string]bool{},
			}
			if volume.hashed {
				// Start a leaf at whichever of the pair sorts second.
				fixture.splitBefore[max(a, b)] = true
			}
			image := fixture.build()
			r := openTestReader(t, image)
			if r.hashedNames != volume.hashed || r.foldNames != volume.fold {
				t.Fatalf("hashedNames %v foldNames %v", r.hashedNames, r.foldNames)
			}
			entries, err := r.ReadDirID(types.ROOT_DIR_INO_NUM)
			if err != nil || len(entries) != len(names)+1 {
				t.Fatal(len(entries), err)
			}
			byName := make(map[string]Entry, len(entries))
			for _, want := range entries {
				byName[want.Name] = want
				got, err := r.Lookup("/" + want.Name)
				if err != nil || got != want {
					t.Fatalf("Lookup(%q) = %v, %v; want %v", want.Name, got, err, want)
				}
			}
			inner, err := r.Lookup("/sub/inner")
			if err != nil || inner.ID != 10 {
				t.Fatal(inner, err)
			}
			// A case-insensitive volume finds an ASCII name whatever the case of
			// its letters, and gives the entry the name the directory has; any
			// other volume matches names exactly. A name that is not ASCII is
			// matched exactly everywhere.
			folded := []struct {
				path string
				want Entry
			}{
				{"/MIXEDCASE", byName["MixedCase"]},
				{"/mixedCase", byName["MixedCase"]},
				{"/file00001.dylib", byName["File00001.dylib"]},
				{"/" + strings.ToUpper(a), byName[a]},
				{"/" + strings.ToUpper(b), byName[b]},
				{"/sub/Inner", inner},
				{"/SUB/inner", inner},
			}
			missing := []string{"/missing", "/File00001.dylib/x", "/Café", "/CAFÉ", "/naïve", "/a\x00b"}
			for _, f := range folded {
				if !volume.fold {
					missing = append(missing, f.path)
				} else if got, err := r.Lookup(f.path); err != nil || got != f.want {
					t.Fatalf("Lookup(%q) = %v, %v; want %v", f.path, got, err, f.want)
				}
			}
			for _, path := range missing {
				_, err := r.Lookup(path)
				if !errContains(err, "APFS path component missing") {
					t.Fatalf("Lookup(%q): error = %v, want a missing component", path, err)
				}
			}
		})
	}
}

// TestReaderLookupExactPreferred checks that on a case-insensitive volume, if a
// malformed directory contains entries differing only in ASCII case, Lookup
// prefers the exact match over a case-folded match.
func TestReaderLookupExactPreferred(t *testing.T) {
	image := dirFixture{
		incompat: uint64(types.APFS_INCOMPAT_CASE_INSENSITIVE),
		names:    []string{"Dup", "dup"},
	}.build()
	r := openTestReader(t, image)
	entries, err := r.ReadDirID(types.ROOT_DIR_INO_NUM)
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	for _, tc := range []struct {
		path string
		want Entry
	}{
		{"/Dup", byName["Dup"]},
		{"/dup", byName["dup"]},
		{"/DUP", byName["Dup"]},
	} {
		if got, err := r.Lookup(tc.path); err != nil || got != tc.want {
			t.Fatalf("Lookup(%q) = %v, %v; want %v", tc.path, got, err, tc.want)
		}
	}
}

// TestReaderLookupReads checks that a lookup on a volume with hashed names
// reads the path from the root to one leaf instead of the whole directory, and
// that StatID does so on every volume.
func TestReaderLookupReads(t *testing.T) {
	names := dirFixtureNames(4000)
	leaves := len(names) / dirFixtureFanout
	for _, volume := range dirFixtureVolumes {
		image := dirFixture{incompat: volume.incompat, names: names}.build()
		source := &countingReaderAt{ReaderAt: bytes.NewReader(image)}
		r, err := OpenReader(source, int64(len(image)))
		if err != nil {
			t.Fatal(err)
		}
		// reads returns the blocks that read reads past those already cached.
		reads := func(read func() error) int {
			before := source.reads
			if err := read(); err != nil {
				t.Fatal(err)
			}
			return source.reads - before
		}
		lookup := reads(func() error { _, err := r.Lookup("/" + names[len(names)/2]); return err })
		if volume.hashed && lookup >= 10 {
			t.Fatalf("%s: a seek read %d blocks", volume.name, lookup)
		}
		if !volume.hashed && (lookup < leaves || lookup > leaves+20) {
			t.Fatalf("%s: a scan read %d blocks of a directory in %d leaves", volume.name, lookup, leaves)
		}
		if stat := reads(func() error { _, err := r.StatID(types.ROOT_DIR_INO_NUM); return err }); stat >= 10 {
			t.Fatalf("%s: StatID read %d blocks of a directory in %d leaves", volume.name, stat, leaves)
		}
	}
}

// TestReaderLookupShortRecord checks that a hashed lookup still reports a
// directory record of the directory too short to hold a hash.
func TestReaderLookupShortRecord(t *testing.T) {
	image := dirFixture{incompat: uint64(types.APFS_INCOMPAT_NORMALIZATION_INSENSITIVE), names: []string{"a"}}.build()
	// Shorten the first directory record's key (record 1 of the one leaf) to
	// 8 bytes.
	r := openTestReader(t, image)
	leaf := int(r.root)
	block := testBlock(image, leaf)
	le.PutUint16(block[56+8+2:], 8)
	sealTestBlock(block)
	r = openTestReader(t, image)
	if _, err := r.Lookup("/a"); !errContains(err, "short APFS directory record") {
		t.Fatalf("error = %v, want a short directory record", err)
	}
}

// TestDirNameHashVectors checks dirNameHash against on-disk hashes produced by
// macOS hdiutil (testdata/test.dmg), as well as length and ASCII boundaries.
func TestDirNameHashVectors(t *testing.T) {
	for _, tc := range []struct {
		name string
		fold bool
		want uint32
		ok   bool
	}{
		{"private-dir", true, 0xaca68c00, true},
		{"root", true, 0xb671e400, true},
		{"root", false, 0xb671e400, true},
		{"README.md", true, 0x83bd5c00, true},
		{"readme.md", false, 0x83bd5c00, true},
		{"café", true, 0, false},
		{"café", false, 0, false},
		{strings.Repeat("a", 256), true, 0, false},
	} {
		got, ok := dirNameHash(tc.name, tc.fold)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("dirNameHash(%q, fold=%v) = (%#08x, %v); want (%#08x, %v)", tc.name, tc.fold, got, ok, tc.want, tc.ok)
		}
	}
	if _, ok := dirNameHash(strings.Repeat("a", 255), true); !ok {
		t.Fatal("dirNameHash rejected 255-byte ASCII name")
	}
	folded, _ := dirNameHash("README.md", true)
	if unfolded, _ := dirNameHash("README.md", false); unfolded == folded {
		t.Fatalf("expected case-sensitive hash for README.md to differ from folded hash %#08x", folded)
	}
}

// openTestDMG opens the APFS container in testdata/test.dmg, closing it when
// the test ends.
func openTestDMG(t *testing.T) *Reader {
	t.Helper()
	d, err := dmg.Open("testdata/test.dmg", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	r, err := OpenReader(d, int64(d.GetSize()))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestReaderLookupFixtureDMG verifies hashed Lookup against a real macOS
// hdiutil-created APFS volume in testdata/test.dmg.
func TestReaderLookupFixtureDMG(t *testing.T) {
	r := openTestDMG(t)
	if !r.hashedNames || !r.foldNames {
		t.Fatalf("testdata/test.dmg: hashedNames=%v foldNames=%v; want true, true", r.hashedNames, r.foldNames)
	}
	entries, err := r.ReadDirID(types.ROOT_DIR_INO_NUM)
	if err != nil || len(entries) == 0 {
		t.Fatalf("ReadDirID(root): entries=%v err=%v", entries, err)
	}
	var readme Entry
	for _, want := range entries {
		if want.Name == "README.md" {
			readme = want
		}
		got, err := r.Lookup("/" + want.Name)
		if err != nil || got != want {
			t.Fatalf("Lookup(%q) = %v, %v; want %v", want.Name, got, err, want)
		}
	}
	// The volume is case-insensitive, so a name in another case finds the
	// entry, which keeps the name the directory holds.
	if got, err := r.Lookup("/readme.md"); err != nil || got != readme {
		t.Fatalf("Lookup(/readme.md) = %v, %v; want %v", got, err, readme)
	}
}

// TestReaderLookupImage checks Lookup against a directory scan for every name
// of a real APFS image, such as a restore image's system volume extracted as
// a raw container. Set APFS_LOOKUP_IMAGE to its path to run it.
func TestReaderLookupImage(t *testing.T) {
	path := os.Getenv("APFS_LOOKUP_IMAGE")
	if path == "" {
		t.Skip("APFS_LOOKUP_IMAGE is not set")
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	r, err := OpenReader(file, info.Size())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("hashed names %v, case-folded %v", r.hashedNames, r.foldNames)
	checked, hashed := 0, 0
	var walk func(dir string, id uint64)
	walk = func(dir string, id uint64) {
		entries, err := r.ReadDirID(id)
		if err != nil {
			t.Fatal(dir, err)
		}
		for _, entry := range entries {
			path := dir + "/" + entry.Name
			if got, err := r.Lookup(path); err != nil || got != entry {
				t.Fatalf("Lookup(%q) = %v, %v; want %v", path, got, err, entry)
			}
			checked++
			if _, ok := dirNameHash(entry.Name, r.foldNames); ok && r.hashedNames {
				hashed++
			}
			if entry.Type == uint16(types.DT_DIR) {
				walk(path, entry.ID)
			}
		}
	}
	walk("", types.ROOT_DIR_INO_NUM)
	t.Logf("looked up %d names, %d by hash", checked, hashed)
}

// BenchmarkReaderLookupDir looks up every name of a directory of 5000
// entries, once by seeking to each name's hashed key and once by scanning
// the directory for each, as Lookup does on a volume without hashed keys.
func BenchmarkReaderLookupDir(b *testing.B) {
	names := dirFixtureNames(5000)
	image := dirFixture{incompat: uint64(types.APFS_INCOMPAT_NORMALIZATION_INSENSITIVE), names: names}.build()
	for _, mode := range []string{"seek", "scan"} {
		b.Run(mode, func(b *testing.B) {
			for b.Loop() {
				r := openTestReader(b, image)
				r.hashedNames = mode == "seek"
				for _, name := range names {
					if _, err := r.Lookup("/" + name); err != nil {
						b.Fatal(err)
					}
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(names)), "ns/lookup")
		})
	}
}
