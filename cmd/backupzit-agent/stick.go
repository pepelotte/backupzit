package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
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

// measureURL serves test data for the download speed (25 MB).
const measureURL = "https://speed.cloudflare.com/__down?bytes=25000000"

// measureLoop measures the download speed now and every 30 minutes, for the
// estimated duration of a restore; the facts carry the newest value.
func measureLoop(ctx context.Context) {
	for {
		if bps := measureDownload(ctx); bps > 0 {
			b, _ := json.Marshal(map[string]any{"download_bps": bps, "at": time.Now().UTC().Format(time.RFC3339)})
			_ = os.WriteFile("/run/itdocs/measured.json", b, 0o644) // #nosec G306 -- no secret
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Minute):
		}
	}
}

func measureDownload(ctx context.Context) int64 {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, measureURL, nil)
	if err != nil {
		return 0
	}
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	n, _ := io.Copy(io.Discard, resp.Body)
	d := time.Since(start).Seconds()
	if resp.StatusCode != http.StatusOK || n < 5_000_000 || d <= 0 {
		return 0
	}
	return int64(float64(n) / d)
}
