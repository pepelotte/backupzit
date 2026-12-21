package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"
)

// Paths shared with the BackupZit agent and the stick's system.
var (
	configPath      = "/run/itdocs/rconfig/restore.json"
	agentStatusPath = "/run/itdocs/status.json"
	pubKeyPath      = "/etc/itdocs/stick-sign.pub"
	maintEndedPath  = "/run/itdocs/maintenance-ended"
	versionPath     = "/etc/itdocs-restore-stick"
)

// stickConfig is the part of restore.json the tools need. The enrollment
// token in the same file is never read here.
type stickConfig struct {
	Kind       string `json:"kind"`
	StickID    string `json:"stick_id"`
	CustomerID string `json:"customer_id"`
	Label      string `json:"label"`
	StickKind  string `json:"stick_kind"` // customer | technician
	StickName  string `json:"stick_name"`
	Technician *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"technician"`
	ExpiresAt string `json:"expires_at"`
	Sig       string `json:"sig"`
}

// signedText is what the connector signs for a technician stick
// (itdocs/connector: technicianSignText); both must stay identical.
func signedText(c stickConfig) string {
	tid, tname := "", ""
	if c.Technician != nil {
		tid, tname = c.Technician.ID, c.Technician.Name
	}
	return strings.Join([]string{"itdocs-stick/v1", c.StickID, "technician", tid, tname, c.StickName, c.ExpiresAt}, "\n")
}

// technicianOK tells whether the stick is a valid technician stick: signed by
// the connector's key and not expired. Anything else is a customer stick.
func technicianOK(c stickConfig, pub ed25519.PublicKey, now time.Time) bool {
	if c.StickKind != "technician" || c.Technician == nil || len(pub) != ed25519.PublicKeySize {
		return false
	}
	sig, err := base64.StdEncoding.DecodeString(c.Sig)
	if err != nil || !ed25519.Verify(pub, []byte(signedText(c)), sig) {
		return false
	}
	exp, err := time.Parse(time.RFC3339, c.ExpiresAt)
	return err == nil && now.Before(exp)
}

func loadPubKey() ed25519.PublicKey {
	b, err := os.ReadFile(pubKeyPath)
	if err != nil {
		return nil
	}
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(k) != ed25519.PublicKeySize {
		return nil
	}
	return ed25519.PublicKey(k)
}

type stickState struct {
	mu         sync.Mutex
	cfg        stickConfig
	configured bool
	tech       bool
	maint      maintenance
}

type maintenance struct {
	Active  bool   `json:"active"`
	By      string `json:"by"`
	Title   string `json:"title"`
	Percent *int   `json:"percent"`
	Since   string `json:"since"`
	Ended   string `json:"ended_by_customer_at"`
}

func (s *stickState) reload() {
	var c stickConfig
	b, err := os.ReadFile(configPath)
	ok := err == nil && json.Unmarshal(b, &c) == nil && c.Kind == "itdocs-restore-stick"
	tech := ok && technicianOK(c, loadPubKey(), time.Now())
	s.mu.Lock()
	s.cfg, s.configured, s.tech = c, ok, tech
	if _, err := os.Stat(maintEndedPath); err == nil && s.maint.Ended == "" {
		s.maint.Ended = time.Now().UTC().Format(time.RFC3339)
	}
	s.mu.Unlock()
}

// agentStatus is written by the BackupZit agent (cmd/backupzit-agent/stick.go).
type agentStatus struct {
	Label       string `json:"label"`
	PairingCode string `json:"pairing_code"`
	State       string `json:"state"`
	Detail      string `json:"detail"`
}

func readAgentStatus() agentStatus {
	var a agentStatus
	if b, err := os.ReadFile(agentStatusPath); err == nil {
		_ = json.Unmarshal(b, &a)
	}
	if a.State == "" {
		a.State = "starting"
	}
	return a
}

func (s *stickState) view() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := readAgentStatus()
	kind := "customer"
	if s.tech {
		kind = "technician"
	}
	v := map[string]any{"configured": s.configured, "kind": kind, "label": s.cfg.Label, "stick_name": s.cfg.StickName,
		"pairing_code": a.PairingCode, "agent_state": a.State, "agent_detail": a.Detail, "maintenance": s.maint,
		"version": strings.TrimSpace(readFile(versionPath)), "network": currentNetwork(), "machine": machineName()}
	if s.tech && s.cfg.Technician != nil {
		v["technician"] = s.cfg.Technician.Name
		v["expires_at"] = s.cfg.ExpiresAt
	}
	return v
}

func readFile(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

func machineName() string {
	vendor := strings.TrimSpace(readFile("/sys/class/dmi/id/sys_vendor"))
	product := strings.TrimSpace(readFile("/sys/class/dmi/id/product_version"))
	name := strings.TrimSpace(readFile("/sys/class/dmi/id/product_name"))
	if vendor == "LENOVO" && product != "" { // Lenovo keeps the readable name here
		name = product
	}
	switch {
	case vendor == "" || strings.Contains(strings.ToLower(name), strings.ToLower(firstWord(vendor))):
		return name
	default:
		return strings.TrimSpace(titleVendor(vendor) + " " + name)
	}
}

func firstWord(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return s
}

func titleVendor(v string) string {
	switch strings.ToUpper(firstWord(v)) {
	case "LENOVO":
		return "Lenovo"
	case "HP", "HEWLETT-PACKARD":
		return "HP"
	case "DELL":
		return "Dell"
	case "FUJITSU":
		return "Fujitsu"
	}
	return v
}
