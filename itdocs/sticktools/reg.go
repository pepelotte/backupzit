package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// The registry of a Windows that is not running: its hive files, read with
// hivexsh and changed with hivexregedit. Before the first change of a hive
// in this session, the hive file is copied to "IT DOCS Wartung".

type hive struct {
	ID       string `json:"id"`   // SYSTEM, SOFTWARE, SAM, DEFAULT, user:<name>
	Name     string `json:"name"` // shown in the tree
	ReadOnly bool   `json:"read_only"`
	path     string
}

func hives(vol string) ([]hive, error) {
	root, _, err := volPath(vol, "/")
	if err != nil {
		return nil, err
	}
	out := []hive{}
	for _, h := range []struct{ id, name string }{{"SYSTEM", "SYSTEM"}, {"SOFTWARE", "SOFTWARE"}, {"SAM", "SAM (nur lesen)"}, {"DEFAULT", "DEFAULT"}} {
		if p := ciPath(root, "Windows/System32/config/"+h.id); p != "" {
			out = append(out, hive{ID: h.id, Name: h.name, ReadOnly: h.id == "SAM", path: p})
		}
	}
	users := ciPath(root, "Users")
	if users != "" {
		ents, _ := os.ReadDir(users)
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			if p := ciPath(filepath.Join(users, e.Name()), "NTUSER.DAT"); p != "" {
				out = append(out, hive{ID: "user:" + e.Name(), Name: "Benutzer: " + e.Name(), path: p})
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("Auf diesem Laufwerk ist kein Windows")
	}
	return out, nil
}

func findHive(vol, id string) (hive, error) {
	hs, err := hives(vol)
	if err != nil {
		return hive{}, err
	}
	for _, h := range hs {
		if h.ID == id {
			return h, nil
		}
	}
	return hive{}, errors.New("Registry-Datei nicht gefunden")
}

type regValue struct {
	Name    string `json:"name"`
	Type    string `json:"type"` // REG_SZ, REG_EXPAND_SZ, REG_DWORD, REG_QWORD, REG_MULTI_SZ, REG_BINARY, …
	Display string `json:"display"`
	Edit    string `json:"edit"` // value as text for the editor
}

// keyPath turns "ControlSet001/Services" into hivexsh's "\ControlSet001\Services".
func keyPath(p string) (string, error) {
	p = strings.Trim(strings.ReplaceAll(p, "/", `\`), `\`)
	if strings.ContainsAny(p, "\n\r") {
		return "", errors.New("ungültiger Schlüssel")
	}
	return `\` + p, nil
}

func readKey(ctx context.Context, vol, hiveID, path string) ([]string, []regValue, error) {
	h, err := findHive(vol, hiveID)
	if err != nil {
		return nil, nil, err
	}
	kp, err := keyPath(path)
	if err != nil {
		return nil, nil, err
	}
	script := fmt.Sprintf("cd %s\nls\nlsval\n", kp)
	tmp, err := os.CreateTemp("", "itdocs-hivexsh-*")
	if err != nil {
		return nil, nil, err
	}
	defer os.Remove(tmp.Name())
	_, _ = tmp.WriteString(script)
	tmp.Close()
	cmd := exec.CommandContext(ctx, "hivexsh", "-f", tmp.Name(), h.path)
	// Subkeys come as plain names, values as "name"=… lines.
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return nil, nil, errors.New("Schlüssel nicht gefunden")
	}
	keys := []string{}
	vals := []regValue{}
	for _, l := range strings.Split(string(out), "\n") {
		if l == "" {
			continue
		}
		if strings.HasPrefix(l, `"`) || strings.HasPrefix(l, "@=") {
			if v, ok := parseValueLine(l); ok {
				vals = append(vals, v)
			}
			continue
		}
		keys = append(keys, l)
	}
	if keys == nil {
		keys = []string{}
	}
	if vals == nil {
		vals = []regValue{}
	}
	return keys, vals, nil
}

// parseValueLine reads one line of hivexsh's lsval output.
func parseValueLine(l string) (regValue, bool) {
	var name, rest string
	if strings.HasPrefix(l, "@=") {
		name, rest = "(Standard)", l[2:]
	} else {
		n, r, ok := cutQuoted(l)
		if !ok || !strings.HasPrefix(r, "=") {
			return regValue{}, false
		}
		name, rest = n, r[1:]
	}
	v := regValue{Name: name}
	switch {
	case strings.HasPrefix(rest, `"`):
		s, _, _ := cutQuoted(rest)
		v.Type, v.Display, v.Edit = "REG_SZ", s, s
	case strings.HasPrefix(rest, `str(2):`):
		s, _, _ := cutQuoted(rest[7:])
		v.Type, v.Display, v.Edit = "REG_EXPAND_SZ", s, s
	case strings.HasPrefix(rest, "dword:"):
		n, _ := strconv.ParseUint(rest[6:], 16, 32)
		v.Type, v.Display, v.Edit = "REG_DWORD", fmt.Sprintf("%d (0x%08x)", n, n), strconv.FormatUint(n, 10)
	case strings.HasPrefix(rest, "qword:"):
		n, _ := strconv.ParseUint(strings.TrimPrefix(rest[6:], "0x"), 16, 64)
		v.Type, v.Display, v.Edit = "REG_QWORD", fmt.Sprintf("%d", n), strconv.FormatUint(n, 10)
	case strings.HasPrefix(rest, "hex"):
		typ, data := hexType(rest)
		v.Type = typ
		switch typ {
		case "REG_MULTI_SZ":
			parts := splitMulti(data)
			v.Display, v.Edit = strings.Join(parts, " · "), strings.Join(parts, "\n")
		case "REG_SZ", "REG_EXPAND_SZ":
			s := utf16String(data)
			v.Display, v.Edit = s, s
		case "REG_DWORD":
			if len(data) >= 4 {
				n := uint32(data[0]) | uint32(data[1])<<8 | uint32(data[2])<<16 | uint32(data[3])<<24
				v.Display, v.Edit = fmt.Sprintf("%d (0x%08x)", n, n), strconv.FormatUint(uint64(n), 10)
			}
		default:
			hex := make([]string, 0, len(data))
			for i, b := range data {
				if i >= 64 {
					hex = append(hex, "…")
					break
				}
				hex = append(hex, fmt.Sprintf("%02x", b))
			}
			v.Display = strings.Join(hex, " ")
		}
	default:
		v.Type, v.Display = "?", rest
	}
	return v, true
}

func cutQuoted(s string) (string, string, bool) {
	if !strings.HasPrefix(s, `"`) {
		return "", s, false
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			}
		case '"':
			return b.String(), s[i+1:], true
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String(), "", false
}

var regTypes = map[int]string{0: "REG_NONE", 1: "REG_SZ", 2: "REG_EXPAND_SZ", 3: "REG_BINARY", 4: "REG_DWORD", 7: "REG_MULTI_SZ", 11: "REG_QWORD"}

func hexType(rest string) (string, []byte) {
	typ := 3
	body := rest
	if strings.HasPrefix(rest, "hex(") {
		end := strings.Index(rest, ")")
		if end > 4 {
			n, err := strconv.ParseInt(rest[4:end], 16, 32)
			if err == nil {
				typ = int(n)
			}
			body = rest[end+1:]
		}
	} else {
		body = strings.TrimPrefix(rest, "hex")
	}
	body = strings.TrimPrefix(body, ":")
	var data []byte
	for _, h := range strings.Split(body, ",") {
		if b, err := strconv.ParseUint(strings.TrimSpace(h), 16, 8); err == nil {
			data = append(data, byte(b))
		}
	}
	name, ok := regTypes[typ]
	if !ok {
		name = fmt.Sprintf("Typ %d", typ)
	}
	return name, data
}

func utf16String(b []byte) string {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		c := uint16(b[i]) | uint16(b[i+1])<<8
		if c == 0 {
			break
		}
		u = append(u, c)
	}
	return string(utf16.Decode(u))
}

func splitMulti(b []byte) []string {
	var out []string
	var cur []uint16
	for i := 0; i+1 < len(b); i += 2 {
		c := uint16(b[i]) | uint16(b[i+1])<<8
		if c == 0 {
			if len(cur) == 0 {
				break
			}
			out = append(out, string(utf16.Decode(cur)))
			cur = nil
			continue
		}
		cur = append(cur, c)
	}
	return out
}

func utf16Hex(s string, multi bool) string {
	var u []uint16
	if multi {
		for _, p := range strings.Split(s, "\n") {
			if p = strings.TrimRight(p, "\r"); p != "" {
				u = append(u, utf16.Encode([]rune(p))...)
				u = append(u, 0)
			}
		}
		u = append(u, 0)
	} else {
		u = append(utf16.Encode([]rune(s)), 0)
	}
	parts := make([]string, 0, len(u)*2)
	for _, c := range u {
		parts = append(parts, fmt.Sprintf("%02x", c&0xff), fmt.Sprintf("%02x", c>>8))
	}
	return strings.Join(parts, ",")
}

// regLine builds the .reg line for one value; strings are always written
// as UTF-16 hex, so umlauts survive hivexregedit.
func regLine(name, typ, value string) (string, error) {
	var lhs string
	if name == "" || name == "(Standard)" {
		lhs = "@"
	} else {
		lhs = `"` + strings.ReplaceAll(strings.ReplaceAll(name, `\`, `\\`), `"`, `\"`) + `"`
	}
	switch typ {
	case "delete":
		return lhs + "=-", nil
	case "REG_SZ":
		return lhs + "=hex(1):" + utf16Hex(value, false), nil
	case "REG_EXPAND_SZ":
		return lhs + "=hex(2):" + utf16Hex(value, false), nil
	case "REG_MULTI_SZ":
		return lhs + "=hex(7):" + utf16Hex(value, true), nil
	case "REG_DWORD":
		n, err := parseNumber(value, 32)
		if err != nil {
			return "", err
		}
		return lhs + fmt.Sprintf("=dword:%08x", n), nil
	case "REG_QWORD":
		n, err := parseNumber(value, 64)
		if err != nil {
			return "", err
		}
		b := make([]string, 8)
		for i := range b {
			b[i] = fmt.Sprintf("%02x", byte(n>>(8*i)))
		}
		return lhs + "=hex(b):" + strings.Join(b, ","), nil
	}
	return "", errors.New("Dieser Typ lässt sich hier nicht bearbeiten")
}

func parseNumber(s string, bits int) (uint64, error) {
	s = strings.TrimSpace(s)
	base := 10
	if strings.HasPrefix(strings.ToLower(s), "0x") {
		s, base = s[2:], 16
	}
	n, err := strconv.ParseUint(s, base, bits)
	if err != nil {
		return 0, errors.New("keine gültige Zahl")
	}
	return n, nil
}

var hiveBackedUp = map[string]bool{}

// setValue changes (or deletes, typ "delete") one value; creates the key if needed.
func setValue(ctx context.Context, vol, hiveID, path, name, typ, value string, dropHiber bool) error {
	h, err := findHive(vol, hiveID)
	if err != nil {
		return err
	}
	if h.ReadOnly {
		return errors.New("Diese Registry-Datei ist nur zum Lesen")
	}
	if err := makeWritable(ctx, vol, dropHiber); err != nil {
		return err
	}
	h, err = findHive(vol, hiveID) // path is the same after the remount; read again to be safe
	if err != nil {
		return err
	}
	kp, err := keyPath(path)
	if err != nil {
		return err
	}
	line, err := regLine(name, typ, value)
	if err != nil {
		return err
	}
	if !hiveBackedUp[h.path] {
		root, _, _ := volPath(vol, "/")
		if err := backupOriginal(root, h.path); err != nil {
			return fmt.Errorf("Sicherung der Registry fehlgeschlagen: %v", err)
		}
		hiveBackedUp[h.path] = true
	}
	reg := fmt.Sprintf("Windows Registry Editor Version 5.00\r\n\r\n[%s]\r\n%s\r\n\r\n", kp, line)
	tmp, err := os.CreateTemp("", "itdocs-*.reg")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(reg); err != nil {
		return err
	}
	tmp.Close()
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if _, err := run(cctx, "hivexregedit", "--merge", h.path, tmp.Name()); err != nil {
		return fmt.Errorf("Registry nicht geändert: %v", err)
	}
	return nil
}
