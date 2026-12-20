package aeszip

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
)

// leCTR is the counter mode WinZip AE-2 encrypts with (ADR-0051 item 3):
// AES in CTR mode whose 16-byte counter block is a little-endian integer
// that starts at 1 for the first block of the file and grows by one for
// each block. The standard library's cipher.NewCTR counts big-endian, so it
// cannot make this keystream; this is the one construction of ours, a mode
// over crypto/aes's cipher.Block and not a primitive (open question 106,
// answered by Albie on 2026-12-19). It implements cipher.Stream.
type leCTR struct {
	block cipher.Block
	// counter is the counter block of the keystream block in stream.
	counter [aes.BlockSize]byte
	// stream is the current keystream block, of which used bytes are
	// spent.
	stream [aes.BlockSize]byte
	used   int
}

var _ cipher.Stream = (*leCTR)(nil)

// newLECTR returns the AE-2 keystream of block, positioned before its
// first block (counter 1).
func newLECTR(block cipher.Block) *leCTR {
	return &leCTR{block: block, used: aes.BlockSize}
}

// next moves to the next keystream block: the counter grows by one, as a
// little-endian integer of 16 bytes, and is encrypted.
func (c *leCTR) next() {
	for i := range c.counter {
		c.counter[i]++
		if c.counter[i] != 0 {
			break
		}
	}
	c.block.Encrypt(c.stream[:], c.counter[:])
	c.used = 0
}

// XORKeyStream XORs each byte of src with the next byte of the keystream
// into dst, which must be at least as long as src; dst and src may be the
// same slice. Bytes of dst beyond len(src) are left as they are.
func (c *leCTR) XORKeyStream(dst, src []byte) {
	dst = dst[:len(src)]
	for len(src) > 0 {
		if c.used == aes.BlockSize {
			c.next()
		}
		n := subtle.XORBytes(dst, src, c.stream[c.used:])
		c.used += n
		dst, src = dst[n:], src[n:]
	}
}
