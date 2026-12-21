package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// stick.claim_code (werkzeuge-00 section 4): a short code for the Windows
// stick creator. The connector puts the stick's medium (image link and
// restore.json with a fresh enrollment code) on the BackupZit console,
// encrypted with a key derived from the code; the creator fetches it once
// with the code. The console only sees a hash of the code. Same derivation
// in itdocs/stickcreator/claim.go.

const (
	claimAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	claimTTL      = 30 * time.Minute
	claimRounds   = 200000
)

func newClaimCode() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	out := make([]byte, 0, 9)
	for i, x := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, claimAlphabet[int(x)%len(claimAlphabet)])
	}
	return string(out)
}

// normClaim: upper case, without spaces and dashes.
func normClaim(code string) string {
	r := strings.NewReplacer("-", "", " ", "")
	return strings.ToUpper(r.Replace(strings.TrimSpace(code)))
}

func claimID(code string) string {
	h := sha256.Sum256([]byte("itdocs-claim-id/v1\n" + normClaim(code)))
	return hex.EncodeToString(h[:])
}

// claimKey is PBKDF2-HMAC-SHA256 of the code (one block of 32 bytes).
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

func sealClaim(code string, payload []byte) ([]byte, error) {
	blk, err := aes.NewCipher(claimKey(code))
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	return gcm.Seal(nonce, nonce, payload, []byte("itdocs-claim/v1")), nil
}

func (c *connector) creatorURL() string {
	if u := c.cfg.RestoreStick.CreatorURL; u != "" {
		return u
	}
	u := c.cfg.RestoreStick.ImageURL
	i := strings.LastIndex(u, "/")
	if i < 0 {
		return ""
	}
	name := strings.Replace(strings.TrimSuffix(u[i+1:], ".img"), "itdocs-restore-stick-", "itdocs-stick-ersteller-", 1) + ".exe"
	return u[:i+1] + name
}

func actStickClaimCode(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		StickID string `json:"stick_id"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	media, err := c.stickMedia(ctx, cmd, p.StickID)
	if err != nil {
		return nil, err
	}
	media["v"], media["stick_id"] = 1, p.StickID
	payload, _ := json.Marshal(media)
	code := newClaimCode()
	blob, err := sealClaim(code, payload)
	if err != nil {
		return nil, err
	}
	expires := time.Now().Add(claimTTL).UTC().Truncate(time.Second)
	if err := c.bz.call(ctx, http.MethodPost, "/stick-claims", map[string]any{"id": claimID(code),
		"blob": base64.StdEncoding.EncodeToString(blob), "expires_at": expires}, nil); err != nil {
		return nil, err
	}
	c.log.Info("stick claim code handed out", "customer", cmd.CustomerID, "stick", p.StickID, "expires", expires)
	return map[string]any{"claim_code": code, "expires_at": expires.Format(time.RFC3339), "download_url": c.creatorURL()}, nil
}

// printCreatorInfo prints the console's public address and certificate as
// the agents see them (from a short-lived enrollment code, revoked at
// once), for the GitHub variables ITDOCS_CONSOLE_URL and
// ITDOCS_CONSOLE_FINGERPRINT of the stick creator. Neither is secret.
func (c *connector) printCreatorInfo(ctx context.Context) error {
	const label = "itdocs:creator-info"
	var code struct {
		Code string `json:"code"`
	}
	if err := c.bz.call(ctx, http.MethodPost, "/agents/enroll-code", map[string]any{"ttl_minutes": 5, "single_use": true, "label": label}, &code); err != nil {
		return err
	}
	_ = c.bz.call(ctx, http.MethodPost, "/agents/enroll-codes/revoke", map[string]any{"label_prefix": label}, nil)
	b, err := recoveryJSON(code.Code)
	if err != nil {
		return err
	}
	var r struct {
		Server      string `json:"server"`
		Fingerprint string `json:"fingerprint"`
	}
	_ = json.Unmarshal(b, &r)
	fmt.Println("ITDOCS_CONSOLE_URL=" + r.Server)
	fmt.Println("ITDOCS_CONSOLE_FINGERPRINT=" + r.Fingerprint)
	return nil
}
