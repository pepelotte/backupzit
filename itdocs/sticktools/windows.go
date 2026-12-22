package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Repairs on a Windows that does not run: disk controller drivers, the
// attributes of partitions and disks. Every change of the registry is
// preceded by a copy of the hive (backupOriginal via setValue / mergeReg).

// windowsInstall is a Windows found on a partition.
type windowsInstall struct {
	Vol  string `json:"vol"` // device name of the partition, e.g. nvme0n1p3
	Name string `json:"name"`
	Disk int    `json:"disk"`
	Part int    `json:"partition"`
}

func windowsInstalls(ctx context.Context) ([]windowsInstall, error) {
	disks, err := inventory(ctx, false)
	if err != nil {
		return nil, err
	}
	out := []windowsInstall{}
	for _, d := range disks {
		if d.Stick {
			continue
		}
		for _, p := range d.Partitions {
			if p.Windows != "" {
				out = append(out, windowsInstall{Vol: filepath.Base(p.Path), Name: p.Windows, Disk: d.Number, Part: p.Number})
			}
		}
	}
	// Windows on a BitLocker partition the technician has unlocked.
	for _, b := range bitlockerVols(ctx) {
		if b.State == "unlocked" && b.Windows != "" {
			out = append(out, windowsInstall{Vol: b.Vol, Name: b.Windows + " (BitLocker)", Disk: b.Disk, Part: b.Partition})
		}
	}
	return out, nil
}

// controlSet returns e.g. "ControlSet001", the set Windows starts with.
func controlSet(ctx context.Context, hive string) (string, error) {
	cur, err := exec.CommandContext(ctx, "hivexget", hive, `\Select`, "Current").Output()
	if err != nil {
		return "", errors.New("Registry von Windows nicht lesbar")
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(cur)))
	if err != nil || n < 1 || n > 999 {
		return "", fmt.Errorf("unerwarteter Steuersatz %q", strings.TrimSpace(string(cur)))
	}
	return fmt.Sprintf("ControlSet%03d", n), nil
}

// mergeReg applies a .reg text to a hive file, after a copy of the hive.
func mergeReg(ctx context.Context, vol, hivePath, reg string) error {
	root, _, err := volPath(vol, "/")
	if err != nil {
		return err
	}
	if !hiveBackedUp[hivePath] {
		if err := backupOriginal(root, hivePath); err != nil {
			return fmt.Errorf("Sicherung der Registry fehlgeschlagen: %v", err)
		}
		hiveBackedUp[hivePath] = true
	}
	f, err := os.CreateTemp("", "itdocs-*.reg")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString("Windows Registry Editor Version 5.00\r\n\r\n" + withParents(reg)); err != nil {
		return err
	}
	f.Close()
	if _, err := run(ctx, "hivexregedit", "--merge", hivePath, f.Name()); err != nil {
		return fmt.Errorf("Registry nicht geändert: %v", err)
	}
	return nil
}

// bootStorageDrivers: as internal/imaging/drivers.go (disk controllers that
// ship with Windows or are common).
var bootStorageDrivers = []string{
	"storahci", "stornvme", "msahci", "pciide", "intelide", "atapi", "iaStorV", "iaStorAVC", "iaStorAC", "iaStorA",
	"LSI_SAS", "LSI_SAS2i", "LSI_SAS3i", "LSI_SSS", "megasas", "megasas2i", "megasas35i", "percsas2i", "percsas3i",
	"SmartPqi", "arcsas", "ADP80XX", "HpSAMD", "storvsc", "pvscsi", "vioscsi", "viostor", "VMSCSI",
}

type driverState struct {
	Name     string `json:"name"`
	Start    int    `json:"start"`
	Override bool   `json:"override"` // StartOverride keeps it off
	Boot     bool   `json:"boot"`     // starts at boot
}

// storageDrivers lists the disk controller drivers of a Windows.
func storageDrivers(ctx context.Context, vol string) ([]driverState, string, error) {
	root, _, err := volPath(vol, "/")
	if err != nil {
		return nil, "", err
	}
	hive := ciPath(root, "Windows/System32/config/SYSTEM")
	if hive == "" {
		return nil, "", errors.New("Auf diesem Laufwerk ist kein Windows")
	}
	cs, err := controlSet(ctx, hive)
	if err != nil {
		return nil, "", err
	}
	var out []driverState
	for _, name := range bootStorageDrivers {
		key := `\` + cs + `\Services\` + name
		start, err := exec.CommandContext(ctx, "hivexget", hive, key, "Start").Output()
		if err != nil {
			continue
		}
		n, _ := strconv.Atoi(strings.TrimSpace(string(start)))
		_, oerr := exec.CommandContext(ctx, "hivexget", hive, key+`\StartOverride`).Output()
		out = append(out, driverState{Name: name, Start: n, Override: oerr == nil, Boot: n == 0 && oerr != nil})
	}
	return out, hive, nil
}

// resetStorageDrivers lets Windows start on another disk controller (AHCI ↔
// RAID, NVMe, new hardware): Start=0 and no StartOverride for the drivers.
func resetStorageDrivers(ctx context.Context, j *Job, vol string, dropHiber bool) (any, error) {
	if err := makeWritable(ctx, vol, dropHiber); err != nil {
		return nil, err
	}
	drivers, hive, err := storageDrivers(ctx, vol)
	if err != nil {
		return nil, err
	}
	cs, _ := controlSet(ctx, hive)
	var reg strings.Builder
	var changed []string
	for _, d := range drivers {
		if d.Boot {
			continue
		}
		key := `\` + cs + `\Services\` + d.Name
		fmt.Fprintf(&reg, "[%s]\r\n\"Start\"=dword:00000000\r\n\r\n", key)
		if d.Override {
			fmt.Fprintf(&reg, "[-%s\\StartOverride]\r\n\r\n", key)
		}
		changed = append(changed, d.Name)
	}
	if len(changed) == 0 {
		j.logf("Alle Standardtreiber starten schon beim Systemstart")
		return map[string]any{"changed": []string{}}, nil
	}
	if err := mergeReg(ctx, vol, hive, reg.String()); err != nil {
		return nil, err
	}
	j.logf("Beim Systemstart eingeschaltet: %s", strings.Join(changed, ", "))
	return map[string]any{"changed": changed}, nil
}

// ---- attributes of partitions and disks

const (
	attrReadOnly = 60
	attrHidden   = 62
	attrNoLetter = 63
)

// partAttrs changes the GPT type and attributes of one partition.
// set/clear: efi_type, no_letter, hidden, readonly.
func partAttrs(ctx context.Context, d *Disk, p *Partition, set, clear []string) ([]string, error) {
	if d.Style != "gpt" {
		return nil, errors.New("Nur auf GPT-Platten")
	}
	bits := map[int]bool{}
	for _, a := range p.Attrs {
		switch a {
		case "readonly":
			bits[attrReadOnly] = true
		case "hidden":
			bits[attrHidden] = true
		case "no_letter":
			bits[attrNoLetter] = true
		}
	}
	required := false
	for _, a := range p.Attrs {
		if a == "required" {
			required = true
		}
	}
	var done []string
	efi := false
	for _, s := range set {
		switch s {
		case "efi_type":
			if p.FS != "fat32" {
				return nil, errors.New("Startpartition kann nur eine FAT32-Partition sein")
			}
			efi = true
		case "no_letter":
			bits[attrNoLetter] = true
		case "hidden":
			bits[attrHidden] = true
		case "readonly":
			bits[attrReadOnly] = true
		default:
			return nil, fmt.Errorf("unbekanntes Merkmal %q", s)
		}
		done = append(done, "+"+s)
	}
	for _, c := range clear {
		switch c {
		case "no_letter":
			delete(bits, attrNoLetter)
		case "hidden":
			delete(bits, attrHidden)
		case "readonly":
			delete(bits, attrReadOnly)
		default:
			return nil, fmt.Errorf("unbekanntes Merkmal %q", c)
		}
		done = append(done, "-"+c)
	}
	n := strconv.Itoa(p.Number)
	if efi {
		if _, err := run(ctx, "sfdisk", "--part-type", d.Path, n, "C12A7328-F81F-11D2-BA4B-00A0C93EC93B"); err != nil {
			return nil, err
		}
	}
	var list []string
	if required {
		list = append(list, "RequiredPartition")
	}
	var guidBits []string
	for _, b := range []int{attrReadOnly, attrHidden, attrNoLetter} {
		if bits[b] {
			guidBits = append(guidBits, strconv.Itoa(b))
		}
	}
	if len(guidBits) > 0 {
		list = append(list, "GUID:"+strings.Join(guidBits, ","))
	}
	if _, err := run(ctx, "sfdisk", "--part-attrs", d.Path, n, strings.Join(list, " ")); err != nil {
		return nil, err
	}
	_, _ = run(ctx, "partprobe", d.Path)
	return done, nil
}

// clearDiskFlags removes the "offline" and "read-only" flags that Windows
// keeps for disks in its registry (Partmgr\Attributes of each disk), and
// optionally sets the SAN policy to "all disks online".
func clearDiskFlags(ctx context.Context, j *Job, vol string, sanOnline, dropHiber bool) (any, error) {
	if err := makeWritable(ctx, vol, dropHiber); err != nil {
		return nil, err
	}
	root, _, err := volPath(vol, "/")
	if err != nil {
		return nil, err
	}
	hive := ciPath(root, "Windows/System32/config/SYSTEM")
	if hive == "" {
		return nil, errors.New("Auf diesem Laufwerk ist kein Windows")
	}
	cs, err := controlSet(ctx, hive)
	if err != nil {
		return nil, err
	}
	j.progress(-1, "Registry wird durchsucht …", 0)
	// No Enum key (never seen on a real Windows) means: no disk flags.
	out, _ := exec.CommandContext(ctx, "hivexregedit", "--export", hive, `\`+cs+`\Enum`).Output()
	keys := partmgrKeysWithAttributes(out)
	var reg strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&reg, "[%s]\r\n\"Attributes\"=-\r\n\r\n", k)
	}
	if sanOnline {
		fmt.Fprintf(&reg, "[\\%s\\Services\\partmgr\\Parameters]\r\n\"SanPolicy\"=dword:00000001\r\n\r\n", cs)
	}
	if reg.Len() == 0 {
		j.logf("Keine Platte ist in Windows als offline oder schreibgeschützt markiert")
		return map[string]any{"disks": 0}, nil
	}
	if err := mergeReg(ctx, vol, hive, reg.String()); err != nil {
		return nil, err
	}
	j.logf("Merkmale bei %d Platte(n) gelöscht", len(keys))
	if sanOnline {
		j.logf("Richtlinie: alle Platten online")
	}
	return map[string]any{"disks": len(keys)}, nil
}

// partmgrKeysWithAttributes finds "…\Device Parameters\Partmgr" keys with an
// "Attributes" value in hivexregedit's export (UTF-8 .reg text).
func partmgrKeysWithAttributes(export []byte) []string {
	var keys []string
	cur := ""
	sc := bufio.NewScanner(bytes.NewReader(export))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(l, "[") && strings.HasSuffix(l, "]") {
			cur = l[1 : len(l)-1]
			continue
		}
		if strings.HasSuffix(strings.ToLower(cur), `\device parameters\partmgr`) && strings.HasPrefix(l, `"Attributes"=`) {
			keys = append(keys, cur)
		}
	}
	return keys
}

// storageControllers lists the disk controllers of this computer (lspci).
func storageControllers(ctx context.Context) []string {
	out, err := run(ctx, "lspci", "-nn", "-d", "::01xx")
	if err != nil {
		return []string{}
	}
	var l []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if i := strings.Index(line, " "); i > 0 && line != "" {
			l = append(l, strings.TrimSpace(line[i:]))
		}
	}
	return l
}
