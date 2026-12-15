package main

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The itdocs restore stick: its restore.json lies on the RCONFIG partition,
// which the stick's system mounts here. The stick's screen shows what the
// agent writes to stickStatusPath.
const (
	stickConfigPath = "/run/itdocs/rconfig/restore.json"
	stickStatusPath = "/run/itdocs/status.json"
)

// pairingCode is shown on the stick's screen and in the management tools;
// the user compares both before a restore. It is derived from the agent's
// UUID, as the itdocs connector does (itdocs/connector/plan.go).
func pairingCode(agentUUID string) string {
	if agentUUID == "" {
		return ""
	}
	h := sha256.Sum256([]byte("itdocs-pair/v1\n" + strings.ToLower(agentUUID)))
	const alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	var b [6]byte
	for i := range b {
		b[i] = alphabet[int(h[i])%len(alphabet)]
	}
	return string(b[:3]) + "-" + string(b[3:])
}

// stickStatus tells the stick's screen how far the connection is.
func stickStatus(c recoveryConfig, code, state, detail string) {
	if !c.restoreStick() {
		return
	}
	b, _ := json.Marshal(map[string]any{"label": c.Label, "pairing_code": code, "state": state, "detail": detail,
		"at": time.Now().UTC().Format(time.RFC3339)})
	_ = os.MkdirAll(filepath.Dir(stickStatusPath), 0o755)
	tmp := stickStatusPath + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil { // #nosec G306 -- read by the screen; no secret
		_ = os.Rename(tmp, stickStatusPath)
	}
}
