package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeWorkspace is the Workspace app's command list (claim/result).
type fakeWorkspace struct {
	mu      sync.Mutex
	queue   []Command
	results map[string]map[string]any
	auth    []string
}

func (w *fakeWorkspace) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.auth = append(w.auth, r.Header.Get("Authorization"))
	if r.Header.Get("Authorization") != "Bearer ws-token-0123456789abcdef0123456789abcdef" {
		writeJSON(rw, 401, map[string]string{"error": "unauthorized"})
		return
	}
	body := readBody(r)
	switch r.URL.Path {
	case "/api/public/backup/claim":
		n := int(body["limit"].(float64))
		if n > len(w.queue) {
			n = len(w.queue)
		}
		out := w.queue[:n]
		w.queue = w.queue[n:]
		writeJSON(rw, 200, map[string]any{"commands": out})
	case "/api/public/backup/result":
		w.results[body["id"].(string)] = body
		writeJSON(rw, 200, map[string]any{"ok": true})
	default:
		writeJSON(rw, 404, map[string]string{"error": "no route"})
	}
}

func TestWorkspaceSource(t *testing.T) {
	f, c := newFakes(t)
	f.cloud()
	ids := newIDServer(t)
	c.cfg.IDServer.Issuer, c.cfg.IDServer.ConfirmClient, c.cfg.StateDir = "https://login.itdocs.ai/realms/itdocs", "itdocs-confirm", t.TempDir()
	c.confirm = newConfirmer(c.cfg)
	c.confirm.jwksURL = ids.srv.URL

	ws := &fakeWorkspace{results: map[string]map[string]any{}}
	srv := httptest.NewServer(ws)
	t.Cleanup(srv.Close)
	c.ws = newWorkspaceSource(srv.URL+"/api/public/backup", "ws-token-0123456789abcdef0123456789abcdef")

	priv, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	fp := sha256.Sum256(der)
	nonce := confirmNonce("backup.key.show", customer, fmt.Sprintf("%x", fp))
	p, _ := json.Marshal(map[string]any{"id_token": ids.token(nonce, nil), "public_key": base64.StdEncoding.EncodeToString(der)})
	other, _ := json.Marshal(map[string]any{"job_id": 1})
	ws.queue = []Command{
		{ID: "w1", CustomerID: customer, Action: "key.show", Params: p},
		{ID: "w2", CustomerID: customer, Action: "job.run", Params: other},
		{ID: "w3", CustomerID: customer, Action: "target.delete", Params: other},
	}
	c.cfg.WorkspacePollSeconds = 15
	if d := c.workspaceWait(time.Now()); d != 15*time.Second {
		t.Errorf("idle pace: %v", d)
	}
	if err := c.processWorkspace(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Quick after a command, slow again after two minutes; an empty answer
	// does not prolong it.
	if d := c.workspaceWait(time.Now()); d != workspaceBusyPoll {
		t.Errorf("pace after a command: %v", d)
	}
	busy := c.wsBusyUntil
	if err := c.processWorkspace(context.Background()); err != nil || !c.wsBusyUntil.Equal(busy) {
		t.Errorf("empty answer: %v, busy until %v, before %v", err, c.wsBusyUntil, busy)
	}
	if d := c.workspaceWait(busy); d != 15*time.Second {
		t.Errorf("pace after the busy time: %v", d)
	}
	r := ws.results["w1"]
	if r["status"] != "done" || r["result"].(map[string]any)["key_id"] != "5f1c2a9e" {
		t.Fatalf("key.show from the workspace app: %v", r)
	}
	enc, _ := base64.StdEncoding.DecodeString(r["result"].(map[string]any)["encrypted_key"].(string))
	if plain, err := rsa.DecryptOAEP(sha256.New(), nil, priv, enc, nil); err != nil || !strings.HasPrefix(string(plain), "K7QM") {
		t.Fatalf("decrypt: %v", err)
	}
	for _, id := range []string{"w2", "w3"} {
		if r := ws.results[id]; r["status"] != "failed" || !strings.Contains(fmt.Sprint(r["error"]), "nicht erlaubt") {
			t.Errorf("%s must be refused: %v", id, r)
		}
	}
	if len(f.keyReads) != 1 || len(f.jobPosts) != 0 {
		t.Errorf("console touched: keys %v jobs %v", f.keyReads, f.jobPosts)
	}
	// Nothing went to the management platform.
	if len(f.completed) != 0 {
		t.Errorf("platform got results: %v", f.completed)
	}
	// Wrong token: an error, no panic.
	c.ws.token = "wrong"
	if err := c.processWorkspace(context.Background()); err == nil {
		t.Error("wrong token must fail")
	}
}

func TestWorkspaceConfig(t *testing.T) {
	base := func() *Config {
		c := &Config{}
		c.Platform.URL, c.Platform.Token, c.BackupZit.Token = "https://p", "t", "b"
		c.BackupZit.URL, c.IDServer.Issuer = "http://127.0.0.1:1", "https://login.itdocs.ai/realms/itdocs"
		return c
	}
	c := base()
	if err := c.validate(); err != nil {
		t.Fatalf("without workspace: %v", err)
	}
	c.Workspace.URL, c.Workspace.Token = "https://itdocs.ai/api/public/backup", "short"
	if err := c.validate(); err == nil {
		t.Error("short token accepted")
	}
	c.Workspace.Token = strings.Repeat("a", 64)
	if err := c.validate(); err != nil {
		t.Errorf("valid: %v", err)
	}
	c.Workspace.URL = "http://itdocs.ai"
	if err := c.validate(); err == nil {
		t.Error("http accepted")
	}
}
