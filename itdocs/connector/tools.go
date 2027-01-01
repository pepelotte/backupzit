package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Tools on a restore stick from the management app (werkzeuge-00 section 5).
// The connector checks the technician's second factor and hands the plan to
// the stick through BackupZit's mailbox of the stick's agent
// (/agents/{id}/messages); the stick's tools check and run it themselves
// and report their state with the agent's polls ("tools" of the agent).

// readOnlyTools need no confirmation.
var readOnlyTools = map[string]bool{"disk_check": true, "surface_scan": true, "partition_scan": true, "rescue_search": true}

// toolJobKeep: finished tool jobs stay in the state this long.
const toolJobKeep = 7 * 24 * time.Hour

type toolJobRec struct {
	JobID       string         `json:"job_id"`
	CustomerID  string         `json:"customer_id"`
	AgentID     int64          `json:"agent_id"`
	StartedBy   string         `json:"started_by"`
	ConfirmedBy string         `json:"confirmed_by"`
	Job         map[string]any `json:"job"`
	UpdatedAt   time.Time      `json:"updated_at"`
}

// toolCall leaves a request for the stick and waits for its answer.
var toolWait = 90 * time.Second

func (c *connector) toolCall(ctx context.Context, agentID int64, body map[string]any) (map[string]any, error) {
	var m struct {
		ID int64 `json:"id"`
	}
	if err := c.bz.call(ctx, http.MethodPost, fmt.Sprintf("/agents/%d/messages", agentID), map[string]any{"body": body}, &m); err != nil {
		return nil, fail("Der Stick kann gerade keine Aufträge annehmen: %v", err)
	}
	deadline := time.Now().Add(toolWait)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
		var st struct {
			State string          `json:"state"`
			Reply json.RawMessage `json:"reply"`
		}
		if err := c.bz.call(ctx, http.MethodGet, fmt.Sprintf("/agents/%d/messages/%d", agentID, m.ID), nil, &st); err != nil {
			continue
		}
		switch st.State {
		case "answered":
			var out map[string]any
			if err := json.Unmarshal(st.Reply, &out); err != nil {
				return nil, fail("Der Stick hat unverständlich geantwortet")
			}
			if e, ok := out["error"].(string); ok && e != "" {
				return nil, &userError{e}
			}
			return out, nil
		case "expired":
			return nil, fail("Der Stick antwortet nicht. Ist er noch online?")
		}
	}
	return nil, fail("Der Stick antwortet nicht. Ist er noch online?")
}

// toolAgent checks that the agent is a stick of (or used by) the customer
// and gives its tools' state.
func (c *connector) toolAgent(ctx context.Context, cmd Command, agentID int64) (map[string]any, error) {
	if !c.technicianAllowed(cmd) {
		return nil, &userError{errWorkspaceAction.Error()}
	}
	if _, err := customerPrefix(cmd.CustomerID); err != nil {
		return nil, err
	}
	a, err := c.restoreAgent(ctx, cmd.CustomerID, agentID)
	if err != nil {
		return nil, err
	}
	tools, _ := a["tools"].(map[string]any)
	if tools == nil {
		return nil, fail("Dieser Stick kann noch keine Werkzeuge. Bitte einen neuen Stick erstellen")
	}
	if m, _ := tools["maintenance"].(map[string]any); m != nil && m["ended_by_customer_at"] != nil {
		return nil, fail("Der Kunde hat die Wartung am Gerät beendet. Werkzeuge gehen erst nach einem Neustart des Sticks wieder")
	}
	return tools, nil
}

// diskSerials: the disks the app saw, so the stick refuses a plan when
// the disks changed in between.
func diskSerials(tools map[string]any) map[string]string {
	out := map[string]string{}
	l, _ := tools["disks"].([]any)
	for _, d := range l {
		dm, _ := d.(map[string]any)
		out[strconv.FormatInt(toInt(dm["number"]), 10)] = str(dm["serial"])
	}
	return out
}

func actToolInspect(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		AgentID int64 `json:"agent_id"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	if _, err := c.toolAgent(ctx, cmd, p.AgentID); err != nil {
		return nil, err
	}
	if _, err := c.toolCall(ctx, p.AgentID, map[string]any{"op": "inspect", "by": cmd.RequestedBy}); err != nil {
		return nil, err
	}
	c.kickRestoreStatus()
	return map[string]any{}, nil
}

func toolPlanName(plan string) (string, error) {
	var p struct {
		Tool string `json:"tool"`
	}
	if err := json.Unmarshal([]byte(plan), &p); err != nil || p.Tool == "" {
		return "", fail("Der Plan ist kein gültiges JSON mit „tool“")
	}
	return p.Tool, nil
}

func actToolCheck(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		AgentID int64  `json:"agent_id"`
		Plan    string `json:"plan"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	if _, err := toolPlanName(p.Plan); err != nil {
		return nil, err
	}
	tools, err := c.toolAgent(ctx, cmd, p.AgentID)
	if err != nil {
		return nil, err
	}
	return c.toolCall(ctx, p.AgentID, map[string]any{"op": "check", "plan": p.Plan, "by": cmd.RequestedBy, "serials": diskSerials(tools)})
}

func actToolRun(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		AgentID      int64  `json:"agent_id"`
		Plan         string `json:"plan"`
		ConfirmToken string `json:"confirm_token"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	tool, err := toolPlanName(p.Plan)
	if err != nil {
		return nil, err
	}
	tools, err := c.toolAgent(ctx, cmd, p.AgentID)
	if err != nil {
		return nil, err
	}
	confirmed, confirmedBy := false, ""
	if strings.TrimSpace(p.ConfirmToken) != "" || !readOnlyTools[tool] {
		cl, err := c.confirmStaff(ctx, cmd, p.ConfirmToken, "backup.tool", cmd.CustomerID, strconv.FormatInt(p.AgentID, 10), planHash(p.Plan))
		if err != nil {
			return nil, err
		}
		confirmed, confirmedBy = true, cl.Email
	}
	if c.agentBusy(p.AgentID) {
		return nil, fail("Auf diesem Gerät läuft gerade eine Wiederherstellung")
	}
	jobID := newUUID()
	by := cmd.RequestedBy
	if by == "" {
		by = confirmedBy
	}
	if _, err := c.toolCall(ctx, p.AgentID, map[string]any{"op": "run", "plan": p.Plan, "confirmed": confirmed, "by": c.technicianName(by),
		"job_id": jobID, "serials": diskSerials(tools)}); err != nil {
		return nil, err
	}
	c.rs.mu.Lock()
	c.rs.st.ToolJobs = append(c.rs.st.ToolJobs, &toolJobRec{JobID: jobID, CustomerID: cmd.CustomerID, AgentID: p.AgentID,
		StartedBy: cmd.RequestedBy, ConfirmedBy: confirmedBy, UpdatedAt: time.Now().UTC(),
		Job: map[string]any{"job_id": jobID, "tool": tool, "title": tool, "origin": "app", "state": "queued", "started_at": time.Now().UTC().Format(time.RFC3339),
			"progress": map[string]any{"percent": nil, "text": "", "eta_seconds": 0}, "steps": []any{}, "log": []any{}, "result": nil, "error": nil}})
	err = c.rs.save()
	c.rs.mu.Unlock()
	c.log.Info("tool started", "customer", cmd.CustomerID, "agent", p.AgentID, "tool", tool, "job", jobID, "by", cmd.RequestedBy, "confirmed_by", confirmedBy)
	c.kickRestoreStatus()
	return map[string]any{"job_id": jobID}, err
}

// technicianName: the stick shows the name, not the e-mail address.
func (c *connector) technicianName(email string) string {
	name := email
	if i := strings.Index(name, "@"); i > 0 {
		name = name[:i]
	}
	parts := strings.FieldsFunc(name, func(r rune) bool { return r == '.' || r == '_' || r == '-' })
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	if len(parts) == 0 {
		return "IT DOCS"
	}
	return strings.Join(parts, " ")
}

func actToolCancel(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		JobID string `json:"job_id"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	var rec *toolJobRec
	c.rs.mu.Lock()
	for _, r := range c.rs.st.ToolJobs {
		if r.JobID == p.JobID && r.CustomerID == cmd.CustomerID {
			rec = r
		}
	}
	c.rs.mu.Unlock()
	if rec == nil {
		return nil, fail("Vorgang nicht gefunden")
	}
	if _, err := c.toolAgent(ctx, cmd, rec.AgentID); err != nil {
		return nil, err
	}
	if _, err := c.toolCall(ctx, rec.AgentID, map[string]any{"op": "cancel", "job_id": p.JobID, "by": cmd.RequestedBy}); err != nil {
		return nil, err
	}
	c.kickRestoreStatus()
	return map[string]any{}, nil
}

func actToolRescueList(ctx context.Context, c *connector, cmd Command) (any, error) {
	var p struct {
		AgentID int64 `json:"agent_id"`
	}
	if err := json.Unmarshal(cmd.Params, &p); err != nil {
		return nil, fail("ungültige Parameter")
	}
	if _, err := c.toolAgent(ctx, cmd, p.AgentID); err != nil {
		return nil, err
	}
	var list map[string]any
	_ = json.Unmarshal(cmd.Params, &list)
	delete(list, "agent_id")
	return c.toolCall(ctx, p.AgentID, map[string]any{"op": "rescue_list", "list": list})
}

// ---- state

// applyTools puts the tools' state into a restore agent of the state.
func applyTools(m map[string]any, tools map[string]any) {
	if tools == nil {
		return
	}
	for _, k := range []string{"disks", "images", "maintenance", "busy_tool_job_id"} {
		if v, ok := tools[k]; ok && v != nil || k == "busy_tool_job_id" {
			m[k] = tools[k]
		}
	}
	if n, ok := tools["network"].(map[string]any); ok && n["kind"] != "none" {
		m["network"] = map[string]any{"kind": n["kind"], "ip": n["ip"], "interface": n["interface"]}
	}
}

// mergeToolJobs takes the jobs a stick reports; the caller holds rs.mu.
func (c *connector) mergeToolJobs(customer string, agentID int64, tools map[string]any) bool {
	l, _ := tools["tool_jobs"].([]any)
	changed := false
	for _, x := range l {
		j, _ := x.(map[string]any)
		id := str(j["job_id"])
		if id == "" {
			continue
		}
		var rec *toolJobRec
		for _, r := range c.rs.st.ToolJobs {
			if r.JobID == id {
				rec = r
			}
		}
		if rec == nil {
			if customer == "" {
				continue // a free technician stick: the job belongs to no customer
			}
			rec = &toolJobRec{JobID: id, CustomerID: customer, AgentID: agentID, StartedBy: str(j["started_by"])}
			c.rs.st.ToolJobs = append(c.rs.st.ToolJobs, rec)
			changed = true
		}
		if str(rec.Job["state"]) != str(j["state"]) {
			changed = true
		}
		rec.Job, rec.UpdatedAt = j, time.Now().UTC()
	}
	return changed
}

// toolJobsView: the tool jobs of the state (section 3.3); the caller holds
// rs.mu. Jobs of sticks that went away are marked failed.
func (c *connector) toolJobsView(online map[int64]bool) ([]map[string]any, bool, bool) {
	out := []map[string]any{}
	keep := c.rs.st.ToolJobs[:0]
	active, changed := false, false
	for _, r := range c.rs.st.ToolJobs {
		st := str(r.Job["state"])
		running := st == "running" || st == "queued"
		if running && !online[r.AgentID] && time.Since(r.UpdatedAt) > 2*time.Minute {
			r.Job["state"], r.Job["error"] = "failed", "Der Stick ist nicht mehr erreichbar"
			r.Job["finished_at"] = time.Now().UTC().Format(time.RFC3339)
			running, changed = false, true
		}
		if !running && time.Since(r.UpdatedAt) > toolJobKeep {
			changed = true
			continue
		}
		keep = append(keep, r)
		active = active || running
		v := make(map[string]any, len(r.Job)+5)
		for k, x := range r.Job {
			v[k] = x
		}
		v["customer_id"], v["agent_id"] = r.CustomerID, r.AgentID
		if r.StartedBy != "" {
			v["started_by"] = r.StartedBy
		}
		v["confirmed_by"] = nullStr(r.ConfirmedBy)
		out = append(out, v)
	}
	c.rs.st.ToolJobs = keep
	return out, active, changed
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// actToolAccounts lists the local accounts of a Windows on the device.
func actToolAccounts(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		AgentID int64 `json:"agent_id"`
		Windows struct {
			Disk      *int `json:"disk"`
			Partition *int `json:"partition"`
		} `json:"windows"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	if p.Windows.Disk == nil || p.Windows.Partition == nil {
		return nil, fail("windows: disk und partition fehlen")
	}
	if _, err := c.toolAgent(ctx, cmd, p.AgentID); err != nil {
		return nil, err
	}
	return c.toolCall(ctx, p.AgentID, map[string]any{"op": "accounts", "windows": p.Windows})
}
