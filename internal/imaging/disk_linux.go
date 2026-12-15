//go:build linux

package imaging

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// Image restore on Linux, for the restore stick (a live system that
// writes Windows disk images): disks from sysfs and sfdisk, the partition
// table with sfdisk, NTFS sizes with ntfsresize, new partitions with mkntfs.

// ListDisks returns the disks of this machine, numbered in name order
// (nvme0n1, sda, …). Disks on USB, SD cards and the disk the live system
// runs from count as removable.
func ListDisks() ([]Disk, error) {
	names, err := blockDisks()
	if err != nil {
		return nil, err
	}
	live := liveDisk()
	var out []Disk
	for i, name := range names {
		d := Disk{Number: i, Style: StyleRaw}
		d.Size = sysUint(name, "size") * 512
		d.SectorSize = uint32(max(sysUint(name, "queue/logical_block_size"), 512)) // #nosec G115 -- a sector size
		d.Model = strings.TrimSpace(sysString(name, "device/model"))
		if link, err := filepath.EvalSymlinks("/sys/block/" + name); err == nil && strings.Contains(link, "/usb") {
			d.Bus = "usb"
		} else if strings.HasPrefix(name, "mmcblk") {
			d.Bus = "sd"
		} else if sysUint(name, "removable") == 1 || name == live {
			d.Bus = "removable"
		}
		if t, err := readTable("/dev/" + name); err == nil {
			d.Style, d.GPTDiskID = t.style(), strings.ToUpper(t.ID)
			if d.Style == StyleMBR {
				v, _ := strconv.ParseUint(strings.TrimPrefix(t.ID, "0x"), 16, 32)
				d.MBRSignature, d.GPTDiskID = uint32(v), ""
			}
			for _, p := range t.Partitions {
				part := Partition{Number: partNumber(p.Node), Offset: p.Start * uint64(t.SectorSize), Length: p.Size * uint64(t.SectorSize), Name: p.Name}
				if d.Style == StyleGPT {
					part.GPTType, part.GPTID = strings.ToUpper(p.Type), strings.ToUpper(p.UUID)
				} else {
					v, _ := strconv.ParseUint(p.Type, 16, 8)
					part.MBRType, part.Bootable = uint8(v), p.Bootable
				}
				part.FileSystem, part.Label = probeFS(p.Node)
				d.Partitions = append(d.Partitions, part)
			}
		}
		out = append(out, d)
	}
	return out, nil
}

func blockDisks() ([]string, error) {
	ents, err := os.ReadDir("/sys/block")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		n := e.Name()
		switch {
		case strings.HasPrefix(n, "loop"), strings.HasPrefix(n, "ram"), strings.HasPrefix(n, "zram"), strings.HasPrefix(n, "sr"),
			strings.HasPrefix(n, "dm-"), strings.HasPrefix(n, "md"), strings.HasPrefix(n, "fd"), strings.HasPrefix(n, "nbd"):
			continue
		}
		if strings.HasPrefix(n, "mmcblk") && strings.Contains(n, "boot") || strings.HasSuffix(n, "rpmb") {
			continue
		}
		if sysUint(n, "size") == 0 {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}

func sysString(disk, file string) string {
	b, _ := os.ReadFile(filepath.Join("/sys/block", disk, file)) // #nosec G304 -- sysfs
	return string(b)
}

func sysUint(disk, file string) uint64 {
	v, _ := strconv.ParseUint(strings.TrimSpace(sysString(disk, file)), 10, 64)
	return v
}

// liveDisk is the disk the live system was started from ("" if unknown).
func liveDisk() string {
	out, err := exec.Command("findmnt", "-no", "SOURCE", "/run/live/medium").Output()
	if err != nil {
		out, err = exec.Command("findmnt", "-no", "SOURCE", "/cdrom").Output()
	}
	if err != nil {
		return ""
	}
	dev := strings.TrimPrefix(strings.TrimSpace(string(out)), "/dev/")
	if pk, err := exec.Command("lsblk", "-no", "PKNAME", "/dev/"+dev).Output(); err == nil && strings.TrimSpace(string(pk)) != "" {
		return strings.TrimSpace(string(pk))
	}
	return dev
}

func probeFS(node string) (fs, label string) {
	out, err := exec.Command("blkid", "-o", "export", node).Output()
	if err != nil {
		return "", ""
	}
	for _, l := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(l, "=")
		switch k {
		case "TYPE":
			fs = map[string]string{"ntfs": "NTFS", "vfat": "FAT32", "exfat": "exFAT", "ext4": "ext4", "xfs": "XFS", "refs": "ReFS"}[v]
			if fs == "" {
				fs = v
			}
		case "LABEL":
			label = v
		}
	}
	return fs, label
}

// sfdiskTable is the JSON of sfdisk --json.
type sfdiskTable struct {
	Label      string       `json:"label"`
	ID         string       `json:"id"`
	Device     string       `json:"device"`
	SectorSize int          `json:"sectorsize"`
	Partitions []sfdiskPart `json:"partitions"`
}

func (t sfdiskTable) style() string {
	switch t.Label {
	case "gpt":
		return StyleGPT
	case "dos":
		return StyleMBR
	}
	return StyleRaw
}

type sfdiskPart struct {
	Node     string `json:"node"`
	Start    uint64 `json:"start"`
	Size     uint64 `json:"size"`
	Type     string `json:"type"`
	UUID     string `json:"uuid"`
	Name     string `json:"name"`
	Attrs    string `json:"attrs"`
	Bootable bool   `json:"bootable"`
}

// number of a partition from its node: /dev/sda3 -> 3, /dev/nvme0n1p3 -> 3.
func partNumber(node string) int {
	i := len(node)
	for i > 0 && node[i-1] >= '0' && node[i-1] <= '9' {
		i--
	}
	n, _ := strconv.Atoi(node[i:])
	return n
}

func readTable(dev string) (sfdiskTable, error) {
	var t struct {
		PT sfdiskTable `json:"partitiontable"`
	}
	out, err := exec.Command("sfdisk", "--json", dev).Output()
	if err != nil {
		return t.PT, err
	}
	if err := json.Unmarshal(out, &t); err != nil {
		return t.PT, err
	}
	if t.PT.SectorSize == 0 {
		t.PT.SectorSize = 512
	}
	return t.PT, nil
}

// partDev is the device of partition n of disk dev.
func partDev(dev string, n int) string {
	if c := dev[len(dev)-1]; c >= '0' && c <= '9' {
		return fmt.Sprintf("%sp%d", dev, n)
	}
	return fmt.Sprintf("%s%d", dev, n)
}

func diskDevice(number int) (string, Disk, error) {
	disks, err := ListDisks()
	if err != nil {
		return "", Disk{}, err
	}
	names, _ := blockDisks()
	for _, d := range disks {
		if d.Number == number && number < len(names) {
			return "/dev/" + names[number], d, nil
		}
	}
	return "", Disk{}, fmt.Errorf("target disk %d not found", number)
}

// RestoreOptions configure an image restore.
type RestoreOptions struct {
	TargetDisk  int
	Image       int
	Progress    func(done, total uint64)
	KeepOffline bool // ignored on Linux
	// Layout writes the partitions in another order or size; nil = as in the backup.
	Layout *Layout
	// Log receives the steps, for the run's log.
	Log func(string)
}

// RestoreStats summarises an image restore.
type RestoreStats struct {
	Partitions   int
	BytesWritten uint64
	Duration     time.Duration
}

// Restore writes a disk image to a disk of this machine.
func Restore(ctx context.Context, r *repo.Repository, sn *repo.Snapshot, opts RestoreOptions) (*RestoreStats, error) {
	if opts.Image < 0 || opts.Image >= len(sn.Images) {
		return nil, fmt.Errorf("snapshot %s has no disk image %d", sn.ID.Short(), opts.Image)
	}
	logf := func(f string, a ...any) {
		if opts.Log != nil {
			opts.Log(fmt.Sprintf(f, a...))
		}
	}
	img := &sn.Images[opts.Image]
	start := time.Now()
	dev, target, err := diskDevice(opts.TargetDisk)
	if err != nil {
		return nil, err
	}
	if target.Bus != "" {
		return nil, fmt.Errorf("disk %d (%s) is removable or holds the restore stick and cannot be overwritten", opts.TargetDisk, dev)
	}
	if target.SectorSize != img.SectorSize && img.SectorSize != 0 {
		return nil, fmt.Errorf("target disk has %d byte sectors, image was taken from %d byte sectors", target.SectorSize, img.SectorSize)
	}
	src := make([]SourcePart, 0, len(img.Partitions))
	for _, p := range img.Partitions {
		src = append(src, SourcePart{Number: p.Number, Offset: p.Offset, Length: p.Length, GPTType: p.GPTType, GPTID: p.GPTID,
			Attrs: p.GPTAttributes, Name: p.Name, Included: p.Included})
	}
	w := &diskWriter{ctx: ctx, r: r, img: img, dev: dev, progress: opts.Progress, st: &RestoreStats{}, log: logf}
	if opts.Layout != nil && len(opts.Layout.Pairs) > 0 {
		err = w.pairs(opts.Layout.Pairs)
	} else {
		var placed []PlacedPart
		if opts.Layout != nil {
			if img.Style != StyleGPT {
				return nil, errors.New("a changed partition layout needs a GPT disk in the backup")
			}
			if placed, err = PlaceLayout(src, *opts.Layout, target.Size); err == nil {
				err = FitsWhileWriting(placed, target.Size)
			}
		} else {
			placed, err = asInBackup(img, target.Size)
		}
		if err == nil {
			err = w.whole(placed)
		}
	}
	if err != nil {
		return w.st, err
	}
	_ = exec.Command("sync").Run()
	w.st.Duration = time.Since(start)
	return w.st, nil
}

// asInBackup places the partitions where they were.
func asInBackup(img *repo.DiskImage, size uint64) ([]PlacedPart, error) {
	var out []PlacedPart
	for i, p := range img.Partitions {
		if p.Offset+p.Length+gptTail > size+uint64(img.SectorSize) && img.Style == StyleGPT || p.Offset+p.Length > size {
			return nil, fmt.Errorf("target disk is too small: %d bytes, image needs %d", size, p.Offset+p.Length+gptTail)
		}
		out = append(out, PlacedPart{Number: i + 1, Source: p.Number, Offset: p.Offset, Length: p.Length, OrigLen: p.Length,
			GPTType: p.GPTType, GPTID: p.GPTID, Attrs: p.GPTAttributes, Name: p.Name})
	}
	return out, nil
}

type diskWriter struct {
	ctx         context.Context
	r           *repo.Repository
	img         *repo.DiskImage
	dev         string
	progress    func(done, total uint64)
	done, total uint64
	st          *RestoreStats
	log         func(string, ...any)
}

func (w *diskWriter) source(n int) *repo.PartitionImage {
	for i := range w.img.Partitions {
		if w.img.Partitions[i].Number == n {
			return &w.img.Partitions[i]
		}
	}
	return nil
}

func (w *diskWriter) whole(parts []PlacedPart) error {
	for _, p := range parts {
		if sp := w.source(p.Source); sp != nil && sp.Included {
			w.total += sp.StoredBytes
		}
	}
	_ = run(w.ctx, nil, "wipefs", "-a", "-f", w.dev)
	if err := w.table(parts); err != nil {
		return err
	}
	w.log("Platte geleert, Partitionstabelle angelegt")
	for i, p := range parts {
		if p.Source == 0 {
			if err := run(w.ctx, nil, "mkntfs", "-Q", "-F", "-L", p.NewLabel, partDev(w.dev, p.Number)); err != nil {
				return fmt.Errorf("new partition %d: %w", p.Number, err)
			}
			w.log("Neue Partition %d angelegt (NTFS %q)", p.Number, p.NewLabel)
			continue
		}
		sp := w.source(p.Source)
		if sp == nil || !sp.Included {
			continue // only the layout was backed up
		}
		shrink := p.Length < p.OrigLen
		if shrink {
			// Written at the old size first, then made smaller: the table
			// holds this partition at its old size, nothing after it.
			tmp := append([]PlacedPart(nil), parts[:i+1]...)
			tmp[i].Length = alignUp(p.OrigLen)
			if err := w.table(tmp); err != nil {
				return err
			}
		}
		if err := w.writePart(sp, p.Offset, p.OrigLen); err != nil {
			return err
		}
		w.st.Partitions++
		if err := fixBootSector(w.dev, p.Offset); err != nil {
			return err
		}
		if p.Resized() && strings.EqualFold(sp.FileSystem, "NTFS") {
			size := ""
			if shrink {
				size = strconv.FormatUint(p.Length-layoutAlign/2, 10) // leave room for the backup boot sector
			}
			if err := ntfsResize(w.ctx, partDev(w.dev, p.Number), size); err != nil {
				return fmt.Errorf("partition %d: %w", p.Source, err)
			}
			if shrink {
				if err := w.table(parts); err != nil {
					return err
				}
			}
			w.log("Partition %d auf %s angepasst", p.Source, humanSize(p.Length))
		} else if p.Resized() {
			return fmt.Errorf("partition %d (%s) cannot change its size", p.Source, sp.FileSystem)
		}
	}
	return nil
}

// table writes the GPT (or MBR for backups without a layout).
func (w *diskWriter) table(parts []PlacedPart) error {
	ss := uint64(max(w.img.SectorSize, 512))
	var b strings.Builder
	if w.img.Style == StyleMBR {
		fmt.Fprintf(&b, "label: dos\nlabel-id: 0x%08x\nunit: sectors\n", w.img.MBRSignature)
		for _, p := range parts {
			sp := w.source(p.Source)
			typ, boot := uint8(0x07), false
			if sp != nil {
				typ, boot = sp.MBRType, sp.Bootable
			}
			fmt.Fprintf(&b, "start=%d, size=%d, type=%x", p.Offset/ss, p.Length/ss, typ)
			if boot {
				b.WriteString(", bootable")
			}
			b.WriteString("\n")
		}
	} else {
		fmt.Fprintf(&b, "label: gpt\nunit: sectors\nfirst-lba: 34\n")
		if w.img.GPTDiskID != "" {
			fmt.Fprintf(&b, "label-id: %s\n", w.img.GPTDiskID)
		}
		for _, p := range parts {
			fmt.Fprintf(&b, "start=%d, size=%d, type=%s", p.Offset/ss, p.Length/ss, p.GPTType)
			if p.GPTID != "" {
				fmt.Fprintf(&b, ", uuid=%s", p.GPTID)
			}
			if p.Name != "" {
				fmt.Fprintf(&b, ", name=%q", strings.ReplaceAll(p.Name, `"`, ""))
			}
			if a := gptAttrs(p.Attrs); a != "" {
				fmt.Fprintf(&b, ", attrs=%q", a)
			}
			b.WriteString("\n")
		}
	}
	if err := run(w.ctx, strings.NewReader(b.String()), "sfdisk", "--no-reread", "--no-tell-kernel", "-q", "--wipe", "always", w.dev); err != nil {
		return fmt.Errorf("write partition table: %w", err)
	}
	_ = run(w.ctx, nil, "partx", "-u", w.dev)
	_ = run(w.ctx, nil, "udevadm", "settle")
	if err := run(w.ctx, nil, "blockdev", "--rereadpt", w.dev); err != nil {
		_ = run(w.ctx, nil, "partprobe", w.dev)
		_ = run(w.ctx, nil, "udevadm", "settle")
	}
	if w.img.Style == StyleMBR {
		return w.mbrBootCode()
	}
	return nil
}

// gptAttrs turns GPT attribute bits into sfdisk's words.
func gptAttrs(a uint64) string {
	var out []string
	if a&1 != 0 {
		out = append(out, "RequiredPartition")
	}
	if a&2 != 0 {
		out = append(out, "NoBlockIOProtocol")
	}
	if a&4 != 0 {
		out = append(out, "LegacyBIOSBootable")
	}
	for bit := 48; bit < 64; bit++ {
		if a&(1<<bit) != 0 {
			out = append(out, fmt.Sprintf("GUID:%d", bit))
		}
	}
	return strings.Join(out, " ")
}

// mbrBootCode writes the boot code of the backed-up MBR (first 440 bytes).
func (w *diskWriter) mbrBootCode() error {
	if w.img.Head.IsNull() {
		return nil
	}
	head, err := w.r.LoadBlob(w.ctx, repo.DataBlob, w.img.Head)
	if err != nil || len(head) < 440 {
		return err
	}
	f, err := os.OpenFile(w.dev, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteAt(head[:440], 0)
	return err
}

// writePart writes the stored blocks of a partition at offset, up to limit bytes.
func (w *diskWriter) writePart(p *repo.PartitionImage, offset, limit uint64) error {
	f, err := os.OpenFile(w.dev, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", w.dev, err)
	}
	defer f.Close()
	var ids []repo.ID
	err = w.retry(func() (e error) { ids, e = w.r.LoadBlockMap(w.ctx, p); return })
	if err != nil {
		return fmt.Errorf("partition %d: %w", p.Number, err)
	}
	for b, id := range ids {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if id.IsNull() || uint64(b)*uint64(p.BlockSize) >= limit {
			continue
		}
		var data []byte
		err := w.retry(func() (e error) { data, e = w.r.LoadBlob(w.ctx, repo.DataBlob, id); return })
		if err != nil {
			return fmt.Errorf("partition %d block %d: %w", p.Number, b, err)
		}
		if _, err := f.WriteAt(data, int64(offset)+int64(b)*int64(p.BlockSize)); err != nil { // #nosec G115 -- offsets on a disk
			return fmt.Errorf("partition %d block %d: write: %w", p.Number, b, err)
		}
		w.st.BytesWritten += uint64(len(data))
		w.done += uint64(len(data))
		if w.progress != nil {
			w.progress(w.done, w.total)
		}
	}
	return f.Sync()
}

// pairs writes backup partitions into existing partitions; the table stays.
func (w *diskWriter) pairs(pairs []LayoutPair) error {
	t, err := readTable(w.dev)
	if err != nil {
		return fmt.Errorf("read partition table: %w", err)
	}
	ss := uint64(t.SectorSize)
	for _, pr := range pairs {
		if sp := w.source(pr.Source); sp != nil && sp.Included {
			w.total += sp.StoredBytes
		}
	}
	for _, pr := range pairs {
		sp := w.source(pr.Source)
		if sp == nil || !sp.Included {
			return fmt.Errorf("partition %d is not in the backup", pr.Source)
		}
		var tp *sfdiskPart
		for i := range t.Partitions {
			if partNumber(t.Partitions[i].Node) == pr.Target {
				tp = &t.Partitions[i]
			}
		}
		if tp == nil {
			return fmt.Errorf("partition %d does not exist on the target disk", pr.Target)
		}
		off, size := tp.Start*ss, tp.Size*ss
		if size < sp.Length {
			return fmt.Errorf("partition %d (%s) is smaller than partition %d of the backup (%s)", pr.Target, humanSize(size), pr.Source, humanSize(sp.Length))
		}
		_ = run(w.ctx, nil, "wipefs", "-a", "-f", tp.Node)
		if err := w.writePart(sp, off, sp.Length); err != nil {
			return err
		}
		w.st.Partitions++
		if err := fixBootSector(w.dev, off); err != nil {
			return err
		}
		if size > sp.Length && strings.EqualFold(sp.FileSystem, "NTFS") {
			if err := ntfsResize(w.ctx, tp.Node, ""); err != nil {
				return fmt.Errorf("partition %d: %w", pr.Target, err)
			}
		}
		w.log("Partition %d in Partition %d geschrieben", pr.Source, pr.Target)
	}
	return nil
}

// fixBootSector sets "hidden sectors" in the boot sector of an NTFS or FAT
// volume to its new start, as Windows expects (also in NTFS's backup boot
// sector at the volume's end).
func fixBootSector(dev string, offset uint64) error {
	f, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	bs := make([]byte, 512)
	if _, err := f.ReadAt(bs, int64(offset)); err != nil { // #nosec G115 -- offset on a disk
		return err
	}
	bps := uint64(binary.LittleEndian.Uint16(bs[0x0B:]))
	if bps < 512 || bps > 4096 || bs[510] != 0x55 || bs[511] != 0xAA {
		return nil // no FAT or NTFS boot sector
	}
	ntfs := bytes.Equal(bs[3:11], []byte("NTFS    "))
	fat := bytes.Equal(bs[0x52:0x5A], []byte("FAT32   ")) || bytes.Equal(bs[0x36:0x3B], []byte("FAT16")) || bytes.Equal(bs[0x36:0x3B], []byte("FAT12"))
	if !ntfs && !fat {
		return nil
	}
	hidden := uint32(offset / bps) // #nosec G115 -- LBA of a partition start
	binary.LittleEndian.PutUint32(bs[0x1C:], hidden)
	if _, err := f.WriteAt(bs, int64(offset)); err != nil { // #nosec G115 -- offset on a disk
		return err
	}
	if ntfs {
		total := binary.LittleEndian.Uint64(bs[0x28:])
		backup := make([]byte, 512)
		at := int64(offset + total*bps) // #nosec G115 -- the volume's last sector
		if _, err := f.ReadAt(backup, at); err == nil && bytes.Equal(backup[3:11], []byte("NTFS    ")) {
			binary.LittleEndian.PutUint32(backup[0x1C:], hidden)
			_, _ = f.WriteAt(backup, at)
		}
	}
	return f.Sync()
}

func ntfsResize(ctx context.Context, part, size string) error {
	args := []string{"--force", "--force", "--no-progress-bar"}
	if size != "" {
		args = append(args, "--size", size)
	}
	return run(ctx, strings.NewReader("y\n"), "ntfsresize", append(args, part)...)
}

func run(ctx context.Context, stdin *strings.Reader, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		return fmt.Errorf("%s: %v: %s", name, err, lines[len(lines)-1])
	}
	return nil
}

func humanSize(n uint64) string {
	return strconv.FormatFloat(float64(n)/1e9, 'f', 1, 64) + " GB"
}

// retryFor is how long a restore waits for the backup storage to be
// reachable again (a cable pulled, Wi-Fi gone, the line down).
var retryFor = 2 * time.Hour

// retry runs load until it works; on a network error it waits and tries
// again at the same place, so the restore goes on where it stopped. Errors
// of the data itself ("… blob <id>: …") are not retried.
func (w *diskWriter) retry(load func() error) error {
	wait, deadline, told := 5*time.Second, time.Time{}, false
	for {
		err := load()
		if err == nil || w.ctx.Err() != nil || strings.Contains(err.Error(), " blob ") {
			if err == nil && told {
				w.log("Verbindung wieder da, es geht weiter")
			}
			return err
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(retryFor)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("backup storage unreachable for %s: %w", retryFor, err)
		}
		if !told {
			w.log("Verbindung unterbrochen, warte: %v", err)
			told = true
		}
		select {
		case <-w.ctx.Done():
			return w.ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Minute)
	}
}
