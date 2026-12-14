package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// idServer signs ID tokens like Keycloak and serves its keys.
type idServer struct {
	key *rsa.PrivateKey
	srv *httptest.Server
	n   int
}

func newIDServer(t *testing.T) *idServer {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := &idServer{key: k}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{"kid": "k1", "kty": "RSA", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes())}}})
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// token is an ID token of a customer admin of the test customer; change edits the claims.
func (s *idServer) token(nonce string, change func(m map[string]any)) string {
	s.n++
	now := time.Now().Unix()
	ws := "11111111-1111-4111-8111-111111111111"
	m := map[string]any{"iss": "https://login.itdocs.ai/realms/itdocs", "aud": "itdocs-confirm", "azp": "itdocs-confirm", "typ": "ID",
		"sub": "u-anna", "email": "anna@muster.de", "exp": now + 300, "iat": now, "auth_time": now - 8*3600, "nonce": nonce, "jti": fmt.Sprintf("j%d", s.n),
		"itdocs_workspace_id": ws, "itdocs_workspace_role": "customer_admin",
		"itdocs_org": map[string]any{ws: map[string]any{"customer_id": []any{customer}, "workspace_id": []any{ws}, "id": "org-1"}}}
	if change != nil {
		change(m)
	}
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1"})
	b, _ := json.Marshal(m)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(b)
	d := sha256.Sum256([]byte(in))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, d[:])
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestKeyShow(t *testing.T) {
	f, c := newFakes(t)
	f.cloud()
	ids := newIDServer(t)
	c.cfg.IDServer.Issuer, c.cfg.IDServer.ConfirmClient, c.cfg.StateDir = "https://login.itdocs.ai/realms/itdocs", "itdocs-confirm", t.TempDir()
	c.confirm = newConfirmer(c.cfg)
	c.confirm.jwksURL = ids.srv.URL

	// The browser's key pair (WebCrypto RSA-OAEP, SHA-256).
	priv, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pub := base64.StdEncoding.EncodeToString(der)
	fp := sha256.Sum256(der)
	nonce := confirmNonce("backup.key.show", customer, fmt.Sprintf("%x", fp))

	id := f.enqueue("key.show", map[string]any{"id_token": ids.token(nonce, nil), "public_key": pub})
	process(t, c)
	res := f.result(id)
	r, _ := res["result"].(map[string]any)
	if res["status"] != "done" || r["key_id"] != "5f1c2a9e" || r["confirmed_by"] != "anna@muster.de" || len(f.keyReads) != 1 || f.keyReads[0] != "/targets/3/recovery-key" {
		t.Fatalf("key.show: %v", res)
	}
	if strings.Contains(fmt.Sprint(res), "K7QM") {
		t.Fatal("the key went to the platform in clear text")
	}
	enc, _ := base64.StdEncoding.DecodeString(r["encrypted_key"].(string))
	plain, err := rsa.DecryptOAEP(sha256.New(), nil, priv, enc, nil)
	if err != nil || string(plain) != "K7QM-2XRD-ABCD-EFGH-JKLM-NPQR-STUV-WXYZ" {
		t.Fatalf("decrypt: %q %v", plain, err)
	}

	// Refused: nothing read from the console.
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	otherDer, _ := x509.MarshalPKIXPublicKey(&other.PublicKey)
	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	smallDer, _ := x509.MarshalPKIXPublicKey(&small.PublicKey)
	reused := ids.token(nonce, nil)
	for name, tc := range map[string]struct {
		token, pub, want string
	}{
		"no admin":         {ids.token(nonce, func(m map[string]any) { m["itdocs_workspace_role"] = "user" }), pub, "nur Administratoren"},
		"other customer":   {ids.token(nonce, func(m map[string]any) { m["itdocs_org"] = map[string]any{} }), pub, "anderen Kunden"},
		"other workspace":  {ids.token(nonce, func(m map[string]any) { m["itdocs_workspace_id"] = "x" }), pub, "anderen Kunden"},
		"old token":        {ids.token(nonce, func(m map[string]any) { m["iat"] = time.Now().Add(-10 * time.Minute).Unix() }), pub, "zweiten Faktor"},
		"other client":     {ids.token(nonce, func(m map[string]any) { m["aud"], m["azp"] = "itdocs-workspace", "itdocs-workspace" }), pub, "zweiten Faktor"},
		"swapped key":      {ids.token(nonce, nil), base64.StdEncoding.EncodeToString(otherDer), "zweiten Faktor"},
		"other action":     {ids.token(confirmNonce("admin.grant", customer, fmt.Sprintf("%x", fp)), nil), pub, "zweiten Faktor"},
		"forged":           {newIDServer(t).token(nonce, nil), pub, "zweiten Faktor"},
		"weak browser key": {ids.token(nonce, nil), base64.StdEncoding.EncodeToString(smallDer), "2048"},
		"no token":         {"", pub, "zweiten Faktor"},
		"org of another workspace": {ids.token(nonce, func(m map[string]any) {
			m["itdocs_org"] = map[string]any{"x": map[string]any{"customer_id": []any{customer}, "workspace_id": []any{"other"}}}
		}), pub, "anderen Kunden"},
		"two orgs for one workspace": {ids.token(nonce, func(m map[string]any) {
			m["itdocs_org"] = map[string]any{
				"a": map[string]any{"customer_id": []any{customer}, "workspace_id": []any{m["itdocs_workspace_id"]}},
				"b": map[string]any{"customer_id": []any{"other"}, "workspace_id": []any{m["itdocs_workspace_id"]}}}
		}), pub, "anderen Kunden"},
		"technician of another customer": {ids.token(nonce, func(m map[string]any) {
			delete(m, "itdocs_workspace_role")
			m["itdocs_org"] = map[string]any{}
			m["itdocs_staff_admin_of"] = []any{"11111111-1111-4111-8111-111111111111/99999999-9999-4999-8999-999999999999"}
		}), pub, "anderen Kunden"},
	} {
		id := f.enqueue("key.show", map[string]any{"id_token": tc.token, "public_key": tc.pub})
		process(t, c)
		if res := f.result(id); res["status"] != "failed" || !strings.Contains(fmt.Sprint(res["error"]), tc.want) {
			t.Errorf("%s: %v", name, res)
		}
	}
	// An older workspace: the organization's alias is not the workspace ID.
	id = f.enqueue("key.show", map[string]any{"id_token": ids.token(nonce, func(m map[string]any) {
		m["itdocs_org"] = map[string]any{"test-workspace": map[string]any{"customer_id": []any{customer}, "workspace_id": []any{m["itdocs_workspace_id"]}}}
	}), "public_key": pub})
	process(t, c)
	if res := f.result(id); res["status"] != "done" {
		t.Fatalf("older workspace: %v", res)
	}

	// A technician made admin of this customer's workspace (add-staff.sh --admin-of).
	id = f.enqueue("key.show", map[string]any{"id_token": ids.token(nonce, func(m map[string]any) {
		delete(m, "itdocs_workspace_role")
		delete(m, "itdocs_workspace_id")
		m["itdocs_org"] = map[string]any{}
		m["email"] = "h.faiss@itdocs.de"
		m["itdocs_staff_admin_of"] = []any{"11111111-1111-4111-8111-111111111111/x", "22222222-2222-4222-8222-222222222222/" + customer}
	}), "public_key": pub})
	process(t, c)
	if res := f.result(id); res["status"] != "done" || res["result"].(map[string]any)["confirmed_by"] != "h.faiss@itdocs.de" {
		t.Fatalf("technician admin: %v", res)
	}

	// Used once only.
	for i, want := range []string{"done", "failed"} {
		id := f.enqueue("key.show", map[string]any{"id_token": reused, "public_key": pub})
		process(t, c)
		if res := f.result(id); res["status"] != want {
			t.Errorf("use %d: %v", i+1, res)
		}
	}
	if len(f.keyReads) != 4 {
		t.Errorf("console asked %d times, want 4", len(f.keyReads))
	}
}
