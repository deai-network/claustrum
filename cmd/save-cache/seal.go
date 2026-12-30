package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"strings"
)

// sealContext is what a sealed file is bound to: whoever opens it names the
// same kind, cache, agent and final name, or it doesn't open.
type sealContext struct {
	Kind  string // "pack" or "index"
	Cache string // 32 hex
	Agent string // 32 hex
	Name  string // the file's final name
}

var errDamaged = gaveUp("damaged", "a stored file is damaged")

const maxSealed = 1 << 30

// A sealed file is magic | salt (32 random bytes) | AES-256-GCM output. Its
// key is HKDF-SHA256 of the agent's key with that salt and the context as info,
// its nonce 12 zero bytes, its additional data magic | salt. Each file is sealed
// once, in one call, under a key made for it alone: no file is added to or
// written over, so a key sees one nonce once.
var magic = [8]byte{0x9F, 0x4F, 0x43, 0x01, 0x0D, 0x0A, 0x1A, 0x00}

const (
	headLen = len(magic) + 32
	sealLen = headLen + 16 // what sealing adds
)

func seal(key []byte, ctx sealContext, plain []byte) ([]byte, error) {
	if len(plain) > maxSealed-sealLen {
		return nil, gaveUp("io", "too much for one stored file")
	}
	out := make([]byte, headLen, sealLen+len(plain))
	copy(out, magic[:])
	rand.Read(out[len(magic):]) // never fails
	gcm, err := fileKey(key, ctx, out[len(magic):])
	if err != nil {
		return nil, err
	}
	return gcm.Seal(out, make([]byte, gcm.NonceSize()), plain, out[:headLen]), nil
}

func open(key []byte, ctx sealContext, sealed []byte) ([]byte, error) {
	if len(sealed) < sealLen || len(sealed) > maxSealed || !bytes.Equal(sealed[:len(magic)], magic[:]) {
		return nil, errDamaged
	}
	gcm, err := fileKey(key, ctx, sealed[len(magic):headLen])
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, make([]byte, gcm.NonceSize()), sealed[headLen:], sealed[:headLen])
	if err != nil {
		return nil, errDamaged
	}
	return plain, nil
}

func fileKey(key []byte, ctx sealContext, salt []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, gaveUp("bad-input", "the key is not 32 bytes")
	}
	info := strings.Join([]string{"optio-save-cache 1", ctx.Kind, ctx.Cache, ctx.Agent, ctx.Name}, "\x00")
	derived, err := hkdf.Key(sha256.New, key, salt, info, 32)
	if err != nil {
		return nil, gaveUp("io", "cannot make a file's key")
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		return nil, gaveUp("io", "cannot make a file's cipher")
	}
	return cipher.NewGCM(block)
}
