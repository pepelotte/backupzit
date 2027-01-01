package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

// workspaceSource is the second, narrow command source: the itdocs Workspace
// app (https://itdocs.ai). It may ask for the customer key (key.show), so the
// key never passes through the management platform, and use restore
// (workspaceActions); everything else is refused. Whatever reveals the key,
// erases or starts a restore needs a fresh second-factor confirmation of a
// customer admin from the ID server, so a stolen workspace token alone does
// little.
//
// Protocol (POST, JSON, "Authorization: Bearer <token>"):
//
//	<url>/claim  {"limit": n}                         -> {"commands": [Command…]}
//	<url>/result {"id", "status": "done"|"failed", "result", "error"} -> 2xx
//	<url>/status {"kind": "restore"|"catalog", …}            -> 2xx
type workspaceSource struct {
	url, token string
	http       *http.Client
}

// workspaceActions are the only actions accepted from the Workspace app.
var workspaceActions = map[string]bool{"key.show": true,
	"stick.create": true, "stick.revoke": true, "stick.extend": true, "stick.log": true,
	"restore.check_source": true, "restore.estimate": true, "restore.start": true, "restore.cancel": true, "restore.power": true,
	"vm.network": true, "vm.power": true, "vm.delete": true, "vm.rdp": true,
	"tests.settings": true, "tests.run_now": true, "gateway.register": true, "gateway.remove": true}

// workspaceTechnicianActions are accepted as well when the server's config says
// so (workspace.technician_actions). Customers use the same app, and the
// connector cannot see who is asking: the app has to offer these to
// technicians only, and what opens a device or hands out an enrollment code
// needs a technician's second factor here.
var workspaceTechnicianActions = map[string]bool{
	"stick.media": true, "stick.progress": true, "stick.assign": true,
	"tool.inspect": true, "tool.check": true, "tool.run": true, "tool.cancel": true, "tool.rescue_list": true}

func (c *connector) workspaceAllowed(action string) bool {
	return workspaceActions[action] || c.cfg.Workspace.TechnicianActions && workspaceTechnicianActions[action]
}

// technicianAllowed: technician sticks and tools are open to the management
// platform, and to the Workspace app only when switched on.
func (c *connector) technicianAllowed(cmd Command) bool {
	return !cmd.fromWorkspace || c.cfg.Workspace.TechnicianActions
}

func newWorkspaceSource(url, token string) *workspaceSource {
	if url == "" {
		return nil
	}
	return &workspaceSource{url: strings.TrimRight(url, "/"), token: token, http: &http.Client{Timeout: time.Minute}}
}

func (w *workspaceSource) call(ctx context.Context, path string, body, out any) error {
	return doJSON(ctx, w.http, http.MethodPost, w.url+path, map[string]string{"Authorization": "Bearer " + w.token}, body, out)
}

func (w *workspaceSource) claim(ctx context.Context, limit int) ([]Command, error) {
	var out struct {
		Commands []Command `json:"commands"`
	}
	err := w.call(ctx, "/claim", map[string]int{"limit": limit}, &out)
	return out.Commands, err
}

func (w *workspaceSource) complete(ctx context.Context, id string, result any, failure error) error {
	body := map[string]any{"id": id, "status": "done", "result": result}
	if failure != nil {
		body = map[string]any{"id": id, "status": "failed", "result": result, "error": failure.Error()}
	}
	if body["result"] == nil {
		body["result"] = map[string]any{}
	}
	return w.call(ctx, "/result", body, nil)
}

var errWorkspaceAction = errors.New("diese Auftragsart ist aus der Workspace-App nicht erlaubt")

// After a command the Workspace app is asked quickly for a while: somebody is
// working there and the next command (e.g. estimate, then start) follows soon.
const (
	workspaceBusyPoll = 5 * time.Second
	workspaceBusyFor  = 2 * time.Minute
)

// workspaceWait is the time until the Workspace app is asked again.
func (c *connector) workspaceWait(now time.Time) time.Duration {
	idle := time.Duration(c.cfg.WorkspacePollSeconds) * time.Second
	if now.Before(c.wsBusyUntil) {
		return min(workspaceBusyPoll, idle)
	}
	return idle
}

// processWorkspace claims and carries out commands of the Workspace app (workspaceActions).
func (c *connector) processWorkspace(ctx context.Context) error {
	cmds, err := c.ws.claim(ctx, 5)
	if err != nil {
		return err
	}
	if len(cmds) > 0 {
		defer func() { c.wsBusyUntil = time.Now().Add(workspaceBusyFor) }()
	}
	for _, cmd := range cmds {
		var res any
		var err error
		cmd.fromWorkspace = true
		if c.workspaceAllowed(cmd.Action) {
			cctx, cancel := context.WithTimeout(context.WithValue(ctx, wsCtxKey{}, true), 2*time.Minute)
			res, err = c.run(cctx, cmd)
			cancel()
		} else {
			err = &userError{errWorkspaceAction.Error()}
		}
		if err == nil {
			c.log.Info("workspace command done", "id", cmd.ID, "action", cmd.Action, "customer", cmd.CustomerID)
		} else {
			c.log.Warn("workspace command failed", "id", cmd.ID, "action", cmd.Action, "customer", cmd.CustomerID, "err", err)
		}
		if cerr := c.ws.complete(context.WithoutCancel(ctx), cmd.ID, res, err); cerr != nil {
			c.log.Error("reporting the workspace result failed", "id", cmd.ID, "err", cerr)
		}
	}
	return nil
}

type wsCtxKey struct{}

// fromWorkspace tells whether the command being run came from the Workspace app.
func fromWorkspace(ctx context.Context) bool {
	v, _ := ctx.Value(wsCtxKey{}).(bool)
	return v
}
