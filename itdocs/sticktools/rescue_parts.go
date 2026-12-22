package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Data rescue, part 2: the source (a disk or an image) and finding lost
// partitions. Like TestDisk, the scan looks for NTFS, FAT32 and exFAT boot
// sectors and their backups everywhere on the source, and a partition whose
// boot sector is damaged is repaired from its backup.

type rescueSource struct {
	Disk  *int   `json:"disk"`
	Image string `json:"image"`
	// BitLocker: the opened (decrypted) partition, by device name.
	BitLocker string `json:"bitlocker,omitempty"`
	Offset    uint64 `json:"offset_bytes"` // one partition only (optional)
	Size      uint64 `json:"size_bytes"`
	Serial    string `json:"serial,omitempty"` // to find the disk again after a restart
}

type openedSource struct {
	Path  string // device or image file (whole)
	Size  uint64
	Label string
	Disk  *Disk
	Image *rescueImage
	Bad   [][2]uint64 // unreadable areas (from the image's mapfile)
}

func openSource(ctx context.Context, s rescueSource) (*openedSource, error) {
	if s.Image != "" {
		im, err := findImage(ctx, s.Image)
		if err != nil {
			return nil, err
		}
		o := &openedSource{Path: im.Path, Size: im.Size, Image: im, Label: "Abbild von " + strings.TrimSpace(im.Model+" · SN "+im.Serial)}
		if fi, err := os.Stat(im.Path); err == nil && uint64(fi.Size()) > o.Size {
			o.Size = uint64(fi.Size())
		}
		if m, err := readMapfile(strings.TrimSuffix(im.Path, ".img") + ".map"); err == nil {
			o.Bad = m.badRanges()
		}
		return o, nil
	}
	if s.BitLocker != "" {
		for _, b := range bitlockerVols(ctx) {
			if b.Dev == s.BitLocker && b.State == "unlocked" {
				fi, err := os.Stat(blFile(b.Dev))
				if err != nil {
					return nil, errors.New("BitLocker-Partition nicht mehr entsperrt")
				}
				return &openedSource{Path: blFile(b.Dev), Size: uint64(fi.Size()),
					Label: fmt.Sprintf("BitLocker entsperrt · Platte %d · Partition %d", b.Disk, b.Partition)}, nil
			}
		}
		return nil, errors.New("BitLocker-Partition ist nicht entsperrt. Bitte zuerst mit dem Wiederherstellungsschlüssel entsperren")
	}
	if s.Disk == nil {
		return nil, errors.New("Quelle fehlt")
	}
	disks, err := inventory(ctx, false)
	if err != nil {
		return nil, err
	}
	d := findDisk(disks, *s.Disk)
	if s.Serial != "" && (d == nil || d.Serial != s.Serial) {
		d = nil
		for _, x := range disks {
			if x.Serial == s.Serial {
				d = x
			}
		}
	}
	if d == nil || d.Stick {
		return nil, errors.New("Platte nicht gefunden")
	}
	return &openedSource{Path: d.Path, Size: d.Size, Disk: d, Label: diskLabel(d)}, nil
}

// view gives a read-only device for one area of the source.
func (o *openedSource) view(ctx context.Context, off, size uint64) (string, func(), error) {
	if off == 0 && (size == 0 || size >= o.Size) {
		return o.Path, func() {}, nil
	}
	if size == 0 || off+size > o.Size {
		size = o.Size - off
	}
	out, err := run(ctx, "losetup", "-r", "-f", "--show", "-o", strconv.FormatUint(off, 10), "--sizelimit", strconv.FormatUint(size, 10), o.Path)
	if err != nil {
		return "", nil, fmt.Errorf("Bereich nicht lesbar: %v", err)
	}
	loop := strings.TrimSpace(string(out))
	return loop, func() { _, _ = run(context.Background(), "losetup", "-d", loop) }, nil
}

// ---- boot sectors

type bootInfo struct {
	FS       string
	BPS      uint64 // bytes per sector
	Total    uint64 // partition size in bytes
	BackupAt uint64 // where the backup lies, relative to the start
	Backup   bool   // this sector is a backup (found by its position)
	Serial   string
}

// parseBoot recognises an NTFS, FAT32 or exFAT boot sector.
func parseBoot(s []byte) *bootInfo {
	if len(s) < 512 || s[510] != 0x55 || s[511] != 0xAA {
		return nil
	}
	le16 := func(o int) uint64 { return uint64(binary.LittleEndian.Uint16(s[o:])) }
	le32 := func(o int) uint64 { return uint64(binary.LittleEndian.Uint32(s[o:])) }
	le64 := func(o int) uint64 { return binary.LittleEndian.Uint64(s[o:]) }
	validBPS := func(b uint64) bool { return b == 512 || b == 1024 || b == 2048 || b == 4096 }
	switch {
	case bytes.Equal(s[3:11], []byte("NTFS    ")):
		bps := le16(0x0B)
		spc := uint64(s[0x0D])
		if spc > 0x80 {
			spc = 1 << (256 - spc)
		}
		total := le64(0x28)
		if !validBPS(bps) || spc == 0 || spc&(spc-1) != 0 || total == 0 {
			return nil
		}
		return &bootInfo{FS: "ntfs", BPS: bps, Total: (total + 1) * bps, BackupAt: total * bps, Serial: fmt.Sprintf("%016X", le64(0x48))}
	case bytes.Equal(s[3:11], []byte("EXFAT   ")):
		shift := uint(s[0x6C])
		if shift < 9 || shift > 12 {
			return nil
		}
		bps := uint64(1) << shift
		total := le64(0x48)
		if total == 0 {
			return nil
		}
		return &bootInfo{FS: "exfat", BPS: bps, Total: total * bps, BackupAt: 12 * bps, Serial: fmt.Sprintf("%08X", le32(0x64))}
	case bytes.Equal(s[0x52:0x5A], []byte("FAT32   ")):
		bps := le16(0x0B)
		total := le32(0x20)
		bk := le16(0x32)
		if !validBPS(bps) || s[0x0D] == 0 || total == 0 || le16(0x0E) == 0 {
			return nil
		}
		if bk == 0 || bk > 64 {
			bk = 6
		}
		return &bootInfo{FS: "fat32", BPS: bps, Total: total * bps, BackupAt: bk * bps, Serial: fmt.Sprintf("%08X", le32(0x43))}
	}
	return nil
}

// checkData looks behind the boot sector: the first MFT record of NTFS, or
// the first FAT entry of FAT32. exFAT is accepted as is.
func checkData(f io.ReaderAt, start uint64, boot []byte, bi *bootInfo) bool {
	le16 := func(o int) uint64 { return uint64(binary.LittleEndian.Uint16(boot[o:])) }
	buf := make([]byte, 4)
	switch bi.FS {
	case "ntfs":
		spc := uint64(boot[0x0D])
		if spc > 0x80 {
			spc = 1 << (256 - spc)
		}
		mft := binary.LittleEndian.Uint64(boot[0x30:]) * spc * bi.BPS
		if mft >= bi.Total {
			return false
		}
		_, err := f.ReadAt(buf, int64(start+mft))
		return err == nil && string(buf) == "FILE"
	case "fat32":
		res := le16(0x0E) * bi.BPS
		_, err := f.ReadAt(buf, int64(start+res))
		return err == nil && buf[0] == boot[0x15] && buf[1] == 0xFF && buf[2] == 0xFF
	}
	return true
}

type foundPart struct {
	Start    uint64 `json:"start_bytes"`
	Size     uint64 `json:"size_bytes"`
	FS       string `json:"fs"`
	Label    string `json:"label"`
	BootOK   bool   `json:"boot_ok"`
	BackupOK bool   `json:"backup_ok"`
	DataOK   bool   `json:"data_ok"`
	InTable  int    `json:"in_table"` // partition number, 0 = not in the table
	Overlaps int    `json:"overlaps"` // partition of the table it overlaps
	State    string `json:"state"`    // ok | repair_boot | add_entry | repair_both | leftover
	Text     string `json:"text"`
	Files    int    `json:"files"` // entries in the root folder (when readable)

	serial string
}

type tableEntry struct {
	Number int    `json:"number"`
	Start  uint64 `json:"start_bytes"`
	Size   uint64 `json:"size_bytes"`
	Type   string `json:"type"`
}

// partTable reads the partition table of a disk or an image file.
func partTable(ctx context.Context, path string) (string, []tableEntry) {
	out, err := run(ctx, "sfdisk", "-J", path)
	if err != nil {
		return "", nil
	}
	var j struct {
		PT struct {
			Label      string `json:"label"`
			SectorSize uint64 `json:"sectorsize"`
			Partitions []struct {
				Node  string `json:"node"`
				Start uint64 `json:"start"`
				Size  uint64 `json:"size"`
				Type  string `json:"type"`
			} `json:"partitions"`
		} `json:"partitiontable"`
	}
	if jsonUnmarshal(out, &j) != nil {
		return "", nil
	}
	ss := j.PT.SectorSize
	if ss == 0 {
		ss = 512
	}
	var t []tableEntry
	for _, p := range j.PT.Partitions {
		t = append(t, tableEntry{Number: partNumber(p.Node), Start: p.Start * ss, Size: p.Size * ss, Type: strings.ToLower(p.Type)})
	}
	return j.PT.Label, t
}

// scanPartitions reads the whole source once.
func scanPartitions(ctx context.Context, j *Job, o *openedSource) ([]*foundPart, error) {
	f, err := os.Open(o.Path)
	if err != nil {
		return nil, fmt.Errorf("Quelle nicht lesbar: %v", err)
	}
	defer f.Close()
	type hit struct {
		pos  uint64
		boot []byte
		bi   *bootInfo
	}
	var hits []hit
	const block = 4 << 20
	buf := make([]byte, block)
	start := time.Now()
	for pos := uint64(0); pos < o.Size; pos += block {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		n, err := f.ReadAt(buf, int64(pos))
		if err != nil && !errors.Is(err, io.EOF) {
			// unreadable block: try sector by sector is too slow on a bad disk; skip it
			if n == 0 {
				continue
			}
		}
		for s := 0; s+512 <= n; s += 512 {
			sec := buf[s : s+512]
			if sec[510] != 0x55 || sec[511] != 0xAA {
				continue
			}
			if bi := parseBoot(sec); bi != nil {
				hits = append(hits, hit{pos + uint64(s), append([]byte(nil), sec...), bi})
			}
		}
		if (pos/block)%16 == 0 {
			done := pos + block
			eta := 0
			if el := time.Since(start).Seconds(); el > 2 {
				eta = int(float64(o.Size-min64(done, o.Size)) / (float64(done) / el))
			}
			j.progress(int(min64(done, o.Size)*100/max64(o.Size, 1)), fmt.Sprintf("%s von %s gelesen · %d Startbereiche gefunden", gb(min64(done, o.Size), o.Size), gb(o.Size, o.Size), len(hits)), eta)
		}
	}
	// Pair primary boot sectors and backups into candidates.
	byKey := map[string]*foundPart{}
	var order []string
	add := func(startPos uint64, h hit, primary bool) {
		if startPos+h.bi.Total > o.Size+h.bi.BPS {
			return // would end behind the disk
		}
		key := fmt.Sprintf("%s@%d", h.bi.FS, startPos)
		c := byKey[key]
		if c == nil {
			c = &foundPart{Start: startPos, Size: h.bi.Total, FS: h.bi.FS, serial: h.bi.Serial}
			byKey[key] = c
			order = append(order, key)
		}
		if primary {
			c.BootOK = true
		} else {
			c.BackupOK = true
		}
		if !c.DataOK {
			c.DataOK = checkData(f, startPos, h.boot, h.bi)
		}
	}
	for _, h := range hits {
		// as a primary boot sector at its own position
		add(h.pos, h, true)
		// as the backup of a partition before it
		if h.pos >= h.bi.BackupAt {
			s := h.pos - h.bi.BackupAt
			// the backup and primary are the same sector content: only
			// count it as a backup if it is not the primary itself
			if s != h.pos {
				add(s, h, false)
			}
		}
	}
	// A "primary" found at a backup position is the backup of another
	// candidate: drop candidates without data behind them.
	var out []*foundPart
	for _, k := range order {
		c := byKey[k]
		if !c.DataOK {
			continue
		}
		// a primary is only real if the backup confirms it or data is behind it
		out = append(out, c)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Start < out[k].Start })
	return out, nil
}

// judge compares the candidates with the partition table.
func judge(ctx context.Context, o *openedSource, cands []*foundPart) []tableEntry {
	_, table := partTable(ctx, o.Path)
	for _, c := range cands {
		for _, t := range table {
			if t.Start == c.Start {
				c.InTable = t.Number
			} else if c.Start < t.Start+t.Size && t.Start < c.Start+c.Size && c.Overlaps == 0 {
				c.Overlaps = t.Number
			}
		}
	}
	// Overlapping candidates: the one in the table or with an intact boot
	// sector wins, the other is a leftover of an earlier layout.
	for _, c := range cands {
		for _, d := range cands {
			if c == d || !(c.Start < d.Start+d.Size && d.Start < c.Start+c.Size) {
				continue
			}
			switch {
			case d.Start <= c.Start && c.Start+c.Size <= d.Start+d.Size && d.Size > c.Size:
				// lies inside another one: a disk image file or a virtual disk
				c.State, c.Text = "leftover", "liegt in einer anderen Partition (z. B. eine Abbild-Datei), nicht wählen"
			case c.Start <= d.Start && d.Start+d.Size <= c.Start+c.Size && c.Size > d.Size:
				// c contains d: c stays
			case d.Start < c.Start && !c.BackupOK && c.InTable == 0:
				// starts inside d and has no backup at its end: data inside d
				c.State, c.Text = "leftover", "liegt in einer anderen Partition (z. B. eine Abbild-Datei), nicht wählen"
			case c.Start < d.Start && !d.BackupOK && d.InTable == 0:
				// the other one is data inside c: c stays
			case score(d) > score(c) || (score(d) == score(c) && d.Start < c.Start):
				c.State = "leftover"
			}
		}
	}
	for _, c := range cands {
		if c.State == "leftover" {
			if c.Text == "" {
				c.Text = "Rest einer früheren Einteilung, nicht wählen"
			}
			continue
		}
		switch {
		case c.InTable > 0 && c.BootOK:
			c.State, c.Text = "ok", "vorhanden, gut"
		case c.InTable > 0:
			c.State, c.Text = "repair_boot", "Startbereich beschädigt, Sicherung vorhanden: reparierbar"
		case c.Overlaps > 0:
			c.State, c.Text = "leftover", fmt.Sprintf("überlappt mit Partition %d, nicht wählen", c.Overlaps)
		case c.BootOK:
			c.State, c.Text = "add_entry", "fehlt in der Partitionstabelle: reparierbar"
		default:
			c.State, c.Text = "repair_both", "fehlt in der Tabelle, Startbereich beschädigt: reparierbar"
		}
		if c.State != "leftover" && c.BootOK {
			if dev, done, err := o.view(ctx, c.Start, c.Size); err == nil {
				if out, err := run(ctx, "blkid", "-p", "-o", "value", "-s", "LABEL", dev); err == nil {
					c.Label = strings.TrimSpace(string(out))
				}
				if out, err := run(ctx, "fls", dev); err == nil {
					for _, l := range strings.Split(string(out), "\n") {
						if strings.Contains(l, ":\t") && !strings.Contains(l, "$") {
							c.Files++
						}
					}
				}
				done()
			}
		}
	}
	return table
}

func score(c *foundPart) int {
	s := 0
	if c.InTable > 0 {
		s += 4
	}
	if c.BootOK {
		s += 2
	}
	if c.BackupOK {
		s++
	}
	return s
}

func runPartitionScan(ctx context.Context, j *Job, src rescueSource) (any, error) {
	o, err := openSource(ctx, src)
	if err != nil {
		return nil, err
	}
	j.logf("Partitionssuche auf %s", o.Label)
	cands, err := scanPartitions(ctx, j, o)
	if err != nil {
		return nil, err
	}
	table := judge(ctx, o, cands)
	if cands == nil {
		cands = []*foundPart{}
	}
	if table == nil {
		table = []tableEntry{}
	}
	return map[string]any{"source": src, "source_label": o.Label, "size_bytes": o.Size, "candidates": cands, "table": table,
		"bad_source": o.Disk != nil && o.Disk.Health != nil && o.Disk.Health.State != "ok" && o.Disk.Health.State != "unknown"}, nil
}

// ---- repair

type recoverRequest struct {
	Source rescueSource `json:"source"`
	Start  uint64       `json:"start_bytes"`
	FS     string       `json:"fs"`
}

// recoverPartition repairs one candidate: boot sector from its backup and,
// if missing, the entry in the partition table. The old values are saved
// first under /run/itdocs/ptbackup.
func recoverPartition(ctx context.Context, r recoverRequest) ([]string, error) {
	o, err := openSource(ctx, r.Source)
	if err != nil {
		return nil, err
	}
	return recoverPartitionPath(ctx, o, r)
}

func recoverPartitionPath(ctx context.Context, o *openedSource, r recoverRequest) ([]string, error) {
	if o.Disk == nil && o.Image == nil {
		return nil, errors.New("Partitionen wiederherstellen geht nur auf einer Platte oder einem Abbild")
	}
	if o.Disk != nil {
		if err := unmountDisk(ctx, o.Disk); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(o.Path, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("Quelle nicht beschreibbar: %v", err)
	}
	defer f.Close()
	sec := make([]byte, 512)
	if _, err := f.ReadAt(sec, int64(r.Start)); err != nil {
		return nil, err
	}
	bi := parseBoot(sec)
	bootOK := bi != nil && bi.FS == r.FS
	var backup []byte
	if !bootOK {
		// find the backup: NTFS at the end, FAT32 at sector 6, exFAT at 12
		backup, bi = findBackup(f, r.Start, r.FS, o.Size)
		if backup == nil {
			return nil, errors.New("Keine gültige Sicherung des Startbereichs gefunden")
		}
	}
	boot := sec
	if !bootOK {
		boot = backup
	}
	if !checkData(f, r.Start, boot, bi) {
		return nil, errors.New("Hinter dem Startbereich liegen keine passenden Daten. Partition wird nicht geändert")
	}
	_ = os.MkdirAll("/run/itdocs/ptbackup", 0o700)
	stamp := time.Now().Format("20060102-150405")
	base := filepath.Base(o.Path)
	var done []string
	label, table := partTable(ctx, o.Path)
	inTable := false
	for _, t := range table {
		if t.Start == r.Start {
			inTable = true
		} else if r.Start < t.Start+t.Size && t.Start < r.Start+bi.Total {
			return nil, fmt.Errorf("Die Partition überlappt mit Partition %d. Bitte zuerst prüfen, welche richtig ist", t.Number)
		}
	}
	if !bootOK {
		n := 1
		if r.FS == "exfat" {
			n = 12 // the whole boot region incl. checksum sector
		}
		n *= int(bi.BPS)
		old := make([]byte, n)
		_, _ = f.ReadAt(old, int64(r.Start))
		if err := os.WriteFile(fmt.Sprintf("/run/itdocs/ptbackup/%s-%s-boot-%d.bin", base, stamp, r.Start), old, 0o600); err != nil {
			return nil, err
		}
		region := make([]byte, n)
		if _, err := f.ReadAt(region, int64(r.Start+bi.BackupAt)); err != nil {
			return nil, err
		}
		if _, err := f.WriteAt(region, int64(r.Start)); err != nil {
			return nil, fmt.Errorf("Startbereich nicht geschrieben: %v", err)
		}
		done = append(done, "Startbereich aus der Sicherung wiederhergestellt")
	}
	_ = f.Sync()
	if !inTable {
		if label == "" {
			return nil, errors.New("Die Platte hat keine Partitionstabelle. Ein Eintrag wird nur in eine vorhandene Tabelle geschrieben")
		}
		if dump, err := run(ctx, "sfdisk", "-d", o.Path); err == nil {
			_ = os.WriteFile(fmt.Sprintf("/run/itdocs/ptbackup/%s-%s.sfdisk", base, stamp), dump, 0o600)
		}
		typ := guidBasic
		if label == "dos" {
			typ = map[string]string{"ntfs": "7", "exfat": "7", "fat32": "c"}[r.FS]
		}
		line := fmt.Sprintf("start=%d, size=%d, type=%s\n", r.Start/512, bi.Total/512, typ)
		cmd := runInput(ctx, line, "sfdisk", "--append", "--no-reread", "--no-tell-kernel", o.Path)
		if cmd != nil {
			return done, fmt.Errorf("Eintrag in der Partitionstabelle nicht geschrieben: %v", cmd)
		}
		if o.Disk != nil {
			_, _ = run(ctx, "partprobe", o.Path)
		}
		done = append(done, "Eintrag in der Partitionstabelle angelegt")
	}
	if r.FS == "ntfs" || r.FS == "fat32" {
		// the partition start in the boot sector must match its position
		if changed, err := setHiddenSectors(o.Path, r.Start, bi); err != nil {
			return done, err
		} else if changed {
			done = append(done, "Startposition im Startbereich angepasst")
		}
	}
	forgetInventory()
	if len(done) == 0 {
		done = append(done, "Nichts zu reparieren, die Partition ist in Ordnung")
	}
	return done, nil
}

func findBackup(f *os.File, start uint64, fs string, size uint64) ([]byte, *bootInfo) {
	try := func(pos uint64) ([]byte, *bootInfo) {
		b := make([]byte, 512)
		if _, err := f.ReadAt(b, int64(pos)); err != nil {
			return nil, nil
		}
		bi := parseBoot(b)
		if bi == nil || bi.FS != fs || pos-start != bi.BackupAt {
			return nil, nil
		}
		return b, bi
	}
	switch fs {
	case "fat32":
		for _, s := range []uint64{6, 12} {
			if b, bi := try(start + s*512); b != nil {
				return b, bi
			}
		}
	case "exfat":
		for _, bps := range []uint64{512, 4096} {
			if b, bi := try(start + 12*bps); b != nil {
				return b, bi
			}
		}
	case "ntfs":
		// The backup is the last sector of the partition. Without the boot
		// sector the size is unknown: search forward for a backup that points
		// back to this start.
		const block = 4 << 20
		buf := make([]byte, block)
		for pos := start + 512; pos < size; pos += block {
			n, _ := f.ReadAt(buf, int64(pos))
			for s := 0; s+512 <= n; s += 512 {
				sec := buf[s : s+512]
				if sec[510] != 0x55 || sec[511] != 0xAA || !bytes.Equal(sec[3:11], []byte("NTFS    ")) {
					continue
				}
				if bi := parseBoot(sec); bi != nil && pos+uint64(s)-start == bi.BackupAt {
					return append([]byte(nil), sec...), bi
				}
			}
			if n < block {
				break
			}
		}
	}
	return nil, nil
}

// setHiddenSectors writes the start sector into the boot sector (0x1C) and,
// for NTFS, the boot sector again into its backup place.
func setHiddenSectors(path string, start uint64, bi *bootInfo) (bool, error) {
	n := start / 512
	if n > 0xFFFFFFFF {
		return false, nil
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	bs := make([]byte, 512)
	if _, err := f.ReadAt(bs, int64(start)); err != nil {
		return false, err
	}
	if uint64(binary.LittleEndian.Uint32(bs[0x1C:])) == n {
		return false, nil
	}
	binary.LittleEndian.PutUint32(bs[0x1C:], uint32(n))
	if _, err := f.WriteAt(bs, int64(start)); err != nil {
		return false, err
	}
	if bi.FS == "ntfs" {
		if _, err := f.WriteAt(bs, int64(start+bi.BackupAt)); err != nil {
			return true, err
		}
	}
	return true, f.Sync()
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// runInput runs a command with text on its standard input.
func runInput(ctx context.Context, input, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		return fmt.Errorf("%v %s", err, msg)
	}
	return nil
}
