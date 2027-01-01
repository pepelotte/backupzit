package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// toolsConsole is a BackupZit console with one restore stick whose tools
// answer the mailbox at once.
type toolsConsole struct {
	mu     sync.Mutex
	bodies []map[string]any
	jobs   []any
}

func (f *toolsConsole) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/api/v1")
	tools := map[string]any{"v": 1, "kind": "customer", "busy_tool_job_id": nil,
		"disks":  []any{map[string]any{"number": 0, "model": "WD Blue", "serial": "WD-1234", "bus": "sata", "size_bytes": 1e12, "partitions": []any{}}},
		"images": []any{}, "tool_jobs": f.jobs, "network": map[string]any{"kind": "wifi", "ip": "192.168.1.5", "interface": "wlan0"},
		"maintenance": map[string]any{"active": true, "by": "H Faiss", "since": "2026-12-21T10:00:00Z", "ended_by_customer_at": nil}}
	stick := map[string]any{"id": 812, "hostname": "backupzit-recovery", "online": true, "recovery": true, "uuid": agentUUID,
		"enroll_label": "itdocs:" + customer + ":stick:s-1", "enrolled": "2026-12-15T09:41:00Z", "tools": tools}
	switch {
	case p == "/agents":
		writeJSON(w, 200, []any{stick})
	case p == "/agents/812":
		writeJSON(w, 200, stick)
	case p == "/agents/812/messages" && r.Method == http.MethodPost:
		var b struct {
			Body map[string]any `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.bodies = append(f.bodies, b.Body)
		writeJSON(w, 200, map[string]any{"id": len(f.bodies)})
	case strings.HasPrefix(p, "/agents/812/messages/"):
		b := f.bodies[len(f.bodies)-1]
		var reply any = map[string]any{}
		switch b["op"] {
		case "check":
			reply = map[string]any{"ok": true, "summary": []any{"x"}, "warnings": []any{}, "seconds": 10}
		case "run":
			reply = map[string]any{"job_id": b["job_id"]}
			f.jobs = append(f.jobs, map[string]any{"job_id": b["job_id"], "tool": "erase", "title": "Platte wird gelöscht", "origin": "app",
				"state": "running", "started_by": b["by"], "progress": map[string]any{"percent": 10}})
		case "rescue_list":
			reply = map[string]any{"error": "Suche nicht gefunden"}
		}
		writeJSON(w, 200, map[string]any{"id": 1, "state": "answered", "reply": reply})
	default:
		writeJSON(w, 404, map[string]any{"error": "not found"})
	}
}

func TestTools(t *testing.T) {
	con := &toolsConsole{}
	bz := httptest.NewServer(con)
	defer bz.Close()
	ids := newIDServer(t)
	cfg := &Config{RunDays: 90, TempDir: t.TempDir(), StateDir: t.TempDir()}
	cfg.BackupZit.URL, cfg.BackupZit.Token = bz.URL, "bz-token"
	cfg.IDServer.Issuer, cfg.IDServer.ConfirmClient = "https://login.itdocs.ai/realms/itdocs", "itdocs-confirm"
	c := newConnector(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.confirm.jwksURL = ids.srv.URL
	toolWait = 5 * time.Second
	ctx := context.Background()
	run := func(ws bool, action string, params any) (map[string]any, error) {
		b, _ := json.Marshal(params)
		cmd := Command{ID: "x", CustomerID: customer, Action: action, Params: b, RequestedBy: "h.faiss@itdocs.de", fromWorkspace: ws}
		res, err := c.run(ctx, cmd)
		m, _ := res.(map[string]any)
		return m, err
	}
	staff := func(m map[string]any) { m["email"], m["itdocs_roles"] = "h.faiss@itdocs.de", []any{"itdocs-staff"} }
	erase := `{"tool":"erase","disk":0,"serial_last4":"1234"}`

	if _, err := run(true, "tool.check", map[string]any{"agent_id": 812, "plan": erase}); err == nil {
		t.Fatal("tools from the Workspace app")
	}
	res, err := run(false, "tool.check", map[string]any{"agent_id": 812, "plan": erase})
	if err != nil || res["ok"] != true {
		t.Fatalf("check: %v %v", res, err)
	}
	if s, _ := con.bodies[0]["serials"].(map[string]any); s["0"] != "WD-1234" {
		t.Fatalf("serials: %v", con.bodies[0])
	}
	if _, err := run(false, "tool.run", map[string]any{"agent_id": 812, "plan": erase}); err == nil {
		t.Fatal("erase without confirmation")
	}
	if _, err := run(false, "tool.run", map[string]any{"agent_id": 812, "plan": erase,
		"confirm_token": ids.token(confirmNonce("backup.tool", customer, "812", planHash(`{"tool":"erase","disk":1,"serial_last4":"1234"}`)), staff)}); err == nil {
		t.Fatal("confirmation of another plan accepted")
	}
	if _, err := run(false, "tool.run", map[string]any{"agent_id": 812, "plan": erase,
		"confirm_token": ids.token(confirmNonce("backup.tool", customer, "812", planHash(erase)), nil)}); err == nil {
		t.Fatal("customer admin may run tools")
	}
	res, err = run(false, "tool.run", map[string]any{"agent_id": 812, "plan": erase,
		"confirm_token": ids.token(confirmNonce("backup.tool", customer, "812", planHash(erase)), staff)})
	if err != nil || res["job_id"] == nil {
		t.Fatalf("run: %v %v", res, err)
	}
	last := con.bodies[len(con.bodies)-1]
	if last["confirmed"] != true || last["by"] != "H Faiss" || last["job_id"] != res["job_id"] {
		t.Fatalf("message: %v", last)
	}
	// reading tools need no confirmation
	if _, err := run(false, "tool.run", map[string]any{"agent_id": 812, "plan": `{"tool":"disk_check","disk":0}`}); err != nil {
		t.Fatalf("disk_check: %v", err)
	}
	if con.bodies[len(con.bodies)-1]["confirmed"] != false {
		t.Fatal("disk_check marked confirmed")
	}
	if _, err := run(false, "tool.rescue_list", map[string]any{"agent_id": 812, "search_id": "x", "view": "named"}); err == nil || !strings.Contains(err.Error(), "Suche nicht gefunden") {
		t.Fatalf("rescue_list error: %v", err)
	}

	st, _, err := c.restoreStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ra := st["restore_agents"].([]map[string]any)[0]
	if d, _ := ra["disks"].([]any); len(d) != 1 || ra["network"].(map[string]any)["kind"] != "wifi" || ra["maintenance"].(map[string]any)["active"] != true {
		t.Fatalf("agent: %v", ra)
	}
	tj := st["tool_jobs"].([]map[string]any)
	if len(tj) != 2 || tj[0]["customer_id"] != customer || tj[0]["confirmed_by"] != "h.faiss@itdocs.de" || tj[0]["state"] != "running" || tj[1]["confirmed_by"] != nil {
		t.Fatalf("tool_jobs: %v", tj)
	}
	if _, ok := forWorkspace(st, false)["tool_jobs"]; ok {
		t.Fatal("tool jobs in the Workspace app's state")
	}
	if _, err := run(false, "tool.cancel", map[string]any{"job_id": res["job_id"]}); err != nil || con.bodies[len(con.bodies)-1]["op"] != "cancel" {
		t.Fatalf("cancel: %v", err)
	}
}
