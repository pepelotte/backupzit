package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// key.show (konzept Z-14 of itdocs_identity): a customer admin sees the backup key of his
// customer. The platform never has the key and cannot unlock it: the admin confirms with
// his second factor at the ID server (client itdocs-confirm, nonce for this action and
// this browser's key pair), the connector checks that ID token itself and returns the
// key encrypted for the admin's browser (RSA-OAEP, SHA-256).

const (
	confirmMaxAge = 5 * time.Minute
	confirmSkew   = time.Minute
)

// confirmNonce is the same function as in the anmelde-worker and the apps:
// base64url(SHA-256("itdocs-confirm/v1\n" + action + "\n" + parts joined by "\n")).
func confirmNonce(action string, parts ...string) string {
	h := sha256.Sum256([]byte("itdocs-confirm/v1\n" + action + "\n" + strings.Join(parts, "\n")))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

type confirmClaims struct {
	Iss      string          `json:"iss"`
	Aud      json.RawMessage `json:"aud"`
	Azp      string          `json:"azp"`
	Typ      string          `json:"typ"`
	Sub      string          `json:"sub"`
	Exp      int64           `json:"exp"`
	Iat      int64           `json:"iat"`
	AuthTime int64           `json:"auth_time"`
	Nonce    string          `json:"nonce"`
	Jti      string          `json:"jti"`
	Email    string          `json:"email"`
	// Set only by the anmelde-worker (admins need a confirmation themselves).
	WorkspaceID   string `json:"itdocs_workspace_id"`
	WorkspaceRole string `json:"itdocs_workspace_role"`
	// Organizations of the account: alias (= workspace ID) -> attributes.
	Orgs map[string]map[string]any `json:"itdocs_org"`
	// IT Docs technicians made admin of a workspace on the ID server (add-staff.sh
	// --admin-of; never the platform): "<workspace_id>/<customer_id>".
	StaffAdminOf []string `json:"itdocs_staff_admin_of"`
	// Realm roles of the account; the confirmation client maps only itdocs-staff.
	Roles []string `json:"itdocs_roles"`
}

// isStaff reports whether the account is an IT Docs technician (role itdocs-staff).
func (c *confirmClaims) isStaff() bool {
	for _, r := range c.Roles {
		if r == "itdocs-staff" {
			return true
		}
	}
	return false
}

// adminOf reports whether the account may act as admin of the customer: a customer
// admin of its workspace, or a technician made admin of it.
func (c *confirmClaims) adminOf(customer string) bool {
	if customer == "" {
		return false
	}
	if c.WorkspaceRole == "customer_admin" && c.customerID() == customer {
		return true
	}
	for _, v := range c.StaffAdminOf {
		if i := strings.IndexByte(v, '/'); i > 0 && v[i+1:] == customer {
			return true
		}
	}
	return false
}

func (c *confirmClaims) hasAud(client string) bool {
	var one string
	if json.Unmarshal(c.Aud, &one) == nil {
		return one == client
	}
	var many []string
	if json.Unmarshal(c.Aud, &many) == nil {
		for _, a := range many {
			if a == client {
				return true
			}
		}
	}
	return false
}

// customerID is the platform customer the account belongs to: the customer_id of the
// organization of its workspace.
// customerID is the customer of the account's workspace. The organization is found by
// its attribute workspace_id: older workspaces have another alias than their ID.
func (c *confirmClaims) customerID() string {
	if c.WorkspaceID == "" {
		return ""
	}
	one := func(org map[string]any, name string) string {
		v, _ := org[name].([]any)
		if len(v) != 1 {
			return ""
		}
		s, _ := v[0].(string)
		return s
	}
	found := ""
	for _, org := range c.Orgs {
		if one(org, "workspace_id") != c.WorkspaceID {
			continue
		}
		if found != "" {
			return "" // two organizations for one workspace: refuse
		}
		found = one(org, "customer_id")
	}
	return found
}

type confirmer struct {
	issuer, client, jwksURL string
	http                    *http.Client
	usedFile                string
	now                     func() time.Time

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetched time.Time
}

func newConfirmer(cfg *Config) *confirmer {
	iss := strings.TrimRight(cfg.IDServer.Issuer, "/")
	return &confirmer{issuer: iss, client: cfg.IDServer.ConfirmClient, jwksURL: iss + "/protocol/openid-connect/certs",
		http: &http.Client{Timeout: 20 * time.Second}, usedFile: filepath.Join(cfg.StateDir, "confirm-used.json"), now: time.Now}
}

var errConfirm = &userError{"Die Bestätigung mit dem zweiten Faktor fehlt oder ist ungültig. Bitte erneut bestätigen"}

// check verifies an ID token of the confirmation client for this nonce and marks it used.
func (v *confirmer) check(ctx context.Context, token, nonce string) (*confirmClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(token) > 16<<10 {
		return nil, errors.New("not a JWT")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSeg(parts[0], &hdr); err != nil || hdr.Alg != "RS256" || hdr.Kid == "" {
		return nil, fmt.Errorf("header: alg %q", hdr.Alg)
	}
	key, err := v.key(ctx, hdr.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("signature encoding")
	}
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, h[:], sig); err != nil {
		return nil, errors.New("signature")
	}
	var cl confirmClaims
	if err := decodeSeg(parts[1], &cl); err != nil {
		return nil, errors.New("claims")
	}
	now := v.now()
	switch {
	case cl.Iss != v.issuer:
		return nil, fmt.Errorf("issuer %q", cl.Iss)
	case !cl.hasAud(v.client) || cl.Azp != v.client:
		return nil, fmt.Errorf("client %q", cl.Azp)
	case cl.Typ != "ID":
		return nil, fmt.Errorf("type %q", cl.Typ)
	case cl.Sub == "" || cl.Jti == "":
		return nil, errors.New("sub or jti missing")
	case now.After(time.Unix(cl.Exp, 0).Add(confirmSkew)):
		return nil, errors.New("expired")
	case cl.Iat == 0 || now.Sub(time.Unix(cl.Iat, 0)) > confirmMaxAge || time.Unix(cl.Iat, 0).After(now.Add(confirmSkew)):
		// Tokens of this client exist only right after the second factor (flow
		// itdocs-confirm-v1), so the issue time is when it was entered. auth_time is the
		// start of the SSO session and may be old.
		return nil, errors.New("token not fresh")
	case cl.Nonce == "" || cl.Nonce != nonce:
		return nil, errors.New("nonce does not match the action")
	}
	if err := v.useOnce(cl.Jti, time.Unix(cl.Iat, 0).Add(confirmMaxAge+confirmSkew)); err != nil {
		return nil, err
	}
	return &cl, nil
}

func decodeSeg(seg string, out any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// useOnce records a token ID until it can no longer pass the freshness check; the list
// survives restarts.
func (v *confirmer) useOnce(jti string, until time.Time) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	used := map[string]int64{}
	if b, err := os.ReadFile(v.usedFile); err == nil {
		_ = json.Unmarshal(b, &used)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	now := v.now().Unix()
	for k, exp := range used {
		if exp < now {
			delete(used, k)
		}
	}
	if _, ok := used[jti]; ok {
		return errors.New("token already used")
	}
	used[jti] = until.Unix()
	b, _ := json.Marshal(used)
	tmp := v.usedFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, v.usedFile)
}

func (v *confirmer) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	k, ok := v.keys[kid]
	stale := v.now().Sub(v.fetched) > time.Minute
	v.mu.Unlock()
	if ok {
		return k, nil
	}
	if !stale {
		return nil, fmt.Errorf("unknown key %q", kid)
	}
	keys, err := v.fetch(ctx)
	if err != nil {
		return nil, fmt.Errorf("keys of the ID server: %w", err)
	}
	v.mu.Lock()
	v.keys, v.fetched = keys, v.now()
	k, ok = keys[kid]
	v.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown key %q", kid)
	}
	return k, nil
}

func (v *confirmer) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct{ Kid, Kty, Use, Alg, N, E string } `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, err
	}
	out := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != "RS256") {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		pk := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if pk.N.BitLen() >= 2048 {
			out[k.Kid] = pk
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no RS256 signing key")
	}
	return out, nil
}

// browserKey parses the public key of the browser (SPKI, base64): RSA, 2048 to 4096 bits.
// fp is its SHA-256 in hex, part of the nonce.
func browserKey(b64 string) (*rsa.PublicKey, string, error) {
	der, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil || len(der) > 4096 {
		return nil, "", fail("public_key ist kein gültiger Schlüssel (SPKI, Base64)")
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	rk, ok := pub.(*rsa.PublicKey)
	if err != nil || !ok || rk.N.BitLen() < 2048 || rk.N.BitLen() > 4096 {
		return nil, "", fail("public_key muss ein RSA-Schlüssel mit 2048 bis 4096 Bit sein")
	}
	h := sha256.Sum256(der)
	return rk, hex.EncodeToString(h[:]), nil
}

// actKeyShow returns the backup key of the command's customer, encrypted for the browser
// of a customer admin who just confirmed with his second factor.
func actKeyShow(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		IDToken   string `json:"id_token"`
		PublicKey string `json:"public_key"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	if _, err := customerPrefix(cmd.CustomerID); err != nil {
		return nil, err
	}
	if c.confirm == nil || c.confirm.client == "" {
		return nil, fail("Die Bestätigung über den ID-Server ist am Backup-Server nicht eingerichtet")
	}
	pub, fp, err := browserKey(p.PublicKey)
	if err != nil {
		return nil, err
	}
	cl, err := c.confirm.check(ctx, strings.TrimSpace(p.IDToken), confirmNonce("backup.key.show", cmd.CustomerID, fp))
	if err != nil {
		c.log.Warn("key.show refused", "customer", cmd.CustomerID, "reason", err.Error())
		if strings.HasPrefix(err.Error(), "keys of the ID server") {
			return nil, err // try again later
		}
		return nil, errConfirm
	}
	switch {
	case cl.adminOf(cmd.CustomerID):
	case cl.WorkspaceRole != "customer_admin" && len(cl.StaffAdminOf) == 0:
		c.log.Warn("key.show refused: not a customer admin", "customer", cmd.CustomerID, "user", cl.Sub, "email", cl.Email)
		return nil, fail("Den Backup-Schlüssel können nur Administratoren des Kunden anzeigen")
	default:
		c.log.Warn("key.show refused: other customer", "customer", cmd.CustomerID, "user", cl.Sub, "email", cl.Email)
		return nil, fail("Die Bestätigung gehört zu einem anderen Kunden")
	}
	cloud, _, err := c.customerCloudTarget(ctx, cmd.CustomerID)
	if err != nil {
		return nil, err
	}
	var rk struct {
		Key   string `json:"recovery_key"`
		KeyID string `json:"key_id"`
	}
	if err := c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/targets/%d/recovery-key", toInt(cloud["id"])), nil, &rk); err != nil {
		return nil, err
	}
	if rk.Key == "" {
		return nil, fail("Der Backup-Speicher dieses Kunden ist nicht verschlüsselt")
	}
	enc, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, pub, []byte(rk.Key), nil)
	if err != nil {
		return nil, err
	}
	c.log.Info("backup key shown", "customer", cmd.CustomerID, "user", cl.Sub, "email", cl.Email, "key_id", rk.KeyID)
	return map[string]any{"key_id": rk.KeyID, "encrypted_key": base64.StdEncoding.EncodeToString(enc),
		"algorithm": "RSA-OAEP-256", "confirmed_by": cl.Email}, nil
}
