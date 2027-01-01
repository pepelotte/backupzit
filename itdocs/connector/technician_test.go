package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTechnicianStick(t *testing.T) {
	con := &restoreConsole{runStatus: "running"}
	bz := httptest.NewServer(con)
	defer bz.Close()
	ids := newIDServer(t)
	cfg := &Config{RunDays: 90, TempDir: t.TempDir(), StateDir: t.TempDir()}
	cfg.BackupZit.URL, cfg.BackupZit.Token = bz.URL, "bz-token"
	cfg.IDServer.Issuer, cfg.IDServer.ConfirmClient = "https://login.itdocs.ai/realms/itdocs", "itdocs-confirm"
	cfg.RestoreStick.ImageURL, cfg.RestoreStick.SHA256, cfg.RestoreStick.SizeBytes = "https://example/restore.img", strings.Repeat("ab", 32), 912261120
	c := newConnector(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.confirm.jwksURL = ids.srv.URL
	ctx := context.Background()
	run := func(ws bool, action string, params any) (map[string]any, error) {
		b, _ := json.Marshal(params)
		cmd := Command{ID: "x", CustomerID: customer, Action: action, Params: b, RequestedBy: "h.faiss@itdocs.de", fromWorkspace: ws}
		cctx := ctx
		if ws {
			cctx = context.WithValue(ctx, wsCtxKey{}, true)
		}
		res, err := c.run(cctx, cmd)
		m, _ := res.(map[string]any)
		return m, err
	}
	techID := "22222222-2222-4222-8222-222222222222"
	staff := func(m map[string]any) { m["email"], m["itdocs_roles"] = "h.faiss@itdocs.de", []any{"itdocs-staff"} }
	create := map[string]any{"kind": "technician", "technician_id": techID, "technician_name": "Heiko Faiss", "name": "T-03"}

	// Only technicians of IT DOCS, never from the Workspace app.
	create["confirm_token"] = ids.token(confirmNonce("backup.stick.technician", techID, "T-03"), nil)
	if _, err := run(false, "stick.create", create); err == nil {
		t.Fatal("customer admin created a technician stick")
	}
	create["confirm_token"] = ids.token(confirmNonce("backup.stick.technician", techID, "T-03"), staff)
	if _, err := run(true, "stick.create", create); err == nil {
		t.Fatal("technician stick created from the Workspace app")
	}
	create["confirm_token"] = ids.token(confirmNonce("backup.stick.technician", techID, "T-03"), staff)
	res, err := run(false, "stick.create", create)
	if err != nil {
		t.Fatalf("stick.create: %v", err)
	}
	if m, _ := res["media"].(map[string]any); m == nil || m["config_b64"] == nil {
		t.Fatalf("stick.create brings no medium: %v", res)
	}
	stick := res["stick_id"].(string)

	// The MeshCentral agent for the technicians' sticks.
	agent := append([]byte("\x7fELF"), make([]byte, 5000)...)
	sum := sha256.Sum256(agent)
	ms := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(agent) }))
	defer ms.Close()
	meshHTTP = ms.Client()
	if _, err := run(false, "mesh.settings", map[string]any{"scope": "technicians", "network_id": "n1", "agent_url": ms.URL + "/a",
		"agent_sha256": strings.Repeat("0", 64)}); err == nil {
		t.Fatal("wrong checksum accepted")
	}
	if _, err := run(false, "mesh.settings", map[string]any{"scope": "technicians", "network_id": "n1", "agent_url": ms.URL + "/a",
		"agent_sha256": hex.EncodeToString(sum[:])}); err != nil {
		t.Fatalf("mesh.settings: %v", err)
	}

	// The stick's config is signed; the stick checks it with the public key.
	// Writing it again needs a technician's second factor.
	if _, err := run(false, "stick.media", map[string]any{"stick_id": stick}); err == nil {
		t.Fatal("technician stick written without confirmation")
	}
	if _, err := run(true, "stick.media", map[string]any{"stick_id": stick, "confirm_token": ids.token(confirmNonce("backup.stick.media", stick), staff)}); err == nil {
		t.Fatal("technician stick written from the Workspace app")
	}
	res, err = run(false, "stick.media", map[string]any{"stick_id": stick, "confirm_token": ids.token(confirmNonce("backup.stick.media", stick), staff)})
	if err != nil {
		t.Fatalf("stick.media: %v", err)
	}
	b, _ := base64.StdEncoding.DecodeString(res["config_b64"].(string))
	var conf struct {
		StickID    string `json:"stick_id"`
		StickKind  string `json:"stick_kind"`
		StickName  string `json:"stick_name"`
		ExpiresAt  string `json:"expires_at"`
		Sig        string `json:"sig"`
		Mesh       string `json:"mesh_agent_b64"`
		Technician struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"technician"`
	}
	if err := json.Unmarshal(b, &conf); err != nil || conf.StickKind != "technician" || conf.StickName != "T-03" {
		t.Fatalf("config %s: %v", b, err)
	}
	key, _ := stickKey(cfg.StateDir)
	sig, _ := base64.StdEncoding.DecodeString(conf.Sig)
	if !ed25519.Verify(key.Public().(ed25519.PublicKey), []byte(stickSignText(conf.StickID, conf.Technician.ID, conf.Technician.Name, conf.StickName, conf.ExpiresAt)), sig) {
		t.Fatal("signature does not verify")
	}
	if mesh, _ := base64.StdEncoding.DecodeString(conf.Mesh); string(mesh) != string(agent) {
		t.Fatal("MeshCentral agent missing in the config")
	}
	last := con.codes[len(con.codes)-1]
	if last["label"] != "itdocs:"+techScope+":stick:"+stick || last["ttl_minutes"].(float64) < 90*24*60 || last["ttl_minutes"].(float64) > 92*24*60 {
		t.Fatalf("enrollment code: %v", last)
	}

	// The Workspace app never sees technician sticks' details or uses them.
	if _, err := run(true, "stick.revoke", map[string]any{"stick_id": stick}); err == nil {
		t.Fatal("Workspace app revoked a technician stick")
	}

	// Extending starts another 90 days (and asks for a new write).
	res, err = run(false, "stick.extend", map[string]any{"stick_id": stick, "confirm_token": ids.token(confirmNonce("backup.stick.extend", stick), staff)})
	if err != nil || res["rewrite"] != true {
		t.Fatalf("extend: %v %v", res, err)
	}
	exp, _ := time.Parse(time.RFC3339, res["expires_at"].(string))
	if time.Until(exp) < 89*24*time.Hour {
		t.Fatalf("extended to %v", exp)
	}

	// One customer at a time.
	if c.bindTech(900, customer) != nil || c.bindTech(900, customer) != nil {
		t.Fatal("binding refused")
	}
	if c.bindTech(900, "33333333-3333-4333-8333-333333333333") == nil {
		t.Fatal("bound to a second customer")
	}
	c.forgetTechBindings(map[int64]bool{})
	if c.techBinding(900) != "" {
		t.Fatal("binding kept after restart")
	}

	// Status: the technician stick has no customer.
	st, _, err := c.restoreStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range st["sticks"].([]map[string]any) {
		if s["stick_id"] == stick && (s["kind"] != "technician" || s["customer_id"] != nil || s["name"] != "T-03") {
			t.Fatalf("status of the technician stick: %v", s)
		}
	}
}

func TestMeshHostname(t *testing.T) {
	if meshHostname("XQ7-K2M") != "itdocs-stick-xq7k2m" || meshHostname("") != "" {
		t.Fatal(meshHostname("XQ7-K2M"))
	}
}

func TestForWorkspace(t *testing.T) {
	st := map[string]any{"kind": "restore", "sticks": []map[string]any{{"kind": "technician"}, {"kind": "customer"}},
		"restore_agents": []map[string]any{{"stick_kind": "technician"}}, "tool_jobs": []any{1}}
	w := forWorkspace(st, false)
	if len(w["sticks"].([]map[string]any)) != 1 || len(w["restore_agents"].([]map[string]any)) != 0 || w["tool_jobs"] != nil {
		t.Fatalf("%v", w)
	}
	if len(st["sticks"].([]map[string]any)) != 2 {
		t.Fatal("original changed")
	}
}
