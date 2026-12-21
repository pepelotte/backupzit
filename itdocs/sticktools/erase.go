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
	"time"
)

// Erasing a disk, always the safe way (decision IT DOCS, 21.12.2026):
//   NVMe SSD:  Sanitize (block erase, else crypto erase), else Format with user data erase
//   SATA:      ATA Secure Erase (enhanced if possible)
//   otherwise: once with zeros (also when Secure Erase is blocked)
// Then a sample check: 2048 random blocks plus start and end of the disk.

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
}

const sampleBlocks = 2048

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
	before := sampleHashes(d.Path, d.Size, sampleOffsets(d.Size))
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
	j.progress(-1, "Stichprobe wird geprüft …", 0)
	offs := sampleOffsets(d.Size)
	rep.Samples = len(offs)
	if rep.Method == "nvme_crypto_erase" {
		// Crypto erase leaves random data: check that nothing old is left.
		after := sampleHashes(d.Path, d.Size, offs)
		same := 0
		for i := range after {
			if after[i] == before[i] && before[i] != zeroHash {
				same++
			}
		}
		rep.VerifiedOK = same == 0
	} else {
		rep.VerifiedOK = uniformSamples(d.Path, offs)
	}
	rep.Finished = time.Now().Format(time.RFC3339)
	_, _ = run(ctx, "partprobe", d.Path)
	invMu.Lock()
	invCache = nil
	invMu.Unlock()
	if !rep.VerifiedOK {
		return map[string]any{"report": rep}, errors.New("Die Stichprobe hat noch Daten gefunden. Bitte erneut löschen")
	}
	j.logf("Gelöscht mit %s, Stichprobe von %d Stellen in Ordnung", rep.MethodText, rep.Samples)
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
	f, err := os.OpenFile(d.Path, os.O_WRONLY|os.O_SYNC, 0)
	if err != nil {
		return fmt.Errorf("Platte nicht beschreibbar: %v", err)
	}
	defer f.Close()
	const block = 16 << 20
	buf := make([]byte, block)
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
	if d.Bus != "usb" && !d.Rotational {
		_, _ = run(ctx, "blkdiscard", d.Path) // SSD: give the blocks back as well
	}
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

func sampleHashes(dev string, size uint64, offs []uint64) [][32]byte {
	out := make([][32]byte, len(offs))
	f, err := os.Open(dev)
	if err != nil {
		return out
	}
	defer f.Close()
	buf := make([]byte, 4096)
	for i, o := range offs {
		if _, err := f.ReadAt(buf, int64(o)); err == nil {
			out[i] = sha256.Sum256(buf)
		}
	}
	return out
}

// uniformSamples: every sample reads as all 0x00 (or all 0xFF after a block erase).
func uniformSamples(dev string, offs []uint64) bool {
	_ = exec.Command("blockdev", "--flushbufs", dev).Run()
	f, err := os.Open(dev)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 4096)
	for _, o := range offs {
		if _, err := f.ReadAt(buf, int64(o)); err != nil {
			return false
		}
		v := buf[0]
		if v != 0 && v != 0xFF {
			return false
		}
		for _, c := range buf {
			if c != v {
				return false
			}
		}
	}
	return true
}
