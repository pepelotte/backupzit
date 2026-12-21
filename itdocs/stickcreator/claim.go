package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
)

// The claim code: same derivation as in itdocs/connector/claim.go.

const (
	claimAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	claimRounds   = 200000
)

func normClaim(code string) string {
	r := strings.NewReplacer("-", "", " ", "")
	return strings.ToUpper(r.Replace(strings.TrimSpace(code)))
}

// validClaim checks the form: 8 characters of the alphabet.
func validClaim(code string) bool {
	c := normClaim(code)
	if len(c) != 8 {
		return false
	}
	for _, r := range c {
		if !strings.ContainsRune(claimAlphabet, r) {
			return false
		}
	}
	return true
}

func claimID(code string) string {
	h := sha256.Sum256([]byte("itdocs-claim-id/v1\n" + normClaim(code)))
	return hex.EncodeToString(h[:])
}

func claimKey(code string) []byte {
	mac := hmac.New(sha256.New, []byte(normClaim(code)))
	mac.Write([]byte("itdocs-claim-key/v1"))
	var ctr [4]byte
	binary.BigEndian.PutUint32(ctr[:], 1)
	mac.Write(ctr[:])
	u := mac.Sum(nil)
	key := append([]byte(nil), u...)
	for i := 1; i < claimRounds; i++ {
		mac.Reset()
		mac.Write(u)
		u = mac.Sum(u[:0])
		for k := range key {
			key[k] ^= u[k]
		}
	}
	return key
}

func openClaim(code string, sealed []byte) ([]byte, error) {
	blk, err := aes.NewCipher(claimKey(code))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	if len(sealed) < gcm.NonceSize() {
		return nil, errors.New("short")
	}
	return gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], []byte("itdocs-claim/v1"))
}
