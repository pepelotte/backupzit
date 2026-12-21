package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/imaging"
)

// recoveryConfig is read from \backupzit\recovery.json on any drive (the
// boot USB/ISO), so recovery media can connect without typing.
type recoveryConfig struct {
	Server      string `json:"server"`
	Token       string `json:"token"`
	Fingerprint string `json:"fingerprint"`
	// Kind "itdocs-restore-stick": an itdocs restore stick (restore.json on
	// its RCONFIG partition) with its number and label.
	Kind    string `json:"kind,omitempty"`
	StickID string `json:"stick_id,omitempty"`
	Label   string `json:"label,omitempty"`
}

// restoreStick tells whether this is an itdocs restore stick.
func (c recoveryConfig) restoreStick() bool { return c.Kind == "itdocs-restore-stick" }

func findRecoveryConfig() (recoveryConfig, string) {
	var candidates []string
	if runtime.GOOS == "windows" {
		for d := 'C'; d <= 'Z'; d++ {
			candidates = append(candidates, string(d)+`:\backupzit\recovery.json`)
		}
	} else {
		// The Linux recovery ISO (live medium) and other mounted media.
		for _, pat := range []string{stickConfigPath, "/run/live/medium/backupzit/recovery.json", "/mnt/*/backupzit/recovery.json",
			"/media/*/backupzit/recovery.json", "/media/*/*/backupzit/recovery.json"} {
			m, _ := filepath.Glob(pat)
			candidates = append(candidates, m...)
		}
	}
	for _, p := range candidates {
		b, err := os.ReadFile(p) // #nosec G304 -- file named on the command line by the administrator
		if err != nil {
			continue
		}
		var c recoveryConfig
		if json.Unmarshal(b, &c) == nil && c.Server != "" {
			return c, p
		}
	}
	return recoveryConfig{}, ""
}

func prompt(in *bufio.Reader, q string) string {
	fmt.Print(q)
	s, _ := in.ReadString('\n')
	return strings.TrimSpace(s)
}

// cmdRecovery runs a temporary agent from recovery media (WinPE). It
// connects to the server, reports the local disks and executes restore
// runs until the machine is rebooted.
func cmdRecovery(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("recovery", flag.ExitOnError)
	c := recoveryConfig{}
	fs.StringVar(&c.Server, "server", "", "server URL")
	fs.StringVar(&c.Token, "token", "", "recovery/enrollment token")
	fs.StringVar(&c.Fingerprint, "fingerprint", "", "server certificate fingerprint")
	stick := fs.Bool("stick", false, "itdocs restore stick: wait for restore.json, never ask")
	_ = fs.Parse(args)
	if *stick {
		// The configuration partition may come up late; without restore.json
		// the stick was not written by the management agent.
		for {
			if fc, path := findRecoveryConfig(); path != "" && fc.restoreStick() {
				c = fc
				break
			}
			stickStatus(recoveryConfig{Kind: "itdocs-restore-stick"}, "", "no_config", "restore.json fehlt")
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
			}
		}
	}

	fmt.Println("==============================================")
	fmt.Println(" BackupZit recovery environment  " + version)
	fmt.Println("==============================================")
	if c.Server == "" {
		if fc, path := findRecoveryConfig(); path != "" {
			fmt.Println("using settings from", path)
			c = fc
		}
	}
	in := bufio.NewReader(os.Stdin)
	for c.Server == "" {
		c.Server = prompt(in, "Server address (e.g. https://192.168.1.10:8443): ")
	}
	if !strings.HasPrefix(c.Server, "https://") {
		c.Server = "https://" + c.Server
	}
	for c.Token == "" {
		c.Token = prompt(in, "Recovery code (Console > Recovery): ")
	}
	if c.Fingerprint == "" {
		fp, err := agent.FetchFingerprint(ctx, c.Server)
		if err != nil {
			return fmt.Errorf("cannot reach %s: %w", c.Server, err)
		}
		fmt.Println("The server presented this certificate fingerprint:")
		fmt.Println("  " + fp)
		if a := prompt(in, "Does it match the fingerprint shown in the console? [y/N]: "); !strings.EqualFold(a, "y") {
			return errors.New("fingerprint not confirmed")
		}
		c.Fingerprint = fp
	}

	var cfg *agent.Config
	var err error
	stickStatus(c, "", "connecting", "")
	for attempt := 1; ; attempt++ {
		cfg, err = agent.EnrollRecovery(ctx, c.Server, c.Token, c.Fingerprint, version)
		if err == nil {
			break
		}
		fmt.Printf("connecting to %s failed: %v\n", c.Server, err)
		if strings.Contains(err.Error(), "token") || strings.Contains(err.Error(), "fingerprint") {
			stickStatus(c, "", "refused", err.Error())
			return err
		}
		// A restore stick waits for a network as long as it takes (a cable
		// or a USB network adapter may come later).
		if attempt >= 30 && !c.restoreStick() {
			return err
		}
		stickStatus(c, "", "no_network", err.Error())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second): // network may still be starting
		}
	}
	host, _ := os.Hostname()
	fmt.Printf("connected to %s as %s\n\n", c.Server, host)
	if disks, err := imaging.ListDisks(); err == nil {
		fmt.Println("Local disks:")
		for _, d := range disks {
			fmt.Printf("  Disk %d: %s, %s, %d partitions\n", d.Number, d.Model, humanBytes(d.Size), len(d.Partitions))
		}
	}
	fmt.Println("\nWaiting for a restore started from the console. Keep this window open.")

	a := agent.New(cfg, slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})), version)
	a.VSS = false
	a.InventoryInterval = time.Minute
	if c.restoreStick() {
		code := pairingCode(cfg.AgentUUID)
		fmt.Println("Kennwort für die Wiederherstellung:", code)
		stickStatus(c, code, "connected", "")
		a.Facts = machineFacts
		a.Tools = stickToolsState
		a.HandleMessage = stickToolsMessage
		go measureLoop(ctx)
	}
	a.Run(ctx)
	return nil
}
