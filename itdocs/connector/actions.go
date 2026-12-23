package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// userError is a failure whose text is meant for the technician in the
// platform (German, like the platform's interface).
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

// retryDelay is the pause between connection tests of a new target.
var retryDelay = 5 * time.Second

func fail(format string, a ...any) error { return &userError{fmt.Sprintf(format, a...)} }

// friendly turns errors of the console into texts for the platform.
func friendly(err error) error {
	var ue *userError
	if err == nil || errors.As(err, &ue) {
		return err
	}
	var he *httpError
	if errors.As(err, &he) {
		switch he.Status {
		case http.StatusBadRequest:
			return fail("BackupZit hat den Auftrag abgelehnt: %s", he.Msg)
		case http.StatusNotFound:
			return fail("Nicht gefunden: %s", he.Msg)
		case http.StatusConflict:
			return fail("Nicht möglich: %s", he.Msg)
		case http.StatusUnauthorized, http.StatusForbidden:
			return fail("Der Connector darf das in BackupZit nicht (%s) – API-Token und Rolle von svc-connector prüfen", he.Msg)
		}
	}
	return fmt.Errorf("interner Fehler: %w", err)
}

type handler func(ctx context.Context, c *connector, cmd Command) (any, error)

var actions = map[string]handler{
	"target.provision":  actTargetProvision,
	"target.create":     actTargetCreate,
	"target.test":       actTargetTest,
	"agent.enroll_code": actEnrollCode,
	"agent.log":         actAgentLog,
	"agent.installer":   actAgentInstaller,
	"job.create":        actJobCreate,
	"job.update":        actJobUpdate,
	"job.delete":        actJobDelete,
	"job.run":           actJobPost("run"),
	"job.restore_test":  actJobPost("test"),
	"job.enable":        actJobPost("enable"),
	"job.disable":       actJobPost("disable"),
	"run.cancel":        actRunCancel,
	"files.list":        actFilesList,
	"files.download":    actFilesDownload,
	"restore.to_folder": actRestoreFolder,
	// actions_more.go
	"target.update":          actTargetUpdate,
	"agent.browse":           actAgentBrowse,
	"restore.files_original": actRestoreOriginal,
	"restore.machine":        actRestoreDisks(false),
	"restore.volumes":        actRestoreDisks(true),
	"recovery.code":          actRecoveryCode,
	"recovery.revoke":        actRecoveryRevoke,
	"key.show":               actKeyShow,

	// Restore from the apps (restore.go).
	"stick.create":         actStickCreate,
	"stick.revoke":         actStickRevoke,
	"stick.extend":         actStickExtend,
	"stick.media":          actStickMedia,
	"stick.progress":       actStickProgress,
	"stick.log":            actStickLog,
	"stick.assign":         actStickAssign,
	"mesh.settings":        actMeshSettings,
	"tool.inspect":         actToolInspect,
	"tool.check":           actToolCheck,
	"tool.run":             actToolRun,
	"tool.cancel":          actToolCancel,
	"tool.rescue_list":     actToolRescueList,
	"tool.accounts":        actToolAccounts,
	"restore.check_source": actRestoreCheckSource,
	"restore.estimate":     actRestoreEstimate,
	"restore.start":        actRestoreStart,
	"restore.cancel":       actRestoreCancel,
	"restore.power":        actRestorePower,
	"vm.network":           actNotYetVirtual,
	"vm.power":             actNotYetVirtual,
	"vm.delete":            actNotYetVirtual,
	"vm.rdp":               actNotYetVirtual,
	"tests.settings":       actNotYetVirtual,
	"tests.run_now":        actNotYetVirtual,
	"gateway.register":     actNotYetVirtual,
	"gateway.remove":       actNotYetVirtual,
}

// notYet are actions the platform already sends that need more work in
// BackupZit or the connector.
var notYet = map[string]string{}

func (c *connector) run(ctx context.Context, cmd Command) (any, error) {
	if h, ok := actions[cmd.Action]; ok {
		res, err := h(ctx, c, cmd)
		return res, friendly(err)
	}
	if what, ok := notYet[cmd.Action]; ok {
		return nil, fail("%s ist im Connector noch nicht umgesetzt", what)
	}
	return nil, fail("unbekannte Auftragsart %q", cmd.Action)
}

func params[T any](cmd Command) (T, error) {
	var p T
	if len(cmd.Params) == 0 {
		return p, nil
	}
	if err := json.Unmarshal(cmd.Params, &p); err != nil {
		return p, fail("ungültige Parameter: %v", err)
	}
	return p, nil
}

type idParams struct {
	TargetID int64 `json:"target_id"`
	AgentID  int64 `json:"agent_id"`
	JobID    int64 `json:"job_id"`
	RunID    int64 `json:"run_id"`
}

func need(name string, v int64) error {
	if v <= 0 {
		return fail("%s fehlt", name)
	}
	return nil
}

// ---- storage

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// customerPrefix is the customer's folder in the shared bucket: an id,
// never a name, so a leaked key or listing reveals no customer names.
func customerPrefix(customerID string) (string, error) {
	if !uuidRe.MatchString(customerID) {
		return "", fail("ungültige Kunden-ID %q", customerID)
	}
	return "c-" + strings.ToLower(customerID), nil
}

func actTargetProvision(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		Name string `json:"name"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	if !c.cfg.b2Ready() {
		return nil, fail("Der Backblaze-Zugang des Connectors ist nicht eingerichtet (b2.key_id, b2.app_key, b2.bucket)")
	}
	prefix, err := customerPrefix(cmd.CustomerID)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = prefix
	}
	// One storage target per customer: a second provision would leave two
	// targets with different recovery keys on the same folder.
	var targets []map[string]any
	if err := c.bz.call(ctx, http.MethodGet, "/targets", nil, &targets); err != nil {
		return nil, err
	}
	for _, t := range targets {
		if loc, _ := t["location"].(string); strings.Contains(loc, "/"+c.cfg.B2.Bucket+"/"+prefix) {
			return nil, fail("Für diesen Kunden gibt es bereits einen Backup-Speicher (BackupZit-Ziel %v, %q)", t["id"], t["name"])
		}
	}
	bucketID, err := c.b2.bucket(ctx, c.cfg.B2.Bucket)
	if err != nil {
		return nil, err
	}
	host, region := c.b2.s3Endpoint()
	if host == "" {
		return nil, fail("Backblaze hat keinen S3-Endpunkt gemeldet")
	}
	key, err := c.b2.createKey(ctx, keyName("bz-"+prefix), bucketID, prefix+"/")
	if err != nil {
		return nil, err
	}
	var res struct {
		Target map[string]any `json:"target"`
		Test   *struct {
			OK      bool   `json:"ok"`
			Message string `json:"message"`
		} `json:"test"`
	}
	err = c.bz.call(ctx, http.MethodPost, "/targets", map[string]any{
		"name": name, "kind": "s3", "s3_endpoint": host, "s3_region": region, "s3_bucket": c.cfg.B2.Bucket,
		"s3_prefix": prefix, "s3_access_key": key.ID, "s3_secret_key": key.Secret, "s3_lock_days": c.cfg.B2.LockDays,
	}, &res)
	if err != nil {
		// Leave no orphaned key behind.
		if derr := c.b2.deleteKey(context.WithoutCancel(ctx), key.ID); derr != nil {
			c.log.Error("could not delete the unused customer key", "key", key.ID, "err", derr)
		}
		return nil, err
	}
	id, _ := res.Target["id"].(float64)
	test := res.Test
	// A new Backblaze key can take a few seconds until S3 accepts it.
	for i := 0; i < 6 && test != nil && !test.OK && ctx.Err() == nil; i++ {
		select {
		case <-ctx.Done():
		case <-time.After(retryDelay):
			_ = c.bz.call(ctx, http.MethodPost, fmt.Sprintf("/targets/%d/test", int64(id)), nil, &test)
		}
	}
	c.log.Info("customer storage provisioned", "customer", cmd.CustomerID, "target", int64(id), "prefix", prefix)
	// The recovery key stays on the backup server; customer admins see it with key.show.
	out := map[string]any{"target": res.Target, "key_id": res.Target["key_id"], "bucket": c.cfg.B2.Bucket, "prefix": prefix}
	if test != nil {
		out["test"] = test
	}
	return out, nil
}

func actTargetCreate(ctx context.Context, c *connector, cmd Command) (any, error) {
	var p map[string]any
	if err := json.Unmarshal(cmd.Params, &p); err != nil {
		return nil, fail("ungültige Parameter: %v", err)
	}
	allowed := map[string]bool{"name": true, "s3_endpoint": true, "s3_region": true, "s3_bucket": true, "s3_prefix": true,
		"s3_access_key": true, "s3_secret_key": true, "s3_lock_days": true}
	body := map[string]any{"kind": "s3"}
	for k, v := range p {
		if allowed[k] {
			body[k] = v
		}
	}
	var res map[string]any
	if err := c.bz.call(ctx, http.MethodPost, "/targets", body, &res); err != nil {
		return nil, err
	}
	delete(res, "recovery_key") // stays on the backup server (key.show)
	if t, ok := res["target"].(map[string]any); ok {
		res["key_id"] = t["key_id"]
	}
	return res, nil
}

func actTargetTest(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[idParams](cmd)
	if err == nil {
		err = need("target_id", p.TargetID)
	}
	if err != nil {
		return nil, err
	}
	var res map[string]any
	err = c.bz.call(ctx, http.MethodPost, fmt.Sprintf("/targets/%d/test", p.TargetID), nil, &res)
	return res, err
}

// ---- agents

func actEnrollCode(ctx context.Context, c *connector, cmd Command) (any, error) {
	var res map[string]any
	err := c.bz.call(ctx, http.MethodPost, "/agents/enroll-code", nil, &res)
	return res, err
}

func actAgentLog(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[idParams](cmd)
	if err == nil {
		err = need("agent_id", p.AgentID)
	}
	if err != nil {
		return nil, err
	}
	var res map[string]any
	err = c.bz.call(ctx, http.MethodPost, fmt.Sprintf("/agents/%d/log", p.AgentID), nil, &res)
	return res, err
}

// ---- jobs

// jobExtras are the parts of a job command that need BackupZit to be
// asked first: the destination and a disk selection over several disks.
type jobExtras struct {
	Destination json.RawMessage
	ExtDisks    json.RawMessage
}

// jobBody turns the platform's job parameters into what BackupZit takes:
// known fields only; the ext wishes BackupZit can fulfil are translated,
// the others come back as warnings.
func jobBody(raw json.RawMessage, create bool) (map[string]any, []string, jobExtras, error) {
	var x jobExtras
	var p map[string]json.RawMessage
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, nil, x, fail("ungültige Parameter: %v", err)
	}
	var warn []string
	body := map[string]any{}
	keep := []string{"name", "paths", "excludes"}
	if create {
		keep = append(keep, "kind", "agent_id", "target_id", "source_job_id", "image_disk", "image_partitions", "enabled")
	}
	for _, k := range keep {
		if v, ok := p[k]; ok && string(v) != "null" {
			body[k] = v
		}
	}
	if d, ok := p["destination"]; ok && string(d) != "null" && string(d) != "{}" {
		var dst struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(d, &dst)
		switch {
		case dst.Type != "local" && dst.Type != "network":
			// The customer's cloud storage (target_id).
		case create:
			x.Destination = d
		default:
			warn = append(warn, "Das Speicherziel eines Jobs lässt sich nicht ändern; dafür den Job neu anlegen")
		}
	}
	if v, ok := p["encryption_password"]; ok && string(v) != "null" && string(v) != `""` {
		warn = append(warn, "Ein Kennwort pro Job gibt es in BackupZit nicht: verschlüsselt wird immer mit dem Wiederherstellungsschlüssel des Kunden")
	}
	if v, ok := p["ext_disks"]; ok && string(v) != "null" && string(v) != "[]" {
		if create {
			x.ExtDisks = v
		} else {
			warn = append(warn, "Die Datenträgerauswahl eines Jobs lässt sich nicht ändern; dafür den Job neu anlegen")
		}
	}
	var schedule map[string]any
	if s, ok := p["schedule"]; ok && string(s) != "null" {
		m, ext, err := splitExt(s)
		if err != nil {
			return nil, nil, x, err
		}
		warn = append(warn, mapScheduleExt(m, ext)...)
		body["schedule"], schedule = m, m
	}
	if r, ok := p["retention"]; ok && string(r) != "null" {
		m, ext, err := splitExt(r)
		if err != nil {
			return nil, nil, x, err
		}
		warn = append(warn, mapRetentionExt(m, ext, schedule)...)
		for k := range m {
			if k != "keep_last" && k != "keep_daily" && k != "keep_weekly" && k != "keep_monthly" {
				delete(m, k)
			}
		}
		body["retention"] = m
	}
	if o, ok := p["options"]; ok && string(o) != "null" {
		m, ext, err := splitExt(o)
		if err != nil {
			return nil, nil, x, err
		}
		known := map[string]bool{"compression": true, "rpo_hours": true, "max_hours": true, "limit_mbps": true, "limit_from": true,
			"limit_to": true, "window": true, "window_from": true, "window_to": true, "pre_command": true, "post_command": true, "command_minutes": true}
		for k := range m {
			if !known[k] {
				delete(m, k)
			}
		}
		warn = append(warn, mapOptionsExt(m, ext)...)
		body["options"] = m
	}
	return body, warn, x, nil
}

// splitExt decodes an object and takes its "ext" member out.
func splitExt(raw json.RawMessage) (map[string]any, map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil, fail("ungültige Parameter: %v", err)
	}
	ext, _ := m["ext"].(map[string]any)
	delete(m, "ext")
	if ext == nil {
		ext = map[string]any{}
	}
	return m, ext, nil
}

func withWarnings(res map[string]any, warn []string) map[string]any {
	if res == nil {
		res = map[string]any{}
	}
	if len(warn) > 0 {
		res["warnings"] = warn
	}
	return res
}

func actJobCreate(ctx context.Context, c *connector, cmd Command) (any, error) {
	body, warn, x, err := jobBody(cmd.Params, true)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if x.Destination != nil {
		target, created, w, err := c.destinationTarget(ctx, cmd.CustomerID, x.Destination)
		if err != nil {
			return nil, err
		}
		warn = append(warn, w...)
		body["target_id"] = target["id"]
		out["destination_target"] = target
		out["destination_created"] = created
	}
	if x.ExtDisks != nil {
		w, err := c.mapExtDisks(ctx, body, x.ExtDisks)
		if err != nil {
			return nil, err
		}
		warn = append(warn, w...)
	}
	if err := c.agentOfCustomer(ctx, toInt(body["agent_id"]), cmd.CustomerID); err != nil {
		return nil, err
	}
	var job map[string]any
	if err := c.bz.call(ctx, http.MethodPost, "/jobs", body, &job); err != nil {
		return nil, err
	}
	out["id"], out["job"] = job["id"], job
	return withWarnings(out, warn), nil
}

func actJobUpdate(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[idParams](cmd)
	if err == nil {
		err = need("job_id", p.JobID)
	}
	if err != nil {
		return nil, err
	}
	body, warn, _, err := jobBody(cmd.Params, false)
	if err != nil {
		return nil, err
	}
	var cur map[string]any
	if err := c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/jobs/%d", p.JobID), nil, &cur); err == nil {
		if err := c.agentOfCustomer(ctx, toInt(cur["agent_id"]), cmd.CustomerID); err != nil {
			return nil, err
		}
	}
	var job map[string]any
	if err := c.bz.call(ctx, http.MethodPatch, fmt.Sprintf("/jobs/%d", p.JobID), body, &job); err != nil {
		return nil, err
	}
	return withWarnings(map[string]any{"id": job["id"], "job": job}, warn), nil
}

func actJobDelete(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[idParams](cmd)
	if err == nil {
		err = need("job_id", p.JobID)
	}
	if err != nil {
		return nil, err
	}
	var res map[string]any
	err = c.bz.call(ctx, http.MethodDelete, fmt.Sprintf("/jobs/%d", p.JobID), nil, &res)
	return res, err
}

func actJobPost(op string) handler {
	return func(ctx context.Context, c *connector, cmd Command) (any, error) {
		p, err := params[idParams](cmd)
		if err == nil {
			err = need("job_id", p.JobID)
		}
		if err != nil {
			return nil, err
		}
		var res map[string]any
		err = c.bz.call(ctx, http.MethodPost, fmt.Sprintf("/jobs/%d/%s", p.JobID, op), nil, &res)
		return res, err
	}
}

func actRunCancel(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[idParams](cmd)
	if err == nil {
		err = need("run_id", p.RunID)
	}
	if err != nil {
		return nil, err
	}
	var res map[string]any
	err = c.bz.call(ctx, http.MethodPost, fmt.Sprintf("/runs/%d/cancel", p.RunID), nil, &res)
	return res, err
}

// ---- files and restore

func actFilesList(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		RunID int64  `json:"run_id"`
		Path  string `json:"path"`
	}](cmd)
	if err == nil {
		err = need("run_id", p.RunID)
	}
	if err != nil {
		return nil, err
	}
	var res map[string]any
	err = c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/runs/%d/files?path=%s", p.RunID, url.QueryEscape(p.Path)), nil, &res)
	return res, err
}

func actFilesDownload(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		RunID int64    `json:"run_id"`
		Paths []string `json:"paths"`
	}](cmd)
	if err == nil {
		err = need("run_id", p.RunID)
	}
	if err != nil {
		return nil, err
	}
	if len(p.Paths) == 0 {
		return nil, fail("keine Dateien ausgewählt")
	}
	file, name, size, err := c.bz.download(ctx, p.RunID, p.Paths, c.cfg.TempDir)
	if err != nil {
		return nil, err
	}
	defer os.Remove(file)
	path, err := c.pf.upload(ctx, cmd.ID, name, file)
	if err != nil {
		return nil, fmt.Errorf("Hochladen zur Plattform: %w", err)
	}
	return map[string]any{"storage_path": path, "filename": name, "size": size,
		"expires": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)}, nil
}

func actRestoreFolder(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		RunID   int64    `json:"run_id"`
		AgentID int64    `json:"agent_id"`
		Target  string   `json:"target"`
		Paths   []string `json:"paths"`
	}](cmd)
	if err == nil {
		err = need("run_id", p.RunID)
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.Target) == "" {
		return nil, fail("Zielordner fehlt (Wiederherstellung an den Originalort ist nicht Teil dieses Auftrags)")
	}
	body := map[string]any{"target": p.Target, "paths": p.Paths}
	if p.AgentID > 0 {
		body["agent_id"] = p.AgentID
	}
	var res map[string]any
	err = c.bz.call(ctx, http.MethodPost, fmt.Sprintf("/runs/%d/restore", p.RunID), body, &res)
	return res, err
}

// agentOfCustomer: a backup job only for an agent of the same customer. The
// customer of an agent is in its enrollment label (itdocs:<customer>:...);
// restores, file browsing and the status go by it. A mismatch means the
// agent was installed with another customer's package (23.12.2026: agents
// 16-21) and must be corrected on the backup server first.
func (c *connector) agentOfCustomer(ctx context.Context, agentID int64, customer string) error {
	if agentID <= 0 || customer == "" {
		return nil
	}
	var a map[string]any
	if err := c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/agents/%d", agentID), nil, &a); err != nil {
		return nil // the backup server answers for unknown agents itself
	}
	cust, _, ok := parseLabel(str(a["enroll_label"]))
	if ok && cust != techScope && cust != customer {
		c.log.Warn("backup job refused: agent of another customer", "agent", agentID, "customer", customer, "agent_customer", cust)
		return fail("Der Backup-Agent %d ist am Backup-Server einem anderen Kunden zugeordnet. Bitte IT DOCS informieren: die Zuordnung muss erst am Backup-Server korrigiert werden", agentID)
	}
	return nil
}
