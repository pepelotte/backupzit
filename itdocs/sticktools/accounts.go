package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Local Windows accounts: read from the SAM hive (hivexsh) and changed
// with chntpw's tools (sampasswd, samusrgrp) or by editing the account's
// flags in its F value. Before the first change the SAM is copied to
// "IT DOCS Wartung" (mergeReg / backupSAM). Passwords are only cleared,
// never set: offline setting is not reliable on current Windows.

const (
	acbDisabled = 0x0001
	acbAutoLock = 0x0400
	ridAdmin    = 0x1f4
	ridGuest    = 0x1f5
	groupAdmins = 0x220
)

type account struct {
	RID          uint32   `json:"rid"`
	Name         string   `json:"name"`
	FullName     string   `json:"full_name"`
	Kind         string   `json:"kind"` // local | builtin | microsoft
	Microsoft    string   `json:"microsoft_account,omitempty"`
	Disabled     bool     `json:"disabled"`
	Locked       bool     `json:"locked"`
	Admin        bool     `json:"admin"`
	PasswordSet  bool     `json:"password_set"`
	LastLogon    string   `json:"last_logon,omitempty"`
	FailedLogons int      `json:"failed_logons"`
	Actions      []string `json:"actions"` // what makes sense for this account
}

func samPath(vol string) (string, error) {
	root, _, err := volPath(vol, "/")
	if err != nil {
		return "", err
	}
	p := ciPath(root, "Windows/System32/config/SAM")
	if p == "" {
		return "", errors.New("Auf diesem Laufwerk ist kein Windows mit Kontodatei (SAM)")
	}
	return p, nil
}

// sampasswd -l: rid:name:admin:acb:hashlen (hex numbers).
func parseSamList(out string) []account {
	l := []account{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), ":")
		if len(f) < 5 {
			continue
		}
		rid, err := strconv.ParseUint(f[0], 16, 32)
		if err != nil {
			continue
		}
		name := strings.Join(f[1:len(f)-3], ":")
		acb, _ := strconv.ParseUint(f[len(f)-2], 16, 32)
		hlen, _ := strconv.ParseUint(f[len(f)-1], 16, 32)
		a := account{RID: uint32(rid), Name: name, Admin: f[len(f)-3] == "1", Disabled: acb&acbDisabled != 0, Locked: acb&acbAutoLock != 0,
			PasswordSet: hlen > 4, Kind: "local"}
		if rid < 1000 {
			a.Kind = "builtin"
		}
		l = append(l, a)
	}
	return l
}

// userValues reads the values of one account's key.
func userValues(ctx context.Context, sam string, rid uint32) map[string][]byte {
	script := fmt.Sprintf("cd \\SAM\\Domains\\Account\\Users\\%08X\nlsval\n", rid)
	tmp, err := os.CreateTemp("", "itdocs-hivexsh-*")
	if err != nil {
		return nil
	}
	defer os.Remove(tmp.Name())
	_, _ = tmp.WriteString(script)
	tmp.Close()
	out, _ := exec.CommandContext(ctx, "hivexsh", "-f", tmp.Name(), sam).Output()
	vals := map[string][]byte{}
	for _, l := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(l, `"`) {
			continue
		}
		name, rest, ok := cutQuoted(l)
		if !ok || !strings.HasPrefix(rest, "=") {
			continue
		}
		_, b := hexType(rest[1:])
		vals[name] = b
	}
	return vals
}

func filetime(b []byte) string {
	if len(b) < 8 {
		return ""
	}
	ft := binary.LittleEndian.Uint64(b)
	if ft == 0 || ft == 0x7FFFFFFFFFFFFFFF {
		return ""
	}
	t := time.Unix(int64(ft/10000000)-11644473600, 0).UTC()
	return t.Format(time.RFC3339)
}

// vString reads one of the strings in an account's V value.
func vString(v []byte, entry int) string {
	o := entry * 12
	if len(v) < o+8 {
		return ""
	}
	off := int(binary.LittleEndian.Uint32(v[o:])) + 0xCC
	n := int(binary.LittleEndian.Uint32(v[o+4:]))
	if n <= 0 || off+n > len(v) {
		return ""
	}
	return utf16String(v[off : off+n])
}

func listAccounts(ctx context.Context, vol string) ([]account, error) {
	sam, err := samPath(vol)
	if err != nil {
		return nil, err
	}
	return listAccountsSAM(ctx, sam)
}

func listAccountsSAM(ctx context.Context, sam string) ([]account, error) {
	out, err := run(ctx, "sampasswd", "-l", sam)
	if err != nil {
		return nil, fmt.Errorf("Kontodatei nicht lesbar: %v", err)
	}
	accs := parseSamList(string(out))
	for i := range accs {
		a := &accs[i]
		vals := userValues(ctx, sam, a.RID)
		if f := vals["F"]; len(f) >= 0x44 {
			a.LastLogon = filetime(f[0x08:])
			a.FailedLogons = int(binary.LittleEndian.Uint16(f[0x40:]))
		}
		a.FullName = vString(vals["V"], 2)
		if ms := vals["InternetUserName"]; len(ms) > 0 {
			a.Kind, a.Microsoft = "microsoft", utf16String(ms)
		}
		a.Actions = accountActions(*a)
	}
	sort.SliceStable(accs, func(i, k int) bool {
		// people first, built-in accounts after
		if (accs[i].Kind == "builtin") != (accs[k].Kind == "builtin") {
			return accs[k].Kind == "builtin"
		}
		return strings.ToLower(accs[i].Name) < strings.ToLower(accs[k].Name)
	})
	return accs, nil
}

func accountActions(a account) []string {
	var l []string
	if a.Kind != "microsoft" && a.PasswordSet {
		l = append(l, "clear_password")
	}
	if a.Locked || a.FailedLogons > 0 {
		l = append(l, "unlock")
	}
	if a.Disabled {
		l = append(l, "enable")
	}
	if !a.Admin && a.RID != ridGuest {
		l = append(l, "add_admin")
	}
	if a.RID == ridAdmin && (a.Disabled || a.PasswordSet) {
		l = append(l, "enable_admin")
	}
	if l == nil {
		l = []string{}
	}
	return l
}

var accountActionText = map[string]string{
	"clear_password": "Passwort leeren",
	"unlock":         "Entsperren",
	"enable":         "Aktivieren",
	"add_admin":      "Zu Administratoren hinzufügen",
	"enable_admin":   "Eingebauten Administrator aktivieren und Passwort leeren",
}

func findAccount(ctx context.Context, vol string, rid uint32) (*account, error) {
	accs, err := listAccounts(ctx, vol)
	if err != nil {
		return nil, err
	}
	for i := range accs {
		if accs[i].RID == rid {
			return &accs[i], nil
		}
	}
	return nil, errors.New("Konto nicht gefunden")
}

// setFlags edits the account's F value: clear ACB bits and/or the count of
// failed logons.
func setFlags(ctx context.Context, merge func(string) error, sam string, rid uint32, clearACB uint16, resetFailed bool) error {
	f := userValues(ctx, sam, rid)["F"]
	if len(f) < 0x44 {
		return errors.New("Kontodaten unlesbar")
	}
	f = append([]byte(nil), f...)
	acb := binary.LittleEndian.Uint16(f[0x38:])
	binary.LittleEndian.PutUint16(f[0x38:], acb&^clearACB)
	if resetFailed {
		binary.LittleEndian.PutUint16(f[0x40:], 0)
	}
	hexs := make([]string, len(f))
	for i, b := range f {
		hexs[i] = fmt.Sprintf("%02x", b)
	}
	reg := fmt.Sprintf("[\\SAM\\Domains\\Account\\Users\\%08X]\r\n\"F\"=hex(3):%s\r\n\r\n", rid, strings.Join(hexs, ","))
	return merge(reg)
}

// backupSAM copies the SAM once per session before chntpw's tools change it.
func backupSAM(vol, sam string) error {
	if hiveBackedUp[sam] {
		return nil
	}
	root, _, err := volPath(vol, "/")
	if err != nil {
		return err
	}
	if err := backupOriginal(root, sam); err != nil {
		return fmt.Errorf("Sicherung der Kontodatei fehlgeschlagen: %v", err)
	}
	hiveBackedUp[sam] = true
	return nil
}

func samTool(ctx context.Context, name string, args ...string) error {
	if out, err := exec.CommandContext(ctx, name, args...).CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return fmt.Errorf("%s: %v %s", name, err, msg)
	}
	return nil
}

// changeAccount runs one action on one account.
func changeAccount(ctx context.Context, vol string, rid uint32, action string, dropHiber bool) (string, error) {
	a, err := findAccount(ctx, vol, rid)
	if err != nil {
		return "", err
	}
	allowed := false
	for _, x := range a.Actions {
		allowed = allowed || x == action
	}
	if !allowed {
		if action == "clear_password" && a.Kind == "microsoft" {
			return "", errors.New("Bei einem Microsoft-Konto liegt das Passwort bei Microsoft. Stattdessen den eingebauten Administrator aktivieren")
		}
		return "", fmt.Errorf("„%s“ passt nicht zu diesem Konto", accountActionText[action])
	}
	if err := makeWritable(ctx, vol, dropHiber); err != nil {
		return "", err
	}
	sam, err := samPath(vol)
	if err != nil {
		return "", err
	}
	if err := backupSAM(vol, sam); err != nil {
		return "", err
	}
	merge := func(reg string) error { return mergeReg(ctx, vol, sam, reg) }
	if err := applyAccount(ctx, sam, a, action, merge); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s: %s", a.Name, accountActionText[action]), nil
}

// applyAccount changes the SAM file for one action.
func applyAccount(ctx context.Context, sam string, a *account, action string, merge func(string) error) error {
	rid := a.RID
	r := fmt.Sprintf("0x%x", rid)
	switch action {
	case "clear_password":
		if err := samTool(ctx, "sampasswd", "-r", "-u", r, sam); err != nil {
			return err
		}
		if a.Locked || a.FailedLogons > 0 {
			if err := setFlags(ctx, merge, sam, rid, acbAutoLock, true); err != nil {
				return err
			}
		}
	case "unlock":
		if err := setFlags(ctx, merge, sam, rid, acbAutoLock, true); err != nil {
			return err
		}
	case "enable":
		if err := setFlags(ctx, merge, sam, rid, acbDisabled|acbAutoLock, true); err != nil {
			return err
		}
	case "add_admin":
		if err := samTool(ctx, "samusrgrp", "-a", "-u", r, "-g", fmt.Sprintf("0x%x", groupAdmins), sam); err != nil {
			return err
		}
	case "enable_admin":
		if a.PasswordSet {
			if err := samTool(ctx, "sampasswd", "-r", "-u", r, sam); err != nil {
				return err
			}
		}
		if err := setFlags(ctx, merge, sam, rid, acbDisabled|acbAutoLock, true); err != nil {
			return err
		}
	default:
		return errors.New("unbekannte Aktion")
	}
	return nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
