// Package credbox encrypts small values (credentials) before they reach the
// database, using AES-256-GCM with a key derived from SHIRIMIRI_SECRET_KEY.
package credbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
)

// MinKeyLen is the shortest accepted SHIRIMIRI_SECRET_KEY.
const MinKeyLen = 16

// ErrNoKey is returned when credentials must be stored but no key is set.
var ErrNoKey = errors.New("SHIRIMIRI_SECRET_KEY is not set, so credentials cannot be stored")

// Box seals and opens values. A nil *Box means "no key configured".
type Box struct{ aead cipher.AEAD }

// New derives a 256-bit key from the passphrase. An empty one gives a nil Box.
func New(passphrase string) (*Box, error) {
	if passphrase == "" {
		return nil, nil
	}
	if len(passphrase) < MinKeyLen {
		return nil, fmt.Errorf("SHIRIMIRI_SECRET_KEY must be at least %d characters", MinKeyLen)
	}
	k := sha256.Sum256([]byte("shirimiri/secrets/v1:" + passphrase))
	blk, err := aes.NewCipher(k[:])
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	return &Box{aead: g}, nil
}

// Seal returns nonce||ciphertext. aad binds the value to its owner.
func (b *Box) Seal(plain []byte, aad string) ([]byte, error) {
	if b == nil {
		return nil, ErrNoKey
	}
	n := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(n); err != nil {
		return nil, err
	}
	return b.aead.Seal(n, n, plain, []byte(aad)), nil
}

// Open reverses Seal.
func (b *Box) Open(sealed []byte, aad string) ([]byte, error) {
	if b == nil {
		return nil, ErrNoKey
	}
	ns := b.aead.NonceSize()
	if len(sealed) < ns {
		return nil, errors.New("stored credentials are corrupt")
	}
	out, err := b.aead.Open(nil, sealed[:ns], sealed[ns:], []byte(aad))
	if err != nil {
		return nil, errors.New("stored credentials cannot be decrypted (was SHIRIMIRI_SECRET_KEY changed?)")
	}
	return out, nil
}
