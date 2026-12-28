package dmg

import (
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
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	EncryptedMagic = "encrcdsa"

	blobEncAlgorithm3DESLegacy = 17
	blobEncAlgorithm3DESCMS    = 0x80000001
	blobEncModeCBC             = 6
	blobEncPaddingPKCS7        = 7

	// decryptBufferSize is a multiple of the AES block size.
	decryptBufferSize = 64 << 10

	// diskutil gets a fixed allowance plus time in proportion to the image.
	diskutilBaseTimeout = 5 * time.Minute
	diskutilMinRate     = 1 << 20 // bytes per second
)

// MaxKDFIterations limits the PBKDF2 work that an encrypted DMG can demand.
// The largest count seen in the hdiutil images at hand is 666666; this is 100
// times that and takes about 12 seconds on Apple silicon. Raise it to open an
// image that needs more.
var MaxKDFIterations uint32 = 1 << 26

var ErrNotEncrypted = fmt.Errorf("not an encrypted DMG")

type EncryptionHeader struct {
	Magic                [8]byte // "encrcdsa"
	Version              uint32  // 2
	EncIvSize            uint32
	Unknown1             uint32
	Unknown2             uint32
	DataEncKeyBits       uint32
	Unknown3             uint32
	HmacKeyBits          uint32
	UUID                 [16]byte
	Blocksize            uint32
	Datasize             uint64
	Dataoffset           uint64
	Unknown4             [24]byte
	KdfAlgorithm         uint32
	KdfPrngAlgorithm     uint32
	KdfIterationCount    uint32
	KdfSaltLen           uint32
	KdfSalt              [32]byte
	BlobEncIvSize        uint32
	BlobEncIv            [32]byte
	BlobEncKeyBits       uint32
	BlobEncAlgorithm     uint32 // 17 (legacy) or 0x80000001 (CMS wrapped)
	BlobEncPadding       uint32 // 7
	BlobEncMode          uint32 // 6
	EncryptedKeyblobSize uint32
	EncryptedKeyblob1    [32]byte
	EncryptedKeyblob2    [32]byte
}

// readEncryptionHeader reads and identifies the header at the start of r.
func readEncryptionHeader(r io.Reader) (*EncryptionHeader, error) {
	var hdr EncryptionHeader
	if err := binary.Read(r, binary.BigEndian, &hdr); err != nil {
		return nil, fmt.Errorf("failed to read encryption header: %w", err)
	}
	if string(hdr.Magic[:]) != EncryptedMagic {
		return nil, ErrNotEncrypted
	}
	if hdr.Version != 2 {
		return nil, fmt.Errorf("unsupported encryption version: %d", hdr.Version)
	}
	return &hdr, nil
}

// checkData checks the encrypted data's block size and its extent in a file of
// fileSize bytes.
func (hdr *EncryptionHeader) checkData(fileSize int64) error {
	size, blockSize := uint64(fileSize), uint64(hdr.Blocksize)
	if hdr.Dataoffset > size {
		return fmt.Errorf("failed to seek to data offset %d: the file has %d bytes",
			hdr.Dataoffset, size)
	}
	if blockSize == 0 || blockSize%aes.BlockSize != 0 {
		return fmt.Errorf("invalid block size %d: not a positive multiple of %d",
			blockSize, aes.BlockSize)
	}
	// Data is encrypted in whole blocks, so the last one is padded.
	available := size - hdr.Dataoffset
	if blockSize > available && hdr.Datasize > 0 {
		return fmt.Errorf("block size %d exceeds the %d bytes of data in the file",
			blockSize, available)
	}
	if hdr.Datasize > available/blockSize*blockSize {
		return fmt.Errorf("data size %d in %d-byte blocks exceeds the %d bytes of data in the file",
			hdr.Datasize, blockSize, available)
	}
	return nil
}

// checkBlobMode checks how the key blob is encrypted.
func (hdr *EncryptionHeader) checkBlobMode() error {
	known := hdr.BlobEncAlgorithm == blobEncAlgorithm3DESCMS ||
		hdr.BlobEncAlgorithm == blobEncAlgorithm3DESLegacy
	if !known || hdr.BlobEncMode != blobEncModeCBC || hdr.BlobEncPadding != blobEncPaddingPKCS7 {
		return fmt.Errorf("unsupported blob encryption algorithm: %d, mode: %d, padding: %d",
			hdr.BlobEncAlgorithm, hdr.BlobEncMode, hdr.BlobEncPadding)
	}
	return nil
}

// checkKeyDerivation checks the key derivation fields of the legacy password format.
func (hdr *EncryptionHeader) checkKeyDerivation() error {
	if hdr.KdfAlgorithm != 103 || hdr.KdfPrngAlgorithm != 0 || hdr.KdfSaltLen != 20 {
		return fmt.Errorf("unsupported key derivation algorithm: %d, prng algorithm: %d, salt length: %d",
			hdr.KdfAlgorithm, hdr.KdfPrngAlgorithm, hdr.KdfSaltLen)
	}
	if hdr.KdfIterationCount == 0 {
		return errors.New("invalid PBKDF2 iteration count 0")
	}
	return nil
}

// checkPassword checks what both password formats need before any key derivation,
// here or in diskutil. The image has fileSize bytes.
func (hdr *EncryptionHeader) checkPassword(fileSize int64) error {
	if err := hdr.checkBlobMode(); err != nil {
		return err
	}
	if err := hdr.checkData(fileSize); err != nil {
		return err
	}
	if hdr.KdfIterationCount > MaxKDFIterations {
		return fmt.Errorf("PBKDF2 iteration count %d is outside 1 to %d (MaxKDFIterations)",
			hdr.KdfIterationCount, MaxKDFIterations)
	}
	return nil
}

// keySizes returns the sizes in bytes of the AES and HMAC keys in the key blob.
func (hdr *EncryptionHeader) keySizes() (aesKey, hmacKey uint64) {
	return uint64(hdr.DataEncKeyBits) / 8, uint64(hdr.HmacKeyBits) / 8
}

// checkKeyblob checks the key blob sizes of the legacy password format.
func (hdr *EncryptionHeader) checkKeyblob() error {
	if hdr.BlobEncIvSize != des.BlockSize {
		return fmt.Errorf("invalid keyblob IV size %d, want %d", hdr.BlobEncIvSize, des.BlockSize)
	}
	limit := len(hdr.EncryptedKeyblob1) + len(hdr.EncryptedKeyblob2)
	if uint64(hdr.EncryptedKeyblobSize) > uint64(limit) {
		return fmt.Errorf("invalid keyblob size %d: the header holds %d bytes",
			hdr.EncryptedKeyblobSize, limit)
	}
	if hdr.EncryptedKeyblobSize%des.BlockSize != 0 {
		return fmt.Errorf("invalid keyblob size, not a multiple of block size")
	}
	aesKeySize, hmacKeySize := hdr.keySizes()
	if uint64(hdr.EncryptedKeyblobSize) < aesKeySize+hmacKeySize {
		return fmt.Errorf("invalid keyblob size %d: the AES and HMAC keys need %d bytes",
			hdr.EncryptedKeyblobSize, aesKeySize+hmacKeySize)
	}
	return nil
}

// unwrapKeys decrypts the key blob of the legacy password format.
func (hdr *EncryptionHeader) unwrapKeys(password string) (aesKey, hmacKey []byte, err error) {
	if err := errors.Join(hdr.checkKeyDerivation(), hdr.checkKeyblob()); err != nil {
		return nil, nil, err
	}

	// derive key using PBKDF2 with SHA1
	dk, err := pbkdf2.Key(sha1.New, password, hdr.KdfSalt[:20], int(hdr.KdfIterationCount), 24)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to derive key: %w", err)
	}

	// Decrypt the keyblob using Triple DES (DES_EDE3_CBC).
	tdes, err := des.NewTripleDESCipher(dk)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create 3DES cipher: %w", err)
	}
	keyblob := append(hdr.EncryptedKeyblob1[:], hdr.EncryptedKeyblob2[:]...)
	keyblob = keyblob[:hdr.EncryptedKeyblobSize]
	cipher.NewCBCDecrypter(tdes, hdr.BlobEncIv[:des.BlockSize]).CryptBlocks(keyblob, keyblob)

	// Extract AES and HMAC keys from the decrypted keyblob.
	aesKeySize, hmacKeySize := hdr.keySizes()
	return keyblob[:aesKeySize], keyblob[aesKeySize : aesKeySize+hmacKeySize], nil
}

// DecryptDMGWithPassword decrypts a DMG file using a password.
// The caller is responsible for removing the returned temporary file.
func DecryptDMGWithPassword(path string, password string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	hdr, err := readEncryptionHeader(f)
	if err != nil {
		return "", err
	}
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("failed to stat encrypted DMG: %w", err)
	}
	if err := hdr.checkPassword(info.Size()); err != nil {
		return "", err
	}
	if hdr.BlobEncAlgorithm == blobEncAlgorithm3DESCMS {
		return decryptDMGWithPasswordUsingDiskutil(path, password, info.Size())
	}

	aesKey, hmacKey, err := hdr.unwrapKeys(password)
	if err != nil {
		return "", err
	}
	return decryptDMGWithKeys(path, aesKey, hmacKey)
}

// diskutilCommand converts the encrypted image at path to a plain one at out.
// The password goes over a private pipe: arguments and environment are visible
// to other processes. hdiutil convert can only take a source password as an
// argument: it does not use -stdinpass to open an encrypted source.
func diskutilCommand(ctx context.Context, path, out, password string) (*exec.Cmd, error) {
	if strings.ContainsRune(password, 0) {
		return nil, fmt.Errorf("password contains a NUL byte")
	}
	cmd := exec.CommandContext(ctx, "/usr/sbin/diskutil",
		"image", "create", "from", "--stdinpass", "--format", "UDRO", "--", path, out)
	cmd.Stdin = strings.NewReader(password + "\x00")
	cmd.WaitDelay = 10 * time.Second // a helper can hold the output pipe open
	return cmd, nil
}

// diskutilTimeout returns the time allowed to convert an image of size bytes.
func diskutilTimeout(size int64) time.Duration {
	seconds := min(size/diskutilMinRate, int64((math.MaxInt64-diskutilBaseTimeout)/time.Second))
	return diskutilBaseTimeout + time.Duration(seconds)*time.Second
}

func redactPassword(output, password string) string {
	if password != "" {
		output = strings.ReplaceAll(output, password, "[redacted]")
	}
	return strings.TrimSpace(output)
}

// emptyTempImage returns the path of a new, empty temporary file that only this
// user can read. diskutil overwrites it in place, which keeps its mode.
func emptyTempImage() (string, error) {
	tmp, err := os.CreateTemp("", "dmg-*.dmg")
	if err != nil {
		return "", fmt.Errorf("failed to create temp DMG file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return "", fmt.Errorf("failed to close temp DMG file: %w", err)
	}
	return tmp.Name(), nil
}

func decryptDMGWithPasswordUsingDiskutil(path, password string, size int64) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", fmt.Errorf("unsupported blob encryption algorithm for non-darwin hosts")
	}
	source, err := filepath.Abs(path) // diskutil takes a bare "disk3" for a device
	if err != nil {
		return "", fmt.Errorf("failed to resolve encrypted DMG path: %w", err)
	}
	tmpPath, err := emptyTempImage()
	if err != nil {
		return "", err
	}
	if err := convertWithDiskutil(source, tmpPath, password, diskutilTimeout(size)); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return tmpPath, nil
}

func convertWithDiskutil(path, out, password string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd, err := diskutilCommand(ctx, path, out, password)
	if err != nil {
		return err
	}
	output, err := runConversion(cmd)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("diskutil image create did not finish in %s: %w", timeout, ctx.Err())
	}
	return fmt.Errorf("diskutil image create failed (needs macOS 26 or later): %w: %s",
		err, redactPassword(string(output), password))
}

// runConversion runs cmd and returns its output. ErrWaitDelay is not a failure: cmd
// succeeded, and only a helper still held its output open.
func runConversion(cmd *exec.Cmd) ([]byte, error) {
	output, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return output, err
}

// DecryptDMGWithKey decrypts a DMG file using a hex-encoded key string.
// The key string should be 72 characters: 32 for AES key (16 bytes) + 40 for HMAC key (20 bytes).
// The caller is responsible for removing the returned temporary file.
func DecryptDMGWithKey(path string, keyString string) (string, error) {
	if len(keyString) != 72 {
		return "", fmt.Errorf("invalid key length: expected 72 hex characters (16 bytes AES + 20 bytes HMAC)")
	}

	aesKey, err := hex.DecodeString(keyString[:32])
	if err != nil {
		return "", fmt.Errorf("invalid AES key format: %w", err)
	}

	hmacKey, err := hex.DecodeString(keyString[32:])
	if err != nil {
		return "", fmt.Errorf("invalid HMAC key format: %w", err)
	}

	return decryptDMGWithKeys(path, aesKey, hmacKey)
}

// decryptDMGWithKeys decrypts a DMG file using the provided AES and HMAC keys directly.
func decryptDMGWithKeys(path string, aesKey []byte, hmacKey []byte) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	hdr, err := readEncryptionHeader(f)
	if err != nil {
		return "", err
	}
	if hdr.DataEncKeyBits != 128 && hdr.DataEncKeyBits != 256 {
		return "", fmt.Errorf("unsupported AES key size %d", hdr.DataEncKeyBits)
	}
	blk, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", fmt.Errorf("failed to create AES %d-bit cipher: %w", hdr.DataEncKeyBits, err)
	}
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("failed to stat encrypted DMG: %w", err)
	}
	if err := hdr.checkData(info.Size()); err != nil {
		return "", err
	}
	return writeDecrypted(hdr, f, blk, hmacKey)
}

// writeDecrypted decrypts the data of f to a new temporary file, which it
// removes on failure.
func writeDecrypted(hdr *EncryptionHeader, f io.ReaderAt, blk cipher.Block, hmacKey []byte) (string,
	error) {
	tmp, err := os.CreateTemp("", "dmg")
	if err != nil {
		return "", fmt.Errorf("failed to create temp DMG file: %w", err)
	}
	err = hdr.decryptData(tmp, f, blk, hmacKey)
	if closeErr := tmp.Close(); err == nil && closeErr != nil {
		err = fmt.Errorf("failed to close decrypted DMG: %w", closeErr)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// decryptData decrypts hdr.Datasize bytes from r to w. Every block has its own
// IV, made from its index.
func (hdr *EncryptionHeader) decryptData(
	w io.Writer, r io.ReaderAt, blk cipher.Block, hmacKey []byte,
) error {
	src := io.NewSectionReader(r, int64(hdr.Dataoffset), math.MaxInt64-int64(hdr.Dataoffset))
	buf := make([]byte, min(hdr.Blocksize, decryptBufferSize))
	mac := hmac.New(sha1.New, hmacKey)
	remaining := hdr.Datasize
	for index := uint32(0); remaining > 0; index++ {
		mac.Reset()
		if err := binary.Write(mac, binary.BigEndian, index); err != nil {
			return fmt.Errorf("failed to write IV HMAC: %w", err)
		}
		cbc := cipher.NewCBCDecrypter(blk, mac.Sum(nil)[:aes.BlockSize])
		size := min(remaining, uint64(hdr.Blocksize))
		if err := decryptBlock(w, src, cbc, buf, size); err != nil {
			return fmt.Errorf("block %d: %w", index, err)
		}
		remaining -= size
	}
	return nil
}

// decryptBlock decrypts the first size bytes of one encrypted block through buf.
func decryptBlock(w io.Writer, r io.Reader, cbc cipher.BlockMode, buf []byte, size uint64) error {
	for size > 0 {
		plain := min(size, uint64(len(buf)))
		chunk := buf[:(plain+aes.BlockSize-1)/aes.BlockSize*aes.BlockSize]
		if _, err := io.ReadFull(r, chunk); err != nil {
			return fmt.Errorf("failed to read encrypted data: %w", err)
		}
		cbc.CryptBlocks(chunk, chunk)
		if _, err := w.Write(chunk[:plain]); err != nil {
			return fmt.Errorf("failed to write to decrypted DMG: %w", err)
		}
		size -= plain
	}
	return nil
}
