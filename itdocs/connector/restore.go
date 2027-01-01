package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Restore from the apps (restore-00-schnittstelle.md): restore sticks, the
// devices started from them (restore agents), restores with a plan, and the
// state both apps show. Virtual machines, restore tests and emergency
// gateways come with the emergency host (step 2); until then their actions
// answer that it is not connected.

var errNoVirtualization = &userError{"Notfall-Host noch nicht verbunden"}

// ---- state kept across restarts

type stickWrite struct {
	DeviceID   string `json:"device_id"`
	USBModel   string `json:"usb_model"`
	Percent    int    `json:"percent"`
	ETASeconds int    `json:"eta_seconds"`
	Error      string `json:"error,omitempty"`
	State      string `json:"state"` // writing | ready | failed
	// Where it stands or stopped (sticklog.go): step id, error code and the
	// technical detail for IT DOCS.
	Step   string `json:"step,omitempty"`
	Code   string `json:"code,omitempty"`
	Detail string `json:"detail,omitempty"`
}

type stickRec struct {
	ID          string      `json:"stick_id"`
	CustomerID  string      `json:"customer_id"`
	Number      int         `json:"number"`
	CreatedAt   time.Time   `json:"created_at"`
	CreatedBy   string      `json:"created_by"`
	ExpiresAt   time.Time   `json:"expires_at"`
	Revoked     bool        `json:"revoked,omitempty"`
	Write       *stickWrite `json:"write,omitempty"`
	WriteAt     time.Time   `json:"write_at,omitempty"`
	CodeExpires time.Time   `json:"code_expires,omitempty"` // of the newest enrollment code on a stick
	// Technician sticks (technician.go): CustomerID is techScope.
	Kind           string `json:"kind,omitempty"`
	TechnicianID   string `json:"technician_id,omitempty"`
	TechnicianName string `json:"technician_name,omitempty"`
	Name           string `json:"name,omitempty"`
	// Write protocol (sticklog.go); WriteID marks one attempt.
	WriteID string       `json:"write_id,omitempty"`
	Events  []stickEvent `json:"events,omitempty"`
	// WriteSeq: highest result.seq taken over for WriteID; WriteFinal: a
	// final report (ready/failed) came, the state does not change any more.
	WriteSeq   int  `json:"write_seq,omitempty"`
	WriteFinal bool `json:"write_final,omitempty"`
}

type logEntry struct {
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

type restoreRec struct {
	ID          string   `json:"restore_id"`
	CustomerID  string   `json:"customer_id"`
	DeviceID    string   `json:"device_id"`
	DeviceName  string   `json:"device_name"`
	JobID       int64    `json:"job_id"`
	RunID       int64    `json:"run_id"`
	RunAt       string   `json:"run_at"`
	AgentID     int64    `json:"agent_id"`
	TargetName  string   `json:"target_name"`
	Runs        []int64  `json:"runs"` // BackupZit restore runs, one per target disk
	Steps       []string `json:"steps"`
	Bytes       uint64   `json:"bytes"`
	StartedAt   time.Time
	StartedBy   string     `json:"started_by"`
	ConfirmedBy string     `json:"confirmed_by"`
	State       string     `json:"state"`
	Error       string     `json:"error,omitempty"`
	Log         []logEntry `json:"log"`
	Rates       []float64  `json:"rates,omitempty"` // one per minute
	RateAt      time.Time  `json:"rate_at,omitempty"`
	Done        uint64     `json:"done,omitempty"`
	FinishedAt  time.Time  `json:"finished_at,omitempty"`
}

type restoreState struct {
	Sticks    []*stickRec    `json:"sticks"`
	Restores  []*restoreRec  `json:"restores"`
	NextStick map[string]int `json:"next_stick"` // per customer
	ToolJobs  []*toolJobRec  `json:"tool_jobs"`
}

type restoreStore struct {
	mu   sync.Mutex
	file string
	st   restoreState
}

func newRestoreStore(dir string) *restoreStore {
	s := &restoreStore{st: restoreState{NextStick: map[string]int{}}}
	if dir == "" {
		return s
	}
	s.file = filepath.Join(dir, "restore-state.json")
	if b, err := os.ReadFile(s.file); err == nil {
		_ = json.Unmarshal(b, &s.st)
	}
	if s.st.NextStick == nil {
		s.st.NextStick = map[string]int{}
	}
	return s
}

// save writes the state; the caller holds mu.
func (s *restoreStore) save() error {
	if s.file == "" {
		return nil
	}
	b, err := json.Marshal(&s.st)
	if err != nil {
		return err
	}
	tmp := s.file + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.file)
}

func (s *restoreStore) stick(customer, id string) (*stickRec, error) {
	for _, k := range s.st.Sticks {
		if k.ID == id && k.CustomerID == customer {
			return k, nil
		}
	}
	return nil, fail("Diesen Restore-Stick gibt es nicht")
}

// stickFor finds a stick of the command's customer, or a technician stick
// (technicianAllowed); the caller holds rs.mu.
func (c *connector) stickFor(cmd Command, id string) (*stickRec, error) {
	for _, k := range c.rs.st.Sticks {
		if k.ID == id && (k.CustomerID == cmd.CustomerID || (k.Kind == "technician" && c.technicianAllowed(cmd))) {
			return k, nil
		}
	}
	return nil, fail("Diesen Restore-Stick gibt es nicht")
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func stickEnrollLabel(customer, stickID string) string {
	return "itdocs:" + customer + ":stick:" + stickID
}

func stickLabel(n int) string { return fmt.Sprintf("RESTORE-%d", n) }

// ---- sticks

func validTTL(h int) bool { return h == 24 || h == 168 || h == 720 }

func actStickCreate(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		TTLHours int    `json:"ttl_hours"`
		Kind     string `json:"kind"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	switch p.Kind {
	case "technician":
		// Written right away by the management agent: the medium comes with
		// the answer, under the same confirmation.
		res, err := actTechStickCreate(ctx, c, cmd)
		if err != nil {
			return nil, err
		}
		m := res.(map[string]any)
		// The stick exists even if its medium cannot be made now; it can be
		// written later with stick.media.
		if media, err := c.stickMedia(ctx, cmd, m["stick_id"].(string)); err == nil {
			m["media"] = media
		} else {
			m["media"], m["media_error"] = nil, err.Error()
		}
		return m, nil
	case "", "customer":
	default:
		return nil, fail("kind: customer oder technician")
	}
	if _, err := customerPrefix(cmd.CustomerID); err != nil {
		return nil, err
	}
	if p.TTLHours == 0 {
		p.TTLHours = 168
	}
	if !validTTL(p.TTLHours) {
		return nil, fail("Gültigkeit 24, 168 oder 720 Stunden")
	}
	s := c.rs
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.NextStick[cmd.CustomerID]++
	n := s.st.NextStick[cmd.CustomerID]
	k := &stickRec{ID: newUUID(), CustomerID: cmd.CustomerID, Number: n, CreatedAt: time.Now().UTC(), CreatedBy: cmd.RequestedBy,
		ExpiresAt: time.Now().UTC().Add(time.Duration(p.TTLHours) * time.Hour)}
	s.st.Sticks = append(s.st.Sticks, k)
	if err := s.save(); err != nil {
		return nil, err
	}
	c.log.Info("restore stick created", "customer", cmd.CustomerID, "stick", k.ID, "number", n, "by", cmd.RequestedBy)
	return map[string]any{"stick_id": k.ID, "number": n, "label": stickLabel(n), "expires_at": k.ExpiresAt.Format(time.RFC3339)}, nil
}

func actStickRevoke(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		StickID string `json:"stick_id"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	c.rs.mu.Lock()
	k, err := c.stickFor(cmd, p.StickID)
	c.rs.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := c.revokeStickCodes(ctx, k); err != nil {
		return nil, err
	}
	c.rs.mu.Lock()
	defer c.rs.mu.Unlock()
	k.Revoked = true
	c.log.Info("restore stick revoked", "customer", cmd.CustomerID, "stick", k.ID, "by", cmd.RequestedBy)
	return map[string]any{}, c.rs.save()
}

// revokeStickCodes revokes the stick's enrollment codes, so no further
// device can start from it. Devices already started stay connected until
// they are switched off.
func (c *connector) revokeStickCodes(ctx context.Context, k *stickRec) error {
	return c.bz.call(ctx, http.MethodPost, "/agents/enroll-codes/revoke",
		map[string]any{"label_prefix": stickEnrollLabel(k.CustomerID, k.ID)}, nil)
}

func actStickExtend(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		StickID      string `json:"stick_id"`
		TTLHours     int    `json:"ttl_hours"`
		ConfirmToken string `json:"confirm_token"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	c.rs.mu.Lock()
	tk, _ := c.stickFor(cmd, p.StickID)
	c.rs.mu.Unlock()
	if tk != nil && tk.Kind == "technician" {
		return actTechStickExtend(ctx, c, cmd, tk, p.ConfirmToken)
	}
	if !validTTL(p.TTLHours) {
		return nil, fail("Gültigkeit 24, 168 oder 720 Stunden")
	}
	s := c.rs
	s.mu.Lock()
	defer s.mu.Unlock()
	k, err := s.stick(cmd.CustomerID, p.StickID)
	if err != nil {
		return nil, err
	}
	if k.Revoked {
		return nil, fail("Der Stick ist gesperrt. Bitte einen neuen Stick erstellen")
	}
	until := time.Now().UTC().Add(time.Duration(p.TTLHours) * time.Hour)
	if !k.CodeExpires.IsZero() && until.After(k.CodeExpires) {
		return nil, fail("Länger als bis %s geht mit diesem Stick nicht. Bitte den Stick neu schreiben", k.CodeExpires.Local().Format("02.01.2006"))
	}
	k.ExpiresAt = until
	return map[string]any{"expires_at": until.Format(time.RFC3339)}, s.save()
}

// actStickMedia gives the app what its agent writes to the stick: the image
// and restore.json with a fresh enrollment code. The Workspace app may ask
// only with workspace.technician_actions.
func actStickMedia(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		StickID      string `json:"stick_id"`
		ConfirmToken string `json:"confirm_token"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	c.rs.mu.Lock()
	k, err := c.stickFor(cmd, p.StickID)
	tech := k != nil && k.Kind == "technician"
	c.rs.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if tech || cmd.fromWorkspace {
		// A technician stick unlocks all tools: writing it again needs the
		// second factor of a technician, like creating it. From the Workspace
		// app also for customer sticks: the answer holds an enrollment code.
		if _, err := c.confirmStaff(ctx, cmd, p.ConfirmToken, "backup.stick.media", p.StickID); err != nil {
			return nil, err
		}
	}
	return c.stickMedia(ctx, cmd, p.StickID)
}

func (c *connector) stickMedia(ctx context.Context, cmd Command, stickID string) (map[string]any, error) {
	p := struct{ StickID string }{stickID}
	img := c.cfg.RestoreStick
	if img.ImageURL == "" || len(img.SHA256) != 64 || img.SizeBytes <= 0 {
		c.mediaFailed(cmd, stickID, "no_image", "Das Abbild für Restore-Sticks ist am Backup-Server nicht eingerichtet (restore_stick fehlt)")
		return nil, fail("Das Abbild für Restore-Sticks ist am Backup-Server noch nicht eingerichtet")
	}
	c.rs.mu.Lock()
	k, err := c.stickFor(cmd, p.StickID)
	var number int
	var expires time.Time
	if k != nil {
		number, expires = k.Number, k.ExpiresAt
	}
	c.rs.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if k.Revoked || time.Now().After(expires) {
		c.mediaFailed(cmd, stickID, "stick_expired", "Stick ist abgelaufen oder gesperrt, keine Daten ausgegeben")
		return nil, fail("Der Stick ist abgelaufen oder gesperrt. Bitte einen neuen Stick erstellen")
	}
	// Customer sticks: the code is valid for 30 days, so the stick can be
	// extended; the connector revokes it when the stick expires. Technician
	// sticks: until the stick expires (90 days).
	ttl := 720 * 60
	if k.Kind == "technician" {
		ttl = min(int(time.Until(expires).Minutes())+24*60, 92*24*60)
	}
	var code struct {
		Code    string `json:"code"`
		Expires string `json:"expires"`
	}
	if err := c.bz.call(ctx, http.MethodPost, "/agents/enroll-code", map[string]any{
		"ttl_minutes": ttl, "single_use": false, "label": stickEnrollLabel(k.CustomerID, k.ID),
	}, &code); err != nil {
		c.mediaFailed(cmd, stickID, "enroll_code", "Anmeldecode am Backup-Server nicht erzeugt: "+err.Error())
		return nil, err
	}
	rec, err := recoveryJSON(code.Code)
	if err != nil {
		c.mediaFailed(cmd, stickID, "config", "restore.json nicht erzeugt: "+err.Error())
		return nil, err
	}
	var conf map[string]any
	_ = json.Unmarshal(rec, &conf)
	conf["kind"] = "itdocs-restore-stick"
	conf["stick_id"], conf["customer_id"], conf["number"], conf["label"] = k.ID, k.CustomerID, number, stickLabel(number)
	conf["stick_kind"] = "customer"
	if k.Kind == "technician" {
		if err := c.techStickConfig(conf, k); err != nil {
			c.mediaFailed(cmd, stickID, "config", "Techniker-Daten nicht erzeugt: "+err.Error())
			return nil, err
		}
	}
	// Remote support: the MeshCentral agent of the customer's (or the
	// technicians') device group, if the management platform sent it.
	if m := c.meshAgentB64(k.CustomerID); m != "" {
		conf["mesh_agent_b64"] = m
	}
	b, _ := json.Marshal(conf)
	ce, _ := time.Parse(time.RFC3339, code.Expires)
	_, hasMesh := conf["mesh_agent_b64"]
	c.rs.mu.Lock()
	k.CodeExpires = ce
	// Every hand-out is a new attempt with its own id; the protocol keeps
	// the earlier attempts until it is full.
	k.WriteID, k.WriteSeq, k.WriteFinal = newWriteID(), 0, false
	k.Write, k.WriteAt = &stickWrite{State: "writing", Step: "media"}, time.Now()
	c.addEvent(k, stickEvent{Source: "backup_server", Step: "media", Level: "info",
		Text: fmt.Sprintf("Daten ausgegeben: Abbild %s (%d Bytes, SHA-256 %s…), restore.json %d Bytes, Fernwartung %s, Windows-Setups %s, Stick-Art %s",
			imageVersion(img.ImageURL), img.SizeBytes, strings.ToLower(img.SHA256)[:12], len(b), yesNo(hasMesh),
			yesNo(k.Kind == "technician"), conf["stick_kind"])}, true)
	writeID := k.WriteID
	_ = c.rs.save()
	c.rs.mu.Unlock()
	return map[string]any{"image_url": img.ImageURL, "sha256": strings.ToLower(img.SHA256), "size_bytes": img.SizeBytes,
		"url_expires_at": nil, "label": stickLabel(number), "config_file": "restore.json",
		"config_b64": base64.StdEncoding.EncodeToString(b), "config_size_bytes": len(b), "stick_kind": conf["stick_kind"],
		// technician sticks get the Windows setups of the writing PC (partition WINSETUP)
		"winsetup": k.Kind == "technician",
		// write_id goes back with every stick.progress of this attempt
		"write_id": writeID, "image_version": imageVersion(img.ImageURL), "layout": stickLayout}, nil
}

func actStickProgress(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		StickID string       `json:"stick_id"`
		WriteID string       `json:"write_id"`
		Phase   string       `json:"phase"` // older agents: their name for the step
		Source  string       `json:"source"`
		Events  []stickEvent `json:"events"`
		// From the agent (result.seq, result.final): running number per
		// attempt and "this is the last report".
		Seq   int  `json:"seq"`
		Final bool `json:"final"`
		stickWrite
	}](cmd)
	if err != nil {
		return nil, err
	}
	switch p.State {
	case "writing", "ready", "failed":
	default:
		return nil, fail("Unbekannter Zustand %q", p.State)
	}
	s := c.rs
	s.mu.Lock()
	defer s.mu.Unlock()
	k, err := c.stickFor(cmd, p.StickID)
	if err != nil {
		return nil, err
	}
	if p.WriteID != "" && k.WriteID != "" && p.WriteID != k.WriteID {
		// An older attempt reports late: keep it in the protocol, not as state.
		for _, e := range limitEvents(p.Events) {
			e.WriteID = p.WriteID
			c.addEvent(k, e, false)
		}
		c.addEvent(k, stickEvent{Source: "backup_server", Level: "warning", Code: "old_attempt", WriteID: p.WriteID,
			Text: "Meldung zu einem früheren Schreibversuch, Zustand nicht übernommen: " + p.State}, false)
		return map[string]any{"ignored": "old_attempt"}, s.save()
	}
	// Reports can overtake each other on the way: take only newer ones, and
	// nothing after the final one (its lines still go into the protocol).
	stale := ""
	switch {
	case k.WriteFinal:
		stale = "nach dem Abschluss"
	case p.Seq > 0 && p.Seq <= k.WriteSeq:
		stale = fmt.Sprintf("veraltet (Nr. %d, übernommen bis Nr. %d)", p.Seq, k.WriteSeq)
	case p.Seq == 0 && k.Write != nil && (k.Write.State == "ready" || k.Write.State == "failed") && p.State == "writing":
		stale = "nach dem Abschluss" // agents without seq
	}
	if stale != "" {
		for _, e := range limitEvents(p.Events) {
			c.addEvent(k, e, false)
		}
		c.addEvent(k, stickEvent{Source: "backup_server", Level: "info", Code: "stale_report", Step: cleanID(orStr(p.Step, p.Phase)),
			Text: fmt.Sprintf("Meldung %s, Zustand nicht übernommen: %s, %d %%", stale, p.State, p.Percent)}, false)
		return map[string]any{"write_id": k.WriteID, "ignored": "stale"}, s.save()
	}
	if p.Seq > 0 {
		k.WriteSeq = p.Seq
	}
	if p.Final || p.State == "ready" || p.State == "failed" {
		k.WriteFinal = true
	}
	w := p.stickWrite
	w.Percent = min(max(w.Percent, 0), 100)
	w.Error = cleanText(w.Error, 500)
	w.Detail = cleanText(w.Detail, stickTextMax)
	if w.Step == "" {
		w.Step = p.Phase
	}
	w.Step, w.Code = cleanID(w.Step), cleanID(w.Code)
	for _, e := range limitEvents(p.Events) {
		c.addEvent(k, e, false)
	}
	prev := k.Write
	changed := prev == nil || prev.State != w.State || prev.Step != w.Step || prev.Code != w.Code
	if changed {
		src := p.Source
		if src == "" {
			src = "agent"
		}
		e := stickEvent{Source: src, Step: w.Step, Level: "info", Code: w.Code,
			Text: fmt.Sprintf("Zustand %s, Schritt %s, %d %%", w.State, orDash(w.Step), w.Percent)}
		if w.State == "failed" {
			e.Level, e.Text = "error", fmt.Sprintf("Fehlgeschlagen im Schritt %s: %s", orDash(w.Step), orDash(w.Error))
			if w.Detail != "" {
				e.Text += " | Detail: " + w.Detail
			}
		}
		c.addEvent(k, e, true)
	}
	k.Write, k.WriteAt = &w, time.Now()
	return map[string]any{"write_id": k.WriteID}, s.save()
}

func limitEvents(ev []stickEvent) []stickEvent {
	if len(ev) > stickEventsPerCall {
		ev = ev[len(ev)-stickEventsPerCall:]
	}
	return ev
}

// mediaFailed notes in the protocol why no media was handed out.
func (c *connector) mediaFailed(cmd Command, stickID, code, text string) {
	c.rs.mu.Lock()
	defer c.rs.mu.Unlock()
	k, err := c.stickFor(cmd, stickID)
	if err != nil {
		return
	}
	c.addEvent(k, stickEvent{Source: "backup_server", Step: "media", Level: "error", Code: code, Text: text}, true)
	k.Write, k.WriteAt = &stickWrite{State: "failed", Step: "media", Code: code, Error: "Der Backup-Server konnte die Daten für den Stick nicht bereitstellen."}, time.Now()
	_ = c.rs.save()
}

func imageVersion(url string) string {
	i := strings.LastIndex(url, "/")
	n := strings.TrimSuffix(url[i+1:], ".img")
	return strings.TrimPrefix(n, "itdocs-restore-stick-")
}

func yesNo(b bool) string {
	if b {
		return "ja"
	}
	return "nein"
}

func orDash(s string) string {
	if s == "" {
		return "–"
	}
	return s
}

// ---- restores

func actRestoreCheckSource(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		AgentID int64 `json:"agent_id"`
		JobID   int64 `json:"job_id"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	ag, err := c.restoreAgent(ctx, cmd.CustomerID, p.AgentID)
	if err != nil {
		return nil, err
	}
	job, typ, err := c.customerJob(ctx, cmd.CustomerID, p.JobID)
	if err != nil {
		return map[string]any{"reachable": false, "state": "not_found", "message": "Backup-Job nicht gefunden"}, nil
	}
	_ = job
	switch {
	case !truthy(ag["online"]):
		return map[string]any{"reachable": false, "state": "network", "message": "Zielgerät ist nicht verbunden"}, nil
	case typ == "cloud":
		return map[string]any{"reachable": true, "state": "ok", "message": "erreichbar"}, nil
	case typ == "nas":
		return map[string]any{"reachable": true, "state": "ok", "message": "erreichbar, sofern das NAS im Netz des Zielgeräts ist"}, nil
	case typ == "files":
		return map[string]any{"reachable": false, "state": "not_for_stick", "message": "Datei-Backups werden in der Dateiansicht wiederhergestellt"}, nil
	}
	return map[string]any{"reachable": false, "state": "not_for_stick", "message": "Vom Restore-Stick gehen Cloud- und NAS-Backups"}, nil
}

// planContext loads what a plan is checked against.
func (c *connector) planContext(ctx context.Context, customer string, p *restorePlan) (map[string]any, []imagePartition, []targetDisk, map[string]any, error) {
	ag, err := c.restoreAgent(ctx, customer, p.Target.AgentID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if code := pairingCode(fmt.Sprint(ag["uuid"])); code != "" && !strings.EqualFold(strings.TrimSpace(p.Target.PairingCode), code) {
		return nil, nil, nil, nil, fail("Das Kennwort passt nicht zum Gerät")
	}
	job, typ, err := c.customerJob(ctx, customer, p.Source.JobID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if typ != "cloud" && typ != "nas" {
		return nil, nil, nil, nil, fail("Vom Restore-Stick gehen Cloud- und NAS-Backups")
	}
	var run map[string]any
	if err := c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/runs/%d", p.Source.RunID), nil, &run); err != nil {
		return nil, nil, nil, nil, fail("Dieses Backup gibt es nicht mehr")
	}
	if toInt(run["job_id"]) != toInt(job["id"]) || run["kind"] != "image-backup" || truthy(run["expired"]) ||
		(run["status"] != "success" && run["status"] != "warning") {
		return nil, nil, nil, nil, fail("Dieses Backup lässt sich nicht als Ganzes zurückspielen")
	}
	return ag, imageParts(run), agentDisks(ag), run, nil
}

func actRestoreEstimate(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		Plan string `json:"plan"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	plan, err := parsePlan(p.Plan)
	if err != nil {
		return nil, err
	}
	ag, src, disks, _, err := c.planContext(ctx, cmd.CustomerID, plan)
	if err != nil {
		return nil, err
	}
	jobs, err := planJobs(plan, src, disks)
	if err != nil {
		return nil, err
	}
	var bytes uint64
	for _, j := range jobs {
		bytes += j.Bytes
	}
	return map[string]any{"seconds": estimateSeconds(bytes, ag), "bytes": bytes}, nil
}

// estimateSeconds: the slower of download and disk, 40 MB/s without
// measurements, plus preparing and finishing.
func estimateSeconds(bytes uint64, ag map[string]any) int64 {
	rate := 40e6
	if f, ok := ag["facts"].(map[string]any); ok {
		if m, ok := f["measured"].(map[string]any); ok {
			d, _ := num(m["download_bps"])
			w, _ := num(m["disk_write_bps"])
			if d > 0 {
				rate = d
				if w > 0 && w < d {
					rate = w
				}
			}
		}
	}
	return int64(float64(bytes)/rate) + 180
}

func actRestoreStart(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		Plan         string `json:"plan"`
		ConfirmToken string `json:"confirm_token"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	if _, err := customerPrefix(cmd.CustomerID); err != nil {
		return nil, err
	}
	plan, err := parsePlan(p.Plan)
	if err != nil {
		return nil, err
	}
	cl, err := c.confirmAdmin(ctx, cmd, p.ConfirmToken, "backup.restore", cmd.CustomerID, planHash(p.Plan))
	if err != nil {
		return nil, err
	}
	ag, src, disks, run, err := c.planContext(ctx, cmd.CustomerID, plan)
	if err != nil {
		return nil, err
	}
	if cust, _, _ := parseLabel(fmt.Sprint(ag["enroll_label"])); cust == techScope && cmd.fromWorkspace && !cl.isStaff() {
		return nil, fail("Auf einem Techniker-Stick können nur Techniker von IT DOCS bestätigen")
	}
	if toInt(ag["busy_restore"]) > 0 || c.agentBusy(plan.Target.AgentID) {
		return nil, fail("Auf diesem Gerät läuft schon eine Wiederherstellung")
	}
	jobs, err := planJobs(plan, src, disks)
	if err != nil {
		return nil, err
	}
	rec := &restoreRec{ID: newUUID(), CustomerID: cmd.CustomerID, DeviceID: plan.Source.DeviceID, JobID: plan.Source.JobID,
		RunID: plan.Source.RunID, RunAt: fmt.Sprint(run["finished_at"]), AgentID: plan.Target.AgentID, TargetName: agentModel(ag),
		StartedAt: time.Now().UTC(), StartedBy: cmd.RequestedBy, ConfirmedBy: cl.Email, State: "preparing"}
	if dev, err := c.deviceName(ctx, cmd.CustomerID, toInt(run["agent_id"])); err == nil {
		rec.DeviceName = dev
	}
	for i, j := range jobs {
		layout, _ := json.Marshal(struct {
			diskLayout
			Reboot bool `json:"reboot,omitempty"`
		}{j.Layout, plan.Options.AutoReboot && i == len(jobs)-1})
		var res struct {
			RunID int64 `json:"run_id"`
		}
		err := c.bz.call(ctx, http.MethodPost, fmt.Sprintf("/runs/%d/restore-disk", plan.Source.RunID), map[string]any{
			"agent_id": plan.Target.AgentID, "confirm_erase": true, "new_hardware": plan.Options.NewHardware,
			"disk": j.SourceDisk, "target_disk": j.TargetDisk, "layout": json.RawMessage(layout)}, &res)
		if err != nil {
			for _, id := range rec.Runs {
				_ = c.bz.call(context.WithoutCancel(ctx), http.MethodPost, fmt.Sprintf("/runs/%d/cancel", id), nil, nil)
			}
			return nil, err
		}
		rec.Runs = append(rec.Runs, res.RunID)
		rec.Steps = append(rec.Steps, fmt.Sprintf("Platte %d · %s", j.TargetDisk, humanGB(j.Bytes)))
		rec.Bytes += j.Bytes
	}
	rec.Log = []logEntry{{At: time.Now().UTC(), Text: "Wiederherstellung gestartet, bestätigt von " + cl.Email}}
	c.rs.mu.Lock()
	c.rs.st.Restores = append(c.rs.st.Restores, rec)
	err = c.rs.save()
	c.rs.mu.Unlock()
	c.log.Info("restore started", "customer", cmd.CustomerID, "restore", rec.ID, "agent", rec.AgentID, "runs", rec.Runs,
		"by", cmd.RequestedBy, "confirmed_by", cl.Email)
	c.kickRestoreStatus()
	return map[string]any{"restore_id": rec.ID}, err
}

func (c *connector) agentBusy(agentID int64) bool {
	c.rs.mu.Lock()
	defer c.rs.mu.Unlock()
	for _, r := range c.rs.st.Restores {
		if r.AgentID == agentID && !restoreFinished(r.State) {
			return true
		}
	}
	return false
}

func restoreFinished(state string) bool {
	return state == "done" || state == "failed" || state == "cancelled"
}

func actRestoreCancel(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		RestoreID string `json:"restore_id"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	c.rs.mu.Lock()
	var rec *restoreRec
	for _, r := range c.rs.st.Restores {
		if r.ID == p.RestoreID && r.CustomerID == cmd.CustomerID {
			rec = r
		}
	}
	var runs []int64
	if rec != nil {
		runs = append(runs, rec.Runs...)
	}
	c.rs.mu.Unlock()
	if rec == nil {
		return nil, fail("Diese Wiederherstellung gibt es nicht")
	}
	for _, id := range runs {
		if err := c.bz.call(ctx, http.MethodPost, fmt.Sprintf("/runs/%d/cancel", id), nil, nil); err != nil {
			var he *httpError
			if !errors.As(err, &he) || he.Status != http.StatusConflict { // 409: already finished
				return nil, err
			}
		}
	}
	c.log.Info("restore cancelled", "customer", cmd.CustomerID, "restore", rec.ID, "by", cmd.RequestedBy)
	c.kickRestoreStatus()
	return map[string]any{}, nil
}

func actRestorePower(ctx context.Context, c *connector, cmd Command) (any, error) {
	return nil, fail("Bitte das Gerät am Bildschirm neu starten oder ausschalten")
}

// confirmAdmin checks a second-factor confirmation of an admin of this customer.
func (c *connector) confirmAdmin(ctx context.Context, cmd Command, token, action string, parts ...string) (*confirmClaims, error) {
	if c.confirm == nil || c.confirm.client == "" {
		return nil, fail("Die Bestätigung über den ID-Server ist am Backup-Server nicht eingerichtet")
	}
	cl, err := c.confirm.check(ctx, strings.TrimSpace(token), confirmNonce(action, parts...))
	if err != nil {
		c.log.Warn("confirmation refused", "action", action, "customer", cmd.CustomerID, "reason", err.Error())
		if strings.HasPrefix(err.Error(), "keys of the ID server") {
			return nil, err
		}
		return nil, errConfirm
	}
	// Restores, VMs and tests: customer admins, and every IT Docs technician
	// (decision of IT Docs, 15.12.2026). The backup key stays with admins (key.show).
	if !cl.adminOf(cmd.CustomerID) && !cl.isStaff() {
		c.log.Warn("confirmation refused: not an admin of the customer", "action", action, "customer", cmd.CustomerID, "user", cl.Sub, "email", cl.Email)
		return nil, fail("Bestätigen können nur Administratoren dieses Kunden und Techniker von IT DOCS")
	}
	return cl, nil
}

// ---- VMs, tests, gateways (step 2)

func actNotYetVirtual(ctx context.Context, c *connector, cmd Command) (any, error) {
	return nil, errNoVirtualization
}

// ---- lookups

func parseLabel(label string) (customer, rest string, ok bool) {
	parts := strings.SplitN(label, ":", 3)
	if len(parts) != 3 || parts[0] != "itdocs" || !uuidRe.MatchString(parts[1]) {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// restoreAgent is an agent started from one of the customer's sticks.
func (c *connector) restoreAgent(ctx context.Context, customer string, id int64) (map[string]any, error) {
	var a map[string]any
	if id <= 0 || c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/agents/%d", id), nil, &a) != nil {
		return nil, fail("Das Zielgerät ist nicht mehr verbunden")
	}
	cust, rest, ok := parseLabel(fmt.Sprint(a["enroll_label"]))
	if !ok || !strings.HasPrefix(rest, "stick:") || !truthy(a["recovery"]) {
		return nil, fail("Das Zielgerät gehört nicht zu diesem Kunden")
	}
	if cust == techScope { // a technician stick works for the customer that uses it first
		// From the Workspace app only after a confirmed stick.assign, never by
		// first use: customers can send commands there, too.
		if fromWorkspace(ctx) && (!c.cfg.Workspace.TechnicianActions || c.techBinding(id) != customer) {
			return nil, fail("Das Zielgerät gehört nicht zu diesem Kunden")
		}
		if err := c.bindTech(id, customer); err != nil {
			return nil, err
		}
		return a, nil
	}
	if cust != customer {
		return nil, fail("Das Zielgerät gehört nicht zu diesem Kunden")
	}
	return a, nil
}

// customerJob finds a job of one of the customer's devices and its type.
func (c *connector) customerJob(ctx context.Context, customer string, id int64) (map[string]any, string, error) {
	var job map[string]any
	if err := c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/jobs/%d", id), nil, &job); err != nil {
		return nil, "", fail("Backup-Job nicht gefunden")
	}
	var ag map[string]any
	if err := c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/agents/%d", toInt(job["agent_id"])), nil, &ag); err != nil {
		return nil, "", fail("Backup-Job nicht gefunden")
	}
	if cust, _, ok := parseLabel(fmt.Sprint(ag["enroll_label"])); !ok || cust != customer {
		return nil, "", fail("Backup-Job nicht gefunden")
	}
	var t map[string]any
	_ = c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/targets/%d", toInt(job["target_id"])), nil, &t)
	return job, c.jobType(job, t), nil
}

// jobType: cloud | nas | usb | internal | files.
func (c *connector) jobType(job, target map[string]any) string {
	if job["kind"] != "image-backup" {
		return "files"
	}
	loc := strings.ToLower(fmt.Sprint(target["location"]))
	switch {
	case c.cfg.B2.Bucket != "" && strings.Contains(loc, "/"+strings.ToLower(c.cfg.B2.Bucket)+"/"),
		strings.HasPrefix(loc, "s3:"), strings.HasPrefix(loc, "b2:"):
		return "cloud"
	case strings.HasPrefix(loc, "smb:"), strings.HasPrefix(loc, `\\`), strings.HasPrefix(loc, "//"):
		return "nas"
	case strings.Contains(loc, "usb") || truthy(target["removable"]):
		return "usb"
	}
	return "internal"
}

func (c *connector) deviceName(ctx context.Context, customer string, agentID int64) (string, error) {
	var a map[string]any
	if err := c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/agents/%d", agentID), nil, &a); err != nil {
		return "", err
	}
	return fmt.Sprint(a["hostname"]), nil
}

func agentModel(a map[string]any) string {
	if f, ok := a["facts"].(map[string]any); ok {
		if m, _ := f["model"].(string); m != "" {
			return m
		}
	}
	return fmt.Sprint(a["hostname"])
}

// imageParts lists the partitions of an image backup run.
func imageParts(run map[string]any) []imagePartition {
	var out []imagePartition
	disks, _ := run["image_disks"].([]any)
	for _, d := range disks {
		dm, _ := d.(map[string]any)
		parts, _ := dm["partitions"].([]any)
		for _, p := range parts {
			pm, _ := p.(map[string]any)
			size, used := uint64(toInt(pm["size"])), uint64(toInt(pm["used"]))
			if used == 0 || used > size {
				used = size
			}
			out = append(out, imagePartition{Disk: int(toInt(dm["number"])), Number: int(toInt(pm["number"])), Size: size, Used: used,
				FS: strings.ToLower(fmt.Sprint(pm["file_system"])), Included: truthy(pm["included"]),
				Kind: partitionKind(str(pm["gpt_type"]), str(pm["file_system"]), str(pm["label"]), strs(pm["mount_points"]), size)})
		}
	}
	return out
}

// agentDisks lists the disks of a restore agent.
func agentDisks(a map[string]any) []targetDisk {
	var out []targetDisk
	disks, _ := a["disks"].([]any)
	for _, d := range disks {
		dm, _ := d.(map[string]any)
		td := targetDisk{Number: int(toInt(dm["number"])), Size: uint64(toInt(dm["size"])), Partitions: map[int]uint64{}}
		bus := str(dm["bus"])
		td.Removable = bus == "usb" || bus == "sd" || bus == "removable" || bus == "virtual-file"
		parts, _ := dm["partitions"].([]any)
		for _, p := range parts {
			pm, _ := p.(map[string]any)
			td.Partitions[int(toInt(pm["number"]))] = uint64(toInt(pm["length"]))
		}
		out = append(out, td)
	}
	return out
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func strs(v any) []string {
	l, _ := v.([]any)
	var out []string
	for _, x := range l {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// ---- state for the apps

// restoreStatus builds the "restore" state (3.1 to 3.7) and updates the
// restores from their BackupZit runs. active: something runs, report often.
func (c *connector) restoreStatus(ctx context.Context) (map[string]any, bool, error) {
	var agents []map[string]any
	if err := c.bz.call(ctx, http.MethodGet, "/agents", nil, &agents); err != nil {
		return nil, false, err
	}
	now := time.Now()
	online := map[string]int{} // stick id -> devices online
	onlineAgents := map[int64]bool{}
	ras := []map[string]any{}
	busy := map[int64]string{}
	c.rs.mu.Lock()
	for _, r := range c.rs.st.Restores {
		if !restoreFinished(r.State) {
			busy[r.AgentID] = r.ID
		}
	}
	c.rs.mu.Unlock()
	for _, a := range agents {
		cust, rest, ok := parseLabel(str(a["enroll_label"]))
		if !ok || !strings.HasPrefix(rest, "stick:") || !truthy(a["recovery"]) {
			continue
		}
		stickID := strings.TrimPrefix(rest, "stick:")
		if !truthy(a["online"]) {
			continue // switched off; only devices that are on are shown
		}
		online[stickID]++
		onlineAgents[toInt(a["id"])] = true
		var full map[string]any
		if err := c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/agents/%d", toInt(a["id"])), nil, &full); err != nil {
			full = a
		}
		ra := c.restoreAgentState(cust, stickID, full, busy[toInt(a["id"])])
		ras = append(ras, ra)
		if tools, ok := full["tools"].(map[string]any); ok {
			owner, _ := ra["customer_id"].(string)
			c.rs.mu.Lock()
			if c.mergeToolJobs(owner, toInt(a["id"]), tools) {
				_ = c.rs.save()
			}
			c.rs.mu.Unlock()
		}
	}
	c.forgetTechBindings(onlineAgents)
	active := false
	c.rs.mu.Lock()
	defer c.rs.mu.Unlock()
	changed := false
	sticks := []map[string]any{}
	for _, k := range c.rs.st.Sticks {
		state := "created"
		switch {
		case k.Revoked:
			state = "revoked"
		case now.After(k.ExpiresAt):
			state = "expired"
		case online[k.ID] > 0:
			state = "in_use"
		case k.Write != nil && k.Write.State == "writing" && now.Sub(k.WriteAt) > stickNoProgress:
			c.addEvent(k, stickEvent{Source: "backup_server", Step: k.Write.Step, Level: "error", Code: "no_progress",
				Text: fmt.Sprintf("Seit %d Minuten keine Meldung (letzter Schritt %s, %d %%). Plattform oder Management-Agent melden nicht weiter.",
					int(stickNoProgress.Minutes()), orDash(k.Write.Step), k.Write.Percent)}, true)
			k.Write.State, k.Write.Code, changed = "failed", "no_progress", true
			k.Write.Error = "Keine Rückmeldung vom Management-Agenten"
			state = "failed"
		case k.Write != nil:
			state = k.Write.State
		}
		if state == "writing" {
			active = true
		}
		if state == "expired" && k.CodeExpires.After(now) {
			// Revoke once the stick has expired; CodeExpires then marks it done.
			if c.revokeStickCodes(ctx, k) == nil {
				k.CodeExpires, changed = now, true
			}
		}
		if (state == "expired" || state == "revoked") && now.Sub(k.ExpiresAt) > 30*24*time.Hour {
			continue // forgotten after 30 days
		}
		m := map[string]any{"stick_id": k.ID, "customer_id": k.CustomerID, "number": k.Number, "label": stickLabel(k.Number),
			"created_at": k.CreatedAt.Format(time.RFC3339), "created_by": k.CreatedBy, "expires_at": k.ExpiresAt.Format(time.RFC3339),
			"state": state, "write": nil, "agents_online": online[k.ID], "kind": "customer"}
		if k.Kind == "technician" {
			m["kind"], m["customer_id"], m["name"] = "technician", nil, k.Name
			m["technician"] = map[string]any{"id": k.TechnicianID, "name": k.TechnicianName}
		}
		if k.Write != nil {
			w := map[string]any{"device_id": k.Write.DeviceID, "usb_model": k.Write.USBModel, "percent": k.Write.Percent,
				"eta_seconds": k.Write.ETASeconds, "error": nil, "state": k.Write.State, "step": k.Write.Step,
				"code": k.Write.Code, "detail": k.Write.Detail, "write_id": k.WriteID, "updated_at": k.WriteAt.UTC().Format(time.RFC3339)}
			if k.Write.Error != "" {
				w["error"] = k.Write.Error
			}
			m["write"] = w
		}
		if len(k.Events) > 0 {
			m["log"] = eventsView(k.Events, 30)
		}
		sticks = append(sticks, m)
	}
	restores := []map[string]any{}
	keep := c.rs.st.Restores[:0]
	for _, r := range c.rs.st.Restores {
		if !restoreFinished(r.State) {
			if c.updateRestore(ctx, r, agents) {
				changed = true
			}
			active = active || !restoreFinished(r.State)
		}
		if restoreFinished(r.State) && now.Sub(r.FinishedAt) > 7*24*time.Hour {
			changed = true
			continue // shown for a week after the end
		}
		keep = append(keep, r)
		restores = append(restores, restoreView(r))
	}
	c.rs.st.Restores = keep
	if changed {
		_ = c.rs.save()
	}
	toolJobs, toolsActive, toolsChanged := c.toolJobsView(onlineAgents)
	if toolsChanged {
		_ = c.rs.save()
	}
	active = active || toolsActive
	return map[string]any{"kind": "restore", "at": now.UTC().Format(time.RFC3339), "tool_jobs": toolJobs,
		"virtualization": map[string]any{"available": false, "reason": "not_configured"},
		"restore_agents": ras, "sticks": sticks, "restores": restores, "vms": []any{}, "gateways": []any{},
		"tests": map[string]any{"settings": []any{}, "results": []any{}}}, active, nil
}

func (c *connector) restoreAgentState(customer, stickID string, a map[string]any, busy string) map[string]any {
	c.rs.mu.Lock()
	number := 0
	for _, k := range c.rs.st.Sticks {
		if k.ID == stickID {
			number = k.Number
		}
	}
	c.rs.mu.Unlock()
	facts, _ := a["facts"].(map[string]any)
	if facts == nil {
		facts = map[string]any{}
	}
	code := pairingCode(str(a["uuid"]))
	m := map[string]any{"agent_id": toInt(a["id"]), "customer_id": customer, "stick_id": stickID, "stick_number": number,
		"online": truthy(a["online"]), "since": a["enrolled"], "model": agentModel(a), "vendor": facts["vendor"],
		"pairing_code": code, "network": facts["network"], "ram_bytes": facts["ram_bytes"],
		"firmware": facts["firmware"], "secure_boot": facts["secure_boot"], "busy_restore_id": nil,
		"stick_kind": "customer", "technician": nil, "stick_name": stickLabel(number), "suggested_customer_ids": []string{},
		"mesh_hostname": meshHostname(code), "busy_tool_job_id": nil,
		"maintenance": map[string]any{"active": false, "by": nil, "since": nil, "ended_by_customer_at": nil}, "images": []any{}}
	if customer == techScope {
		m["stick_kind"], m["customer_id"] = "technician", nil
		if b := c.techBinding(toInt(a["id"])); b != "" {
			m["customer_id"] = b
		}
		c.rs.mu.Lock()
		for _, k := range c.rs.st.Sticks {
			if k.ID == stickID {
				m["technician"] = map[string]any{"id": k.TechnicianID, "name": k.TechnicianName}
				m["stick_name"] = k.Name
			}
		}
		c.rs.mu.Unlock()
	}
	if m["network"] == nil {
		ip := ""
		if l := strs(a["local_ips"]); len(l) > 0 {
			ip = l[0]
		}
		m["network"] = map[string]any{"kind": "cable", "ip": ip, "interface": ""}
	}
	if ms, ok := facts["measured"]; ok {
		m["measured"] = ms
	}
	if busy != "" {
		m["busy_restore_id"] = busy
	}
	disks := []map[string]any{}
	dl, _ := a["disks"].([]any)
	for _, d := range dl {
		dm, _ := d.(map[string]any)
		bus := str(dm["bus"])
		parts := []map[string]any{}
		pl, _ := dm["partitions"].([]any)
		for _, p := range pl {
			pm, _ := p.(map[string]any)
			size := uint64(toInt(pm["length"]))
			letter := ""
			for _, mp := range strs(pm["mount_points"]) {
				if len(mp) >= 2 && mp[1] == ':' {
					letter = mp[:1]
				}
			}
			pp := map[string]any{"number": toInt(pm["number"]), "offset_bytes": toInt(pm["offset"]), "size_bytes": size,
				"kind": partitionKind(str(pm["gpt_type"]), str(pm["file_system"]), str(pm["label"]), strs(pm["mount_points"]), size),
				"fs":   strings.ToLower(str(pm["file_system"])), "label": str(pm["label"]), "letter": letter}
			if u, ok := pm["used"]; ok {
				pp["used_bytes"] = u
			}
			parts = append(parts, pp)
		}
		disks = append(disks, map[string]any{"number": toInt(dm["number"]), "model": str(dm["model"]), "size_bytes": toInt(dm["size"]),
			"style": strings.ToLower(str(dm["style"])), "removable": bus == "usb" || bus == "sd" || bus == "removable" || bus == "virtual-file",
			"partitions": parts})
	}
	m["disks"] = disks
	if tools, ok := a["tools"].(map[string]any); ok {
		applyTools(m, tools)
	}
	return m
}

// updateRestore reads the restore's BackupZit runs; the caller holds rs.mu.
func (c *connector) updateRestore(ctx context.Context, r *restoreRec, agents []map[string]any) bool {
	var done, total uint64
	var rate float64
	states := map[string]int{}
	var errs []string
	for _, id := range r.Runs {
		var run map[string]any
		if err := c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/runs/%d", id), nil, &run); err != nil {
			return false
		}
		st := str(run["status"])
		states[st]++
		if p, ok := run["progress"].(map[string]any); ok {
			d, _ := num(p["bytes_done"])
			t, _ := num(p["bytes_total"])
			s, _ := num(p["speed_bps"])
			done, total, rate = done+uint64(d), total+uint64(t), rate+s
		} else if st == "success" || st == "warning" {
			var s struct {
				BytesWritten uint64 `json:"bytes_written"`
			}
			if b, _ := json.Marshal(run["stats"]); b != nil {
				_ = json.Unmarshal(b, &s)
			}
			done += s.BytesWritten
			total += s.BytesWritten
		}
		if m := str(run["message"]); m != "" && (st == "failed" || st == "cancelled") {
			errs = append(errs, m)
		}
		for _, e := range strs(run["errors"]) {
			errs = append(errs, e)
		}
	}
	if total < r.Bytes {
		total = r.Bytes
	}
	online := false
	for _, a := range agents {
		if toInt(a["id"]) == r.AgentID {
			online = truthy(a["online"])
		}
	}
	old := r.State
	n := len(r.Runs)
	switch {
	case states["failed"] > 0:
		r.State = "failed"
	case states["cancelled"] > 0:
		r.State = "cancelled"
	case states["success"]+states["warning"] == n:
		r.State = "done"
	case states["running"] > 0 && !online:
		r.State = "waiting_network"
	case states["running"] > 0:
		r.State = "running"
	default:
		r.State = "preparing"
	}
	if done > r.Done {
		r.Done = done
	}
	if now := time.Now(); now.Sub(r.RateAt) >= time.Minute && r.State == "running" {
		r.Rates = append(r.Rates, rate)
		if len(r.Rates) > 10 {
			r.Rates = r.Rates[len(r.Rates)-10:]
		}
		r.RateAt = now
	}
	if r.State != old {
		text := map[string]string{"running": "Daten werden geschrieben", "waiting_network": "Verbindung unterbrochen, es geht von selbst weiter",
			"done": "Wiederherstellung fertig", "failed": "Wiederherstellung fehlgeschlagen", "cancelled": "Abgebrochen"}[r.State]
		if text != "" {
			r.Log = append(r.Log, logEntry{At: time.Now().UTC(), Text: text})
			if len(r.Log) > 20 {
				r.Log = r.Log[len(r.Log)-20:]
			}
		}
		if restoreFinished(r.State) {
			r.FinishedAt = time.Now().UTC()
			if r.State == "failed" && len(errs) > 0 {
				r.Error = strings.Join(errs, "; ")
				if len(r.Error) > 1000 {
					r.Error = r.Error[:1000]
				}
			}
		}
		return true
	}
	return false
}

func restoreView(r *restoreRec) map[string]any {
	pct := 0
	total := max(r.Bytes, 1)
	if r.Done > 0 {
		pct = int(min(r.Done*100/total, 100))
	}
	if r.State == "done" {
		pct = 100
	}
	var rate float64
	if len(r.Rates) > 0 {
		rate = r.Rates[len(r.Rates)-1]
	}
	prog := map[string]any{"percent": pct, "bytes_done": r.Done, "bytes_total": r.Bytes, "rate_bps": int64(rate),
		"eta_seconds": nil, "finish_at": nil, "rate_history": r.Rates}
	if r.Rates == nil {
		prog["rate_history"] = []float64{}
	}
	if rate > 0 && r.State == "running" && r.Bytes > r.Done {
		eta := int64(float64(r.Bytes-r.Done) / rate)
		prog["eta_seconds"], prog["finish_at"] = eta, time.Now().Add(time.Duration(eta)*time.Second).UTC().Format(time.RFC3339)
	}
	steps := []map[string]any{}
	for _, s := range r.Steps {
		steps = append(steps, map[string]any{"name": s, "state": stepState(r.State), "percent": pct})
	}
	var errv any
	if r.Error != "" {
		errv = r.Error
	}
	return map[string]any{"restore_id": r.ID, "customer_id": r.CustomerID, "kind": "device",
		"source": map[string]any{"device_id": r.DeviceID, "device_name": r.DeviceName, "job_id": r.JobID, "run_id": r.RunID, "run_at": r.RunAt},
		"target": map[string]any{"agent_id": r.AgentID, "vm_id": nil, "name": r.TargetName},
		"state":  r.State, "started_at": r.StartedAt.Format(time.RFC3339), "started_by": r.StartedBy, "confirmed_by": r.ConfirmedBy,
		"progress": prog, "steps": steps, "log": r.Log, "error": errv, "can_power": false}
}

func stepState(s string) string {
	switch s {
	case "done":
		return "done"
	case "failed", "cancelled":
		return s
	case "preparing":
		return "waiting"
	}
	return "running"
}

// ---- catalog (3.8)

func (c *connector) catalog(ctx context.Context) (map[string]any, error) {
	var agents, jobs, targets []map[string]any
	if err := c.bz.call(ctx, http.MethodGet, "/agents", nil, &agents); err != nil {
		return nil, err
	}
	if err := c.bz.call(ctx, http.MethodGet, "/jobs", nil, &jobs); err != nil {
		return nil, err
	}
	if err := c.bz.call(ctx, http.MethodGet, "/targets", nil, &targets); err != nil {
		return nil, err
	}
	var runs []map[string]any
	if err := c.bz.call(ctx, http.MethodGet, "/runs?limit=5000", nil, &runs); err != nil {
		return nil, err
	}
	tByID := map[int64]map[string]any{}
	for _, t := range targets {
		tByID[toInt(t["id"])] = t
	}
	runsByJob := map[int64][]map[string]any{}
	for _, r := range runs {
		st := str(r["status"])
		if r["kind"] != "image-backup" || (st != "success" && st != "warning") || truthy(r["expired"]) {
			continue
		}
		jid := toInt(r["job_id"])
		if len(runsByJob[jid]) < 30 {
			runsByJob[jid] = append(runsByJob[jid], r)
		}
	}
	devices := []map[string]any{}
	for _, a := range agents {
		cust, device, ok := parseLabel(str(a["enroll_label"]))
		if !ok || !uuidRe.MatchString(device) || truthy(a["recovery"]) {
			continue
		}
		dj := []map[string]any{}
		for _, j := range jobs {
			if toInt(j["agent_id"]) != toInt(a["id"]) {
				continue
			}
			typ := c.jobType(j, tByID[toInt(j["target_id"])])
			src := "files"
			if j["kind"] == "image-backup" {
				src = "volumes"
				if j["image_partitions"] == nil {
					src = "machine"
				}
			}
			jr := []map[string]any{}
			for _, r := range runsByJob[toInt(j["id"])] {
				disks, used := c.runDisks(ctx, toInt(r["id"]))
				state := "ok"
				if r["status"] == "warning" {
					state = "warning"
				}
				jr = append(jr, map[string]any{"run_id": toInt(r["id"]), "at": r["finished_at"], "state": state, "used_bytes": used, "disks": disks})
			}
			var retention any
			if rp, ok := j["retention"].(map[string]any); ok {
				retention = rp["keep_last"]
				if retention == nil {
					retention = rp["keep_daily"]
				}
			}
			dj = append(dj, map[string]any{"job_id": toInt(j["id"]), "name": j["name"], "type": typ, "source_kind": src,
				"retention": retention, "target_name": tByID[toInt(j["target_id"])]["name"], "runs": jr})
		}
		ip := ""
		if l := strs(a["local_ips"]); len(l) > 0 {
			ip = l[0]
		}
		devices = append(devices, map[string]any{"customer_id": cust, "device_id": device, "device_name": a["hostname"],
			"os": a["os"], "online": truthy(a["online"]), "ip": ip, "last_seen": a["last_seen"], "jobs": dj})
	}
	sort.Slice(devices, func(i, j int) bool { return str(devices[i]["device_name"]) < str(devices[j]["device_name"]) })
	return map[string]any{"kind": "catalog", "at": time.Now().UTC().Format(time.RFC3339), "devices": devices}, nil
}

// runDisks gives the disks of a finished image backup, cached: they do not change.
func (c *connector) runDisks(ctx context.Context, id int64) ([]map[string]any, uint64) {
	c.mu.Lock()
	cached, ok := c.diskCache[id]
	c.mu.Unlock()
	if ok {
		return cached.disks, cached.used
	}
	var run map[string]any
	if err := c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/runs/%d", id), nil, &run); err != nil {
		return []map[string]any{}, 0
	}
	disks := []map[string]any{}
	var used uint64
	dl, _ := run["image_disks"].([]any)
	for _, d := range dl {
		dm, _ := d.(map[string]any)
		parts := []map[string]any{}
		pl, _ := dm["partitions"].([]any)
		for _, p := range pl {
			pm, _ := p.(map[string]any)
			size := uint64(toInt(pm["size"]))
			u := uint64(toInt(pm["used"]))
			if !truthy(pm["included"]) {
				continue
			}
			used += u
			letter := ""
			for _, mp := range strs(pm["mount_points"]) {
				if len(mp) >= 2 && mp[1] == ':' {
					letter = mp[:1]
				}
			}
			parts = append(parts, map[string]any{"number": toInt(pm["number"]), "size_bytes": size, "used_bytes": u,
				"kind": partitionKind(str(pm["gpt_type"]), str(pm["file_system"]), str(pm["label"]), strs(pm["mount_points"]), size),
				"fs":   strings.ToLower(str(pm["file_system"])), "label": str(pm["label"]), "letter": letter})
		}
		disks = append(disks, map[string]any{"number": toInt(dm["number"]), "size_bytes": toInt(dm["size"]),
			"style": strings.ToLower(str(dm["style"])), "partitions": parts})
	}
	c.mu.Lock()
	c.diskCache[id] = runDiskInfo{disks, used}
	c.mu.Unlock()
	return disks, used
}

type runDiskInfo struct {
	disks []map[string]any
	used  uint64
}

// ---- sending

// kickRestoreStatus asks the loop for a restore state soon.
func (c *connector) kickRestoreStatus() {
	select {
	case c.restoreKick <- struct{}{}:
	default:
	}
}

// sendRestore reports the restore state to both apps; it returns whether
// something runs, so the loop reports again in 5 seconds.
func (c *connector) sendRestore(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	st, active, err := c.restoreStatus(ctx)
	if err != nil {
		c.log.Error("reading the restore state failed", "err", err)
		return false
	}
	c.sendBoth(ctx, st)
	return active
}

func (c *connector) sendCatalog(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	st, err := c.catalog(ctx)
	if err != nil {
		c.log.Error("reading the backup catalog failed", "err", err)
		return
	}
	c.sendBoth(ctx, st)
}

func (c *connector) sendBoth(ctx context.Context, st map[string]any) {
	if err := c.pf.status(ctx, st); err != nil {
		c.log.Error("reporting state to the platform failed", "kind", st["kind"], "err", err)
	}
	if c.ws != nil {
		if err := c.ws.call(ctx, "/status", forWorkspace(st, c.cfg.Workspace.TechnicianActions), nil); err != nil {
			c.log.Error("reporting state to the workspace app failed", "kind", st["kind"], "err", err)
		}
	}
}

// forWorkspace leaves out what customers do not see: technician sticks,
// devices started from them, and the tool jobs of IT DOCS. With technician
// these come separately under "technician", which the app must show to
// technicians only.
func forWorkspace(st map[string]any, technician bool) map[string]any {
	if st["kind"] != "restore" {
		return st
	}
	out := make(map[string]any, len(st))
	for k, v := range st {
		out[k] = v
	}
	techSticks, techAgents := []map[string]any{}, []map[string]any{}
	if l, ok := st["sticks"].([]map[string]any); ok {
		keep := []map[string]any{}
		for _, s := range l {
			if s["kind"] != "technician" {
				keep = append(keep, s)
			} else {
				techSticks = append(techSticks, s)
			}
		}
		out["sticks"] = keep
	}
	if l, ok := st["restore_agents"].([]map[string]any); ok {
		keep := []map[string]any{}
		for _, a := range l {
			if a["stick_kind"] != "technician" {
				keep = append(keep, a)
			} else {
				techAgents = append(techAgents, a)
			}
		}
		out["restore_agents"] = keep
	}
	delete(out, "tool_jobs")
	if technician {
		out["technician"] = map[string]any{"sticks": techSticks, "restore_agents": techAgents, "tool_jobs": st["tool_jobs"]}
	}
	return out
}
