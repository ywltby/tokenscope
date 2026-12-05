// Package legacyhash implements the fixed-key Rust v0.11.0 cache hash.
// It is for matching persisted revisions, not for adversarial hashing.
package legacyhash

import (
	"encoding/binary"
	"math/bits"
)

// Material hashes wire bytes already formatted for Rust's DefaultHasher.
func Material(data []byte) uint64 { return sip13(data, false) }

// ByteSlice hashes Rust's [u8], including its 64-bit little-endian length
// prefix on the pinned Windows x64 baseline, without copying the body.
func ByteSlice(data []byte) uint64 { return sip13(data, true) }

func sip13(data []byte, slice bool) uint64 {
	a, b := uint64(0x736f6d6570736575), uint64(0x646f72616e646f6d)
	c, d := uint64(0x6c7967656e657261), uint64(0x7465646279746573)
	round := func() {
		a += b
		b = bits.RotateLeft64(b, 13) ^ a
		a = bits.RotateLeft64(a, 32)
		c += d
		d = bits.RotateLeft64(d, 16) ^ c
		a += d
		d = bits.RotateLeft64(d, 21) ^ a
		c += b
		b = bits.RotateLeft64(b, 17) ^ c
		c = bits.RotateLeft64(c, 32)
	}
	size := len(data)
	if slice {
		word := uint64(size)
		d ^= word
		round()
		a ^= word
		size += 8
	}
	tail := uint64(size&0xff) << 56
	for len(data) >= 8 {
		word := binary.LittleEndian.Uint64(data)
		d ^= word
		round()
		a ^= word
		data = data[8:]
	}
	for i, b := range data {
		tail |= uint64(b) << (8 * i)
	}
	d ^= tail
	round()
	a ^= tail
	c ^= 0xff
	round()
	round()
	round()
	return a ^ b ^ c ^ d
}
