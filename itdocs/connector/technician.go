package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Technician sticks: one per IT DOCS technician, for all customers, valid
// for 90 days. The connector signs what the stick needs to unlock its tools
// offline (itdocs/sticktools: signedText); the stick knows the public key.
// Their enrollment labels and store entries use techScope instead of a
// customer. A technician stick works for one customer at a time: the first
// customer that assigns it or starts something on it (until it restarts).

const (
	techScope    = "00000000-0000-4000-8000-00000000ffff"
	techValidity = 90 * 24 * time.Hour
)

var techNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,19}$`)

// stickSignText must stay identical to signedText in itdocs/sticktools.
func stickSignText(stickID, techID, techName, name, expires string) string {
	return strings.Join([]string{"itdocs-stick/v1", stickID, "technician", techID, techName, name, expires}, "\n")
}

// stickKey loads the signing key from the state directory, or creates it.
func stickKey(dir string) (ed25519.PrivateKey, error) {
	if dir == "" {
		return nil, errors.New("no state directory")
	}
	p := filepath.Join(dir, "stick-sign.key")
	if b, err := os.ReadFile(p); err == nil {
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("%s is damaged", p)
		}
		return ed25519.NewKeyFromSeed(seed), nil
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	if err := os.WriteFile(p, []byte(base64.StdEncoding.EncodeToString(seed)+"\n"), 0o600); err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// printStickKey prints the public key for packaging/restore-stick/stick-sign.pub.
func printStickKey(dir string) error {
	k, err := stickKey(dir)
	if err != nil {
		return err
	}
	fmt.Println(base64.StdEncoding.EncodeToString(k.Public().(ed25519.PublicKey)))
	return nil
}

func (c *connector) confirmStaff(ctx context.Context, cmd Command, token, action string, parts ...string) (*confirmClaims, error) {
	if c.confirm == nil || c.confirm.client == "" {
		return nil, fail("Die Bestätigung über den ID-Server ist am Backup-Server nicht eingerichtet")
	}
	cl, err := c.confirm.check(ctx, strings.TrimSpace(token), confirmNonce(action, parts...))
	if err != nil {
		c.log.Warn("confirmation refused", "action", action, "reason", err.Error())
		return nil, errConfirm
	}
	if !cl.isStaff() {
		c.log.Warn("confirmation refused: not an IT DOCS technician", "action", action, "user", cl.Sub, "email", cl.Email)
		return nil, fail("Bestätigen können nur Techniker von IT DOCS")
	}
	return cl, nil
}

func actTechStickCreate(ctx context.Context, c *connector, cmd Command) (any, error) {
	if !c.technicianAllowed(cmd) {
		return nil, &userError{errWorkspaceAction.Error()}
	}
	p, err := params[struct {
		Kind           string `json:"kind"`
		TechnicianID   string `json:"technician_id"`
		TechnicianName string `json:"technician_name"`
		Name           string `json:"name"`
		ConfirmToken   string `json:"confirm_token"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	p.TechnicianName, p.Name = strings.TrimSpace(p.TechnicianName), strings.TrimSpace(p.Name)
	if !uuidRe.MatchString(p.TechnicianID) || p.TechnicianName == "" || len(p.TechnicianName) > 80 || strings.ContainsAny(p.TechnicianName, "\n\r") {
		return nil, fail("Techniker fehlt")
	}
	if !techNameRe.MatchString(p.Name) {
		return nil, fail("Name des Sticks: bis 20 Zeichen, Buchstaben, Ziffern, Punkt, Bindestrich")
	}
	techID := strings.ToLower(p.TechnicianID)
	cl, err := c.confirmStaff(ctx, cmd, p.ConfirmToken, "backup.stick.technician", techID, p.Name)
	if err != nil {
		return nil, err
	}
	s := c.rs
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.st.Sticks {
		if k.Kind == "technician" && strings.EqualFold(k.Name, p.Name) && !k.Revoked && time.Now().Before(k.ExpiresAt) {
			return nil, fail("Es gibt schon einen gültigen Techniker-Stick %s", p.Name)
		}
	}
	s.st.NextStick[techScope]++
	n := s.st.NextStick[techScope]
	k := &stickRec{ID: newUUID(), CustomerID: techScope, Number: n, CreatedAt: time.Now().UTC(), CreatedBy: cl.Email,
		ExpiresAt: time.Now().UTC().Add(techValidity).Truncate(time.Second), Kind: "technician", TechnicianID: techID,
		TechnicianName: p.TechnicianName, Name: p.Name}
	s.st.Sticks = append(s.st.Sticks, k)
	if err := s.save(); err != nil {
		return nil, err
	}
	c.log.Info("technician stick created", "stick", k.ID, "name", k.Name, "technician", techID, "by", cl.Email)
	return map[string]any{"stick_id": k.ID, "number": n, "label": stickLabel(n), "expires_at": k.ExpiresAt.Format(time.RFC3339)}, nil
}

// actTechStickExtend starts another 90 days. The signed validity is on the
// stick itself, so the stick has to be written again afterwards.
func actTechStickExtend(ctx context.Context, c *connector, cmd Command, k *stickRec, token string) (any, error) {
	if !c.technicianAllowed(cmd) {
		return nil, &userError{errWorkspaceAction.Error()}
	}
	cl, err := c.confirmStaff(ctx, cmd, token, "backup.stick.extend", k.ID)
	if err != nil {
		return nil, err
	}
	c.rs.mu.Lock()
	defer c.rs.mu.Unlock()
	if k.Revoked {
		return nil, fail("Der Stick ist gesperrt. Bitte einen neuen Stick erstellen")
	}
	k.ExpiresAt = time.Now().UTC().Add(techValidity).Truncate(time.Second)
	c.log.Info("technician stick extended", "stick", k.ID, "until", k.ExpiresAt, "by", cl.Email)
	return map[string]any{"expires_at": k.ExpiresAt.Format(time.RFC3339), "rewrite": true}, c.rs.save()
}

// techStickConfig adds what a technician stick needs: its kind, technician
// and validity, signed.
func (c *connector) techStickConfig(conf map[string]any, k *stickRec) error {
	key, err := stickKey(c.cfg.StateDir)
	if err != nil {
		return fmt.Errorf("Signaturschlüssel für Techniker-Sticks fehlt: %v", err)
	}
	exp := k.ExpiresAt.UTC().Format(time.RFC3339)
	sig := ed25519.Sign(key, []byte(stickSignText(k.ID, k.TechnicianID, k.TechnicianName, k.Name, exp)))
	conf["customer_id"] = nil
	conf["stick_kind"], conf["stick_name"], conf["expires_at"] = "technician", k.Name, exp
	conf["technician"] = map[string]any{"id": k.TechnicianID, "name": k.TechnicianName}
	conf["sig"] = base64.StdEncoding.EncodeToString(sig)
	return nil
}

// ---- stick.assign: a free technician stick works for this customer now

func actStickAssign(ctx context.Context, c *connector, cmd Command) (any, error) {
	if !c.technicianAllowed(cmd) {
		return nil, &userError{errWorkspaceAction.Error()}
	}
	p, err := params[struct {
		AgentID      int64  `json:"agent_id"`
		ConfirmToken string `json:"confirm_token"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	if _, err := customerPrefix(cmd.CustomerID); err != nil {
		return nil, err
	}
	if cmd.fromWorkspace {
		// Opens the device to this customer's workspace: a technician's second
		// factor is needed, the management platform has none for this.
		if _, err := c.confirmStaff(ctx, cmd, p.ConfirmToken, "backup.stick.assign", cmd.CustomerID, strconv.FormatInt(p.AgentID, 10)); err != nil {
			return nil, err
		}
		ctx = context.WithValue(ctx, wsCtxKey{}, false) // confirmed: may bind
	}
	if _, err := c.restoreAgent(ctx, cmd.CustomerID, p.AgentID); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// bindTech assigns a technician stick's agent to a customer, unless it works
// for another one. The binding lives as long as the agent (until a restart).
func (c *connector) bindTech(agentID int64, customer string) error {
	c.techMu.Lock()
	defer c.techMu.Unlock()
	if c.techBind == nil {
		c.techBind = map[int64]string{}
	}
	if cur, ok := c.techBind[agentID]; ok && cur != customer {
		return fail("Der Stick wird gerade bei einem anderen Kunden verwendet")
	}
	c.techBind[agentID] = customer
	return nil
}

func (c *connector) techBinding(agentID int64) string {
	c.techMu.Lock()
	defer c.techMu.Unlock()
	return c.techBind[agentID]
}

// forgetTechBindings drops bindings of agents that are gone.
func (c *connector) forgetTechBindings(online map[int64]bool) {
	c.techMu.Lock()
	defer c.techMu.Unlock()
	for id := range c.techBind {
		if !online[id] {
			delete(c.techBind, id)
		}
	}
}

// ---- mesh.settings: the MeshCentral agent for the sticks of a customer

var sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

const maxMeshAgent = 20 << 20

var meshHTTP = &http.Client{Timeout: 2 * time.Minute}

func meshFile(dir, scope string) string {
	return filepath.Join(dir, "mesh", scope+".agent")
}

func actMeshSettings(ctx context.Context, c *connector, cmd Command) (any, error) {
	if cmd.fromWorkspace {
		return nil, &userError{errWorkspaceAction.Error()}
	}
	p, err := params[struct {
		Scope       string `json:"scope"`
		NetworkID   string `json:"network_id"`
		AgentURL    string `json:"agent_url"`
		AgentSHA256 string `json:"agent_sha256"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	scope := ""
	switch p.Scope {
	case "customer":
		if _, err := customerPrefix(cmd.CustomerID); err != nil {
			return nil, err
		}
		scope = strings.ToLower(cmd.CustomerID)
	case "technicians":
		scope = techScope
	default:
		return nil, fail("scope: customer oder technicians")
	}
	sum := strings.ToLower(p.AgentSHA256)
	if !sha256Re.MatchString(sum) || !strings.HasPrefix(p.AgentURL, "https://") {
		return nil, fail("agent_url (https) und agent_sha256 fehlen")
	}
	target := meshFile(c.cfg.StateDir, scope)
	if b, err := os.ReadFile(target); err == nil {
		h := sha256.Sum256(b)
		if hex.EncodeToString(h[:]) == sum {
			return map[string]any{}, nil // unchanged
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.AgentURL, nil)
	if err != nil {
		return nil, fail("agent_url ungültig")
	}
	resp, err := meshHTTP.Do(req)
	if err != nil {
		return nil, fail("Download des MeshCentral-Agenten fehlgeschlagen")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fail("Download des MeshCentral-Agenten: HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxMeshAgent+1))
	if err != nil || len(b) > maxMeshAgent || len(b) < 1000 {
		return nil, fail("MeshCentral-Agent unvollständig oder zu groß")
	}
	h := sha256.Sum256(b)
	if hex.EncodeToString(h[:]) != sum {
		return nil, fail("Prüfsumme des MeshCentral-Agenten passt nicht")
	}
	if len(b) < 4 || string(b[1:4]) != "ELF" {
		return nil, fail("Das ist kein Linux-Agent")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return nil, err
	}
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, target); err != nil {
		return nil, err
	}
	c.log.Info("MeshCentral agent for sticks stored", "scope", scope, "network", p.NetworkID, "bytes", len(b))
	return map[string]any{}, nil
}

// meshAgentB64 returns the stored MeshCentral agent for a stick's config.
func (c *connector) meshAgentB64(scope string) string {
	b, err := os.ReadFile(meshFile(c.cfg.StateDir, strings.ToLower(scope)))
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(b)
}

// meshHostname is the stick's name in MeshCentral (itdocs-stick-<Kennwort>),
// as packaging/restore-stick/itdocs-mesh sets it.
func meshHostname(code string) string {
	if code == "" {
		return ""
	}
	return "itdocs-stick-" + strings.ToLower(strings.ReplaceAll(code, "-", ""))
}
