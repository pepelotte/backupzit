package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	agentUUID = "0b7e3d6a-2f41-4c55-9a1e-6c3f2b8d4e10"
	deviceID  = "5c2d9e1f-8a3b-4c6d-9e0f-1a2b3c4d5e6f"
	gb        = 1_000_000_000
)

// A backup of the technician's PC: EFI, MSR, C: and recovery on disk 0.
var techRun = map[string]any{"id": 2201, "job_id": 14, "agent_id": 12, "kind": "image-backup", "status": "success",
	"finished_at": "2026-12-14T19:44:00Z", "image_disks": []any{map[string]any{"number": 0, "size": 500 * gb, "style": "GPT",
		"partitions": []any{
			map[string]any{"number": 1, "size": 100 << 20, "file_system": "FAT32", "included": true, "used": 30 << 20},
			map[string]any{"number": 2, "size": 16 << 20, "included": true, "used": 16 << 20},
			map[string]any{"number": 3, "size": 465 * gb, "file_system": "NTFS", "mount_points": []any{`C:\`}, "included": true, "used": 94 * gb},
			map[string]any{"number": 4, "size": 750 << 20, "file_system": "NTFS", "included": true, "used": 500 << 20},
		}}}}

func TestPlanJobs(t *testing.T) {
	src := imageParts(techRun)
	if src[0].Kind != "efi" || src[1].Kind != "msr" || src[2].Kind != "windows" || src[3].Kind != "recovery" {
		t.Fatalf("kinds: %+v", src)
	}
	disks := []targetDisk{{Number: 0, Size: 512 * gb, Partitions: map[int]uint64{1: 1 << 30, 3: 300 * gb}},
		{Number: 1, Size: 1000 * gb, Partitions: map[int]uint64{1: 900 * gb}}, {Number: 2, Size: 32 * gb, Removable: true}}
	plan := func(s string) *restorePlan {
		p, err := parsePlan(`{"version":1,"kind":"device","source":{"device_id":"d","job_id":14,"run_id":2201},` +
			`"target":{"agent_id":812,"pairing_code":"X"},` + s + `,"options":{"new_hardware":true}}`)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	whole := `"mode":"whole","disks":[{"target_disk":0,"partitions":[` +
		`{"source":{"disk":0,"partition":1},"size":"same"},{"source":{"disk":0,"partition":2},"size":"same"},` +
		`{"source":{"disk":0,"partition":4},"size":"same"},{"source":{"disk":0,"partition":3},"size":240000000000},` +
		`{"source":null,"size":"rest","new":{"fs":"ntfs","label":"Daten","letter":"D"}}]}],"pairs":[]`
	jobs, err := planJobs(plan(whole), src, disks)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("whole: %v %v", jobs, err)
	}
	l := jobs[0].Layout.Partitions
	if len(l) != 5 || l[2].Source != 4 || l[3].SizeBytes != alignUp(240*gb) || !l[4].Grow || l[4].NewFS != "ntfs" || l[4].NewLabel != "Daten" {
		t.Fatalf("layout: %+v", l)
	}
	if jobs[0].Bytes != (30<<20)+(16<<20)+94*gb+(500<<20) {
		t.Errorf("bytes %d", jobs[0].Bytes)
	}

	for name, tc := range map[string]struct{ plan, want string }{
		"C: too small": {strings.Replace(whole, "240000000000", "100000000000", 1), "kleiner als die belegten Daten"},
		"too big":      {strings.Replace(whole, "240000000000", "600000000000", 1), "zusammen größer"},
		"stick":        {strings.Replace(whole, `"target_disk":0`, `"target_disk":2`, 1), "Restore-Stick"},
		"twice": {`"mode":"whole","disks":[{"target_disk":0,"partitions":[{"source":{"disk":0,"partition":3},"size":"rest"},` +
			`{"source":{"disk":0,"partition":3},"size":"same"}]}]`, "zweimal"},
		"two rests": {strings.Replace(whole, "240000000000", `"rest"`, 1), "nur einmal"},
		"efi apart": {`"mode":"multi","disks":[{"target_disk":0,"partitions":[{"source":{"disk":0,"partition":3},"size":"rest"}]},` +
			`{"target_disk":1,"partitions":[{"source":{"disk":0,"partition":1},"size":"same"}]}]`, "EFI und Windows"},
		"no windows": {`"mode":"whole","disks":[{"target_disk":0,"partitions":[{"source":{"disk":0,"partition":1},"size":"same"}]}]`, "Windows-Partition fehlt"},
		"pair small": {`"mode":"partitions","disks":[],"pairs":[{"source":{"disk":0,"partition":3},"target":{"disk":0,"partition":1}}]`, "passt nicht in Partition 1"},
		"efi resize": {strings.Replace(whole, `"partition":1},"size":"same"`, `"partition":1},"size":500000000`, 1), "EFI und MSR"},
	} {
		if _, err := planJobs(plan(tc.plan), src, disks); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	jobs, err = planJobs(plan(`"mode":"partitions","disks":[],"pairs":[{"source":{"disk":0,"partition":3},"target":{"disk":1,"partition":1}},`+
		`{"source":{"disk":0,"partition":4},"target":{"disk":0,"partition":1}}]`), src, disks)
	if err != nil || len(jobs) != 2 || jobs[0].Layout.Pairs[0] != (layoutPair{3, 1}) {
		t.Fatalf("pairs: %+v %v", jobs, err)
	}
	if _, err := parsePlan(`{"version":1,"kind":"vm","source":{"job_id":1,"run_id":1},"target":{"vm":{}},"mode":"whole"}`); err != errNoVirtualization {
		t.Errorf("vm: %v", err)
	}
	if _, err := parsePlan(`{"version":1,"kind":"device","surprise":1}`); err == nil {
		t.Error("unknown field accepted")
	}
	if c := pairingCode(agentUUID); len(c) != 7 || c[3] != '-' || c != pairingCode(strings.ToUpper(agentUUID)) {
		t.Errorf("pairing code %q", c)
	}
}

// restoreConsole stands in for the BackupZit console in the restore tests.
type restoreConsole struct {
	mu        sync.Mutex
	codes     []map[string]any
	revokes   []map[string]any
	restores  []map[string]any
	runStatus string
}

func (f *restoreConsole) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/api/v1")
	stick := map[string]any{"id": 812, "hostname": "backupzit-recovery", "online": true, "recovery": true, "uuid": agentUUID,
		"enroll_label": "itdocs:" + customer + ":stick:" + stickIDForTest, "enrolled": "2026-12-15T09:41:00Z",
		"facts": map[string]any{"model": "Lenovo ThinkPad T14", "measured": map[string]any{"download_bps": 50e6, "disk_write_bps": 1e9}},
		"disks": []any{map[string]any{"number": 0, "model": "Samsung PM9A1", "size": 512 * gb, "style": "GPT", "partitions": []any{}},
			map[string]any{"number": 1, "model": "SanDisk", "size": 32 * gb, "bus": "usb", "partitions": []any{}}}}
	tech := map[string]any{"id": 12, "hostname": "Technik-PC", "online": true, "os": "windows/amd64", "enroll_label": "itdocs:" + customer + ":" + deviceID, "local_ips": []any{"192.168.55.169"}}
	switch {
	case p == "/agents":
		writeJSON(w, 200, []any{stick, tech})
	case p == "/agents/812":
		writeJSON(w, 200, stick)
	case p == "/agents/12":
		writeJSON(w, 200, tech)
	case p == "/jobs":
		writeJSON(w, 200, []any{map[string]any{"id": 14, "name": "backup_technik_cloud", "kind": "image-backup", "agent_id": 12, "target_id": 3}})
	case p == "/jobs/14":
		writeJSON(w, 200, map[string]any{"id": 14, "kind": "image-backup", "agent_id": 12, "target_id": 3})
	case p == "/targets":
		writeJSON(w, 200, []any{map[string]any{"id": 3, "name": "Cloud Storage", "location": "s3:https://s3.eu-central-003.backblazeb2.com/itdocs-bz-backups/x"}})
	case p == "/targets/3":
		writeJSON(w, 200, map[string]any{"id": 3, "location": "s3:https://s3.eu-central-003.backblazeb2.com/itdocs-bz-backups/x"})
	case p == "/runs":
		writeJSON(w, 200, []any{techRun})
	case p == "/runs/2201":
		writeJSON(w, 200, techRun)
	case p == "/runs/9001":
		writeJSON(w, 200, map[string]any{"id": 9001, "status": f.runStatus, "progress": map[string]any{"bytes_done": 40 * gb, "bytes_total": 95 * gb, "speed_bps": 41e6}})
	case r.Method == "POST" && p == "/runs/2201/restore-disk":
		f.restores = append(f.restores, readBody(r))
		writeJSON(w, 202, map[string]any{"run_id": 9001})
	case r.Method == "POST" && p == "/agents/enroll-code":
		f.codes = append(f.codes, readBody(r))
		writeJSON(w, 202, map[string]any{"code": fakeCode, "expires": "2027-01-14T10:00:00Z"})
	case r.Method == "POST" && p == "/agents/enroll-codes/revoke":
		f.revokes = append(f.revokes, readBody(r))
		writeJSON(w, 202, map[string]any{"revoked": 1})
	default:
		writeJSON(w, 404, map[string]string{"error": "no route " + p})
	}
}

var stickIDForTest string

func TestRestoreFlow(t *testing.T) {
	con := &restoreConsole{runStatus: "running"}
	bz := httptest.NewServer(con)
	defer bz.Close()
	pf := &fakes{t: t, completed: map[string]map[string]any{}}
	ps := httptest.NewServer(http.HandlerFunc(pf.platform))
	defer ps.Close()
	ids := newIDServer(t)
	cfg := &Config{RunDays: 90, TempDir: t.TempDir(), StateDir: t.TempDir()}
	cfg.Platform.URL, cfg.Platform.Token = ps.URL, "pf-token"
	cfg.BackupZit.URL, cfg.BackupZit.Token = bz.URL, "bz-token"
	cfg.B2.Bucket = "itdocs-bz-backups"
	cfg.IDServer.Issuer, cfg.IDServer.ConfirmClient = "https://login.itdocs.ai/realms/itdocs", "itdocs-confirm"
	cfg.RestoreStick.ImageURL, cfg.RestoreStick.SHA256, cfg.RestoreStick.SizeBytes = "https://example/restore.img", strings.Repeat("ab", 32), 912261120
	c := newConnector(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	c.confirm.jwksURL = ids.srv.URL
	ctx := context.Background()
	do := func(action string, params any) (map[string]any, error) {
		b, _ := json.Marshal(params)
		res, err := c.run(ctx, Command{ID: "x", CustomerID: customer, Action: action, Params: b, RequestedBy: "anna@muster.de"})
		m, _ := res.(map[string]any)
		return m, err
	}

	// A stick: created, media handed out, written.
	res, err := do("stick.create", map[string]any{"ttl_hours": 168})
	if err != nil || res["number"] != 1 || res["label"] != "RESTORE-1" {
		t.Fatalf("stick.create: %v %v", res, err)
	}
	stickIDForTest = res["stick_id"].(string)
	if _, err := do("stick.create", map[string]any{"ttl_hours": 5}); err == nil {
		t.Error("ttl 5 accepted")
	}
	res, err = do("stick.media", map[string]any{"stick_id": stickIDForTest})
	if err != nil || res["label"] != "RESTORE-1" || res["size_bytes"] != int64(912261120) {
		t.Fatalf("stick.media: %v %v", res, err)
	}
	conf, _ := base64.StdEncoding.DecodeString(res["config_b64"].(string))
	if !strings.Contains(string(conf), `"token":"tok-123"`) || !strings.Contains(string(conf), stickIDForTest) ||
		con.codes[0]["label"] != "itdocs:"+customer+":stick:"+stickIDForTest || con.codes[0]["ttl_minutes"] != float64(43200) {
		t.Fatalf("restore.json %s, code %v", conf, con.codes)
	}
	wid, _ := res["write_id"].(string)
	if len(wid) != 16 || res["layout"] == nil || res["image_version"] != "restore" || res["config_size_bytes"] != len(conf) {
		t.Fatalf("media protocol fields: %v %v %v", wid, res["image_version"], res["config_size_bytes"])
	}
	// Protocol: agent events and a failure, an old attempt, then success.
	if _, err := do("stick.progress", map[string]any{"stick_id": stickIDForTest, "write_id": wid, "state": "failed", "step": "find_partitions",
		"code": "image_layout", "error": "Das Abbild hat nicht den erwarteten Aufbau.", "detail": "partition 1 RESTORE: marker\nfile missing\u0007",
		"events": []map[string]any{{"source": "agent", "step": "download", "level": "info", "text": "Abbild geladen"},
			{"source": "agent", "step": "find_partitions", "level": "error", "code": "image_layout", "text": "Marker fehlt"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := do("stick.progress", map[string]any{"stick_id": stickIDForTest, "write_id": "0000000000000000", "state": "ready"}); err != nil {
		t.Fatal(err)
	}
	lg, err := do("stick.log", map[string]any{"stick_id": stickIDForTest})
	ev, _ := lg["events"].([]map[string]any)
	if err != nil || len(ev) != 5 || ev[0]["step"] != "media" || ev[0]["source"] != "backup_server" || ev[3]["level"] != "error" ||
		!strings.Contains(ev[3]["text"].(string), "find_partitions") || !strings.Contains(ev[3]["text"].(string), "marker file missing") ||
		strings.Contains(ev[3]["text"].(string), "\u0007") || ev[4]["code"] != "old_attempt" {
		t.Fatalf("stick.log: %v %v", ev, err)
	}
	for _, e := range ev {
		if strings.Contains(e["text"].(string), "tok-123") {
			t.Fatal("secret in the protocol")
		}
	}
	st0, _, _ := c.restoreStatus(ctx)
	if w := st0["sticks"].([]map[string]any)[0]["write"].(map[string]any); w["state"] != "failed" || w["step"] != "find_partitions" || w["code"] != "image_layout" {
		t.Fatalf("write view: %v", w)
	}
	// After a final report the state stays: the failed attempt is not ready later.
	if r, _ := do("stick.progress", map[string]any{"stick_id": stickIDForTest, "write_id": wid, "state": "ready", "percent": 100}); r["ignored"] != "stale" {
		t.Fatalf("report after final taken: %v", r)
	}
	// A new attempt; reports overtake each other (23.12.2026 12:00:43).
	res, err = do("stick.media", map[string]any{"stick_id": stickIDForTest})
	if err != nil {
		t.Fatal(err)
	}
	wid2, _ := res["write_id"].(string)
	t0 := time.Now().UTC()
	at := func(s int) string { return t0.Add(time.Duration(s) * time.Second).Format(time.RFC3339Nano) }
	for _, m := range []map[string]any{
		{"seq": 1, "state": "writing", "percent": 50, "events": []map[string]any{{"at": at(1), "source": "agent", "text": "eins"}}},
		{"seq": 3, "final": true, "state": "ready", "percent": 100, "usb_model": "SanDisk Ultra", "events": []map[string]any{{"at": at(3), "source": "agent", "text": "drei"}}},
		{"seq": 2, "state": "writing", "percent": 92, "events": []map[string]any{{"at": at(2), "source": "agent", "text": "zwei"}}},
		{"state": "writing", "percent": 93}, // agent without seq, after ready
	} {
		m["stick_id"], m["write_id"] = stickIDForTest, wid2
		if _, err := do("stick.progress", m); err != nil {
			t.Fatal(err)
		}
	}
	st1, _, _ := c.restoreStatus(ctx)
	if w := st1["sticks"].([]map[string]any)[0]["write"].(map[string]any); w["state"] != "ready" || w["percent"] != 100 {
		t.Fatalf("late report changed the state: %v", w)
	}
	lg2, _ := do("stick.log", map[string]any{"stick_id": stickIDForTest})
	var order []string
	for _, e := range lg2["events"].([]map[string]any) {
		if txt := e["text"].(string); txt == "eins" || txt == "zwei" || txt == "drei" {
			order = append(order, txt)
		}
	}
	if strings.Join(order, ",") != "eins,zwei,drei" {
		t.Fatalf("protocol not sorted by time: %v", order)
	}
	if _, err := do("stick.extend", map[string]any{"stick_id": stickIDForTest, "ttl_hours": 720}); err == nil {
		t.Error("extended beyond the code's expiry") // the code expires 2027-01-14
	}

	// The device started from the stick shows up; the stick is in use.
	st, active, err := c.restoreStatus(ctx)
	if err != nil || active {
		t.Fatalf("status: %v %v", err, active)
	}
	ras := st["restore_agents"].([]map[string]any)
	sticks := st["sticks"].([]map[string]any)
	if len(ras) != 1 || ras[0]["pairing_code"] != pairingCode(agentUUID) || ras[0]["model"] != "Lenovo ThinkPad T14" || ras[0]["stick_number"] != 1 ||
		len(sticks) != 1 || sticks[0]["state"] != "in_use" {
		t.Fatalf("restore state: %v / %v", ras, sticks)
	}
	disks := ras[0]["disks"].([]map[string]any)
	if disks[1]["removable"] != true {
		t.Errorf("stick disk not removable: %v", disks)
	}

	// Check the source, estimate, start with the second factor.
	res, err = do("restore.check_source", map[string]any{"agent_id": 812, "job_id": 14})
	if err != nil || res["state"] != "ok" {
		t.Fatalf("check_source: %v %v", res, err)
	}
	plan := fmt.Sprintf(`{"version":1,"kind":"device","source":{"device_id":%q,"job_id":14,"run_id":2201},`+
		`"target":{"agent_id":812,"pairing_code":%q},"mode":"whole","disks":[{"target_disk":0,"partitions":[`+
		`{"source":{"disk":0,"partition":1},"size":"same"},{"source":{"disk":0,"partition":2},"size":"same"},`+
		`{"source":{"disk":0,"partition":3},"size":"rest"},{"source":{"disk":0,"partition":4},"size":"same"}]}],"pairs":[],`+
		`"options":{"new_hardware":true,"auto_reboot":false,"block_original":false}}`, deviceID, pairingCode(agentUUID))
	res, err = do("restore.estimate", map[string]any{"plan": plan})
	if err != nil || res["seconds"].(int64) < 1800 || res["seconds"].(int64) > 2200 {
		t.Fatalf("estimate: %v %v", res, err)
	}
	wrong := strings.Replace(plan, pairingCode(agentUUID), "AAA-AAA", 1)
	if _, err := do("restore.estimate", map[string]any{"plan": wrong}); err == nil || !strings.Contains(err.Error(), "Kennwort") {
		t.Errorf("wrong pairing code: %v", err)
	}
	nonce := confirmNonce("backup.restore", customer, planHash(plan))
	if _, err := do("restore.start", map[string]any{"plan": plan, "confirm_token": ids.token(confirmNonce("backup.restore", customer, planHash(wrong)), nil)}); err != errConfirm {
		t.Errorf("token for another plan: %v", err)
	}
	if _, err := do("restore.start", map[string]any{"plan": plan, "confirm_token": ids.token(nonce, func(m map[string]any) {
		m["itdocs_workspace_role"] = "member"
	})}); err == nil || !strings.Contains(err.Error(), "Administratoren") {
		t.Errorf("member confirmed: %v", err)
	}
	// A technician (role in the token) of IT Docs, not in this customer's workspace. The
	// command comes from the Workspace app; without the role it is refused there too.
	ws := func(change func(m map[string]any)) (map[string]any, error) {
		b, _ := json.Marshal(map[string]any{"plan": plan, "confirm_token": ids.token(nonce, change)})
		res, err := c.run(context.WithValue(ctx, wsCtxKey{}, true), Command{ID: "w", CustomerID: customer, Action: "restore.start",
			Params: b, RequestedBy: "h.faiss@itdocs.de", fromWorkspace: true})
		m, _ := res.(map[string]any)
		return m, err
	}
	stranger := func(m map[string]any) {
		delete(m, "itdocs_workspace_role")
		delete(m, "itdocs_org")
		m["email"] = "h.faiss@itdocs.de"
	}
	if _, err := ws(stranger); err == nil || !strings.Contains(err.Error(), "Administratoren") {
		t.Errorf("no technician role confirmed: %v", err)
	}
	if !workspaceActions["restore.start"] {
		t.Error("restore.start must be open to the Workspace app")
	}
	res, err = ws(func(m map[string]any) { stranger(m); m["itdocs_roles"] = []any{"itdocs-staff"} })
	if err != nil || res["restore_id"] == "" || len(con.restores) != 1 {
		t.Fatalf("restore.start: %v %v", res, err)
	}
	b := con.restores[0]
	layout := b["layout"].(map[string]any)["partitions"].([]any)
	if b["agent_id"] != float64(812) || b["target_disk"] != float64(0) || b["disk"] != float64(0) || b["new_hardware"] != true || len(layout) != 4 ||
		layout[2].(map[string]any)["grow"] != true {
		t.Fatalf("restore-disk body: %v", b)
	}
	if _, err := do("restore.start", map[string]any{"plan": plan, "confirm_token": ids.token(nonce, nil)}); err == nil {
		t.Error("second restore on the same device")
	}

	// It runs, then finishes.
	st, active, _ = c.restoreStatus(ctx)
	r := st["restores"].([]map[string]any)[0]
	if !active || r["state"] != "running" || r["confirmed_by"] != "h.faiss@itdocs.de" || r["progress"].(map[string]any)["bytes_done"] != uint64(40*gb) {
		t.Fatalf("running: %v", r)
	}
	con.runStatus = "success"
	st, active, _ = c.restoreStatus(ctx)
	if r := st["restores"].([]map[string]any)[0]; active || r["state"] != "done" {
		t.Fatalf("done: %v", r)
	}

	// The catalog lists the backup with its disks.
	cat, err := c.catalog(ctx)
	devs := cat["devices"].([]map[string]any)
	if err != nil || len(devs) != 1 || devs[0]["device_id"] != deviceID || devs[0]["online"] != true || devs[0]["ip"] != "192.168.55.169" {
		t.Fatalf("catalog: %v %v", cat, err)
	}
	job := devs[0]["jobs"].([]map[string]any)[0]
	run := job["runs"].([]map[string]any)[0]
	if job["type"] != "cloud" || job["source_kind"] != "machine" || run["used_bytes"] != uint64(94*gb+(546<<20)) {
		t.Fatalf("catalog job: %v", job)
	}

	// Revoke; state survives a restart.
	if _, err := do("stick.revoke", map[string]any{"stick_id": stickIDForTest}); err != nil || len(con.revokes) != 1 {
		t.Fatal(err)
	}
	c2 := newConnector(cfg, c.log)
	if len(c2.rs.st.Sticks) != 1 || !c2.rs.st.Sticks[0].Revoked || len(c2.rs.st.Restores) != 1 {
		t.Fatalf("after restart: %+v", c2.rs.st)
	}
	if _, err := do("vm.delete", map[string]any{}); err != errNoVirtualization {
		t.Errorf("vm.delete: %v", err)
	}
}
