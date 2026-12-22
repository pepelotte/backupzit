package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Partition editor: resize, move, create, delete, format, rename. The
// changes are collected on the screen and run here in their order.

type partOp struct {
	Op        string `json:"op"` // resize | delete | create | format | label | layout
	Partition int    `json:"partition"`
	Offset    uint64 `json:"offset_bytes"`
	Size      uint64 `json:"size_bytes"`
	FS        string `json:"fs"`
	Label     string `json:"label"`
	// layout: where the partitions shall be in the end; the stick works out
	// the order of the moves (layoutOps) and turns it into resize steps.
	Layout []layoutEntry `json:"layout,omitempty"`
}

type layoutEntry struct {
	Partition int    `json:"partition"`
	Offset    uint64 `json:"offset_bytes"`
	Size      uint64 `json:"size_bytes"`
}

type partRequest struct {
	Disk   int      `json:"disk"`
	Serial string   `json:"serial"`
	Ops    []partOp `json:"ops"`
}

type seg struct {
	num          int
	offset, size uint64
	fs           string
	p            *Partition
}

func validLabel(fs, l string) error {
	max := 32
	if fs == "fat32" {
		max = 11
	}
	if len([]rune(l)) > max || strings.ContainsAny(l, "\n\r\"/\\") {
		return fmt.Errorf("Bezeichnung zu lang oder ungültig (höchstens %d Zeichen)", max)
	}
	return nil
}

// planPartitions checks the changes against the disk and describes them.
// A layout op is replaced in r.Ops by the resize steps it stands for.
func planPartitions(ctx context.Context, r *partRequest) (*Disk, []string, []string, error) {
	disks, err := inventory(ctx, true)
	if err != nil {
		return nil, nil, nil, err
	}
	d := findDisk(disks, r.Disk)
	if d == nil || (r.Serial != "" && d.Serial != r.Serial) {
		return nil, nil, nil, errors.New("Platte nicht gefunden oder geändert. Bitte neu einlesen")
	}
	if d.Stick {
		return nil, nil, nil, errors.New("Der Restore-Stick selbst lässt sich hier nicht bearbeiten")
	}
	if len(r.Ops) == 0 {
		return nil, nil, nil, errors.New("Keine Änderungen")
	}
	if d.Style != "gpt" && d.Style != "mbr" {
		for _, o := range r.Ops {
			if o.Op != "create" {
				return nil, nil, nil, errors.New("Die Platte hat keine Partitionstabelle")
			}
		}
	}
	segs := []*seg{}
	for _, p := range d.Partitions {
		segs = append(segs, &seg{p.Number, p.Offset, p.Size, p.FS, p})
	}
	find := func(n int) *seg {
		for _, s := range segs {
			if s.num == n {
				return s
			}
		}
		return nil
	}
	limit := floorMiB(d.Size - gptReserve)
	fits := func(self *seg, off, size uint64) error {
		if (self == nil || off != self.offset) && off%mib != 0 {
			return errors.New("Der Start muss auf 1 MiB ausgerichtet sein")
		}
		if (self == nil || size != self.size) && size%mib != 0 {
			return errors.New("Die Größe muss ein Vielfaches von 1 MiB sein")
		}
		if off < mib || off+size > limit || size < mib {
			return errors.New("Außerhalb der Platte")
		}
		for _, s := range segs {
			if s != self && off < s.offset+s.size && s.offset < off+size {
				return fmt.Errorf("Überschneidet sich mit Partition %d", s.num)
			}
		}
		return nil
	}
	var summary, warnings []string
	nextNew := 1000
	ops := append([]partOp(nil), r.Ops...)
	var done []partOp
	for i := 0; i < len(ops); i++ {
		o := ops[i]
		if o.Op == "layout" {
			steps, err := layoutOps(segs, o.Layout, limit)
			if err != nil {
				return nil, nil, nil, err
			}
			ops = append(ops[:i], append(steps, ops[i+1:]...)...)
			i--
			continue
		}
		done = append(done, o)
		switch o.Op {
		case "delete":
			s := find(o.Partition)
			if s == nil {
				return nil, nil, nil, fmt.Errorf("Partition %d gibt es nicht", o.Partition)
			}
			for i := range segs {
				if segs[i] == s {
					segs = append(segs[:i], segs[i+1:]...)
					break
				}
			}
			name := fmt.Sprintf("Partition %d", o.Partition)
			if s.p != nil {
				name = partName(s.p)
				if s.p.Windows != "" || s.p.Kind == "efi" {
					warnings = append(warnings, name+" wird gelöscht: Windows startet danach nicht mehr")
				}
			}
			summary = append(summary, fmt.Sprintf("%s (%s) löschen", name, gb(s.size, s.size)))
		case "create":
			switch o.FS {
			case "ntfs", "fat32", "exfat":
			default:
				return nil, nil, nil, errors.New("Dateisystem: NTFS, FAT32 oder exFAT")
			}
			if err := validLabel(o.FS, o.Label); err != nil {
				return nil, nil, nil, err
			}
			if err := fits(nil, o.Offset, o.Size); err != nil {
				return nil, nil, nil, err
			}
			nextNew++
			segs = append(segs, &seg{nextNew, o.Offset, o.Size, o.FS, nil})
			summary = append(summary, fmt.Sprintf("Neue Partition %s, %s, „%s“", gb(o.Size, o.Size), strings.ToUpper(o.FS), o.Label))
		case "format":
			s := find(o.Partition)
			if s == nil || s.p == nil {
				return nil, nil, nil, fmt.Errorf("Partition %d gibt es nicht", o.Partition)
			}
			switch o.FS {
			case "ntfs", "fat32", "exfat":
			default:
				return nil, nil, nil, errors.New("Dateisystem: NTFS, FAT32 oder exFAT")
			}
			if err := validLabel(o.FS, o.Label); err != nil {
				return nil, nil, nil, err
			}
			s.fs = o.FS
			warnings = append(warnings, fmt.Sprintf("%s wird formatiert: alle Daten darauf sind weg", partName(s.p)))
			summary = append(summary, fmt.Sprintf("%s formatieren (%s)", partName(s.p), strings.ToUpper(o.FS)))
		case "label":
			s := find(o.Partition)
			if s == nil || s.p == nil {
				return nil, nil, nil, fmt.Errorf("Partition %d gibt es nicht", o.Partition)
			}
			if err := validLabel(s.fs, o.Label); err != nil {
				return nil, nil, nil, err
			}
			summary = append(summary, fmt.Sprintf("%s umbenennen in „%s“", partName(s.p), o.Label))
		case "resize":
			s := find(o.Partition)
			if s == nil || s.p == nil {
				return nil, nil, nil, fmt.Errorf("Partition %d gibt es nicht", o.Partition)
			}
			if err := fits(s, o.Offset, o.Size); err != nil {
				return nil, nil, nil, err
			}
			if o.Size != s.size && s.fs != "ntfs" && s.fs != "" {
				return nil, nil, nil, fmt.Errorf("%s: Größe ändern geht nur bei NTFS (verschieben geht)", partName(s.p))
			}
			if o.Size < s.size {
				if min := minPartSize(ctx, s.p); o.Size < min {
					return nil, nil, nil, fmt.Errorf("%s: kleiner als %s geht nicht (belegt)", partName(s.p), gb(min, min))
				}
			}
			var parts []string
			if o.Offset != s.offset {
				parts = append(parts, "verschieben nach "+gb(o.Offset, d.Size))
				if w := fmt.Sprintf("%s wird verschoben: dabei darf der Strom nicht ausfallen", partName(s.p)); !contains(warnings, w) {
					warnings = append(warnings, w)
				}
			}
			if o.Size != s.size {
				parts = append(parts, fmt.Sprintf("Größe %s → %s", gb(s.size, s.size), gb(o.Size, o.Size)))
			}
			if len(parts) == 0 {
				continue
			}
			summary = append(summary, partName(s.p)+": "+strings.Join(parts, ", "))
			s.offset, s.size = o.Offset, o.Size
		default:
			return nil, nil, nil, fmt.Errorf("unbekannte Änderung %q", o.Op)
		}
	}
	r.Ops = done
	return d, summary, warnings, nil
}

// layoutOps orders the moves to reach a layout: first every shrink in place,
// then each move whose target is free; when the partitions block each other
// (a swap), one of them goes to a free area first.
func layoutOps(segs []*seg, want []layoutEntry, limit uint64) ([]partOp, error) {
	type cur struct{ off, size uint64 }
	pos := map[int]*cur{}
	for _, s := range segs {
		pos[s.num] = &cur{s.offset, s.size}
	}
	target := map[int]layoutEntry{}
	for _, e := range want {
		c, ok := pos[e.Partition]
		if !ok {
			return nil, fmt.Errorf("Partition %d gibt es nicht", e.Partition)
		}
		if e.Size == 0 {
			return nil, fmt.Errorf("Partition %d: Größe fehlt", e.Partition)
		}
		if e.Offset != c.off || e.Size != c.size {
			target[e.Partition] = e
		}
	}
	// The end state must fit together.
	final := map[int]cur{}
	for n, c := range pos {
		final[n] = *c
		if t, ok := target[n]; ok {
			final[n] = cur{t.Offset, t.Size}
		}
	}
	for a, x := range final {
		if x.off < mib || x.off+x.size > limit {
			return nil, fmt.Errorf("Partition %d liegt außerhalb der Platte", a)
		}
		for b, y := range final {
			if a < b && x.off < y.off+y.size && y.off < x.off+x.size {
				return nil, fmt.Errorf("Partition %d und %d überschneiden sich", a, b)
			}
		}
	}
	overlapsOthers := func(self int, off, size uint64) bool {
		for n, c := range pos {
			if n != self && off < c.off+c.size && c.off < off+size {
				return true
			}
		}
		return false
	}
	var ops []partOp
	nums := make([]int, 0, len(target))
	for n := range target {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	for _, n := range nums {
		if t, c := target[n], pos[n]; t.Size < c.size {
			ops = append(ops, partOp{Op: "resize", Partition: n, Offset: c.off, Size: t.Size})
			c.size = t.Size
		}
	}
	pending := nums
	for guard := 0; len(pending) > 0; guard++ {
		if guard > 4*len(nums)+4 {
			return nil, errors.New("Für diese Anordnung fehlt freier Platz. Bitte zuerst eine Partition verkleinern")
		}
		var rest []int
		moved := false
		for _, n := range pending {
			t := target[n]
			if overlapsOthers(n, t.Offset, t.Size) {
				rest = append(rest, n)
				continue
			}
			if pos[n].off != t.Offset || pos[n].size != t.Size {
				ops = append(ops, partOp{Op: "resize", Partition: n, Offset: t.Offset, Size: t.Size})
			}
			*pos[n] = cur{t.Offset, t.Size}
			moved = true
		}
		pending = rest
		if moved || len(pending) == 0 {
			continue
		}
		// Blocked: park the smallest waiting partition in a free area.
		sort.Slice(pending, func(a, b int) bool { return pos[pending[a]].size < pos[pending[b]].size })
		parked := false
		for _, n := range pending {
			c := pos[n]
			if off, ok := freeArea(pos, n, c.size, limit, func(n int) (uint64, uint64) { return pos[n].off, pos[n].size }); ok {
				ops = append(ops, partOp{Op: "resize", Partition: n, Offset: off, Size: c.size})
				c.off = off
				parked = true
				break
			}
		}
		if !parked {
			return nil, errors.New("Für diese Anordnung fehlt freier Platz zum Zwischenlagern. Bitte zuerst eine Partition verkleinern")
		}
	}
	return ops, nil
}

// freeArea finds a MiB-aligned place for size bytes that touches no other
// partition and not the partition's own place.
func freeArea[T any](pos map[int]T, self int, size, limit uint64, at func(int) (uint64, uint64)) (uint64, bool) {
	type iv struct{ off, end uint64 }
	var used []iv
	for n := range pos {
		o, s := at(n)
		used = append(used, iv{o, o + s})
	}
	sort.Slice(used, func(a, b int) bool { return used[a].off < used[b].off })
	start := uint64(mib)
	for _, u := range append(used, iv{limit, limit}) {
		a := (start + mib - 1) / mib * mib
		if u.off > a && u.off-a >= size {
			return a, true
		}
		if u.end > start {
			start = u.end
		}
	}
	return 0, false
}

func runPartitions(ctx context.Context, j *Job, r partRequest) (any, error) {
	d, summary, _, err := planPartitions(ctx, &r)
	if err != nil {
		return nil, err
	}
	if err := unmountDisk(ctx, d); err != nil {
		return nil, err
	}
	backupTable(ctx, j, d)
	if d.Style == "raw" {
		if err := sfdiskScript(ctx, d.Path, "label: gpt\n"); err != nil {
			return nil, err
		}
		d.Style = "gpt"
	}
	cur := map[int]*Partition{}
	for _, p := range d.Partitions {
		cur[p.Number] = p
	}
	for i, o := range r.Ops {
		j.progress(i*100/len(r.Ops), summary[min(i, len(summary)-1)], 0)
		switch o.Op {
		case "delete":
			if _, err := run(ctx, "sfdisk", "--no-reread", "--delete", d.Path, strconv.Itoa(o.Partition)); err != nil {
				return nil, err
			}
			_, _ = run(ctx, "partprobe", d.Path)
			delete(cur, o.Partition)
		case "create":
			typ := "EBD0A0A2-B9E5-4433-87C0-68B6B72699C7"
			if d.Style == "mbr" {
				typ = map[string]string{"ntfs": "7", "exfat": "7", "fat32": "c"}[o.FS]
			}
			before := map[int]bool{}
			for n := range cur {
				before[n] = true
			}
			if err := sfdiskScript(ctx, d.Path, fmt.Sprintf("start=%d, size=%d, type=%s\n", o.Offset/512, o.Size/512, typ), "--append"); err != nil {
				return nil, err
			}
			n := newPartNumber(ctx, d.Path, before)
			dev := partDev(d.Path, n)
			if err := waitDev(dev); err != nil {
				return nil, err
			}
			if err := mkfs(ctx, dev, o.FS, o.Label); err != nil {
				return nil, err
			}
			cur[n] = &Partition{Number: n, Path: dev, Offset: o.Offset, Size: o.Size, FS: o.FS}
		case "format":
			if err := mkfs(ctx, cur[o.Partition].Path, o.FS, o.Label); err != nil {
				return nil, err
			}
			cur[o.Partition].FS = o.FS
		case "label":
			p := cur[o.Partition]
			var err error
			switch p.FS {
			case "ntfs":
				_, err = run(ctx, "ntfslabel", "--force", p.Path, o.Label)
			case "fat32":
				_, err = run(ctx, "fatlabel", p.Path, strings.ToUpper(o.Label))
			case "exfat":
				_, err = run(ctx, "exfatlabel", p.Path, o.Label)
			default:
				err = errors.New("Dieses Dateisystem kann hier nicht umbenannt werden")
			}
			if err != nil {
				return nil, err
			}
		case "resize":
			if err := resizeMove(ctx, j, d, cur[o.Partition], o.Offset, o.Size); err != nil {
				return nil, fmt.Errorf("%s: %v", partName(cur[o.Partition]), err)
			}
		}
		j.logf("%s", summary[min(i, len(summary)-1)])
	}
	_, _ = run(ctx, "partprobe", d.Path)
	forgetInventory()
	return map[string]any{"summary": summary}, nil
}

func mkfs(ctx context.Context, dev, fs, label string) error {
	var err error
	switch fs {
	case "ntfs":
		_, err = run(ctx, "mkntfs", "-Q", "-F", "-L", label, dev)
	case "fat32":
		args := []string{"-F", "32"}
		if label != "" {
			args = append(args, "-n", strings.ToUpper(label))
		}
		_, err = run(ctx, "mkfs.vfat", append(args, dev)...)
	case "exfat":
		args := []string{}
		if label != "" {
			args = append(args, "-L", label)
		}
		_, err = run(ctx, "mkfs.exfat", append(args, dev)...)
	default:
		err = errors.New("unbekanntes Dateisystem")
	}
	if err != nil {
		return fmt.Errorf("Formatieren fehlgeschlagen: %v", err)
	}
	return fixHiddenSectors(dev)
}

// resizeMove: shrink first, then move, then grow.
func resizeMove(ctx context.Context, j *Job, d *Disk, p *Partition, newOff, newSize uint64) error {
	n := strconv.Itoa(p.Number)
	off, size := p.Offset, p.Size
	setEntry := func(o, s uint64) error {
		return sfdiskScript(ctx, d.Path, fmt.Sprintf("start=%d, size=%d\n", o/512, s/512), "-N", n)
	}
	if newSize < size {
		j.progress(-1, "Wird verkleinert …", 0)
		if _, err := run(ctx, "ntfsresize", "--force", "--force", "--no-progress-bar", "-s", strconv.FormatUint(newSize, 10), p.Path); err != nil {
			return fmt.Errorf("Verkleinern nicht möglich: %v", err)
		}
		if err := setEntry(off, newSize); err != nil {
			return err
		}
		size = newSize
	}
	if newOff != off {
		if err := moveBlocks(ctx, j, d.Path, off, newOff, size); err != nil {
			return err
		}
		if err := setEntry(newOff, size); err != nil {
			return err
		}
		off = newOff
		if err := waitDev(p.Path); err != nil {
			return err
		}
		if err := fixHiddenSectors(p.Path); err != nil {
			return err
		}
	}
	if newSize > size {
		if err := setEntry(off, newSize); err != nil {
			return err
		}
		if err := waitDev(p.Path); err != nil {
			return err
		}
		if _, err := run(ctx, "ntfsresize", "--force", "--force", "--no-progress-bar", p.Path); err != nil {
			return fmt.Errorf("Vergrößern nicht möglich: %v", err)
		}
	}
	p.Offset, p.Size = off, newSize
	return nil
}

// moveBlocks moves length bytes on a disk from one offset to another, in
// the direction that never overwrites what is still to be read.
func moveBlocks(ctx context.Context, j *Job, dev string, from, to, length uint64) error {
	f, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	const chunk = 16 * mib
	buf := make([]byte, chunk)
	start := time.Now()
	type step struct{ off, n uint64 }
	var steps []step
	for o := uint64(0); o < length; o += chunk {
		steps = append(steps, step{o, min64(chunk, length-o)})
	}
	if to > from { // moving right: from the end backwards
		sort.Slice(steps, func(a, b int) bool { return steps[a].off > steps[b].off })
	}
	for i, s := range steps {
		if _, err := f.ReadAt(buf[:s.n], int64(from+s.off)); err != nil {
			return fmt.Errorf("Lesefehler beim Verschieben: %v", err)
		}
		if _, err := f.WriteAt(buf[:s.n], int64(to+s.off)); err != nil {
			return fmt.Errorf("Schreibfehler beim Verschieben: %v", err)
		}
		done := uint64(i+1) * chunk
		if done > length {
			done = length
		}
		el := time.Since(start).Seconds()
		j.progress(int(done*100/length), fmt.Sprintf("Wird verschoben · %s von %s", gb(done, length), gb(length, length)), int(el/float64(done)*float64(length-done)))
	}
	return f.Sync()
}
