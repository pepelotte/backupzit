package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// A restore plan, as both apps send it in restore.estimate and restore.start
// (restore-00-schnittstelle.md, 4.3). The apps send it as text; the same text
// goes into the confirmation, so it is hashed exactly as received.

type planRef struct {
	Disk      int `json:"disk"`
	Partition int `json:"partition"`
}

type planPart struct {
	Source *planRef        `json:"source"`
	Size   json.RawMessage `json:"size"` // "same", "rest" or bytes
	New    *planNewFS      `json:"new,omitempty"`
	size   planSize        // parsed Size
}

type planNewFS struct {
	FS     string `json:"fs"`
	Label  string `json:"label"`
	Letter string `json:"letter"`
}

type planSize struct {
	same, rest bool
	bytes      uint64
}

type planDisk struct {
	TargetDisk int        `json:"target_disk"`
	Partitions []planPart `json:"partitions"`
}

type planPair struct {
	Source planRef `json:"source"`
	Target planRef `json:"target"`
}

type restorePlan struct {
	Version int    `json:"version"`
	Kind    string `json:"kind"`
	Source  struct {
		DeviceID string `json:"device_id"`
		JobID    int64  `json:"job_id"`
		RunID    int64  `json:"run_id"`
	} `json:"source"`
	Target struct {
		AgentID     int64           `json:"agent_id"`
		PairingCode string          `json:"pairing_code"`
		VM          json.RawMessage `json:"vm,omitempty"`
	} `json:"target"`
	Mode    string     `json:"mode"`
	Disks   []planDisk `json:"disks"`
	Pairs   []planPair `json:"pairs"`
	Options struct {
		NewHardware   bool `json:"new_hardware"`
		AutoReboot    bool `json:"auto_reboot"`
		BlockOriginal bool `json:"block_original"`
	} `json:"options"`
}

// planHash is sha256hex of the plan text, a part of the confirmation nonce.
func planHash(text string) string {
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])
}

func parsePlan(text string) (*restorePlan, error) {
	if len(text) > 64<<10 {
		return nil, fail("Der Plan ist zu groß")
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(text)))
	dec.DisallowUnknownFields()
	var p restorePlan
	if err := dec.Decode(&p); err != nil {
		return nil, fail("Der Plan ist ungültig: %v", err)
	}
	if p.Version != 1 {
		return nil, fail("Plan-Version %d wird nicht unterstützt", p.Version)
	}
	switch p.Kind {
	case "device":
	case "vm":
		return nil, errNoVirtualization
	default:
		return nil, fail("Unbekannte Art der Wiederherstellung %q", p.Kind)
	}
	if p.Source.RunID <= 0 || p.Source.JobID <= 0 || p.Target.AgentID <= 0 {
		return nil, fail("Im Plan fehlen Backup oder Zielgerät")
	}
	for i := range p.Disks {
		for j := range p.Disks[i].Partitions {
			pp := &p.Disks[i].Partitions[j]
			s, err := parseSize(pp.Size)
			if err != nil {
				return nil, err
			}
			pp.size = s
		}
	}
	return &p, nil
}

func parseSize(raw json.RawMessage) (planSize, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		switch s {
		case "same":
			return planSize{same: true}, nil
		case "rest":
			return planSize{rest: true}, nil
		}
		return planSize{}, fail("Unbekannte Größe %q", s)
	}
	var n uint64
	if err := json.Unmarshal(raw, &n); err != nil || n == 0 {
		return planSize{}, fail("Ungültige Größe %s", string(raw))
	}
	return planSize{bytes: n}, nil
}

// imagePartition is a partition of the backup (run.image_disks).
type imagePartition struct {
	Disk, Number int
	Size, Used   uint64
	Kind, FS     string
	Included     bool
}

// targetDisk is a disk of the device started from the stick.
type targetDisk struct {
	Number     int
	Size       uint64
	Removable  bool
	Partitions map[int]uint64 // number -> size
}

const (
	mib         = 1 << 20
	gib         = 1 << 30
	layoutSlack = 2 * mib // the protective MBR, both GPT copies and alignment
)

// layoutPart is one partition of the layout the restore agent writes to
// one target disk, in the order on the disk.
type layoutPart struct {
	Source    int    `json:"source,omitempty"`     // partition number in the backup; 0 = new, empty
	SizeBytes uint64 `json:"size_bytes,omitempty"` // 0 = as in the backup
	Grow      bool   `json:"grow,omitempty"`       // takes the rest of the disk
	NewFS     string `json:"new_fs,omitempty"`
	NewLabel  string `json:"new_label,omitempty"`
}

// diskLayout is sent with POST /runs/{id}/restore-disk as "layout".
type diskLayout struct {
	// Whole disk: the partition table is written anew.
	Partitions []layoutPart `json:"partitions,omitempty"`
	// Single partitions: the table stays, these targets are overwritten.
	Pairs []layoutPair `json:"pairs,omitempty"`
}

type layoutPair struct {
	Source int `json:"source"`
	Target int `json:"target"`
}

// restoreJob is one BackupZit restore run: one source disk to one target disk.
type restoreJob struct {
	SourceDisk int
	TargetDisk int
	Layout     diskLayout
	Bytes      uint64 // data to transfer
}

// planJobs checks the plan against the backup and the target device and
// turns it into restore runs. Errors are for the customer.
func planJobs(p *restorePlan, src []imagePartition, disks []targetDisk) ([]restoreJob, error) {
	part := func(r planRef) (*imagePartition, error) {
		for i := range src {
			if src[i].Disk == r.Disk && src[i].Number == r.Partition {
				if !src[i].Included {
					return nil, fail("Partition %d von Platte %d ist im Backup nicht enthalten", r.Partition, r.Disk)
				}
				return &src[i], nil
			}
		}
		return nil, fail("Partition %d von Platte %d gibt es im Backup nicht", r.Partition, r.Disk)
	}
	disk := func(n int) (*targetDisk, error) {
		for i := range disks {
			if disks[i].Number == n {
				if disks[i].Removable {
					return nil, fail("Platte %d ist der Restore-Stick oder ein Wechseldatenträger und kann nicht Ziel sein", n)
				}
				return &disks[i], nil
			}
		}
		return nil, fail("Platte %d gibt es im Zielgerät nicht", n)
	}
	used := map[planRef]bool{}
	var jobs []restoreJob
	switch p.Mode {
	case "whole", "multi":
		if len(p.Disks) == 0 || (p.Mode == "whole" && len(p.Disks) != 1) || len(p.Pairs) > 0 {
			return nil, fail("Der Plan passt nicht zur gewählten Art der Wiederherstellung")
		}
		efiOn, winOn := -1, -1
		seenTarget := map[int]bool{}
		for _, d := range p.Disks {
			td, err := disk(d.TargetDisk)
			if err != nil {
				return nil, err
			}
			if seenTarget[d.TargetDisk] {
				return nil, fail("Platte %d ist zweimal als Ziel gewählt", d.TargetDisk)
			}
			seenTarget[d.TargetDisk] = true
			if len(d.Partitions) == 0 {
				return nil, fail("Für Platte %d sind keine Partitionen geplant", d.TargetDisk)
			}
			// One BackupZit run reads one disk of the backup.
			srcDisk, rest := -1, 0
			var fixed uint64
			job := restoreJob{TargetDisk: d.TargetDisk}
			for _, pp := range d.Partitions {
				lp := layoutPart{}
				switch {
				case pp.Source == nil:
					if pp.New == nil || !strings.EqualFold(pp.New.FS, "ntfs") {
						return nil, fail("Eine neue Partition braucht ein Dateisystem (NTFS)")
					}
					if pp.size.same {
						return nil, fail("Eine neue Partition braucht eine Größe")
					}
					if len(pp.New.Label) > 32 || (pp.New.Letter != "" && (len(pp.New.Letter) != 1 || pp.New.Letter[0] < 'D' || pp.New.Letter[0] > 'Z')) {
						return nil, fail("Bezeichnung oder Laufwerksbuchstabe der neuen Partition ist ungültig")
					}
					lp.NewFS, lp.NewLabel = "ntfs", pp.New.Label
				default:
					sp, err := part(*pp.Source)
					if err != nil {
						return nil, err
					}
					if used[*pp.Source] {
						return nil, fail("Partition %d ist zweimal eingeplant", pp.Source.Partition)
					}
					used[*pp.Source] = true
					if srcDisk >= 0 && srcDisk != sp.Disk {
						return nil, fail("Auf eine Zielplatte können nur Partitionen einer Quellplatte zurückgespielt werden")
					}
					srcDisk = sp.Disk
					lp.Source = sp.Number
					job.Bytes += sp.Used
					switch sp.Kind {
					case "efi":
						efiOn = d.TargetDisk
					case "windows":
						winOn = d.TargetDisk
					}
					if !pp.size.same && (sp.Kind == "efi" || sp.Kind == "msr") {
						return nil, fail("Die Größe von EFI und MSR bleibt wie im Backup")
					}
					if pp.size.bytes > 0 && pp.size.bytes < minSize(sp) {
						return nil, fail("%s ist kleiner als die belegten Daten (mind. %s)", partName(sp), humanGB(minSize(sp)))
					}
				}
				switch {
				case pp.size.rest:
					rest++
					lp.Grow = true
				case pp.size.bytes > 0:
					lp.SizeBytes = alignUp(pp.size.bytes)
					fixed += lp.SizeBytes
				default:
					sp, _ := part(*pp.Source)
					fixed += alignUp(sp.Size)
				}
				job.Layout.Partitions = append(job.Layout.Partitions, lp)
			}
			if srcDisk < 0 {
				return nil, fail("Auf Platte %d ist keine Partition aus dem Backup geplant", d.TargetDisk)
			}
			if rest > 1 {
				return nil, fail("„Rest der Platte“ geht nur einmal je Platte")
			}
			if fixed+layoutSlack > td.Size || (rest == 1 && fixed+layoutSlack+gib > td.Size) {
				return nil, fail("Die Partitionen sind zusammen größer als Platte %d (%s)", d.TargetDisk, humanGB(td.Size))
			}
			for _, lp := range job.Layout.Partitions {
				if lp.Grow && lp.Source > 0 {
					for _, s := range src {
						if s.Disk == srcDisk && s.Number == lp.Source && td.Size-fixed-layoutSlack < minSize(&s) {
							return nil, fail("%s passt nicht mehr auf Platte %d (mind. %s)", partName(&s), d.TargetDisk, humanGB(minSize(&s)))
						}
					}
				}
			}
			// A partition that shrinks is written at its old size first, then
			// made smaller: its old size must fit from its new start.
			restLen := td.Size - fixed - layoutSlack
			off := uint64(mib)
			for _, lp := range job.Layout.Partitions {
				var orig uint64
				for _, s := range src {
					if lp.Source > 0 && s.Disk == srcDisk && s.Number == lp.Source {
						orig = s.Size
					}
				}
				length := lp.SizeBytes
				switch {
				case lp.Grow:
					length = restLen
				case length == 0:
					length = alignUp(orig)
				}
				if lp.Source > 0 && length < orig && off+alignUp(orig)+mib > td.Size {
					return nil, fail("Zum Verkleinern braucht Platte %d vorübergehend Platz für die alte Größe der Partition (%s ab ihrem Anfang)", d.TargetDisk, humanGB(orig))
				}
				off += length
			}
			job.SourceDisk = srcDisk
			jobs = append(jobs, job)
		}
		if winOn < 0 {
			return nil, fail("Die Windows-Partition fehlt im Plan")
		}
		if efiOn >= 0 && efiOn != winOn {
			return nil, fail("EFI und Windows müssen auf derselben Platte liegen")
		}
	case "partitions":
		if len(p.Pairs) == 0 || len(p.Disks) > 0 {
			return nil, fail("Bitte mindestens eine Partition zuordnen")
		}
		byTarget := map[int]int{} // target disk -> index in jobs
		seen := map[planRef]bool{}
		for _, pr := range p.Pairs {
			sp, err := part(pr.Source)
			if err != nil {
				return nil, err
			}
			td, err := disk(pr.Target.Disk)
			if err != nil {
				return nil, err
			}
			size, ok := td.Partitions[pr.Target.Partition]
			if !ok {
				return nil, fail("Partition %d gibt es auf Platte %d nicht", pr.Target.Partition, pr.Target.Disk)
			}
			if used[pr.Source] || seen[pr.Target] {
				return nil, fail("Eine Partition ist zweimal zugeordnet")
			}
			used[pr.Source], seen[pr.Target] = true, true
			if size < sp.Size {
				return nil, fail("%s passt nicht in Partition %d (mind. %s, so groß wie im Backup)", partName(sp), pr.Target.Partition, humanGB(sp.Size))
			}
			i, ok := byTarget[pr.Target.Disk]
			if !ok {
				jobs = append(jobs, restoreJob{SourceDisk: sp.Disk, TargetDisk: pr.Target.Disk})
				i = len(jobs) - 1
				byTarget[pr.Target.Disk] = i
			}
			j := &jobs[i]
			if j.SourceDisk != sp.Disk {
				return nil, fail("Auf eine Zielplatte können nur Partitionen einer Quellplatte zurückgespielt werden")
			}
			j.Layout.Pairs = append(j.Layout.Pairs, layoutPair{Source: sp.Number, Target: pr.Target.Partition})
			j.Bytes += sp.Used
		}
	default:
		return nil, fail("Unbekannte Art der Wiederherstellung %q", p.Mode)
	}
	return jobs, nil
}

// minSize is the least a restored partition may have: its used blocks and
// 10 % room, at least 1 GiB more, so Windows still starts.
func minSize(p *imagePartition) uint64 {
	m := p.Used + max(p.Used/10, gib)
	if m > p.Size {
		return p.Size
	}
	return alignUp(m)
}

func alignUp(n uint64) uint64 { return (n + mib - 1) / mib * mib }

func partName(p *imagePartition) string {
	switch p.Kind {
	case "windows":
		return "C:"
	case "efi":
		return "EFI"
	case "msr":
		return "MSR"
	case "recovery":
		return "Wiederherstellung"
	}
	return fmt.Sprintf("Partition %d", p.Number)
}

func humanGB(n uint64) string {
	g := float64(n) / 1e9
	if g < 10 {
		return strings.Replace(fmt.Sprintf("%.1f GB", g), ".", ",", 1)
	}
	return fmt.Sprintf("%.0f GB", g)
}

// pairingCode is shown on the screen of the device started from the stick
// and in the apps; the user compares both before the restore. It is
// derived from the agent's UUID, which the agent and the console know.
func pairingCode(agentUUID string) string {
	if agentUUID == "" {
		return ""
	}
	h := sha256.Sum256([]byte("itdocs-pair/v1\n" + strings.ToLower(agentUUID)))
	// No 0/O, 1/I/L: easy to read off a screen.
	const alphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	var b [6]byte
	for i := range b {
		b[i] = alphabet[int(h[i])%len(alphabet)]
	}
	return string(b[:3]) + "-" + string(b[3:])
}

// partitionKind names the role of a partition of a backup or a disk.
func partitionKind(gptType, fs, label string, mounts []string, size uint64) string {
	switch strings.ToUpper(gptType) {
	case "C12A7328-F81F-11D2-BA4B-00A0C93EC93B":
		return "efi"
	case "E3C9E316-0B5C-4DB8-817D-F92DF00215AE":
		return "msr"
	case "DE94BBA4-06D1-4D40-A16A-BFD50179D6AC":
		return "recovery"
	}
	fs = strings.ToLower(fs)
	for _, m := range mounts {
		if strings.HasPrefix(strings.ToUpper(m), "C:") {
			return "windows"
		}
	}
	switch {
	case gptType == "" && fs == "fat32" && size <= 1<<30:
		return "efi"
	case gptType == "" && fs == "" && size <= 128*mib:
		return "msr"
	case fs == "ntfs" && size <= 4<<30 && len(mounts) == 0:
		return "recovery"
	case fs == "ntfs" || fs == "refs" || fs == "fat32" || fs == "exfat":
		return "data"
	}
	return "other"
}
