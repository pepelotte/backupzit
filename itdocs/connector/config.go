package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Config is /etc/backupzit-connector/config.json (mode 0600, owned by the
// connector's user). Secrets can also come from the environment, which
// overrides the file: BZC_PLATFORM_TOKEN, BZC_BACKUPZIT_TOKEN,
// BZC_B2_KEY_ID, BZC_B2_APP_KEY.
type Config struct {
	Platform struct {
		// URL of the platform's connector endpoint, e.g.
		// https://<project>.supabase.co/functions/v1/backupzit-connector
		URL   string `json:"url"`
		Token string `json:"token"`
	} `json:"platform"`
	// Workspace is the itdocs Workspace app (workspaceActions). Optional.
	Workspace struct {
		URL   string `json:"url"`   // https://itdocs.ai/api/public/backup
		Token string `json:"token"` // created on this server, also stored in the app
		// TechnicianActions opens the technicians' functions (technician
		// sticks, tools on the stick) for the Workspace app. Default off.
		TechnicianActions bool `json:"technician_actions"`
	} `json:"workspace"`
	BackupZit struct {
		URL         string `json:"url"`         // https://127.0.0.1:8443
		Token       string `json:"token"`       // API token of the user svc-connector
		Fingerprint string `json:"fingerprint"` // SHA256:… of the console certificate
	} `json:"backupzit"`
	B2 struct {
		// The provisioning key: may list buckets and create and delete
		// application keys. It never leaves this server.
		KeyID  string `json:"key_id"`
		AppKey string `json:"app_key"`
		// The shared bucket for all customers' backups (Object Lock on).
		Bucket string `json:"bucket"`
		// Days every backup file stays immutable (Object Lock).
		LockDays int `json:"lock_days"`
	} `json:"b2"`
	PollSeconds int `json:"poll_seconds"` // default 5
	// WorkspacePollSeconds: how often the Workspace app is asked for commands,
	// default 15. Somebody waits at the screen, so not much slower.
	WorkspacePollSeconds int `json:"workspace_poll_seconds"`
	StatusSeconds        int `json:"status_seconds"` // default 60
	RunDays              int `json:"run_days"`       // runs reported, default 90
	// TempDir holds downloads on their way to the platform.
	TempDir string `json:"temp_dir"`
	// DistDir holds the agent packages the console ships
	// (/usr/share/backupzit/dist); agent.installer takes them from there.
	DistDir string `json:"dist_dir"`
	// IDServer: confirmations by a customer admin with his second factor (key.show).
	IDServer struct {
		Issuer        string `json:"issuer"`         // https://login.itdocs.ai/realms/itdocs
		ConfirmClient string `json:"confirm_client"` // itdocs-confirm
	} `json:"id_server"`
	// StateDir keeps what must survive a restart (used confirmations); systemd sets
	// STATE_DIRECTORY (/var/lib/backupzit-connector).
	StateDir string `json:"state_dir"`
	// RestoreStick is the image the management agent writes to restore
	// sticks (stick.media). It holds no secret; restore.json comes separately.
	RestoreStick struct {
		ImageURL  string `json:"image_url"`
		SHA256    string `json:"sha256"`
		SizeBytes int64  `json:"size_bytes"`
	} `json:"restore_stick"`
}

func loadConfig(path string) (*Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s holds secrets and must not be readable by others (chmod 600)", path)
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	env := func(dst *string, name string) {
		if v := os.Getenv(name); v != "" {
			*dst = v
		}
	}
	env(&c.Platform.Token, "BZC_PLATFORM_TOKEN")
	env(&c.Workspace.Token, "BZC_WORKSPACE_TOKEN")
	env(&c.BackupZit.Token, "BZC_BACKUPZIT_TOKEN")
	env(&c.B2.KeyID, "BZC_B2_KEY_ID")
	env(&c.B2.AppKey, "BZC_B2_APP_KEY")
	if c.BackupZit.URL == "" {
		c.BackupZit.URL = "https://127.0.0.1:8443"
	}
	if c.PollSeconds <= 0 {
		c.PollSeconds = 5
	}
	if c.WorkspacePollSeconds <= 0 {
		c.WorkspacePollSeconds = 15
	}
	if c.StatusSeconds <= 0 {
		c.StatusSeconds = 60
	}
	if c.RunDays <= 0 {
		c.RunDays = 90
	}
	if c.B2.LockDays <= 0 {
		c.B2.LockDays = 30
	}
	if c.TempDir == "" {
		c.TempDir = os.TempDir()
	}
	if c.DistDir == "" {
		c.DistDir = "/usr/share/backupzit/dist"
	}
	if c.IDServer.Issuer == "" {
		c.IDServer.Issuer = "https://login.itdocs.ai/realms/itdocs"
	}
	if c.IDServer.ConfirmClient == "" {
		c.IDServer.ConfirmClient = "itdocs-confirm"
	}
	if c.StateDir == "" {
		c.StateDir = os.Getenv("STATE_DIRECTORY")
	}
	if c.StateDir == "" {
		c.StateDir = c.TempDir
	}
	return &c, c.validate()
}

func (c *Config) validate() error {
	var miss []string
	for name, v := range map[string]string{
		"platform.url": c.Platform.URL, "platform.token": c.Platform.Token,
		"backupzit.token": c.BackupZit.Token,
	} {
		if strings.TrimSpace(v) == "" {
			miss = append(miss, name)
		}
	}
	if len(miss) > 0 {
		return fmt.Errorf("missing in the configuration: %s", strings.Join(miss, ", "))
	}
	// The example configuration has explanations where secrets belong.
	for name, v := range map[string]string{"platform.token": c.Platform.Token, "backupzit.token": c.BackupZit.Token,
		"backupzit.fingerprint": c.BackupZit.Fingerprint, "b2.key_id": c.B2.KeyID, "b2.app_key": c.B2.AppKey} {
		if strings.ContainsAny(v, " …") {
			return fmt.Errorf("%s is not filled in yet (edit /etc/backupzit-connector/config.json)", name)
		}
	}
	if !strings.HasPrefix(c.Platform.URL, "https://") {
		return errors.New("platform.url must be https://")
	}
	if strings.HasPrefix(c.BackupZit.URL, "https://") && c.BackupZit.Fingerprint == "" {
		return errors.New("backupzit.fingerprint is required (journalctl -u backupzit-server | grep fingerprint)")
	}
	if c.Workspace.URL != "" {
		if !strings.HasPrefix(c.Workspace.URL, "https://") {
			return errors.New("workspace.url must be https://")
		}
		if len(strings.TrimSpace(c.Workspace.Token)) < 32 || strings.ContainsAny(c.Workspace.Token, " …") {
			return errors.New("workspace.token is missing or too short (at least 32 characters, e.g. openssl rand -hex 32)")
		}
	}
	if !strings.HasPrefix(c.IDServer.Issuer, "https://") {
		return errors.New("id_server.issuer must be https://")
	}
	if c.B2.LockDays > 3650 {
		return errors.New("b2.lock_days must be at most 3650")
	}
	return nil
}

// b2Ready tells whether customer storage can be provisioned.
func (c *Config) b2Ready() bool {
	return c.B2.KeyID != "" && c.B2.AppKey != "" && c.B2.Bucket != ""
}

func (c *Config) pollEvery() time.Duration   { return time.Duration(c.PollSeconds) * time.Second }
func (c *Config) statusEvery() time.Duration { return time.Duration(c.StatusSeconds) * time.Second }
