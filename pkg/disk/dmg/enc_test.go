package dmg

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// encryptedTestImage builds a legacy-password container that also accepts key.
func encryptedTestImage(t *testing.T, plain []byte) (hdr EncryptionHeader, data []byte, key string) {
	t.Helper()
	const blockSize = 512
	aesKey := bytes.Repeat([]byte{0x5a}, 16)
	hmacKey := bytes.Repeat([]byte{0xa5}, 20)
	hdr = EncryptionHeader{
		Version: 2, DataEncKeyBits: 128, HmacKeyBits: 160,
		Blocksize: blockSize, Datasize: uint64(len(plain)),
		KdfAlgorithm: 103, KdfIterationCount: 1, KdfSaltLen: 20,
		BlobEncIvSize: des.BlockSize, BlobEncKeyBits: 192,
		BlobEncAlgorithm: blobEncAlgorithm3DESLegacy,
		BlobEncPadding:   blobEncPaddingPKCS7, BlobEncMode: blobEncModeCBC,
		EncryptedKeyblobSize: 64,
	}
	copy(hdr.Magic[:], EncryptedMagic)
	hdr.Dataoffset = uint64(binary.Size(hdr))
	dk, err := pbkdf2.Key(sha1.New, "password", hdr.KdfSalt[:20], int(hdr.KdfIterationCount), 24)
	if err != nil {
		t.Fatal(err)
	}
	tdes, err := des.NewTripleDESCipher(dk)
	if err != nil {
		t.Fatal(err)
	}
	keyblob := make([]byte, 64)
	copy(keyblob, aesKey)
	copy(keyblob[len(aesKey):], hmacKey)
	cipher.NewCBCEncrypter(tdes, hdr.BlobEncIv[:des.BlockSize]).CryptBlocks(keyblob, keyblob)
	copy(hdr.EncryptedKeyblob1[:], keyblob[:32])
	copy(hdr.EncryptedKeyblob2[:], keyblob[32:])
	blk, err := aes.NewCipher(aesKey)
	if err != nil {
		t.Fatal(err)
	}
	data = make([]byte, (len(plain)+blockSize-1)/blockSize*blockSize)
	copy(data, plain)
	for offset := 0; offset < len(data); offset += blockSize {
		mac := hmac.New(sha1.New, hmacKey)
		if err := binary.Write(mac, binary.BigEndian, uint32(offset/blockSize)); err != nil {
			t.Fatal(err)
		}
		chunk := data[offset : offset+blockSize]
		cipher.NewCBCEncrypter(blk, mac.Sum(nil)[:aes.BlockSize]).CryptBlocks(chunk, chunk)
	}
	return hdr, data, hex.EncodeToString(aesKey) + hex.EncodeToString(hmacKey)
}

func writeEncryptedTestImage(t *testing.T, hdr EncryptionHeader, data []byte) (string, []byte) {
	t.Helper()
	var image bytes.Buffer
	if err := binary.Write(&image, binary.BigEndian, hdr); err != nil {
		t.Fatal(err)
	}
	image.Write(data)
	path := filepath.Join(t.TempDir(), "encrypted.dmg")
	if err := os.WriteFile(path, image.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, image.Bytes()
}

func decryptedTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	return dir
}

func assertFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("file contents changed: %s", path)
	}
}

func assertTempOutputs(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(want) {
		t.Fatalf("temporary directory has %d entries, want %d: %v", len(entries), len(want), entries)
	}
	for i, entry := range entries {
		if entry.Name() != filepath.Base(want[i]) {
			t.Errorf("unexpected temporary output %q, want %q", entry.Name(), want[i])
		}
	}
}

func TestDecryptTempOwnership(t *testing.T) {
	for _, password := range []bool{false, true} {
		name := "key"
		if password {
			name = "password"
		}
		t.Run(name, func(t *testing.T) {
			plain := bytes.Repeat([]byte("plaintext"), 100)
			hdr, data, key := encryptedTestImage(t, plain)
			path, original := writeEncryptedTestImage(t, hdr, data)
			dir := decryptedTestDir(t)
			var output string
			var err error
			if password {
				output, err = DecryptDMGWithPassword(path, "password")
			} else {
				output, err = DecryptDMGWithKey(path, key)
			}
			if err != nil {
				t.Fatal(err)
			}
			assertFileBytes(t, output, plain)
			assertTempOutputs(t, dir, output)
			if err := os.Remove(output); err != nil {
				t.Fatal(err)
			}
			assertTempOutputs(t, dir)
			assertFileBytes(t, path, original)
		})
	}
}

func TestDecryptFailureCleanup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		password bool
		badKey   bool
		mutate   func(*EncryptionHeader)
		wantErr  string
	}{
		{name: "unsupported AES size", mutate: func(h *EncryptionHeader) { h.DataEncKeyBits = 192 }, wantErr: "unsupported AES key size"},
		{name: "invalid AES key", badKey: true, wantErr: "failed to create AES"},
		{name: "data seek", mutate: func(h *EncryptionHeader) { h.Dataoffset = ^uint64(0) }, wantErr: "failed to seek to data offset"},
		{name: "password KDF", password: true, mutate: func(h *EncryptionHeader) { h.KdfAlgorithm = 0 }, wantErr: "unsupported key derivation"},
		{name: "password keyblob alignment", password: true, mutate: func(h *EncryptionHeader) { h.EncryptedKeyblobSize = 31 }, wantErr: "not a multiple of block size"},
		{name: "password keyblob length", password: true, mutate: func(h *EncryptionHeader) { h.HmacKeyBits = 512 }, wantErr: "invalid keyblob size"},
		{name: "password delegated decrypt", password: true, mutate: func(h *EncryptionHeader) { h.DataEncKeyBits = 192 }, wantErr: "unsupported AES key size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hdr, data, key := encryptedTestImage(t, bytes.Repeat([]byte{'x'}, 512))
			if tc.mutate != nil {
				tc.mutate(&hdr)
			}
			path, original := writeEncryptedTestImage(t, hdr, data)
			dir := decryptedTestDir(t)
			var output string
			var err error
			switch {
			case tc.password:
				output, err = DecryptDMGWithPassword(path, "password")
			case tc.badKey:
				output, err = decryptDMGWithKeys(path, []byte{1}, nil)
			default:
				output, err = DecryptDMGWithKey(path, key)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || output != "" {
				t.Errorf("output=%q error=%v, want %q", output, err, tc.wantErr)
			}
			assertFileBytes(t, path, original)
			assertTempOutputs(t, dir)
		})
	}
}

func TestDecryptRejectsMalformedHeaders(t *testing.T) {
	const dataSize = 1024
	for _, tc := range []struct {
		name     string
		password bool // the field is only used with a password
		mutate   func(*EncryptionHeader)
		wantErr  string
	}{
		{"zero block size", false, func(h *EncryptionHeader) { h.Blocksize = 0 }, "invalid block size 0"},
		{"unaligned block size", false, func(h *EncryptionHeader) { h.Blocksize = 520 },
			"invalid block size 520"},
		{"block size past file", false, func(h *EncryptionHeader) { h.Blocksize = 0xFFFFFFF0 },
			"block size 4294967280 exceeds"},
		{"data size past file", false, func(h *EncryptionHeader) { h.Datasize = dataSize + 1 },
			"data size 1025"},
		{"data size overflow", false, func(h *EncryptionHeader) { h.Datasize = math.MaxUint64 },
			"data size 18446744073709551615"},
		{"data offset past file", false, func(h *EncryptionHeader) { h.Dataoffset = 1 << 40 },
			"failed to seek to data offset"},
		{"padding past file", false, func(h *EncryptionHeader) { h.Dataoffset += 16 }, "data size 1024"},
		{"IV size past array", true, func(h *EncryptionHeader) { h.BlobEncIvSize = 33 },
			"invalid keyblob IV size 33"},
		{"IV size not a block", true, func(h *EncryptionHeader) { h.BlobEncIvSize = 16 },
			"invalid keyblob IV size 16"},
		{"keyblob past arrays", true, func(h *EncryptionHeader) { h.EncryptedKeyblobSize = 72 },
			"invalid keyblob size 72"},
		{"no iterations", true, func(h *EncryptionHeader) { h.KdfIterationCount = 0 },
			"iteration count 0"},
		{"too many iterations", true,
			func(h *EncryptionHeader) { h.KdfIterationCount = MaxKDFIterations + 1 },
			"iteration count 67108865 is outside 1 to 67108864"},
		{"key sizes overflow", true,
			func(h *EncryptionHeader) { h.DataEncKeyBits, h.HmacKeyBits = math.MaxUint32, math.MaxUint32 },
			"invalid keyblob size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hdr, data, key := encryptedTestImage(t, bytes.Repeat([]byte{'x'}, dataSize))
			tc.mutate(&hdr)
			path, _ := writeEncryptedTestImage(t, hdr, data)
			dir := decryptedTestDir(t)
			_, err := DecryptDMGWithPassword(path, "password")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("password error = %v, want %q", err, tc.wantErr)
			}
			if !tc.password {
				_, err := DecryptDMGWithKey(path, key)
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("key error = %v, want %q", err, tc.wantErr)
				}
			}
			assertTempOutputs(t, dir)
		})
	}
}

// TestDecryptStreamsLargeBlocks uses a block larger than the buffer and a data
// size that is not a multiple of the AES block size.
func TestDecryptStreamsLargeBlocks(t *testing.T) {
	const blockSize = 4 * decryptBufferSize
	plain := make([]byte, blockSize+decryptBufferSize+5)
	for i := range plain {
		plain[i] = byte(i * 7 >> 3)
	}
	hdr, _, key := encryptedTestImage(t, nil)
	hdr.Blocksize, hdr.Datasize = blockSize, uint64(len(plain))
	raw, err := hex.DecodeString(key)
	if err != nil {
		t.Fatal(err)
	}
	blk, err := aes.NewCipher(raw[:16])
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 2*blockSize)
	copy(data, plain)
	for i := range 2 {
		mac := hmac.New(sha1.New, raw[16:])
		mac.Write([]byte{0, 0, 0, byte(i)})
		chunk := data[i*blockSize : (i+1)*blockSize]
		cipher.NewCBCEncrypter(blk, mac.Sum(nil)[:aes.BlockSize]).CryptBlocks(chunk, chunk)
	}
	path, _ := writeEncryptedTestImage(t, hdr, data)
	decryptedTestDir(t)
	output, err := DecryptDMGWithKey(path, key)
	if err != nil {
		t.Fatal(err)
	}
	assertFileBytes(t, output, plain)
}

func TestDiskutilCommandHidesPassword(t *testing.T) {
	const password = "s3cret pass"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd, err := diskutilCommand(ctx, "-in.dmg", "out.dmg", password)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/usr/sbin/diskutil", "image", "create", "from", "--stdinpass",
		"--format", "UDRO", "--", "-in.dmg", "out.dmg"}
	if cmd.Path != want[0] || !slices.Equal(cmd.Args, want) || cmd.Env != nil {
		t.Errorf("command = %s %q, env %q", cmd.Path, cmd.Args, cmd.Env)
	}
	stdin, err := io.ReadAll(cmd.Stdin)
	if err != nil || string(stdin) != password+"\x00" {
		t.Errorf("stdin = %q, %v", stdin, err)
	}
	if err := cmd.Run(); !errors.Is(err, context.Canceled) {
		t.Errorf("Run error = %v, want the context's error", err)
	}
}

// useSecureFixture copies the encrypted fixture to name in a new working directory.
func useSecureFixture(t *testing.T, name string) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("needs diskutil")
	}
	image, err := os.ReadFile("../../../testdata/secure.dmg")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if err := os.WriteFile(name, image, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDecryptWithDiskutil(t *testing.T) {
	useSecureFixture(t, "disk987") // diskutil takes this relative path for a device
	dir := decryptedTestDir(t)
	for _, password := range []string{"wrong", "nul\x00"} {
		if _, err := DecryptDMGWithPassword("disk987", password); err == nil {
			t.Errorf("password %q: no error", password)
		}
		assertTempOutputs(t, dir)
	}
	output, err := DecryptDMGWithPassword("disk987", "password")
	if err != nil {
		t.Fatal(err)
	}
	assertTempOutputs(t, dir, output)
	info, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() == 0 || info.Mode().Perm() != 0o600 {
		t.Errorf("decrypted image has %d bytes and mode %s, want 0600", info.Size(), info.Mode())
	}
}

func TestDiskutilCommandRejectsNULPassword(t *testing.T) {
	const password = "a\x00b"
	_, err := diskutilCommand(t.Context(), "in", "out", password)
	if err == nil || strings.Contains(err.Error(), password) {
		t.Errorf("NUL password error = %v", err)
	}
}

func TestDiskutilTimeoutAndRedaction(t *testing.T) {
	if got := diskutilTimeout(60 * diskutilMinRate); got != diskutilBaseTimeout+time.Minute {
		t.Errorf("timeout = %s", got)
	}
	if got := diskutilTimeout(math.MaxInt64); got < diskutilBaseTimeout {
		t.Errorf("timeout overflowed: %s", got)
	}
	if got := redactPassword(" bad pw: pw\n", "pw"); got != "bad [redacted]: [redacted]" {
		t.Errorf("redacted output = %q", got)
	}
	if got := redactPassword("failed\n", ""); got != "failed" {
		t.Errorf("output = %q", got)
	}
}

func TestRunConversionIgnoresHeldOutput(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("needs sh")
	}
	for _, tc := range []struct {
		script string
		ok     bool
	}{{"echo done; sleep 1 & exit 0", true}, {"echo done; sleep 1 & exit 3", false}} {
		cmd := exec.CommandContext(t.Context(), sh, "-c", tc.script)
		cmd.WaitDelay = 10 * time.Millisecond
		output, err := runConversion(cmd)
		if (err == nil) != tc.ok || string(output) != "done\n" {
			t.Errorf("%q: output %q, error %v, want ok=%t", tc.script, output, err, tc.ok)
		}
	}
}

func TestIterationLimitCoversCMS(t *testing.T) {
	hdr, data, _ := encryptedTestImage(t, bytes.Repeat([]byte{'x'}, 512))
	hdr.BlobEncAlgorithm = blobEncAlgorithm3DESCMS
	hdr.KdfIterationCount = MaxKDFIterations + 1
	path, _ := writeEncryptedTestImage(t, hdr, data)
	const secure = "../../../testdata/secure.dmg"
	limit := MaxKDFIterations
	t.Cleanup(func() { MaxKDFIterations = limit })
	for _, tc := range []struct {
		name, path string
		limit      uint32
		want       string
	}{
		{"synthetic header", path, limit, "iteration count 67108865 is outside 1 to 67108864"},
		// "make test-dmgs" rebuilds secure.dmg, and hdiutil picks a new count each time.
		{"secure.dmg", secure, 1, "is outside 1 to 1 (MaxKDFIterations)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			MaxKDFIterations = tc.limit
			dir := decryptedTestDir(t)
			// The NUL keeps a missing check from starting diskutil.
			_, err := DecryptDMGWithPassword(tc.path, "nul\x00")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			assertTempOutputs(t, dir)
		})
	}
}

// TestKeyblobHoldsKeys calls the check that runs before the key derivation.
func TestKeyblobHoldsKeys(t *testing.T) {
	hdr, _, _ := encryptedTestImage(t, nil)
	for _, tc := range []struct {
		size uint32
		ok   bool
	}{{0, false}, {32, false}, {40, true}, {64, true}} { // the keys take 16+20 bytes
		hdr.EncryptedKeyblobSize = tc.size
		if err := hdr.checkKeyblob(); (err == nil) != tc.ok {
			t.Errorf("keyblob of %d bytes: error = %v, want ok=%t", tc.size, err, tc.ok)
		}
	}
}
