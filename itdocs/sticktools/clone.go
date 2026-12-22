package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Cloning: a whole disk or a single partition onto another disk. NTFS is
// copied block by block but only the used blocks (partclone), then resized
// to the new size. A smaller target works without touching the source: the
// source is shrunk inside a device-mapper snapshot whose changes stay in RAM.

const (
	mib        = 1 << 20
	gib        = 1 << 30
	gptReserve = 2 * mib // keep the last MiBs free for the backup GPT
)

func alignMiB(v uint64) uint64 { return (v + mib - 1) / mib * mib }
func floorMiB(v uint64) uint64 { return v / mib * mib }

// minNTFS is the smallest size ntfsresize can shrink a volume to, plus a
// margin (10 %, at least 1 GiB) so Windows can still start and update.
func minNTFS(ctx context.Context, dev string) (uint64, error) {
	// ntfsresize refuses volumes that are mounted writable.
	if mp := mountDir(dev); isMountedRW(mp) {
		if _, err := run(ctx, "umount", mp); err == nil {
			_, _ = mountRO(ctx, dev, "ntfs")
		}
	}
	out, _ := run(ctx, "ntfsresize", "--info", "--force", "--no-progress-bar", dev)
	m := regexp.MustCompile(`You might resize at (\d+) bytes`).FindSubmatch(out)
	if m == nil {
		return 0, errors.New("NTFS nicht auswertbar (ist Windows sauber heruntergefahren?)")
	}
	n, _ := strconv.ParseUint(string(m[1]), 10, 64)
	margin := n / 10
	if margin < gib {
		margin = gib
	}
	return alignMiB(n + margin), nil
}

// minPartSize: how small a partition may become.
func minPartSize(ctx context.Context, p *Partition) uint64 {
	if p.FS == "ntfs" {
		if n, err := minNTFS(ctx, p.Path); err == nil {
			if n > p.Size {
				return p.Size
			}
			return n
		}
	}
	return p.Size // FAT, exFAT, unknown: no shrinking
}

// unmountDisk releases every mount of the stick on this disk's partitions.
func unmountDisk(ctx context.Context, d *Disk) error {
	for _, p := range d.Partitions {
		for _, mp := range []string{mountDir(p.Path), "/mnt/itdocs-efi/" + filepath.Base(p.Path)} {
			if isMounted(mp) {
				if _, err := run(ctx, "umount", mp); err != nil {
					return fmt.Errorf("%s ist noch in Benutzung", p.Path)
				}
			}
		}
	}
	return nil
}

func forgetInventory() {
	invMu.Lock()
	invCache = nil
	invMu.Unlock()
}

// ---- copying one partition

var partcloneProgress = regexp.MustCompile(`Completed:\s*([0-9.]+)%`)

// copyFS copies the file system of src (size srcSize) to dst (size dstSize)
// and fits it to dstSize. report(fraction) reports progress 0..1.
func copyFS(ctx context.Context, j *Job, fs, src string, srcSize uint64, dst string, dstSize uint64, report func(float64)) error {
	switch fs {
	case "ntfs":
		from := src
		if dstSize < srcSize {
			snap, cleanup, err := shrunkSnapshot(ctx, j, src, srcSize, dstSize)
			if err != nil {
				return err
			}
			defer cleanup()
			from = snap
		}
		// -I: Windows may have been shut down with fast startup; -C: the
		// snapshot device is larger than the shrunk file system in it.
		if err := partclone(ctx, "partclone.ntfs", from, dst, from != src, report); err != nil {
			return err
		}
		// The backup boot sector at the end of the volume is not part of
		// what partclone copies: write it from the boot sector.
		if err := ntfsBackupBoot(dst); err != nil {
			return err
		}
		if dstSize > srcSize {
			if _, err := run(ctx, "ntfsresize", "--force", "--no-progress-bar", dst); err != nil {
				return fmt.Errorf("Vergrößern fehlgeschlagen: %v", err)
			}
		}
		// The copy sits at another place of the disk: the boot sector needs
		// the new position ("hidden sectors"), else Windows does not start.
		return fixHiddenSectors(dst)
	case "fat32", "", "exfat":
		if dstSize < srcSize {
			return errors.New("Diese Partition lässt sich nicht verkleinern (nur NTFS)")
		}
		if err := blockCopy(ctx, src, dst, srcSize, report); err != nil {
			return err
		}
		if fs == "fat32" {
			return fixHiddenSectors(dst)
		}
		return nil
	}
	return fmt.Errorf("Dateisystem %s wird nicht unterstützt", fs)
}

func partclone(ctx context.Context, tool, src, dst string, noSizeCheck bool, report func(float64)) error {
	logFile := fmt.Sprintf("/run/itdocs/partclone-%d.log", time.Now().UnixNano())
	args := []string{"-b", "-I", "-L", logFile, "-s", src, "-O", dst}
	if noSizeCheck {
		args = append([]string{"-C"}, args...)
	}
	defer os.Remove(logFile)
	cmd := exec.CommandContext(ctx, tool, args...)
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		return err
	}
	var last bytes.Buffer
	sc := bufio.NewScanner(stderr)
	sc.Split(scanCRLF)
	for sc.Scan() {
		l := sc.Text()
		if m := partcloneProgress.FindStringSubmatch(l); m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				report(v / 100)
			}
		} else if strings.TrimSpace(l) != "" {
			last.Reset()
			last.WriteString(l)
		}
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := strings.TrimSpace(last.String())
		if b, err := os.ReadFile(logFile); err == nil {
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			msg = strings.TrimSpace(lines[len(lines)-1])
		}
		return fmt.Errorf("Kopieren fehlgeschlagen: %s", msg)
	}
	return nil
}

// scanCRLF splits on \r and \n (partclone redraws its progress line with \r).
func scanCRLF(data []byte, atEOF bool) (int, []byte, error) {
	for i, b := range data {
		if b == '\n' || b == '\r' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// blockCopy copies n bytes from src to dst (small partitions without NTFS).
func blockCopy(ctx context.Context, src, dst string, n uint64, report func(float64)) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer out.Close()
	buf := make([]byte, 8*mib)
	for off := uint64(0); off < n; {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		k := uint64(len(buf))
		if n-off < k {
			k = n - off
		}
		if _, err := in.ReadAt(buf[:k], int64(off)); err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("Lesefehler bei %s: %v", gb(off, n), err)
		}
		if _, err := out.WriteAt(buf[:k], int64(off)); err != nil {
			return fmt.Errorf("Schreibfehler bei %s: %v", gb(off, n), err)
		}
		off += k
		report(float64(off) / float64(n))
	}
	return out.Sync()
}

// ntfsBackupBoot copies the boot sector of an NTFS volume to its backup
// place, the last sector of the partition (partclone does not copy it).
func ntfsBackupBoot(dev string) error {
	f, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	var bs [512]byte
	if _, err := f.ReadAt(bs[:], 0); err != nil || string(bs[3:7]) != "NTFS" {
		return nil
	}
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil || end < 1024 {
		return nil
	}
	if _, err := f.WriteAt(bs[:], end-512); err != nil {
		return fmt.Errorf("Sicherungskopie des Startbereichs nicht geschrieben: %v", err)
	}
	return f.Sync()
}

// fixHiddenSectors writes the partition's start sector into the boot sector
// of NTFS and FAT (offset 0x1C), as Windows expects it.
func fixHiddenSectors(dev string) error {
	name := filepath.Base(dev)
	start, err := os.ReadFile("/sys/class/block/" + name + "/start")
	if err != nil {
		return nil // not a partition (e.g. a snapshot): nothing to fix
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(start)), 10, 64)
	if err != nil || n > 0xFFFFFFFF {
		return nil
	}
	f, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	b := []byte{byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)}
	if _, err := f.WriteAt(b, 0x1C); err != nil {
		return err
	}
	// NTFS keeps a copy of the boot sector in the last sector of the partition.
	var bs [512]byte
	if _, err := f.ReadAt(bs[:], 0); err == nil && string(bs[3:7]) == "NTFS" {
		if end, err := f.Seek(0, io.SeekEnd); err == nil && end >= 1024 {
			_, _ = f.WriteAt(bs[:], end-512)
		}
	}
	return f.Sync()
}

var relocRe = regexp.MustCompile(`Needed relocations\s*:\s*\d+\s*\((\d+) MB\)`)

// shrunkSnapshot gives a device with the source's NTFS shrunk to size,
// without writing to the source: a device-mapper snapshot whose changes
// live in RAM.
func shrunkSnapshot(ctx context.Context, j *Job, src string, srcSize, size uint64) (string, func(), error) {
	var si syscall.Sysinfo_t
	_ = syscall.Sysinfo(&si)
	freeRAM := uint64(si.Freeram+si.Bufferram) * uint64(si.Unit)
	cowSize := freeRAM / 2
	if cowSize < 512*mib {
		return "", nil, errors.New("Zu wenig Arbeitsspeicher zum Verkleinern beim Kopieren")
	}
	_ = os.MkdirAll("/run/itdocs/cow", 0o700)
	cowFile := fmt.Sprintf("/run/itdocs/cow/%d", time.Now().UnixNano())
	if err := os.WriteFile(cowFile, nil, 0o600); err != nil {
		return "", nil, err
	}
	if err := os.Truncate(cowFile, int64(cowSize)); err != nil {
		return "", nil, err
	}
	out, err := run(ctx, "losetup", "-f", "--show", cowFile)
	if err != nil {
		os.Remove(cowFile)
		return "", nil, err
	}
	loop := strings.TrimSpace(string(out))
	name := fmt.Sprintf("itdocs-shrink-%d", time.Now().UnixNano()%1e9)
	cleanup := func() {
		_, _ = run(context.Background(), "dmsetup", "remove", "--retry", name)
		_, _ = run(context.Background(), "losetup", "-d", loop)
		_ = os.Remove(cowFile)
	}
	table := fmt.Sprintf("0 %d snapshot %s %s N 8", srcSize/512, src, loop)
	if _, err := run(ctx, "dmsetup", "create", name, "--table", table); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("Arbeitskopie nicht angelegt: %v", err)
	}
	snap := "/dev/mapper/" + name
	plan, _ := run(ctx, "ntfsresize", "--no-action", "--force", "--no-progress-bar", "-s", strconv.FormatUint(size, 10), snap)
	if m := relocRe.FindSubmatch(plan); m != nil {
		mb, _ := strconv.ParseUint(string(m[1]), 10, 64)
		if mb*mib*12/10 > cowSize {
			cleanup()
			return "", nil, fmt.Errorf("Für diese Größe müssten %d GB verschoben werden, der Arbeitsspeicher reicht dafür nicht. Bitte eine größere Zielgröße wählen oder Windows vorher verkleinern", mb/1000+1)
		}
	}
	j.progress(-1, "Windows-Partition wird in der Arbeitskopie verkleinert …", 0)
	if _, err := run(ctx, "ntfsresize", "--force", "--force", "--no-progress-bar", "-s", strconv.FormatUint(size, 10), snap); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("Verkleinern nicht möglich: %v", err)
	}
	return snap, cleanup, nil
}

// ---- the clone plan

type clonePart struct {
	Src    *Partition `json:"-"`
	Number int        `json:"number"`
	Name   string     `json:"name"`
	FS     string     `json:"fs"`
	From   uint64     `json:"source_size_bytes"`
	Offset uint64     `json:"offset_bytes"`
	Size   uint64     `json:"size_bytes"`
	Min    uint64     `json:"min_bytes"`
}

type cloneRequest struct {
	SrcDisk      int    `json:"source_disk"`
	SrcSerial    string `json:"source_serial"`
	SrcPartition int    `json:"source_partition"` // 0 = whole disk
	DstDisk      int    `json:"target_disk"`
	DstSerial    string `json:"target_serial"`
	Mode         string `json:"mode"` // whole | free | replace
	DstPartition int    `json:"target_partition"`
	Offset       uint64 `json:"offset_bytes"`
	Size         uint64 `json:"size_bytes"` // 0 = as large as possible (whole disk: Windows partition gets the rest)
	NewIDs       bool   `json:"new_ids"`
}

type clonePlan struct {
	Src, Dst  *Disk       `json:"-"`
	Parts     []clonePart `json:"partitions"`
	Summary   []string    `json:"summary"`
	Warnings  []string    `json:"warnings"`
	CopyBytes uint64      `json:"copy_bytes"`
	req       cloneRequest
}

func pickDisks(ctx context.Context, r cloneRequest) (*Disk, *Disk, error) {
	disks, err := inventory(ctx, true)
	if err != nil {
		return nil, nil, err
	}
	src, dst := findDisk(disks, r.SrcDisk), findDisk(disks, r.DstDisk)
	switch {
	case src == nil || dst == nil:
		return nil, nil, errors.New("Platte nicht gefunden. Bitte neu einlesen")
	case r.SrcSerial != "" && src.Serial != r.SrcSerial, r.DstSerial != "" && dst.Serial != r.DstSerial:
		return nil, nil, errors.New("Die Platten haben sich geändert. Bitte neu einlesen")
	case dst.Stick || src.Stick:
		return nil, nil, errors.New("Der Restore-Stick selbst kann nicht geklont werden")
	case src.Path == dst.Path || src.Number == dst.Number:
		// Decision IT DOCS 22.12.2026: never onto the source disk, also not
		// a single partition.
		return nil, nil, errors.New("Das Ziel muss eine andere Platte sein als die Quelle")
	}
	return src, dst, nil
}

func usedNTFS(ctx context.Context, p *Partition) uint64 {
	if p.Used > 0 {
		return p.Used
	}
	return p.Size
}

// planClone checks a clone request and works out the target layout.
func planClone(ctx context.Context, r cloneRequest) (*clonePlan, error) {
	src, dst, err := pickDisks(ctx, r)
	if err != nil {
		return nil, err
	}
	pl := &clonePlan{Src: src, Dst: dst, req: r, Summary: []string{}, Warnings: []string{}}
	if r.SrcPartition == 0 {
		if r.Mode != "whole" {
			return nil, errors.New("Eine ganze Platte geht nur auf eine ganze Platte")
		}
		return pl, planWholeDisk(ctx, pl)
	}
	var sp *Partition
	for _, p := range src.Partitions {
		if p.Number == r.SrcPartition {
			sp = p
		}
	}
	if sp == nil {
		return nil, errors.New("Partition nicht gefunden")
	}
	min := minPartSize(ctx, sp)
	size := r.Size
	if size == 0 {
		size = sp.Size
	}
	size = floorMiB(size)
	var offset, room uint64
	switch r.Mode {
	case "whole":
		offset, room = mib, floorMiB(dst.Size-gptReserve)-mib
	case "free":
		offset = alignMiB(r.Offset)
		room = freeRoomAt(dst, offset)
		if room == 0 {
			return nil, errors.New("An dieser Stelle ist kein freier Platz")
		}
	case "replace":
		var tp *Partition
		for _, p := range dst.Partitions {
			if p.Number == r.DstPartition {
				tp = p
			}
		}
		if tp == nil {
			return nil, errors.New("Ziel-Partition nicht gefunden")
		}
		if src.Path == dst.Path && tp.Number == sp.Number {
			return nil, errors.New("Quelle und Ziel sind dieselbe Partition")
		}
		offset = tp.Offset
		room = tp.Size + freeRoomAt(dst, tp.Offset+tp.Size)
		pl.Warnings = append(pl.Warnings, fmt.Sprintf("Partition %d auf %s wird überschrieben", tp.Number, dst.Model))
	default:
		return nil, errors.New("Art des Ziels fehlt")
	}
	if r.Size == 0 && r.Mode != "replace" {
		size = min64(room, max64(sp.Size, size))
	}
	if size > room {
		size = floorMiB(room)
	}
	if size < min {
		return nil, fmt.Errorf("Zu wenig Platz: mindestens %s nötig, frei sind %s", gb(min, min), gb(room, room))
	}
	pl.Parts = []clonePart{{Src: sp, Number: sp.Number, Name: partName(sp), FS: sp.FS, From: sp.Size, Offset: offset, Size: size, Min: min}}
	pl.CopyBytes = usedNTFS(ctx, sp)
	pl.Summary = append(pl.Summary, fmt.Sprintf("%s (%s) → %s auf Platte %d, %s", partName(sp), gb(sp.Size, sp.Size), gb(size, size), dst.Number, map[string]string{
		"whole": "ganze Platte wird gelöscht", "free": "in den freien Bereich", "replace": "ersetzt die Partition"}[r.Mode]))
	if r.Mode == "whole" {
		pl.Warnings = append(pl.Warnings, fmt.Sprintf("Alles auf %s wird gelöscht", dst.Model))
	}
	return pl, nil
}

func min64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}
func max64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

// freeRoomAt: free bytes from offset up to the next partition (or disk end).
func freeRoomAt(d *Disk, offset uint64) uint64 {
	end := floorMiB(d.Size - gptReserve)
	for _, p := range d.Partitions {
		if p.Offset < offset+mib && p.Offset+p.Size > offset {
			return 0 // inside a partition
		}
		if p.Offset >= offset && p.Offset < end {
			end = p.Offset
		}
	}
	if end <= offset {
		return 0
	}
	return end - offset
}

// partName for the summary (as the screens name partitions).
func partName(p *Partition) string {
	switch {
	case p.Kind == "efi":
		return "EFI-Startpartition"
	case p.Kind == "msr":
		return "MSR"
	case p.Kind == "recovery":
		return "Recovery"
	case p.Windows != "":
		return "Windows (" + p.Windows + ")"
	case p.Label != "":
		return p.Label
	}
	return fmt.Sprintf("Partition %d", p.Number)
}

// planWholeDisk: all partitions in the same order; the largest NTFS
// partition takes the difference in size, the others keep theirs.
func planWholeDisk(ctx context.Context, pl *clonePlan) error {
	src, dst := pl.Src, pl.Dst
	if src.Style != "gpt" {
		return errors.New("Ganze Platten klonen geht in dieser Fassung nur mit GPT (UEFI)")
	}
	if len(src.Partitions) == 0 {
		return errors.New("Die Quelle hat keine Partitionen")
	}
	flex := -1
	for i, p := range src.Partitions {
		if p.FS == "ntfs" && (flex < 0 || p.Size > src.Partitions[flex].Size) {
			flex = i
		}
	}
	var fixed uint64
	for i, p := range src.Partitions {
		if i != flex {
			fixed += alignMiB(p.Size)
		}
	}
	start := alignMiB(src.Partitions[0].Offset)
	if start < mib {
		start = mib
	}
	usable := floorMiB(dst.Size-gptReserve) - start
	if fixed >= usable {
		return errors.New("Die Zielplatte ist zu klein")
	}
	off := start
	for i, p := range src.Partitions {
		size := alignMiB(p.Size)
		min := size
		if i == flex {
			size = usable - fixed
			min = minPartSize(ctx, p)
			if pl.req.Size > 0 && pl.req.Size < size {
				size = floorMiB(max64(pl.req.Size, min))
			}
			if size < min {
				return fmt.Errorf("Die Zielplatte ist zu klein: %s braucht mindestens %s, Platz ist für %s", partName(p), gb(min, min), gb(size, size))
			}
		}
		pl.Parts = append(pl.Parts, clonePart{Src: p, Number: p.Number, Name: partName(p), FS: p.FS, From: p.Size, Offset: off, Size: size, Min: min})
		pl.CopyBytes += usedNTFS(ctx, p)
		line := fmt.Sprintf("%s: %s", partName(p), gb(p.Size, p.Size))
		if size != alignMiB(p.Size) {
			line += " → " + gb(size, size)
		}
		pl.Summary = append(pl.Summary, line)
		off += size
	}
	pl.Warnings = append(pl.Warnings, fmt.Sprintf("Alles auf %s (%s) wird gelöscht", dst.Model, gb(dst.Size, dst.Size)))
	return nil
}

// ---- running the clone

func runClone(ctx context.Context, j *Job, r cloneRequest) (any, error) {
	pl, err := planClone(ctx, r)
	if err != nil {
		return nil, err
	}
	src, dst := pl.Src, pl.Dst
	if err := unmountDisk(ctx, src); err != nil {
		return nil, err
	}
	if err := unmountDisk(ctx, dst); err != nil {
		return nil, err
	}
	backupTable(ctx, j, dst)
	j.progress(0, "Partitionen werden angelegt …", 0)
	type pair struct{ src, dst string }
	var pairs []pair
	oldDisk := ""
	if ids, err := readGPTIDs(ctx, src.Path); err == nil {
		oldDisk = ids.Disk
	}
	switch r.Mode {
	case "whole":
		var sc strings.Builder
		sc.WriteString("label: gpt\n")
		if !r.NewIDs && oldDisk != "" {
			fmt.Fprintf(&sc, "label-id: %s\n", oldDisk)
		}
		srcIDs, _ := readGPTIDs(ctx, src.Path)
		names := partNames(ctx, src.Path)
		for _, cp := range pl.Parts {
			fmt.Fprintf(&sc, "start=%d, size=%d, type=%s", cp.Offset/512, cp.Size/512, strings.ToUpper(cp.Src.TypeGUID))
			if n := names[cp.Number]; n != "" {
				fmt.Fprintf(&sc, ", name=%q", n)
			}
			if a := sfdiskAttrs(cp.Src.Attrs); a != "" {
				fmt.Fprintf(&sc, ", attrs=%q", a)
			}
			if !r.NewIDs && srcIDs.Parts[cp.Number] != "" {
				fmt.Fprintf(&sc, ", uuid=%s", srcIDs.Parts[cp.Number])
			}
			sc.WriteString("\n")
		}
		if _, err := run(ctx, "wipefs", "-a", dst.Path); err != nil {
			return nil, err
		}
		if err := sfdiskScript(ctx, dst.Path, sc.String()); err != nil {
			return nil, err
		}
		for i, cp := range pl.Parts {
			pairs = append(pairs, pair{cp.Src.Path, partDev(dst.Path, i+1)})
		}
	case "free", "replace":
		cp := pl.Parts[0]
		num := r.DstPartition
		line := fmt.Sprintf("start=%d, size=%d, type=%s\n", cp.Offset/512, cp.Size/512, strings.ToUpper(cp.Src.TypeGUID))
		if dst.Style != "gpt" {
			line = fmt.Sprintf("start=%d, size=%d, type=7\n", cp.Offset/512, cp.Size/512)
		}
		if r.Mode == "replace" {
			if err := sfdiskScript(ctx, dst.Path, line, "-N", strconv.Itoa(num)); err != nil {
				return nil, err
			}
		} else {
			before := map[int]bool{}
			for _, p := range dst.Partitions {
				before[p.Number] = true
			}
			if err := sfdiskScript(ctx, dst.Path, line, "--append"); err != nil {
				return nil, err
			}
			num = newPartNumber(ctx, dst.Path, before)
		}
		pairs = append(pairs, pair{cp.Src.Path, partDev(dst.Path, num)})
	}

	// Copy, weighted by the data of each partition.
	var total uint64
	for _, cp := range pl.Parts {
		total += max64(usedNTFS(ctx, cp.Src), 1)
	}
	var doneBytes uint64
	start := time.Now()
	for i, cp := range pl.Parts {
		if err := waitDev(pairs[i].dst); err != nil {
			return nil, err
		}
		weight := max64(usedNTFS(ctx, cp.Src), 1)
		j.logf("%s wird kopiert (%s)", cp.Name, gb(cp.Src.Size, cp.Src.Size))
		rep := func(f float64) {
			cur := doneBytes + uint64(f*float64(weight))
			el := time.Since(start).Seconds()
			eta := 0
			if cur > 0 {
				eta = int(el / float64(cur) * float64(total-cur))
			}
			j.progress(int(cur*100/total), fmt.Sprintf("%s wird kopiert · %s von %s", cp.Name, gb(cur, total), gb(total, total)), eta)
		}
		if err := copyFS(ctx, j, cp.FS, pairs[i].src, cp.Src.Size, pairs[i].dst, cp.Size, rep); err != nil {
			return nil, fmt.Errorf("%s: %v", cp.Name, err)
		}
		doneBytes += weight
	}
	j.progress(97, "Abschluss …", 0)
	if r.NewIDs && r.Mode == "whole" && r.SrcPartition == 0 {
		if err := fixClonedWindows(ctx, j, src, dst); err != nil {
			j.logf("Startkonfiguration nicht angepasst: %v. Bitte danach „Windows-Start reparieren“ ausführen", err)
		}
	}
	_ = exec.Command("sync").Run()
	_ = unmountDisk(ctx, dst)
	_, _ = run(ctx, "partprobe", dst.Path)
	forgetInventory()
	j.logf("Fertig: %d Partition(en) auf %s", len(pl.Parts), dst.Model)
	return map[string]any{"summary": pl.Summary}, nil
}

func partDev(disk string, n int) string {
	last := disk[len(disk)-1]
	if last >= '0' && last <= '9' {
		return fmt.Sprintf("%sp%d", disk, n)
	}
	return fmt.Sprintf("%s%d", disk, n)
}

func waitDev(dev string) error {
	for i := 0; i < 50; i++ {
		if _, err := os.Stat(dev); err == nil {
			return nil
		}
		_ = exec.Command("udevadm", "settle", "--timeout=2").Run()
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("%s erscheint nicht", dev)
}

func sfdiskScript(ctx context.Context, dev, script string, args ...string) error {
	a := append([]string{"--no-reread", "--no-tell-kernel", "-q"}, args...)
	a = append(a, dev)
	cmd := exec.CommandContext(ctx, "sfdisk", a...)
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("Partitionstabelle nicht geschrieben: %s", strings.TrimSpace(string(out)))
	}
	_, _ = run(ctx, "partprobe", dev)
	_ = exec.Command("udevadm", "settle", "--timeout=10").Run()
	return nil
}

func newPartNumber(ctx context.Context, dev string, before map[int]bool) int {
	out, _ := run(ctx, "sfdisk", "-J", dev)
	nums := []int{}
	for _, m := range regexp.MustCompile(`"node":\s*"[^"]*?(\d+)"`).FindAllSubmatch(out, -1) {
		n, _ := strconv.Atoi(string(m[1]))
		if !before[n] {
			nums = append(nums, n)
		}
	}
	sort.Ints(nums)
	if len(nums) == 0 {
		return 0
	}
	return nums[0]
}

func partNames(ctx context.Context, dev string) map[int]string {
	out, _ := run(ctx, "sfdisk", "-J", dev)
	names := map[int]string{}
	re := regexp.MustCompile(`"node":\s*"[^"]*?(\d+)"[^}]*?"name":\s*"((?:[^"\\]|\\.)*)"`)
	for _, m := range re.FindAllSubmatch(out, -1) {
		n, _ := strconv.Atoi(string(m[1]))
		names[n] = strings.ReplaceAll(string(m[2]), `\"`, `"`)
	}
	return names
}

func sfdiskAttrs(attrs []string) string {
	var l, bits []string
	for _, a := range attrs {
		switch a {
		case "required":
			l = append(l, "RequiredPartition")
		case "readonly":
			bits = append(bits, "60")
		case "hidden":
			bits = append(bits, "62")
		case "no_letter":
			bits = append(bits, "63")
		}
	}
	if len(bits) > 0 {
		l = append(l, "GUID:"+strings.Join(bits, ","))
	}
	return strings.Join(l, " ")
}

// backupTable keeps the target's old partition table in RAM and in the log.
func backupTable(ctx context.Context, j *Job, d *Disk) {
	out, err := run(ctx, "sfdisk", "-d", d.Path)
	if err != nil || len(out) == 0 {
		return
	}
	_ = os.MkdirAll("/run/itdocs/ptbackup", 0o700)
	p := fmt.Sprintf("/run/itdocs/ptbackup/%s-%s.sfdisk", filepath.Base(d.Path), time.Now().Format("20060102-150405"))
	if os.WriteFile(p, out, 0o600) == nil {
		j.logf("Alte Partitionstabelle gesichert (%s)", p)
	}
}

// fixClonedWindows: the copy has new partition IDs; the boot configuration
// and Windows' drive letters (MountedDevices) still name the old ones.
func fixClonedWindows(ctx context.Context, j *Job, src, dst *Disk) error {
	oldIDs, err := readGPTIDs(ctx, src.Path)
	if err != nil {
		return err
	}
	newIDs, err := readGPTIDs(ctx, dst.Path)
	if err != nil {
		return err
	}
	repl := map[string][]byte{} // old GUID bytes -> new GUID bytes
	add := func(o, n string) {
		ob, e1 := guidBytes(o)
		nb, e2 := guidBytes(n)
		if e1 == nil && e2 == nil {
			repl[string(ob)] = nb
		}
	}
	add(oldIDs.Disk, newIDs.Disk)
	// whole-disk clone: the n-th partition of the source is the n-th of the copy
	srcNums := make([]int, 0, len(oldIDs.Parts))
	for n := range oldIDs.Parts {
		srcNums = append(srcNums, n)
	}
	sort.Ints(srcNums)
	for i, n := range srcNums {
		if nu, ok := newIDs.Parts[i+1]; ok {
			add(oldIDs.Parts[n], nu)
		}
	}
	forgetInventory()
	disks, err := inventory(ctx, true)
	if err != nil {
		return err
	}
	var nd *Disk
	for _, d := range disks {
		if d.Path == dst.Path {
			nd = d
		}
	}
	if nd == nil {
		return errors.New("Kopie nicht gefunden")
	}
	for _, p := range nd.Partitions {
		switch {
		case p.Kind == "efi":
			mp := "/mnt/itdocs-efi/" + filepath.Base(p.Path)
			_ = os.MkdirAll(mp, 0o755)
			if isMounted(mountDir(p.Path)) { // read-only mount of the inventory: a second mount would be read-only too
				_, _ = run(ctx, "umount", mountDir(p.Path))
			}
			if _, err := run(ctx, "mount", "-t", "vfat", "-o", "rw", p.Path, mp); err != nil {
				return err
			}
			if bcd := ciPath(mp, "EFI/Microsoft/Boot/BCD"); bcd != "" {
				n, err := remapBCD(ctx, bcd, repl)
				if err != nil {
					_, _ = run(ctx, "umount", mp)
					return err
				}
				j.logf("Startkonfiguration auf die Kopie angepasst (%d Einträge)", n)
			}
			_, _ = run(ctx, "umount", mp)
		case p.Windows != "":
			vol := filepath.Base(p.Path)
			if err := makeWritable(ctx, vol, false); err != nil {
				return err
			}
			root, _, _ := volPath(vol, "/")
			if hive := ciPath(root, "Windows/System32/config/SYSTEM"); hive != "" {
				n, err := remapMountedDevices(ctx, vol, hive, repl)
				if err != nil {
					return err
				}
				j.logf("Laufwerksbuchstaben von Windows übernommen (%d)", n)
			}
		}
	}
	return nil
}

// remapBCD replaces old partition/disk GUIDs in every device element.
func remapBCD(ctx context.Context, bcd string, repl map[string][]byte) (int, error) {
	objs, err := readBCD(ctx, bcd)
	if err != nil {
		return 0, err
	}
	var reg strings.Builder
	n := 0
	for g, o := range objs {
		for id, b := range o.Elements {
			if o.EType[id] != "hex(3)" || len(b) < 0x48 {
				continue
			}
			nb, changed := replaceGUIDs(b, repl)
			if changed {
				reg.WriteString(bcdElem(g, id, bcdDevice(nb)))
				n++
			}
		}
	}
	if n == 0 {
		return 0, nil
	}
	return n, mergeBCD(ctx, bcd, reg.String())
}

func replaceGUIDs(b []byte, repl map[string][]byte) ([]byte, bool) {
	out := append([]byte(nil), b...)
	changed := false
	for i := 0; i+16 <= len(out); i++ {
		if nb, ok := repl[string(out[i:i+16])]; ok {
			copy(out[i:], nb)
			i += 15
			changed = true
		}
	}
	return out, changed
}

// remapMountedDevices: GPT volumes are stored as "DMIO:ID:" + partition GUID.
func remapMountedDevices(ctx context.Context, vol, hive string, repl map[string][]byte) (int, error) {
	out, err := exec.CommandContext(ctx, "hivexregedit", "--export", hive, `\MountedDevices`).Output()
	if err != nil {
		return 0, nil // no MountedDevices: Windows builds it at start
	}
	var reg strings.Builder
	n := 0
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		name, rest, ok := cutQuoted(l)
		if !ok || !strings.HasPrefix(rest, "=hex") {
			continue
		}
		typ, data := regExportValue(rest[1:])
		if typ != "hex(3)" || len(data) != 24 || string(data[:8]) != "DMIO:ID:" {
			continue
		}
		nb, changed := replaceGUIDs(data, repl)
		if !changed {
			continue
		}
		fmt.Fprintf(&reg, "[\\MountedDevices]\r\n\"%s\"=hex(3):%s\r\n\r\n", strings.ReplaceAll(name, `\`, `\\`), hexList(nb))
		n++
	}
	if n == 0 {
		return 0, nil
	}
	return n, mergeReg(ctx, vol, hive, reg.String())
}
