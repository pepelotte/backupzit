package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// techConsole is a console with a customer stick (812) and a technician
// stick (900); both answer tool calls at once.
type techConsole struct{ toolsConsole }

func (f *techConsole) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/api/v1")
	tech := map[string]any{"id": 900, "online": true, "recovery": true, "uuid": agentUUID,
		"enroll_label": "itdocs:" + techScope + ":stick:t-1", "enrolled": "2027-01-01T09:41:00Z",
		"tools": map[string]any{"v": 1, "disks": []any{}, "tool_jobs": []any{}}}
	switch {
	case p == "/agents":
		writeJSON(w, 200, []any{tech})
	case p == "/agents/900":
		writeJSON(w, 200, tech)
	case p == "/agents/enroll-code":
		writeJSON(w, 202, map[string]any{"code": fakeCode, "expires": "2027-03-14T10:00:00Z"})
	case p == "/agents/enroll-codes/revoke":
		writeJSON(w, 202, map[string]any{"revoked": 1})
	case strings.HasPrefix(p, "/agents/900/"):
		r.URL.Path = strings.Replace(r.URL.Path, "/900/", "/812/", 1)
		f.toolsConsole.ServeHTTP(w, r)
	default:
		f.toolsConsole.ServeHTTP(w, r)
	}
}

func TestWorkspaceTechnicianActions(t *testing.T) {
	bz := httptest.NewServer(&techConsole{})
	defer bz.Close()
	ids := newIDServer(t)
	ws := &fakeWorkspace{results: map[string]map[string]any{}}
	wss := httptest.NewServer(ws)
	defer wss.Close()
	cfg := &Config{RunDays: 90, TempDir: t.TempDir(), StateDir: t.TempDir()}
	cfg.BackupZit.URL, cfg.BackupZit.Token = bz.URL, "bz-token"
	cfg.IDServer.Issuer, cfg.IDServer.ConfirmClient = "https://login.itdocs.ai/realms/itdocs", "itdocs-confirm"
	cfg.RestoreStick.ImageURL, cfg.RestoreStick.SHA256, cfg.RestoreStick.SizeBytes = "https://example/restore.img", strings.Repeat("ab", 32), 912261120
	cfg.Workspace.URL, cfg.Workspace.Token = wss.URL+"/api/public/backup", "ws-token-0123456789abcdef0123456789abcdef"
	c := newConnector(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.confirm.jwksURL = ids.srv.URL
	toolWait = 5 * time.Second
	// The whole way: claimed from the Workspace app, result reported there.
	run := func(action string, params map[string]any) (map[string]any, string) {
		t.Helper()
		b, _ := json.Marshal(params)
		id := newUUID()
		ws.mu.Lock()
		ws.queue = append(ws.queue, Command{ID: id, CustomerID: customer, Action: action, Params: b, RequestedBy: "h.faiss@itdocs.de"})
		ws.mu.Unlock()
		if err := c.processWorkspace(context.Background()); err != nil {
			t.Fatal(err)
		}
		ws.mu.Lock()
		defer ws.mu.Unlock()
		res, _ := ws.results[id]["result"].(map[string]any)
		e, _ := ws.results[id]["error"].(string)
		return res, e
	}
	ok := func(action string, params map[string]any) map[string]any {
		t.Helper()
		res, e := run(action, params)
		if e != "" {
			t.Fatalf("%s: %s", action, e)
		}
		return res
	}
	refused := func(why, action string, params map[string]any) {
		t.Helper()
		if _, e := run(action, params); e == "" {
			t.Fatalf("%s accepted: %s", action, why)
		}
	}
	staff := func(m map[string]any) { m["email"], m["itdocs_roles"] = "h.faiss@itdocs.de", []any{"itdocs-staff"} }
	with := func(tok string, kv ...any) map[string]any {
		m := map[string]any{"confirm_token": tok}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	techID := "22222222-2222-4222-8222-222222222222"
	create := func(claims func(map[string]any)) map[string]any {
		return with(ids.token(confirmNonce("backup.stick.technician", techID, "T-03"), claims), "kind", "technician",
			"technician_id", techID, "technician_name", "Heiko Faiss", "name", "T-03")
	}
	assign := func(claims func(map[string]any)) map[string]any {
		return with(ids.token(confirmNonce("backup.stick.assign", customer, "900"), claims), "agent_id", 900)
	}

	// Switched off (default): nothing of this, even with a good confirmation.
	own := ok("stick.create", map[string]any{"ttl_hours": 24})["stick_id"].(string)
	media := func(stick string, claims func(map[string]any)) map[string]any {
		return with(ids.token(confirmNonce("backup.stick.media", stick), claims), "stick_id", stick)
	}
	refused("off", "stick.create", create(staff))
	refused("off", "stick.media", media(own, staff))
	refused("off", "stick.assign", assign(staff))
	refused("off", "tool.inspect", map[string]any{"agent_id": 812})

	c.cfg.Workspace.TechnicianActions = true
	for _, a := range []string{"tool.accounts", "mesh.settings", "stick.claim_code", "job.create", "files.list"} {
		if c.workspaceAllowed(a) {
			t.Errorf("%s open to the Workspace app", a)
		}
	}

	// Sticks: the medium holds an enrollment code, so always a technician.
	refused("customer admin", "stick.create", create(nil))
	stick := ok("stick.create", create(staff))["stick_id"].(string)
	refused("no confirmation", "stick.media", map[string]any{"stick_id": own})
	refused("customer admin", "stick.media", media(own, nil))
	refused("other stick's confirmation", "stick.media", with(ids.token(confirmNonce("backup.stick.media", stick), staff), "stick_id", own))
	wid := ok("stick.media", media(own, staff))["write_id"]
	ok("stick.progress", map[string]any{"stick_id": own, "write_id": wid, "state": "writing", "percent": 5})
	ok("stick.media", media(stick, staff))
	ok("stick.extend", with(ids.token(confirmNonce("backup.stick.extend", stick), staff), "stick_id", stick))
	ok("stick.log", map[string]any{"stick_id": stick})

	// A technician stick's device: only after a confirmed assignment.
	inspect := map[string]any{"agent_id": 900}
	refused("not assigned", "tool.inspect", inspect)
	refused("no confirmation", "stick.assign", inspect)
	refused("customer admin", "stick.assign", assign(nil))
	refused("still not assigned", "tool.inspect", inspect)
	ok("stick.assign", assign(staff))
	ok("tool.inspect", inspect)

	// Tools: the same confirmation as in the management platform.
	erase := `{"tool":"erase","disk":0,"serial_last4":"1234"}`
	tool := func(claims func(map[string]any)) map[string]any {
		return with(ids.token(confirmNonce("backup.tool", customer, "900", planHash(erase)), claims), "agent_id", 900, "plan", erase)
	}
	ok("tool.check", map[string]any{"agent_id": 900, "plan": erase})
	refused("no confirmation", "tool.run", map[string]any{"agent_id": 900, "plan": erase})
	refused("customer admin", "tool.run", tool(nil))
	job := ok("tool.run", tool(staff))["job_id"]
	ok("tool.cancel", map[string]any{"job_id": job})
	ok("stick.revoke", map[string]any{"stick_id": stick})

	// Working for another customer: refused.
	c.forgetTechBindings(map[int64]bool{})
	if err := c.bindTech(900, "33333333-3333-4333-8333-333333333333"); err != nil {
		t.Fatal(err)
	}
	refused("other customer's device", "tool.inspect", inspect)
	refused("other customer's device", "stick.assign", assign(staff))
}

// A restore onto a technician stick's device, from the Workspace app: the
// customer's own admin is not enough.
func TestWorkspaceRestoreOnTechnicianStick(t *testing.T) {
	con := &restoreConsole{runStatus: "running"}
	bz := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/agents/812") {
			rec := httptest.NewRecorder()
			con.ServeHTTP(rec, r)
			_, _ = io.WriteString(w, strings.Replace(rec.Body.String(), "itdocs:"+customer+":stick:", "itdocs:"+techScope+":stick:", 1))
			return
		}
		con.ServeHTTP(w, r)
	}))
	defer bz.Close()
	ids := newIDServer(t)
	cfg := &Config{RunDays: 90, TempDir: t.TempDir(), StateDir: t.TempDir()}
	cfg.BackupZit.URL, cfg.BackupZit.Token = bz.URL, "bz-token"
	cfg.IDServer.Issuer, cfg.IDServer.ConfirmClient = "https://login.itdocs.ai/realms/itdocs", "itdocs-confirm"
	cfg.Workspace.TechnicianActions = true
	c := newConnector(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.confirm.jwksURL = ids.srv.URL
	if err := c.bindTech(812, customer); err != nil {
		t.Fatal(err)
	}
	plan := `{"version":1,"kind":"device","source":{"device_id":"` + deviceID + `","job_id":14,"run_id":2201},` +
		`"target":{"agent_id":812,"pairing_code":"` + pairingCode(agentUUID) + `"},"mode":"partitions","disks":[],` +
		`"pairs":[],"options":{}}`
	start := func(claims func(map[string]any)) error {
		b, _ := json.Marshal(map[string]any{"plan": plan, "confirm_token": ids.token(confirmNonce("backup.restore", customer, planHash(plan)), claims)})
		_, err := c.run(context.WithValue(context.Background(), wsCtxKey{}, true),
			Command{ID: "x", CustomerID: customer, Action: "restore.start", Params: b, fromWorkspace: true})
		return err
	}
	// Without changes the test token is the one of a customer admin.
	const only = "nur Techniker von IT DOCS"
	if err := start(nil); err == nil || !strings.Contains(err.Error(), only) {
		t.Fatalf("customer admin: %v", err)
	}
	// The technician gets past the confirmation (the plan itself is empty).
	if err := start(func(m map[string]any) { m["itdocs_roles"] = []any{"itdocs-staff"} }); err == nil || strings.Contains(err.Error(), only) ||
		strings.Contains(err.Error(), "bestätig") {
		t.Fatalf("technician: %v", err)
	}
}

func TestForWorkspaceTechnician(t *testing.T) {
	st := map[string]any{"kind": "restore", "sticks": []map[string]any{{"kind": "technician"}, {"kind": "customer"}},
		"restore_agents": []map[string]any{{"stick_kind": "technician"}}, "tool_jobs": []any{1}}
	w := forWorkspace(st, true)
	tech, _ := w["technician"].(map[string]any)
	if len(w["sticks"].([]map[string]any)) != 1 || len(w["restore_agents"].([]map[string]any)) != 0 || w["tool_jobs"] != nil {
		t.Fatalf("customers' part: %v", w)
	}
	if len(tech["sticks"].([]map[string]any)) != 1 || len(tech["restore_agents"].([]map[string]any)) != 1 || tech["tool_jobs"] == nil {
		t.Fatalf("technicians' part: %v", tech)
	}
	if _, ok := forWorkspace(st, false)["technician"]; ok {
		t.Fatal("technicians' part without the switch")
	}
}
