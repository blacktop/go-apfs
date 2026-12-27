package types

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func checksummedBlock() []byte {
	block := make([]byte, NX_DEFAULT_BLOCK_SIZE)
	for i := 8; i < len(block); i++ {
		block[i] = byte(i * 31)
	}
	binary.LittleEndian.PutUint64(block, CreateChecksum(block[8:]))
	return block
}

func TestVerifyChecksum(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(block []byte) []byte
		want   bool
	}{
		{"valid block", func(b []byte) []byte { return b }, true},
		{"corrupt payload byte", func(b []byte) []byte { b[2000] ^= 0xff; return b }, false},
		{"corrupt checksum field", func(b []byte) []byte { b[3] ^= 0x01; return b }, false},
		{"all-zero block", func(b []byte) []byte { return make([]byte, len(b)) }, false},
		{"shorter than the checksum field", func(b []byte) []byte { return b[:7] }, false},
		{"empty", func(b []byte) []byte { return nil }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := VerifyChecksum(tt.change(checksummedBlock())); got != tt.want {
				t.Fatalf("VerifyChecksum = %v, want %v", got, tt.want)
			}
		})
	}
}

// referenceChecksum is Fletcher-64 as the APFS reference describes it, with
// both sums reduced after every word.
func referenceChecksum(data []byte) uint64 {
	const mod = 0xffffffff
	var sum1, sum2 uint64
	for ; len(data) >= 4; data = data[4:] {
		sum1 = (sum1 + uint64(binary.LittleEndian.Uint32(data))) % mod
		sum2 = (sum2 + sum1) % mod
	}
	check1 := mod - (sum1+sum2)%mod
	check2 := mod - (sum1+check1)%mod
	return check2<<32 | check1
}

// TestCreateChecksum covers every tail length, each side of the length at
// which the sums are reduced, and the largest words, which overflow first.
func TestCreateChecksum(t *testing.T) {
	random := make([]byte, 3*checksumRun+16)
	for i := range random {
		random[i] = byte(i*i>>3 ^ i*131)
	}
	for name, data := range map[string][]byte{
		"mixed": random,
		"ones":  bytes.Repeat([]byte{0xff}, len(random)),
		"zeros": make([]byte, len(random)),
	} {
		for _, base := range []int{0, NX_DEFAULT_BLOCK_SIZE - 8, checksumRun - 8, 3 * checksumRun} {
			for length := base; length < base+16; length++ {
				got, want := CreateChecksum(data[:length]), referenceChecksum(data[:length])
				if got != want {
					t.Fatalf("%s, %d bytes: %#x, want %#x", name, length, got, want)
				}
			}
		}
	}
}
