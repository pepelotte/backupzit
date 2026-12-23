package main

// The write protocol of a restore stick: every step of writing a stick, from
// the backup server (media handed out), the management platform (order sent,
// answer of the agent) and the management agent (download, write, check,
// restore.json, WINSETUP), in one list per stick. Both apps show it, so a
// failed write says where it stopped without reading three logs.
//
// Never in the protocol: config_b64, the enrollment code, tokens. Texts are
// cut and stripped of control characters.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	stickEventsMax     = 400 // per stick, oldest dropped
	stickEventsPerCall = 200
	stickTextMax       = 1000
	stickNoProgress    = 15 * time.Minute
)

type stickEvent struct {
	At      time.Time `json:"at"`
	WriteID string    `json:"write_id,omitempty"`
	Source  string    `json:"source"` // backup_server | platform | agent
	Step    string    `json:"step,omitempty"`
	Level   string    `json:"level"` // info | warning | error
	Code    string    `json:"code,omitempty"`
	Text    string    `json:"text"`
}

// stickSteps are the steps of writing a stick, in order. The agent and the
// platform name their steps with these ids (see the orders to both).
var stickSteps = map[string]bool{
	"media":  true, // backup server: image and restore.json handed out
	"order":  true, // platform: order sent to the management agent
	"accept": true, "download": true, "verify_download": true, "prepare_disk": true, "write_image": true,
	"verify_write": true, "find_partitions": true, "write_config": true, "set_label": true,
	"winsetup_partition": true, "winsetup_format": true, "winsetup_copy": true, "winsetup_manifest": true,
	"finish": true,
}

// stickLayout is how the image is built (packaging/restore-stick/build-image.sh).
// The management agent finds the partitions by these GPT names and types.
var stickLayout = map[string]any{
	"table": "gpt", "sector_size": 512,
	"partitions": []map[string]any{
		{"number": 1, "gpt_name": "RESTORE", "type_guid": "C12A7328-F81F-11D2-BA4B-00A0C93EC93B", "fs": "FAT32",
			"role": "system", "marker_file": ".itdocs-restore-stick",
			"note": "EFI system partition: Windows gives it no drive letter and Explorer does not show it"},
		{"number": 2, "gpt_name": "RCONFIG", "type_guid": "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7", "fs": "FAT16",
			"size_mib": 16, "role": "config", "config_file": "restore.json",
			"note": "the only partition Explorer shows; holds LIESMICH.txt and restore.json"},
	},
	"winsetup": map[string]any{"number": 3, "gpt_name": "WINSETUP", "type_guid": "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7",
		"fs": "NTFS", "label": "WINSETUP", "only_if": "winsetup = true"},
}

func newWriteID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func cleanText(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

func cleanID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) > 40 {
		s = s[:40]
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return ""
		}
	}
	return s
}

// addEvent appends to the stick's protocol and writes the same line to the
// journal (warnings and errors always, info only for the backup server's own
// steps and state changes, to keep the journal short).
func (c *connector) addEvent(k *stickRec, e stickEvent, journal bool) {
	if e.At.IsZero() || e.At.After(time.Now().Add(5*time.Minute)) {
		e.At = time.Now()
	}
	e.At = e.At.UTC()
	switch e.Source {
	case "backup_server", "platform", "agent":
	default:
		e.Source = "platform"
	}
	switch e.Level {
	case "info", "warning", "error":
	default:
		e.Level = "info"
	}
	e.Step, e.Code = cleanID(e.Step), cleanID(e.Code)
	e.Text = cleanText(e.Text, stickTextMax)
	if e.WriteID == "" {
		e.WriteID = k.WriteID
	}
	k.Events = append(k.Events, e)
	if n := len(k.Events) - stickEventsMax; n > 0 {
		k.Events = append([]stickEvent(nil), k.Events[n:]...)
	}
	if journal || e.Level != "info" {
		args := []any{"stick", k.ID, "write", e.WriteID, "source", e.Source, "step", e.Step, "code", e.Code, "text", e.Text}
		switch e.Level {
		case "error":
			c.log.Error("restore stick write", args...)
		case "warning":
			c.log.Warn("restore stick write", args...)
		default:
			c.log.Info("restore stick write", args...)
		}
	}
}

// eventsView: sorted by time (reports can arrive out of order), the last n.
func eventsView(ev []stickEvent, last int) []map[string]any {
	ev = append([]stickEvent(nil), ev...)
	sort.SliceStable(ev, func(a, b int) bool { return ev[a].At.Before(ev[b].At) })
	if last > 0 && len(ev) > last {
		ev = ev[len(ev)-last:]
	}
	out := make([]map[string]any, 0, len(ev))
	for _, e := range ev {
		m := map[string]any{"at": e.At.Format(time.RFC3339Nano), "write_id": e.WriteID, "source": e.Source,
			"step": e.Step, "level": e.Level, "code": e.Code, "text": e.Text}
		out = append(out, m)
	}
	return out
}

// actStickLog returns the whole protocol of a stick (the status shows the
// last 30 lines).
func actStickLog(ctx context.Context, c *connector, cmd Command) (any, error) {
	p, err := params[struct {
		StickID string `json:"stick_id"`
	}](cmd)
	if err != nil {
		return nil, err
	}
	c.rs.mu.Lock()
	defer c.rs.mu.Unlock()
	k, err := c.rs.stickFor(cmd, p.StickID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"stick_id": k.ID, "write_id": k.WriteID, "events": eventsView(k.Events, 0)}, nil
}

func orStr(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
