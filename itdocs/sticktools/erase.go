package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Erasing a disk, always the safe way (decision IT DOCS, 21.12.2026):
//   NVMe SSD:  Sanitize (block erase, else crypto erase), else Format with user data erase
//   SATA:      ATA Secure Erase (enhanced if possible)
//   otherwise: once with zeros (also when Secure Erase is blocked)
// Then a sample check, read past the kernel's cache (O_DIRECT): 8192 random
// blocks plus start and end of the disk. If the check after a hardware erase
// is not clean (some SSDs return leftovers or random data for erased blocks),
// the disk is overwritten once with zeros and checked again (IT DOCS,
// 23.12.2026).

type eraseReport struct {
	Model      string `json:"model"`
	Serial     string `json:"serial"`
	Size       uint64 `json:"size_bytes"`
	Method     string `json:"method"`
	MethodText string `json:"method_text"`
	Started    string `json:"started_at"`
	Finished   string `json:"finished_at"`
	Operator   string `json:"operator"`
	Samples    int    `json:"verified_samples"`
	VerifiedOK bool   `json:"verified_ok"`
	Note       string `json:"note,omitempty"`
	// What the checks found (every check, in order).
	Checks []sampleCheck `json:"checks,omitempty"`
	Steps  []string      `json:"steps,omitempty"`
}

// sampleCheck: result of one check of the samples.
type sampleCheck struct {
	After      string `json:"after"`      // which step it checked
	Total      int    `json:"total"`      // samples read
	Unreadable int    `json:"unreadable"` // read errors
	NotEmpty   int    `json:"not_empty"`  // not all 0x00 / all 0xFF
	Unchanged  int    `json:"unchanged"`  // still the old content (had data before)
}

func (c sampleCheck) clean() bool { return c.Total > 0 && c.Unreadable == 0 && c.NotEmpty == 0 }

func (c sampleCheck) text() string {
	if c.clean() {
		return fmt.Sprintf("%s: alle %d Stellen leer", c.After, c.Total)
	}
	return fmt.Sprintf("%s: %d von %d Stellen nicht leer, davon %d mit unverändert altem Inhalt, %d nicht lesbar", c.After, c.NotEmpty, c.Total, c.Unchanged, c.Unreadable)
}

const sampleBlocks = 8192

// eraseDisk erases d. operator is the technician's name for the report.
func eraseDisk(ctx context.Context, j *Job, d *Disk, operator string) (any, error) {
	if d.Stick {
		return nil, errors.New("Der Restore-Stick selbst kann nicht gelöscht werden")
	}
	// Nothing of the disk may stay mounted.
	for _, p := range d.Partitions {
		mp := mountDir(p.Path)
		if isMounted(mp) {
			if _, err := run(ctx, "umount", mp); err != nil {
				return nil, fmt.Errorf("%s ist noch in Benutzung", p.Path)
			}
		}
	}
	rep := &eraseReport{Model: d.Model, Serial: d.Serial, Size: d.Size, Operator: operator, Started: time.Now().Format(time.RFC3339)}
	// The same places are read before and after (to see what stayed).
	offs := sampleOffsets(d.Size)
	before := sampleHashes(d.Path, offs)
	var err error
	switch {
	case d.Bus == "nvme":
		err = eraseNVMe(ctx, j, d, rep)
	case d.Bus == "sata" || d.Bus == "sas":
		err = eraseATA(ctx, j, d, rep)
		if errors.Is(err, errNoHardwareErase) {
			j.logf("Secure Erase nicht möglich (%s), daher einmal mit Nullen", rep.Note)
			err = eraseZeros(ctx, j, d, rep)
		}
	default:
		err = eraseZeros(ctx, j, d, rep)
	}
	if err != nil {
		return map[string]any{"report": rep}, err
	}
	rep.Steps = append(rep.Steps, rep.MethodText)
	j.progress(-1, "Stichprobe wird geprüft …", 0)
	rep.Samples = len(offs)
	c := checkSamples(d.Path, offs, before, rep.MethodText)
	rep.Checks = append(rep.Checks, c)
	j.logf("Prüfung %s", c.text())
	rep.VerifiedOK = c.clean()
	if !rep.VerifiedOK && rep.Method != "zeros" {
		// Hardware erase not provably clean: overwrite once with zeros.
		j.logf("Nach %s ist die Platte nicht nachweisbar leer. Sie wird jetzt einmal komplett mit Nullen überschrieben.", rep.MethodText)
		first := rep.MethodText
		rep.Method, rep.MethodText = "zeros", "Einmal mit Nullen überschrieben"
		if err := eraseZeros(ctx, j, d, rep); err != nil {
			return map[string]any{"report": rep}, err
		}
		rep.Method, rep.MethodText = "zeros_after_"+strings.ToLower(strings.Fields(first)[0]), first+", danach einmal mit Nullen überschrieben"
		rep.Steps = append(rep.Steps, "Einmal mit Nullen überschrieben")
		j.progress(-1, "Stichprobe wird erneut geprüft …", 0)
		c = checkSamples(d.Path, offs, before, "Nach dem Überschreiben")
		rep.Checks = append(rep.Checks, c)
		j.logf("Prüfung %s", c.text())
		rep.VerifiedOK = c.clean()
	}
	rep.Finished = time.Now().Format(time.RFC3339)
	_, _ = run(ctx, "partprobe", d.Path)
	invMu.Lock()
	invCache = nil
	invMu.Unlock()
	if !rep.VerifiedOK {
		last := rep.Checks[len(rep.Checks)-1]
		if last.Unreadable > 0 {
			return map[string]any{"report": rep}, fmt.Errorf("Die Platte lässt sich an %d Stellen nicht lesen. Sie ist vermutlich defekt und sollte physisch vernichtet werden", last.Unreadable)
		}
		return map[string]any{"report": rep}, fmt.Errorf("Auch nach dem Überschreiben mit Nullen sind %d von %d Stellen nicht leer. Die Platte hält Schreibvorgänge nicht ein (defekt oder schreibgeschützt) und sollte physisch vernichtet werden", last.NotEmpty, last.Total)
	}
	j.logf("Gelöscht (%s). Stichprobe von %d Stellen in Ordnung", rep.MethodText, rep.Samples)
	return map[string]any{"report": rep}, nil
}

var errNoHardwareErase = errors.New("no hardware erase")

var (
	eraseMinRe    = regexp.MustCompile(`(\d+)min for SECURITY ERASE UNIT`)
	eraseMinEnhRe = regexp.MustCompile(`(\d+)min for ENHANCED SECURITY ERASE UNIT`)
)

// secFlag reads hdparm -I's security section: a line is "\t\tfrozen" when
// set and "\tnot\tfrozen" when not.
func secFlag(sec, flag string) bool {
	for _, l := range strings.Split(sec, "\n") {
		if strings.TrimSpace(l) == flag {
			return true
		}
	}
	return false
}

func eraseNVMe(ctx context.Context, j *Job, d *Disk, rep *eraseReport) error {
	out, _ := run(ctx, "nvme", "id-ctrl", "-o", "json", d.Path)
	var id struct {
		SaniCap uint32 `json:"sanicap"`
		FNA     uint32 `json:"fna"`
	}
	_ = json.Unmarshal(out, &id)
	sanact := ""
	switch {
	case id.SaniCap&2 != 0:
		sanact, rep.Method, rep.MethodText = "2", "nvme_sanitize", "NVMe Sanitize (Block Erase)"
	case id.SaniCap&1 != 0:
		sanact, rep.Method, rep.MethodText = "4", "nvme_crypto_erase", "NVMe Sanitize (Crypto Erase)"
	}
	if sanact != "" {
		j.logf("Starte %s", rep.MethodText)
		if _, err := run(ctx, "nvme", "sanitize", d.Path, "--sanact="+sanact); err != nil {
			return fmt.Errorf("Sanitize nicht gestartet: %v", err)
		}
		return waitSanitize(ctx, j, d)
	}
	rep.Method, rep.MethodText = "nvme_format", "NVMe Format (User Data Erase)"
	j.progress(-1, rep.MethodText+" …", 0)
	cctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	if _, err := run(cctx, "nvme", "format", d.Path, "--ses=1", "--force"); err != nil {
		return fmt.Errorf("NVMe Format fehlgeschlagen: %v", err)
	}
	return nil
}

func waitSanitize(ctx context.Context, j *Job, d *Disk) error {
	start := time.Now()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
		out, err := run(ctx, "nvme", "sanitize-log", "-o", "json", d.Path)
		if err != nil {
			continue
		}
		var l map[string]any
		_ = json.Unmarshal(out, &l)
		// nvme-cli puts the log under the device name in newer versions.
		for _, v := range l {
			if m, ok := v.(map[string]any); ok {
				if _, ok := m["sprog"]; ok {
					l = m
				}
			}
		}
		prog, _ := l["sprog"].(float64)
		sstat, _ := l["sstat"].(float64)
		state := int(sstat) & 7 // 0 never, 1 done, 2 running, 3 failed, 4 done (no deallocate)
		pct := int(prog * 100 / 65535)
		if state == 2 {
			el := time.Since(start).Seconds()
			eta := 0
			if pct > 0 {
				eta = int(el / float64(pct) * float64(100-pct))
			}
			j.progress(pct, "Platte wird gelöscht …", eta)
			continue
		}
		if state == 3 {
			return errors.New("Die Platte meldet: Sanitize fehlgeschlagen")
		}
		if state == 1 || state == 4 || (state == 0 && time.Since(start) > 30*time.Second) {
			return nil
		}
	}
}

func eraseATA(ctx context.Context, j *Job, d *Disk, rep *eraseReport) error {
	out, err := run(ctx, "hdparm", "-I", d.Path)
	if err != nil {
		rep.Note = "Platte antwortet nicht auf hdparm"
		return errNoHardwareErase
	}
	info := string(out)
	sec := info
	if i := strings.Index(info, "Security:"); i >= 0 {
		sec = info[i:]
		if k := strings.Index(sec, "\n\n"); k > 0 {
			sec = sec[:k]
		}
	}
	switch {
	case !secFlag(sec, "supported"):
		rep.Note = "Secure Erase wird nicht unterstützt"
		return errNoHardwareErase
	case secFlag(sec, "frozen"):
		rep.Note = "Platte ist gesperrt (frozen)"
		return errNoHardwareErase
	case secFlag(sec, "enabled"):
		rep.Note = "Platte hat schon ein Kennwort"
		return errNoHardwareErase
	}
	enhanced := secFlag(sec, "supported: enhanced erase")
	rep.Method, rep.MethodText = "ata_secure_erase", "ATA Secure Erase"
	opt := "--security-erase"
	re := eraseMinRe
	if enhanced {
		rep.Method, rep.MethodText, opt, re = "ata_secure_erase_enhanced", "ATA Enhanced Secure Erase", "--security-erase-enhanced", eraseMinEnhRe
	}
	minutes := 0
	if m := re.FindStringSubmatch(sec); m != nil {
		minutes, _ = strconv.Atoi(m[1])
	}
	// A temporary password is required by the ATA standard; it is removed by the erase.
	pass := "itdocs"
	if _, err := run(ctx, "hdparm", "--user-master", "u", "--security-set-pass", pass, d.Path); err != nil {
		rep.Note = "Kennwort für Secure Erase nicht gesetzt"
		return errNoHardwareErase
	}
	j.logf("Starte %s (Hersteller schätzt %d Minuten)", rep.MethodText, minutes)
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := run(context.Background(), "hdparm", "--user-master", "u", opt, pass, d.Path)
		done <- err
	}()
	for {
		select {
		case err := <-done:
			if err != nil {
				_, _ = run(context.Background(), "hdparm", "--user-master", "u", "--security-disable", pass, d.Path)
				return fmt.Errorf("Secure Erase fehlgeschlagen: %v", err)
			}
			return nil
		case <-time.After(3 * time.Second):
			el := time.Since(start)
			if minutes > 0 {
				pct := int(el.Minutes() * 100 / float64(minutes))
				j.progress(min(pct, 99), "Platte wird gelöscht …", max(0, minutes*60-int(el.Seconds())))
			} else {
				j.progress(-1, "Platte wird gelöscht …", 0)
			}
		}
	}
}

// eraseZeros writes zeros over the whole disk once.
func eraseZeros(ctx context.Context, j *Job, d *Disk, rep *eraseReport) error {
	if rep.Method == "" || strings.HasPrefix(rep.Method, "ata") {
		rep.Method, rep.MethodText = "zeros", "Einmal mit Nullen überschrieben"
	}
	// O_DIRECT: past the cache, straight onto the disk (and much faster than O_SYNC)
	f, err := os.OpenFile(d.Path, os.O_WRONLY|syscall.O_DIRECT, 0)
	if err != nil {
		f, err = os.OpenFile(d.Path, os.O_WRONLY|os.O_SYNC, 0)
	}
	if err != nil {
		return fmt.Errorf("Platte nicht beschreibbar: %v", err)
	}
	defer f.Close()
	const block = 16 << 20
	buf := alignedBuf(block)
	start := time.Now()
	for off := uint64(0); off < d.Size; off += block {
		if ctx.Err() != nil {
			rep.Note = "abgebrochen, Platte nur teilweise gelöscht"
			return ctx.Err()
		}
		n := uint64(block)
		if d.Size-off < n {
			n = d.Size - off
		}
		if _, err := f.WriteAt(buf[:n], int64(off)); err != nil {
			return fmt.Errorf("Schreibfehler bei %s: %v", gb(off, d.Size), err)
		}
		el := time.Since(start).Seconds()
		done := off + n
		eta := int(el / float64(done) * float64(d.Size-done))
		j.progress(int(done*100/d.Size), fmt.Sprintf("%s von %s überschrieben", gb(done, d.Size), gb(d.Size, d.Size)), eta)
	}
	// No discard afterwards: some SSDs return undefined data for discarded
	// blocks, and the check must see the zeros.
	_ = f.Sync()
	return nil
}

// sampleOffsets: the first and last MiB and 2048 random 4 KiB blocks.
func sampleOffsets(size uint64) []uint64 {
	var offs []uint64
	for i := uint64(0); i < 256 && i*4096 < size; i++ {
		offs = append(offs, i*4096)
		if size > 1<<20 {
			offs = append(offs, size-(1<<20)+i*4096)
		}
	}
	blocks := size / 4096
	var b [8]byte
	for i := 0; i < sampleBlocks && blocks > 0; i++ {
		_, _ = rand.Read(b[:])
		offs = append(offs, (binary.LittleEndian.Uint64(b[:])%blocks)*4096)
	}
	return offs
}

var zeroHash = sha256.Sum256(make([]byte, 4096))

// alignedBuf: a buffer aligned to 4 KiB, as O_DIRECT needs.
func alignedBuf(n int) []byte {
	b := make([]byte, n+4096)
	off := 0
	if r := int(uintptr(unsafe.Pointer(&b[0])) & 4095); r != 0 {
		off = 4096 - r
	}
	return b[off : off+n]
}

// openDirect opens the disk for reading past the kernel's page cache, so a
// check sees what the disk returns now, not what was read before the erase.
func openDirect(dev string) (*os.File, error) {
	f, err := os.OpenFile(dev, os.O_RDONLY|syscall.O_DIRECT, 0)
	if err == nil {
		return f, nil
	}
	// fallback: drop the cache, then read normally
	_ = exec.Command("blockdev", "--flushbufs", dev).Run()
	_ = os.WriteFile("/proc/sys/vm/drop_caches", []byte("1"), 0o644) // #nosec G306 -- kernel knob
	return os.Open(dev)
}

// sampleHashes: hash of every sample; zero value for unreadable ones.
func sampleHashes(dev string, offs []uint64) [][32]byte {
	out := make([][32]byte, len(offs))
	f, err := openDirect(dev)
	if err != nil {
		return out
	}
	defer f.Close()
	buf := alignedBuf(4096)
	for i, o := range offs {
		if _, err := f.ReadAt(buf, int64(o)); err == nil {
			out[i] = sha256.Sum256(buf)
		}
	}
	return out
}

// checkSamples reads the samples past the cache: a sample is empty when all
// bytes are 0x00 or all 0xFF; unchanged when it still has its old content.
func checkSamples(dev string, offs []uint64, before [][32]byte, after string) sampleCheck {
	c := sampleCheck{After: "Nach " + after, Total: len(offs)}
	if strings.HasPrefix(after, "Nach ") {
		c.After = after
	}
	_ = exec.Command("blockdev", "--flushbufs", dev).Run()
	f, err := openDirect(dev)
	if err != nil {
		c.Unreadable = len(offs)
		return c
	}
	defer f.Close()
	buf := alignedBuf(4096)
	for i, o := range offs {
		if _, err := f.ReadAt(buf, int64(o)); err != nil {
			c.Unreadable++
			continue
		}
		if !uniform(buf) {
			c.NotEmpty++
			if i < len(before) && before[i] != ([32]byte{}) && before[i] != zeroHash && sha256.Sum256(buf) == before[i] {
				c.Unchanged++
			}
		}
	}
	return c
}

func uniform(b []byte) bool {
	v := b[0]
	if v != 0 && v != 0xFF {
		return false
	}
	for _, x := range b {
		if x != v {
			return false
		}
	}
	return true
}
