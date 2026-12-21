package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Windows-Start reparieren (UEFI): what "bcdboot C:\Windows /f UEFI" does,
// from Linux:
//  1. copy the boot files of this Windows (\Windows\Boot\EFI, Fonts,
//     Resources) to \EFI\Microsoft\Boot on the EFI system partition, and
//     bootmgfw.efi to \EFI\Boot\bootx64.efi (start without a firmware entry);
//  2. the boot configuration (BCD): an existing one is kept and its
//     partition references are corrected; without a usable one a new BCD is
//     built from \Windows\System32\config\BCD-Template;
//  3. a firmware entry "Windows Boot Manager", if the stick runs in UEFI mode
//     on this computer.
// The old BCD stays next to it as BCD.itdocs-<time>.

const (
	guidBootmgr      = "{9dea862c-5cdd-4e70-acc1-f32b344d4795}"
	guidGlobal       = "{7ea2e1ac-2e61-4728-aaa3-896d9d0a9f0e}"
	guidLoaderSettgs = "{6efb52bf-1766-41db-a6b3-0ee5eff72bd7}"
	guidMemdiag      = "{b2721d73-1db4-4c62-bf78-c548a880142d}"

	bcdTypeBootmgr  = 0x10100002
	bcdTypeOSLoader = 0x10200003
	bcdTypeResume   = 0x10200004
	bcdTypeMemdiag  = 0x10200005
)

// guidBytes turns "c4c61c51-3456-4733-96ad-ae760a41c392" into the 16 bytes
// as Windows stores a GUID (first three fields little endian).
func guidBytes(g string) ([]byte, error) {
	g = strings.Trim(strings.ToLower(g), "{}")
	h, err := hex.DecodeString(strings.ReplaceAll(g, "-", ""))
	if err != nil || len(h) != 16 {
		return nil, fmt.Errorf("ungültige GUID %q", g)
	}
	b := make([]byte, 16)
	b[0], b[1], b[2], b[3] = h[3], h[2], h[1], h[0]
	b[4], b[5] = h[5], h[4]
	b[6], b[7] = h[7], h[6]
	copy(b[8:], h[8:])
	return b, nil
}

// partitionDevice is the BCD device element for a GPT partition (88 bytes):
// 16 bytes zero, device type 6 (partition) at 0x10, size 0x48 at 0x18,
// partition GUID at 0x20, partition style 0 (GPT) at 0x34, disk GUID at 0x38.
func partitionDevice(partGUID, diskGUID string) ([]byte, error) {
	pg, err := guidBytes(partGUID)
	if err != nil {
		return nil, err
	}
	dg, err := guidBytes(diskGUID)
	if err != nil {
		return nil, err
	}
	b := make([]byte, 0x58)
	b[0x10] = 6
	b[0x18] = 0x48
	copy(b[0x20:], pg)
	copy(b[0x38:], dg)
	return b, nil
}

// isGPTPartitionDevice: a plain partition device on a GPT disk (not a
// ramdisk, "boot" or "locate" device).
func isGPTPartitionDevice(b []byte) bool {
	return len(b) == 0x58 && b[0x10] == 6 && b[0x18] == 0x48 && b[0x34] == 0
}

type gptIDs struct {
	Disk  string
	Parts map[int]string // partition number -> unique GUID
}

func readGPTIDs(ctx context.Context, dev string) (gptIDs, error) {
	out, err := run(ctx, "sfdisk", "-J", dev)
	if err != nil {
		return gptIDs{}, err
	}
	var j struct {
		PT struct {
			Label      string `json:"label"`
			ID         string `json:"id"`
			Partitions []struct {
				Node string `json:"node"`
				UUID string `json:"uuid"`
			} `json:"partitions"`
		} `json:"partitiontable"`
	}
	if err := json.Unmarshal(out, &j); err != nil || j.PT.Label != "gpt" {
		return gptIDs{}, errors.New("Die Platte hat keine GPT-Partitionstabelle (für UEFI nötig)")
	}
	ids := gptIDs{Disk: strings.ToLower(j.PT.ID), Parts: map[int]string{}}
	for _, p := range j.PT.Partitions {
		ids.Parts[partNumber(p.Node)] = strings.ToLower(p.UUID)
	}
	return ids, nil
}

// bcdObject is one object of a BCD store, read from hivexregedit's export.
type bcdObject struct {
	GUID     string
	Type     uint32
	Elements map[string][]byte // element id (e.g. "11000001") -> raw value
	EType    map[string]string // element id -> value type (hex(N))
}

func readBCD(ctx context.Context, path string) (map[string]*bcdObject, error) {
	out, err := exec.CommandContext(ctx, "hivexregedit", "--export", path, `\Objects`).Output()
	if err != nil {
		return nil, errors.New("BCD nicht lesbar")
	}
	objs := map[string]*bcdObject{}
	var cur *bcdObject
	curElem, inDesc := "", false
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(l, "[") {
			parts := strings.Split(strings.Trim(l, "[]"), `\`)
			// [\Objects\{guid}], [\Objects\{guid}\Description], [\Objects\{guid}\Elements\11000001]
			cur, curElem, inDesc = nil, "", false
			if len(parts) >= 3 && parts[1] == "Objects" {
				g := strings.ToLower(parts[2])
				if objs[g] == nil {
					objs[g] = &bcdObject{GUID: g, Elements: map[string][]byte{}, EType: map[string]string{}}
				}
				cur = objs[g]
				if len(parts) == 4 && parts[3] == "Description" {
					inDesc = true
				}
				if len(parts) == 5 && parts[3] == "Elements" {
					curElem = strings.ToLower(parts[4])
				}
			}
			continue
		}
		if cur == nil {
			continue
		}
		switch {
		case inDesc && strings.HasPrefix(l, `"Type"=dword:`):
			v, _ := strconv.ParseUint(strings.TrimPrefix(l, `"Type"=dword:`), 16, 32)
			cur.Type = uint32(v)
		case curElem != "" && strings.HasPrefix(l, `"Element"=`):
			typ, data := regExportValue(strings.TrimPrefix(l, `"Element"=`))
			cur.Elements[curElem], cur.EType[curElem] = data, typ
		}
	}
	return objs, nil
}

// regExportValue reads one value of a .reg export: hex(N):aa,bb or dword:….
func regExportValue(v string) (string, []byte) {
	if strings.HasPrefix(v, "dword:") {
		n, _ := strconv.ParseUint(v[6:], 16, 32)
		return "dword", []byte{byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)}
	}
	if !strings.HasPrefix(v, "hex") {
		return "?", nil
	}
	typ := "hex"
	if strings.HasPrefix(v, "hex(") {
		typ = v[:strings.Index(v, ")")+1]
	}
	body := v[strings.Index(v, ":")+1:]
	var data []byte
	for _, h := range strings.Split(body, ",") {
		if b, err := strconv.ParseUint(strings.TrimSpace(h), 16, 8); err == nil {
			data = append(data, byte(b))
		}
	}
	return typ, data
}

func hexList(b []byte) string {
	s := make([]string, len(b))
	for i, c := range b {
		s[i] = fmt.Sprintf("%02x", c)
	}
	return strings.Join(s, ",")
}

// bcdLine builds one element value line of a .reg file.
func bcdElem(obj, id string, value string) string {
	return fmt.Sprintf("[\\Objects\\%s\\Elements\\%s]\r\n\"Element\"=%s\r\n\r\n", obj, id, value)
}
func bcdDevice(b []byte) string  { return "hex(3):" + hexList(b) }
func bcdString(s string) string  { return "hex(1):" + utf16Hex(s, false) }
func bcdList(l ...string) string { return "hex(7):" + utf16Hex(strings.Join(l, "\n"), true) }
func bcdInt(n uint64) string {
	b := make([]byte, 8)
	for i := range b {
		b[i] = byte(n >> (8 * i))
	}
	return "hex(3):" + hexList(b)
}
func bcdBool(v bool) string {
	if v {
		return "hex(3):01"
	}
	return "hex(3):00"
}

type uefiRequest struct {
	WinVol    string `json:"win_vol"`
	EFIDisk   *int   `json:"efi_disk"`
	EFIPart   *int   `json:"efi_partition"`
	FormatEFI bool   `json:"format_efi"`
	BootEntry bool   `json:"boot_entry"`
	DropHiber bool   `json:"drop_hiber"`
	Locale    string `json:"locale"`
}

type uefiStep struct {
	Name  string `json:"name"`
	State string `json:"state"` // done | skipped | failed
	Text  string `json:"text,omitempty"`
}

// uefiPlan finds the partitions for the repair (also used for the check screen).
func uefiPlan(ctx context.Context, r uefiRequest) (*Disk, *Partition, *Disk, *Partition, error) {
	disks, err := inventory(ctx, true)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	var wd, ed *Disk
	var wp, ep *Partition
	for _, d := range disks {
		for _, p := range d.Partitions {
			if filepath.Base(p.Path) == r.WinVol {
				wd, wp = d, p
			}
		}
	}
	if wp == nil || wp.Windows == "" {
		return nil, nil, nil, nil, errors.New("Auf der gewählten Partition ist kein Windows")
	}
	if r.EFIDisk != nil && r.EFIPart != nil {
		if d := findDisk(disks, *r.EFIDisk); d != nil {
			for _, p := range d.Partitions {
				if p.Number == *r.EFIPart {
					ed, ep = d, p
				}
			}
		}
	} else {
		// The EFI partition on the Windows disk, else on any other disk.
		for _, d := range append([]*Disk{wd}, disks...) {
			if d.Stick || ep != nil {
				continue
			}
			for _, p := range d.Partitions {
				if p.Kind == "efi" {
					ed, ep = d, p
					break
				}
			}
		}
	}
	if ep == nil {
		return wd, wp, nil, nil, errors.New("Keine EFI-Startpartition gefunden. Bitte erst eine anlegen (Partitionen) oder eine Partition als EFI kennzeichnen")
	}
	if ed.Stick {
		return wd, wp, nil, nil, errors.New("Die Startpartition darf nicht auf dem Restore-Stick liegen")
	}
	return wd, wp, ed, ep, nil
}

func uefiRepair(ctx context.Context, j *Job, r uefiRequest) (any, error) {
	steps := []uefiStep{}
	add := func(name, state, text string) {
		steps = append(steps, uefiStep{name, state, text})
		j.setResult(map[string]any{"steps": steps})
		if text != "" {
			j.logf("%s: %s", name, text)
		} else {
			j.logf("%s", name)
		}
	}
	wd, wp, ed, ep, err := uefiPlan(ctx, r)
	if err != nil {
		return nil, err
	}
	winIDs, err := readGPTIDs(ctx, wd.Path)
	if err != nil {
		return nil, err
	}
	efiIDs, err := readGPTIDs(ctx, ed.Path)
	if err != nil {
		return nil, err
	}
	winRoot, _, err := volPath(filepath.Base(wp.Path), "/")
	if err != nil {
		return nil, err
	}
	bootSrc := ciPath(winRoot, "Windows/Boot/EFI")
	if bootSrc == "" || ciPath(bootSrc, "bootmgfw.efi") == "" {
		return nil, errors.New("In diesem Windows fehlen die Startdateien (\\Windows\\Boot\\EFI)")
	}

	// The EFI partition: FAT32, mounted writable.
	j.progress(10, "Startpartition wird eingebunden …", 0)
	efiMnt := "/mnt/itdocs-efi/" + filepath.Base(ep.Path)
	if isMounted(mountDir(ep.Path)) {
		_, _ = run(ctx, "umount", mountDir(ep.Path))
	}
	if r.FormatEFI {
		if _, err := run(ctx, "mkfs.vfat", "-F", "32", "-n", "SYSTEM", ep.Path); err != nil {
			return nil, fmt.Errorf("Startpartition nicht formatiert: %v", err)
		}
		add("Startpartition neu formatiert (FAT32)", "done", "")
	}
	_ = os.MkdirAll(efiMnt, 0o755)
	if !isMounted(efiMnt) {
		if _, err := run(ctx, "mount", "-t", "vfat", "-o", "rw,utf8", ep.Path, efiMnt); err != nil {
			return nil, errors.New("Startpartition nicht lesbar (kein FAT32). Mit „Startpartition neu formatieren“ erneut versuchen")
		}
	}
	defer func() { _, _ = run(context.Background(), "umount", efiMnt) }()

	// 1. Boot files.
	j.progress(25, "Startdateien werden kopiert …", 0)
	msBoot := filepath.Join(efiMnt, "EFI", "Microsoft", "Boot")
	if err := os.MkdirAll(msBoot, 0o755); err != nil {
		return nil, err
	}
	if _, err := run(ctx, "cp", "-r", bootSrc+"/.", msBoot+"/"); err != nil {
		return nil, fmt.Errorf("Startdateien nicht kopiert: %v", err)
	}
	for _, extra := range []string{"Fonts", "Resources"} {
		if src := ciPath(winRoot, "Windows/Boot/"+extra); src != "" {
			_ = os.MkdirAll(filepath.Join(msBoot, extra), 0o755)
			_, _ = run(ctx, "cp", "-r", src+"/.", filepath.Join(msBoot, extra)+"/")
		}
	}
	fallback := filepath.Join(efiMnt, "EFI", "Boot")
	_ = os.MkdirAll(fallback, 0o755)
	if _, err := run(ctx, "cp", filepath.Join(msBoot, "bootmgfw.efi"), filepath.Join(fallback, "bootx64.efi")); err != nil {
		return nil, fmt.Errorf("Ersatz-Start nicht angelegt: %v", err)
	}
	add("Startdateien kopiert", "done", "\\EFI\\Microsoft\\Boot und \\EFI\\Boot\\bootx64.efi")

	// 2. BCD.
	j.progress(55, "Startkonfiguration (BCD) …", 0)
	winDev, err := partitionDevice(winIDs.Parts[wp.Number], winIDs.Disk)
	if err != nil {
		return nil, err
	}
	efiDev, err := partitionDevice(efiIDs.Parts[ep.Number], efiIDs.Disk)
	if err != nil {
		return nil, err
	}
	bcd := ciPath(efiMnt, "EFI/Microsoft/Boot/BCD")
	how := ""
	if bcd != "" {
		backup := bcd + ".itdocs-" + time.Now().Format("20060102-150405")
		_, _ = run(ctx, "cp", bcd, backup)
		n, err := patchBCD(ctx, bcd, winDev, efiDev)
		switch {
		case err == nil && n > 0:
			how = fmt.Sprintf("vorhandene Startkonfiguration angepasst (%d Einträge), alte als %s", n, filepath.Base(backup))
		default:
			bcd = "" // not usable: build a new one
		}
	}
	if bcd == "" {
		tpl := ciPath(winRoot, "Windows/System32/config/BCD-Template")
		if tpl == "" {
			return nil, errors.New("Vorlage für die Startkonfiguration fehlt (BCD-Template)")
		}
		bcd = filepath.Join(msBoot, "BCD")
		if old := ciPath(msBoot, "BCD"); old != "" {
			_, _ = run(ctx, "cp", old, old+".itdocs-"+time.Now().Format("20060102-150405"))
			_ = os.Remove(old)
		}
		if _, err := run(ctx, "cp", tpl, bcd); err != nil {
			return nil, err
		}
		locale := r.Locale
		if locale == "" {
			locale = "de-DE"
		}
		if err := buildBCD(ctx, bcd, winDev, efiDev, wp.Windows, locale); err != nil {
			return nil, err
		}
		how = "neue Startkonfiguration aus der Vorlage von Windows erstellt"
	}
	add("Startkonfiguration (BCD)", "done", how)

	// 3. Firmware entry.
	j.progress(85, "Starteintrag im UEFI …", 0)
	switch {
	case !r.BootEntry:
		add("Starteintrag im UEFI", "skipped", "nicht gewünscht")
	case !isUEFIBoot():
		add("Starteintrag im UEFI", "skipped", "Stick läuft nicht im UEFI-Modus. Der Ersatz-Start bootx64.efi genügt")
	default:
		if err := firmwareEntry(ctx, ed, ep); err != nil {
			add("Starteintrag im UEFI", "failed", err.Error()+". Der Ersatz-Start bootx64.efi genügt meist")
		} else {
			add("Starteintrag im UEFI", "done", "„Windows Boot Manager“ steht an erster Stelle")
		}
	}
	_ = exec.Command("sync").Run()
	return map[string]any{"steps": steps, "windows": wp.Windows,
		"windows_partition": fmt.Sprintf("Platte %d · Partition %d", wd.Number, wp.Number),
		"efi_partition":     fmt.Sprintf("Platte %d · Partition %d", ed.Number, ep.Number)}, nil
}

func isUEFIBoot() bool {
	_, err := os.Stat("/sys/firmware/efi")
	return err == nil
}

// patchBCD points the existing entries at the right partitions: boot
// manager and memory test at the EFI partition, Windows loaders and resume
// at the Windows partition. Returns how many Windows loaders were set.
func patchBCD(ctx context.Context, bcd string, winDev, efiDev []byte) (int, error) {
	objs, err := readBCD(ctx, bcd)
	if err != nil {
		return 0, err
	}
	var reg strings.Builder
	loaders := 0
	for g, o := range objs {
		var dev []byte
		switch o.Type {
		case bcdTypeOSLoader, bcdTypeResume:
			dev = winDev
		case bcdTypeBootmgr, bcdTypeMemdiag:
			dev = efiDev
		default:
			continue
		}
		set := false
		for _, id := range []string{"11000001", "21000001"} {
			if b, ok := o.Elements[id]; ok && isGPTPartitionDevice(b) {
				reg.WriteString(bcdElem(g, id, bcdDevice(dev)))
				set = true
			}
		}
		if set && o.Type == bcdTypeOSLoader {
			loaders++
		}
	}
	if loaders == 0 {
		return 0, nil
	}
	if err := mergeBCD(ctx, bcd, reg.String()); err != nil {
		return 0, err
	}
	return loaders, nil
}

// buildBCD adds the boot manager settings and a new Windows loader to a
// copy of BCD-Template.
func buildBCD(ctx context.Context, bcd string, winDev, efiDev []byte, name, locale string) error {
	objs, _ := readBCD(ctx, bcd)
	loader := "{" + newID() + "}"
	var reg strings.Builder
	fmt.Fprintf(&reg, "[\\Objects\\%s\\Description]\r\n\"Type\"=dword:%08x\r\n\r\n", guidBootmgr, bcdTypeBootmgr)
	reg.WriteString(bcdElem(guidBootmgr, "11000001", bcdDevice(efiDev)))
	reg.WriteString(bcdElem(guidBootmgr, "12000002", bcdString(`\EFI\Microsoft\Boot\bootmgfw.efi`)))
	reg.WriteString(bcdElem(guidBootmgr, "12000004", bcdString("Windows Boot Manager")))
	reg.WriteString(bcdElem(guidBootmgr, "12000005", bcdString(locale)))
	reg.WriteString(bcdElem(guidBootmgr, "14000006", bcdList(guidGlobal)))
	reg.WriteString(bcdElem(guidBootmgr, "23000003", bcdString(loader)))
	reg.WriteString(bcdElem(guidBootmgr, "24000001", bcdList(loader)))
	reg.WriteString(bcdElem(guidBootmgr, "25000004", bcdInt(30)))
	if m, ok := objs[guidMemdiag]; ok && m.Type == bcdTypeMemdiag {
		reg.WriteString(bcdElem(guidBootmgr, "24000010", bcdList(guidMemdiag)))
		reg.WriteString(bcdElem(guidMemdiag, "11000001", bcdDevice(efiDev)))
		reg.WriteString(bcdElem(guidMemdiag, "12000002", bcdString(`\EFI\Microsoft\Boot\memtest.efi`)))
		reg.WriteString(bcdElem(guidMemdiag, "12000005", bcdString(locale)))
	}
	fmt.Fprintf(&reg, "[\\Objects\\%s\\Description]\r\n\"Type\"=dword:%08x\r\n\r\n", loader, bcdTypeOSLoader)
	reg.WriteString(bcdElem(loader, "11000001", bcdDevice(winDev)))
	reg.WriteString(bcdElem(loader, "12000002", bcdString(`\Windows\system32\winload.efi`)))
	reg.WriteString(bcdElem(loader, "12000004", bcdString(name)))
	reg.WriteString(bcdElem(loader, "12000005", bcdString(locale)))
	reg.WriteString(bcdElem(loader, "14000006", bcdList(guidLoaderSettgs)))
	reg.WriteString(bcdElem(loader, "16000060", bcdBool(true))) // isolatedcontext
	reg.WriteString(bcdElem(loader, "21000001", bcdDevice(winDev)))
	reg.WriteString(bcdElem(loader, "22000002", bcdString(`\Windows`)))
	reg.WriteString(bcdElem(loader, "250000c2", bcdInt(1))) // bootmenupolicy Standard
	return mergeBCD(ctx, bcd, reg.String())
}

// withParents puts empty sections for all parent keys in front, since
// hivexregedit only creates a key whose parent exists.
func withParents(reg string) string {
	seen := map[string]bool{}
	var pre strings.Builder
	for _, l := range strings.Split(reg, "\r\n") {
		if !strings.HasPrefix(l, "[\\") || !strings.HasSuffix(l, "]") {
			continue
		}
		parts := strings.Split(strings.Trim(l, "[]"), `\`)
		for i := 2; i < len(parts); i++ {
			k := strings.ToLower(strings.Join(parts[:i], `\`))
			if !seen[k] {
				seen[k] = true
				fmt.Fprintf(&pre, "[%s]\r\n\r\n", strings.Join(parts[:i], `\`))
			}
		}
	}
	return pre.String() + reg
}

func mergeBCD(ctx context.Context, bcd, reg string) error {
	reg = withParents(reg)
	f, err := os.CreateTemp("", "itdocs-bcd-*.reg")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString("Windows Registry Editor Version 5.00\r\n\r\n" + reg); err != nil {
		return err
	}
	f.Close()
	if _, err := run(ctx, "hivexregedit", "--merge", bcd, f.Name()); err != nil {
		return fmt.Errorf("Startkonfiguration nicht geschrieben: %v", err)
	}
	return nil
}

// firmwareEntry adds "Windows Boot Manager" to the UEFI boot entries (once)
// and puts it first.
func firmwareEntry(ctx context.Context, d *Disk, p *Partition) error {
	out, err := run(ctx, "efibootmgr")
	if err != nil {
		return errors.New("UEFI-Einträge nicht lesbar")
	}
	for _, l := range strings.Split(string(out), "\n") {
		if strings.Contains(l, "Windows Boot Manager") && strings.HasPrefix(l, "Boot") {
			num := strings.TrimSuffix(strings.Fields(l)[0][4:], "*")
			_, _ = run(ctx, "efibootmgr", "-b", num, "-B") // replaced by a fresh one for this disk
		}
	}
	if _, err := run(ctx, "efibootmgr", "-c", "-d", d.Path, "-p", strconv.Itoa(p.Number), "-L", "Windows Boot Manager",
		"-l", `\EFI\Microsoft\Boot\bootmgfw.efi`); err != nil {
		return errors.New("Starteintrag nicht angelegt")
	}
	return nil
}
