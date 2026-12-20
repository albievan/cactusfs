package aeszip

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha1"
	"fmt"
	"hash"
)

// SHA-1 is in this file alone, because WinZip AE-2 prescribes it: the keys
// are derived by PBKDF2 with HMAC-SHA1, and the encrypted data is
// authenticated by HMAC-SHA1 truncated to 80 bits. Neither is a use of
// SHA-1 for collision resistance, which is what is broken of it; the
// strength of the archive is the password's (ADR-0051 item 5).

// Parameters of AE-2 with AES-256 ("strength 3").
const (
	// keyBytes is the length of the AES key and of the HMAC key.
	keyBytes = 32
	// saltBytes is the length of the salt AES-256 is given.
	saltBytes = 16
	// verifierBytes is the length of the password verification value.
	verifierBytes = 2
	// tagBytes is the length of the authentication code: HMAC-SHA1
	// truncated to its first 10 bytes.
	tagBytes = 10
	// iterations is PBKDF2's count, which AE-2 fixes at 1000.
	iterations = 1000
)

// keys is what PBKDF2 derives from a password and a salt: 2 x keyBytes + 2
// bytes, split in this order.
type keys struct {
	encryption []byte
	mac        []byte
	verifier   []byte
	all        []byte
}

// deriveKeys derives the AES key, the HMAC key and the password
// verification value from password and salt, as AE-2 does.
func deriveKeys(password string, salt []byte) (keys, error) {
	return deriveKeysAt(password, salt, iterations)
}

// deriveKeysAt is deriveKeys at a count of PBKDF2 iterations other than
// AE-2's, which only the tests of published vectors ask for.
func deriveKeysAt(password string, salt []byte, count int) (keys, error) {
	all, err := pbkdf2.Key(sha1.New, password, salt, count, 2*keyBytes+verifierBytes)
	if err != nil {
		return keys{}, fmt.Errorf("aeszip: derive keys: %w", err)
	}
	return keys{
		encryption: all[:keyBytes],
		mac:        all[keyBytes : 2*keyBytes],
		verifier:   all[2*keyBytes:],
		all:        all,
	}, nil
}

// wipe overwrites the derived keys.
func (k keys) wipe() { clear(k.all) }

// newMAC returns the HMAC-SHA1 that authenticates the encrypted data under
// key.
func newMAC(key []byte) hash.Hash { return hmac.New(sha1.New, key) }
