package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Disk and Partition are what the screens show: every disk with model,
// size and serial number, so source and target are never mixed up.
type Disk struct {
	Number     int          `json:"number"`
	Path       string       `json:"path"`
	Model      string       `json:"model"`
	Serial     string       `json:"serial"`
	Bus        string       `json:"bus"`
	Rotational bool         `json:"rotational"`
	Size       uint64       `json:"size_bytes"`
	Style      string       `json:"style"`
	Removable  bool         `json:"removable"`
	Stick      bool         `json:"stick"` // the restore stick itself: never a target
	Health     *Health      `json:"health"`
	Partitions []*Partition `json:"partitions"`
	SectorSize int          `json:"sector_size"`
}

type Partition struct {
	Number    int      `json:"number"`
	Path      string   `json:"path"`
	Offset    uint64   `json:"offset_bytes"`
	Size      uint64   `json:"size_bytes"`
	Kind      string   `json:"kind"` // efi | msr | windows | recovery | data | other
	FS        string   `json:"fs"`
	Label     string   `json:"label"`
	TypeGUID  string   `json:"type_guid"`
	Attrs     []string `json:"attributes"`
	Used      uint64   `json:"used_bytes"`
	BitLocker string   `json:"bitlocker"` // none | locked | unlocked
	Windows   string   `json:"windows,omitempty"`
	Readable  bool     `json:"readable"`
	Mount     string   `json:"mount,omitempty"`
	Letter    string   `json:"letter,omitempty"`
}

const (
	guidEFI      = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"
	guidMSR      = "e3c9e316-0b5c-4db8-817d-f92df00215ae"
	guidBasic    = "ebd0a0a2-b9e5-4433-87c0-68b6b72699c7"
	guidRecovery = "de94bba4-06d1-4d40-a16a-bfd50179d6ac"
)

type lsblkDev struct {
	Name     string     `json:"name"`
	Path     string     `json:"path"`
	Size     uint64     `json:"size"`
	Model    string     `json:"model"`
	Serial   string     `json:"serial"`
	Tran     string     `json:"tran"`
	Rota     bool       `json:"rota"`
	Type     string     `json:"type"`
	RM       bool       `json:"rm"`
	PTType   string     `json:"pttype"`
	FSType   string     `json:"fstype"`
	Label    string     `json:"label"`
	PartType string     `json:"parttype"`
	LogSec   int        `json:"log-sec"`
	Children []lsblkDev `json:"children"`
}

type sfdiskPart struct {
	Node  string `json:"node"`
	Start uint64 `json:"start"`
	Size  uint64 `json:"size"`
	Type  string `json:"type"`
	Attrs string `json:"attrs"`
}

// run executes a command and returns its standard output.
func run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return out, fmt.Errorf("%s: %v %s", name, err, msg)
	}
	return out, nil
}

// testLoops lists loop devices as disks (local tests only, ITDOCS_TEST_LOOPS=1).
var testLoops = os.Getenv("ITDOCS_TEST_LOOPS") == "1"

var (
	invMu    sync.Mutex
	invCache []*Disk
	invAt    time.Time
)

// inventory reads all disks; results are cached for a few seconds.
func inventory(ctx context.Context, fresh bool) ([]*Disk, error) {
	invMu.Lock()
	defer invMu.Unlock()
	if !fresh && invCache != nil && time.Since(invAt) < 5*time.Second {
		return invCache, nil
	}
	if f := os.Getenv("ITDOCS_FAKE_DISKS"); f != "" { // local UI tests without real disks
		return fakeInventory(ctx, f)
	}
	out, err := run(ctx, "lsblk", "-J", "-b", "-o", "NAME,PATH,SIZE,MODEL,SERIAL,TRAN,ROTA,TYPE,RM,PTTYPE,FSTYPE,LABEL,PARTTYPE,LOG-SEC")
	if err != nil {
		return nil, err
	}
	var l struct {
		Blockdevices []lsblkDev `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, err
	}
	stickDisk := findStickDisk(l.Blockdevices)
	disks := []*Disk{}
	for _, d := range l.Blockdevices {
		if (d.Type != "disk" && !(testLoops && d.Type == "loop" && len(d.Children) > 0)) || d.Size == 0 || strings.HasPrefix(d.Name, "zram") || strings.HasPrefix(d.Name, "nbd") || strings.HasSuffix(d.Name, "rpmb") || (strings.HasPrefix(d.Name, "mmcblk") && strings.Contains(d.Name, "boot")) {
			continue
		}
		disk := &Disk{Path: d.Path, Model: strings.TrimSpace(d.Model), Serial: strings.TrimSpace(d.Serial), Bus: busName(d),
			Rotational: d.Rota, Size: d.Size, Style: styleName(d.PTType), Removable: d.RM || d.Tran == "usb",
			Stick: d.Name == stickDisk, SectorSize: d.LogSec, Health: cachedHealth(d.Path), Partitions: []*Partition{}}
		if disk.SectorSize == 0 {
			disk.SectorSize = 512
		}
		if disk.Model == "" {
			disk.Model = "Unbekannte Platte"
			if disk.Bus == "virtual" || strings.HasPrefix(d.Name, "vd") {
				disk.Model = "Virtuelle Platte"
			}
		}
		parts := sfdiskParts(ctx, d.Path)
		for _, c := range d.Children {
			if c.Type != "part" {
				continue
			}
			p := &Partition{Path: c.Path, FS: fsName(c.FSType), Label: c.Label, TypeGUID: strings.ToLower(c.PartType), Size: c.Size}
			if sp, ok := parts[c.Path]; ok {
				p.Offset, p.Size = sp.Start*uint64(disk.SectorSize), sp.Size*uint64(disk.SectorSize)
				p.Attrs = attrNames(sp.Attrs)
				if p.TypeGUID == "" {
					p.TypeGUID = strings.ToLower(sp.Type)
				}
			}
			p.Number = partNumber(c.Name)
			p.Kind = partKind(p.TypeGUID, p.FS)
			p.BitLocker = "none"
			if c.FSType == "BitLocker" {
				p.BitLocker, p.FS = "locked", "bitlocker"
			}
			if !disk.Stick { // the stick's own partitions stay unmounted
				inspectPartition(ctx, p)
			}
			disk.Partitions = append(disk.Partitions, p)
		}
		sort.Slice(disk.Partitions, func(i, j int) bool { return disk.Partitions[i].Offset < disk.Partitions[j].Offset })
		disks = append(disks, disk)
	}
	// Numbers as the BackupZit agent counts them (all disks in name order,
	// the stick included), so the management tools and this screen mean
	// the same disk by the same number.
	names := make([]string, 0, len(disks))
	for _, d := range disks {
		names = append(names, filepath.Base(d.Path))
	}
	sort.Strings(names)
	for _, d := range disks {
		d.Number = sort.SearchStrings(names, filepath.Base(d.Path))
	}
	sort.SliceStable(disks, func(i, j int) bool { return diskOrder(disks[i]) < diskOrder(disks[j]) })
	invCache, invAt = disks, time.Now()
	return disks, nil
}

func diskOrder(d *Disk) string {
	rank := "2"
	switch {
	case d.Stick:
		rank = "9"
	case d.Bus == "nvme":
		rank = "0"
	case d.Bus == "sata" || d.Bus == "sas":
		rank = "1"
	case d.Bus == "usb":
		rank = "5"
	}
	return rank + d.Path
}

// findStickDisk returns the disk with the stick's RCONFIG partition.
func findStickDisk(devs []lsblkDev) string {
	for _, d := range devs {
		for _, c := range d.Children {
			if c.Label == "RCONFIG" {
				return d.Name
			}
		}
	}
	return ""
}

func busName(d lsblkDev) string {
	switch {
	case strings.HasPrefix(d.Name, "nvme"):
		return "nvme"
	case d.Tran == "sata" || d.Tran == "ata":
		return "sata"
	case d.Tran == "sas":
		return "sas"
	case d.Tran == "usb":
		return "usb"
	case strings.HasPrefix(d.Name, "mmcblk"):
		return "sd"
	case strings.HasPrefix(d.Name, "vd") || strings.HasPrefix(d.Name, "loop"):
		return "virtual"
	}
	return "other"
}

func styleName(pt string) string {
	switch pt {
	case "gpt":
		return "gpt"
	case "dos":
		return "mbr"
	}
	return "raw"
}

func fsName(t string) string {
	switch strings.ToLower(t) {
	case "ntfs":
		return "ntfs"
	case "vfat":
		return "fat32"
	case "exfat":
		return "exfat"
	case "":
		return ""
	}
	return strings.ToLower(t)
}

func partNumber(name string) int {
	i := len(name)
	for i > 0 && name[i-1] >= '0' && name[i-1] <= '9' {
		i--
	}
	n := 0
	fmt.Sscanf(name[i:], "%d", &n)
	return n
}

func partKind(guid, fs string) string {
	switch guid {
	case guidEFI, "0xef":
		return "efi"
	case guidMSR:
		return "msr"
	case guidRecovery, "0x27":
		return "recovery"
	}
	if fs == "ntfs" || fs == "bitlocker" {
		return "data" // becomes "windows" once Windows is found on it
	}
	if fs == "" {
		return "other"
	}
	return "data"
}

// attrNames maps sfdisk's attribute text to the names used in the app.
// GPT basic-data attributes: bit 60 read-only, 62 hidden, 63 no drive letter.
func attrNames(a string) []string {
	out := []string{}
	for _, f := range strings.Fields(a) {
		switch {
		case f == "RequiredPartition":
			out = append(out, "required")
		case strings.HasPrefix(f, "GUID:"):
			for _, b := range strings.Split(strings.TrimPrefix(f, "GUID:"), ",") {
				switch b {
				case "60":
					out = append(out, "readonly")
				case "62":
					out = append(out, "hidden")
				case "63":
					out = append(out, "no_letter")
				}
			}
		}
	}
	return out
}

func sfdiskParts(ctx context.Context, dev string) map[string]sfdiskPart {
	out, err := run(ctx, "sfdisk", "-J", dev)
	m := map[string]sfdiskPart{}
	if err != nil {
		return m
	}
	var j struct {
		PT struct {
			Partitions []sfdiskPart `json:"partitions"`
		} `json:"partitiontable"`
	}
	if json.Unmarshal(out, &j) == nil {
		for _, p := range j.PT.Partitions {
			m[p.Node] = p
		}
	}
	return m
}

// inspectPartition mounts readable Windows file systems read-only (for the
// used space, the Windows check and the explorer) under /mnt/itdocs.
func inspectPartition(ctx context.Context, p *Partition) {
	switch p.FS {
	case "ntfs", "fat32", "exfat":
	default:
		p.Readable = p.FS != "" && p.FS != "bitlocker"
		return
	}
	mp, err := mountRO(ctx, p.Path, p.FS)
	if err != nil {
		p.Readable = false
		return
	}
	p.Readable, p.Mount = true, mp
	var st syscall.Statfs_t
	if syscall.Statfs(mp, &st) == nil {
		p.Used = (st.Blocks - st.Bfree) * uint64(st.Bsize)
	}
	if w := windowsName(mp); w != "" {
		p.Windows, p.Kind = w, "windows"
	}
}

func mountDir(dev string) string { return "/mnt/itdocs/" + filepath.Base(dev) }

// mountRO mounts a partition read-only unless it is mounted already.
func mountRO(ctx context.Context, dev, fs string) (string, error) {
	mp := mountDir(dev)
	if isMounted(mp) {
		return mp, nil
	}
	if err := os.MkdirAll(mp, 0o755); err != nil {
		return "", err
	}
	var err error
	switch fs {
	case "ntfs":
		_, err = run(ctx, "ntfs-3g", "-o", "ro,windows_names", dev, mp)
	case "fat32":
		_, err = run(ctx, "mount", "-t", "vfat", "-o", "ro,utf8", dev, mp)
	default:
		_, err = run(ctx, "mount", "-o", "ro", dev, mp)
	}
	return mp, err
}

func isMounted(mp string) bool {
	b, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) > 1 && strings.ReplaceAll(f[1], `\040`, " ") == mp {
			return true
		}
	}
	return false
}

// windowsName reads the product name from the Windows registry, if any.
func windowsName(mp string) string {
	hive := ciPath(mp, "Windows/System32/config/SOFTWARE")
	if hive == "" {
		return ""
	}
	out, err := exec.Command("hivexget", hive, `\Microsoft\Windows NT\CurrentVersion`, "ProductName").Output()
	name := strings.TrimSpace(string(out))
	if err != nil || name == "" {
		return "Windows"
	}
	// Windows 11 still reports "Windows 10" here; the build number tells.
	if b, err := exec.Command("hivexget", hive, `\Microsoft\Windows NT\CurrentVersion`, "CurrentBuildNumber").Output(); err == nil {
		var build int
		fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &build)
		if build >= 22000 && strings.Contains(name, "Windows 10") {
			name = strings.Replace(name, "Windows 10", "Windows 11", 1)
		}
	}
	return name
}

// ciPath finds a path below root case-insensitively (NTFS keeps the case
// Windows used when creating the folder). Returns "" if it does not exist.
func ciPath(root, rel string) string {
	cur := root
	for _, part := range strings.Split(rel, "/") {
		ents, err := os.ReadDir(cur)
		if err != nil {
			return ""
		}
		found := ""
		for _, e := range ents {
			if strings.EqualFold(e.Name(), part) {
				found = e.Name()
				break
			}
		}
		if found == "" {
			return ""
		}
		cur = filepath.Join(cur, found)
	}
	return cur
}

func findDisk(disks []*Disk, n int) *Disk {
	for _, d := range disks {
		if d.Number == n {
			return d
		}
	}
	return nil
}

func fakeInventory(ctx context.Context, file string) ([]*Disk, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	disks := []*Disk{}
	if err := json.Unmarshal(b, &disks); err != nil {
		return nil, err
	}
	for _, d := range disks {
		if h := cachedHealth(d.Path); h != nil {
			d.Health = h
		}
		for _, p := range d.Partitions {
			inspectPartition(ctx, p)
		}
	}
	invCache, invAt = disks, time.Now()
	return disks, nil
}
