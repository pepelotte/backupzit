package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// Data rescue, part 1: the image. A disk with bad areas is read once with
// ddrescue onto a healthy disk (as an image file or 1:1), and everything
// else then works on the image. The mapfile next to the image lets the copy
// stop and go on later.

const rescueFolder = "IT DOCS Rettung"

type rescueImage struct {
	ID       string `json:"id"` // <vol>:<file name>
	Vol      string `json:"vol"`
	Name     string `json:"name"`
	Path     string `json:"-"`
	Size     uint64 `json:"size_bytes"`
	Model    string `json:"source_model"`
	Serial   string `json:"source_serial"`
	Created  string `json:"created_at"`
	Finished bool   `json:"finished"`
	BadBytes uint64 `json:"bad_bytes"`
	Done     uint64 `json:"rescued_bytes"`
}

type imageMeta struct {
	Model    string `json:"source_model"`
	Serial   string `json:"source_serial"`
	Size     uint64 `json:"size_bytes"`
	Created  string `json:"created_at"`
	Finished bool   `json:"finished"`
	BadBytes uint64 `json:"bad_bytes"`
}

// images lists the image files on all mounted volumes.
func images(ctx context.Context) []rescueImage {
	vols, _ := volumes(ctx)
	out := []rescueImage{}
	for _, v := range vols {
		files, _ := filepath.Glob(filepath.Join("/mnt/itdocs", v.ID, rescueFolder, "*.img"))
		for _, f := range files {
			var m imageMeta
			b, err := os.ReadFile(strings.TrimSuffix(f, ".img") + ".json")
			if err != nil || json.Unmarshal(b, &m) != nil {
				continue
			}
			im := rescueImage{ID: v.ID + ":" + filepath.Base(f), Vol: v.ID, Name: filepath.Base(f), Path: f, Size: m.Size,
				Model: m.Model, Serial: m.Serial, Created: m.Created, Finished: m.Finished, BadBytes: m.BadBytes}
			if mp, err := readMapfile(strings.TrimSuffix(f, ".img") + ".map"); err == nil {
				im.Done, im.BadBytes = mp.count('+'), mp.count('-')
			}
			out = append(out, im)
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Created > out[k].Created })
	return out
}

func findImage(ctx context.Context, id string) (*rescueImage, error) {
	for _, im := range images(ctx) {
		if im.ID == id {
			im := im
			return &im, nil
		}
	}
	return nil, errors.New("Abbild nicht gefunden. Ist die Platte mit dem Abbild eingesteckt?")
}

// ---- ddrescue mapfile

type mapBlock struct {
	Pos, Size uint64
	Status    byte
}

type mapfile struct {
	Blocks []mapBlock
}

var hexNum = regexp.MustCompile(`^0x[0-9A-Fa-f]+$`)

func readMapfile(path string) (*mapfile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m := &mapfile{}
	first := true
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" || l[0] == '#' {
			continue
		}
		fl := strings.Fields(l)
		if first { // current position and status
			first = false
			continue
		}
		if len(fl) < 3 || !hexNum.MatchString(fl[0]) || !hexNum.MatchString(fl[1]) || len(fl[2]) != 1 {
			continue
		}
		pos, _ := strconv.ParseUint(fl[0][2:], 16, 64)
		size, _ := strconv.ParseUint(fl[1][2:], 16, 64)
		m.Blocks = append(m.Blocks, mapBlock{pos, size, fl[2][0]})
	}
	return m, sc.Err()
}

func (m *mapfile) count(status byte) uint64 {
	var n uint64
	for _, b := range m.Blocks {
		if b.Status == status {
			n += b.Size
		}
	}
	return n
}

// cells draws the map as in the surface scan: g read, y skipped for later,
// r not readable, . not yet tried.
func (m *mapfile) cells(size uint64) string {
	cells := []byte(strings.Repeat(".", mapCells))
	if size == 0 {
		return string(cells)
	}
	cell := (size + mapCells - 1) / mapCells
	rank := map[byte]int{'.': 0, 'g': 1, 'y': 2, 'r': 3}
	for _, b := range m.Blocks {
		c := byte('.')
		switch b.Status {
		case '+':
			c = 'g'
		case '*', '/':
			c = 'y'
		case '-':
			c = 'r'
		}
		if c == '.' || b.Size == 0 {
			continue
		}
		for i := b.Pos / cell; i <= (b.Pos+b.Size-1)/cell && i < mapCells; i++ {
			// a cell is green only when it is fully read
			cur := cells[i]
			if c == 'g' && cur == '.' {
				start, end := i*cell, (i+1)*cell
				if end > size {
					end = size
				}
				if b.Pos <= start && b.Pos+b.Size >= end {
					cells[i] = 'g'
				}
				continue
			}
			if rank[c] > rank[cur] {
				cells[i] = c
			}
		}
	}
	return string(cells)
}

// badRanges gives the unreadable areas (for "partially rescued" files).
func (m *mapfile) badRanges() [][2]uint64 {
	var r [][2]uint64
	for _, b := range m.Blocks {
		if b.Status == '-' {
			r = append(r, [2]uint64{b.Pos, b.Pos + b.Size})
		}
	}
	return r
}

// ---- the image job

type imageRequest struct {
	Disk        int    `json:"disk"`
	TargetVol   string `json:"target_vol"`  // as a file on this volume
	TargetDisk  *int   `json:"target_disk"` // or 1:1 onto this disk
	SerialLast4 string `json:"serial_last4"`
}

type imagePlan struct {
	Src     *Disk
	Dst     *Disk  // 1:1
	Out     string // file or device
	Map     string
	Meta    string
	Resume  bool
	Display string
}

func serialName(d *Disk) string {
	s := d.Serial
	if s == "" {
		s = d.Model
	}
	s = regexp.MustCompile(`[^A-Za-z0-9_-]+`).ReplaceAllString(s, "_")
	return "Abbild " + s
}

func confirmWord(d *Disk) string {
	if len(d.Serial) >= 4 {
		return strings.ToUpper(d.Serial[len(d.Serial)-4:])
	}
	return "LÖSCHEN"
}

func planImage(ctx context.Context, r imageRequest) (*imagePlan, error) {
	disks, err := inventory(ctx, true)
	if err != nil {
		return nil, err
	}
	src := findDisk(disks, r.Disk)
	if src == nil || src.Stick {
		return nil, errors.New("Quellplatte nicht gefunden")
	}
	p := &imagePlan{Src: src}
	if r.TargetDisk != nil {
		dst := findDisk(disks, *r.TargetDisk)
		if dst == nil || dst.Stick || dst.Number == src.Number {
			return nil, errors.New("Diese Zielplatte geht nicht")
		}
		if dst.Size < src.Size {
			return nil, fmt.Errorf("Die Zielplatte ist zu klein: gebraucht %s", gb(src.Size, src.Size))
		}
		p.Dst, p.Out = dst, dst.Path
		_ = os.MkdirAll("/run/itdocs/rescue", 0o700)
		key := filepath.Base(src.Path) + "-" + filepath.Base(dst.Path)
		if src.Serial != "" && dst.Serial != "" {
			key = src.Serial + "-" + dst.Serial
		}
		p.Map = "/run/itdocs/rescue/" + regexp.MustCompile(`[^A-Za-z0-9_-]+`).ReplaceAllString(key, "_") + ".map"
		_, err := os.Stat(p.Map)
		p.Resume = err == nil
		p.Display = diskLabel(dst)
		return p, nil
	}
	vol := r.TargetVol
	if vol == "" || strings.ContainsAny(vol, "/\\") || strings.HasPrefix(vol, ".") {
		return nil, errors.New("Ziel fehlt")
	}
	var tv *volume
	vols, _ := volumes(ctx)
	for i := range vols {
		if vols[i].ID == vol {
			tv = &vols[i]
		}
	}
	if tv == nil {
		return nil, errors.New("Ziellaufwerk nicht gefunden")
	}
	if volOnDisk(disks, vol, src) {
		return nil, errors.New("Das Abbild kann nicht auf die Platte, von der es gezogen wird")
	}
	base := serialName(src)
	p.Out = filepath.Join("/mnt/itdocs", vol, rescueFolder, base+".img")
	p.Map = strings.TrimSuffix(p.Out, ".img") + ".map"
	p.Meta = strings.TrimSuffix(p.Out, ".img") + ".json"
	_, err = os.Stat(p.Map)
	p.Resume = err == nil
	have := uint64(0)
	if fi, err := os.Stat(p.Out); err == nil {
		have = uint64(fi.Size())
	}
	if tv.FS == "fat32" && src.Size >= 4<<30 {
		return nil, errors.New("Das Ziel ist FAT32 und kann keine Dateien über 4 GB speichern. Bitte ein Ziel mit NTFS oder exFAT wählen")
	}
	free := tv.Size - tv.Used
	if st, err := statfs(filepath.Join("/mnt/itdocs", vol)); err == nil {
		free = st
	}
	if free+have < src.Size+64<<20 {
		return nil, fmt.Errorf("Zu wenig Platz: gebraucht %s, frei %s", gb(src.Size, src.Size), gb(free+have, src.Size))
	}
	p.Display = tv.Name + " · " + tv.Disk
	return p, nil
}

func statfs(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

func diskLabel(d *Disk) string {
	return fmt.Sprintf("Platte %d · %s · %s · SN %s", d.Number, d.Model, gb(d.Size, d.Size), d.Serial)
}

// volOnDisk tells whether the volume lives on disk d.
func volOnDisk(disks []*Disk, vol string, d *Disk) bool {
	for _, p := range d.Partitions {
		if filepath.Base(p.Path) == vol || "bitlocker-"+filepath.Base(p.Path) == vol {
			return true
		}
	}
	return false
}

// ddrescue runs one pass and reports the map while it runs.
func ddrescuePass(ctx context.Context, args []string, report func()) error {
	cmd := exec.CommandContext(ctx, "ddrescue", args...)
	// stop it gently, so the mapfile is written
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 20 * time.Second
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			report()
			if err != nil && ctx.Err() == nil {
				msg := strings.TrimSpace(stderr.String())
				if len(msg) > 300 {
					msg = msg[len(msg)-300:]
				}
				return fmt.Errorf("ddrescue: %v %s", err, msg)
			}
			return ctx.Err()
		case <-tick.C:
			report()
		}
	}
}

func runImage(ctx context.Context, j *Job, r imageRequest) (any, error) {
	p, err := planImage(ctx, r)
	if err != nil {
		return nil, err
	}
	src := p.Src
	if p.Dst != nil {
		if err := unmountDisk(ctx, p.Dst); err != nil {
			return nil, err
		}
	} else {
		if err := makeWritable(ctx, r.TargetVol, false); err != nil {
			if errors.Is(err, errHibernated) {
				return nil, errors.New("Das Ziel ist ein Windows im Ruhezustand. Bitte ein anderes Ziel wählen")
			}
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(p.Out), 0o755); err != nil {
			return nil, err
		}
		meta := imageMeta{Model: src.Model, Serial: src.Serial, Size: src.Size, Created: time.Now().UTC().Format(time.RFC3339)}
		if b, err := os.ReadFile(p.Meta); err == nil {
			_ = json.Unmarshal(b, &meta)
			meta.Finished = false
		}
		if err := writeJSON(p.Meta, meta); err != nil {
			return nil, err
		}
	}
	// the source is only read: unmount nothing, but make sure nobody writes
	j.logf("Von %s nach %s", diskLabel(src), p.Display)
	if p.Resume {
		j.logf("Ein früher begonnenes Abbild wird fortgesetzt")
	}
	res := map[string]any{"map": strings.Repeat(".", mapCells), "map_cells": mapCells, "bad_bytes": uint64(0), "pass": 1,
		"source": diskLabel(src), "target": p.Display, "size_bytes": src.Size}
	if p.Dst == nil {
		res["image"] = r.TargetVol + ":" + filepath.Base(p.Out)
	}
	j.setResult(res)
	start := time.Now()
	var startDone uint64
	if m, err := readMapfile(p.Map); err == nil {
		startDone = m.count('+')
	}
	passes := []struct {
		text string
		args []string
	}{
		{"Durchgang 1 von 3 · erst alle guten Bereiche", []string{"-n"}},
		{"Durchgang 2 von 3 · übersprungene Stellen langsam", []string{}},
		{"Durchgang 3 von 3 · defekte Stellen noch einmal", []string{"-r2"}},
	}
	for i, pass := range passes {
		args := append([]string{}, pass.args...)
		args = append(args, "--mapfile-interval=2", "-q")
		if p.Dst != nil {
			args = append(args, "-f")
		}
		args = append(args, src.Path, p.Out, p.Map)
		report := func() {
			m, err := readMapfile(p.Map)
			if err != nil {
				return
			}
			rescued, bad := m.count('+'), m.count('-')
			tried := src.Size - m.count('?')
			pct := int(tried * 100 / max64(src.Size, 1))
			if i > 0 {
				pct = int((rescued + bad) * 100 / max64(src.Size, 1))
			}
			speed := float64(rescued-min64(rescued, startDone)) / time.Since(start).Seconds()
			eta := 0
			if speed > 0 && i == 0 {
				eta = int(float64(src.Size-tried) / speed)
			}
			txt := fmt.Sprintf("%s · %s von %s", pass.text, gb(rescued, src.Size), gb(src.Size, src.Size))
			if speed > 1e6 && i == 0 {
				txt += fmt.Sprintf(" · %d MB/s", int(speed/1e6))
			}
			j.progress(min(pct, 99), txt, eta)
			j.mu.Lock()
			res["map"], res["bad_bytes"], res["pass"], res["rescued_bytes"] = m.cells(src.Size), bad, i+1, rescued
			res["skipped_bytes"] = m.count('*') + m.count('/')
			j.mu.Unlock()
		}
		if err := ddrescuePass(ctx, args, report); err != nil {
			saveImageMeta(p, false)
			return res, err
		}
		m, _ := readMapfile(p.Map)
		if m != nil && m.count('?')+m.count('*')+m.count('/') == 0 && m.count('-') == 0 {
			break // everything read: no more passes needed
		}
	}
	saveImageMeta(p, true)
	if p.Dst != nil {
		forgetInventory()
	}
	m, _ := readMapfile(p.Map)
	if m != nil && m.count('-') > 0 {
		j.logf("Nicht lesbar: %s. Diese Stellen sind im Abbild mit Nullen gefüllt", gb(m.count('-'), src.Size))
	} else {
		j.logf("Alles gelesen, die alte Platte wird nicht mehr gebraucht")
	}
	return res, nil
}

func saveImageMeta(p *imagePlan, finished bool) {
	if p.Meta == "" {
		return
	}
	var meta imageMeta
	if b, err := os.ReadFile(p.Meta); err == nil {
		_ = json.Unmarshal(b, &meta)
	}
	meta.Finished = finished
	if m, err := readMapfile(p.Map); err == nil {
		meta.BadBytes = m.count('-')
	}
	_ = writeJSON(p.Meta, meta)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func shortHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:6])
}
