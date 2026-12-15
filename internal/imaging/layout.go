package imaging

import (
	"errors"
	"fmt"
	"strings"
)

// Layout changes how a disk image is written: the partitions in another
// order or size, new empty partitions (Partitions), or single partitions
// into existing ones while the partition table stays (Pairs). Management
// tools send it with an image restore; only agents with the capability
// "image-layout" (the Linux restore stick) can write it.
type Layout struct {
	Partitions []LayoutPart `json:"partitions,omitempty"`
	Pairs      []LayoutPair `json:"pairs,omitempty"`
	// Reboot restarts the machine after a successful restore.
	Reboot bool `json:"reboot,omitempty"`
}

// LayoutPart is one partition of the new table, in the order on the disk.
type LayoutPart struct {
	Source    int    `json:"source,omitempty"`     // partition number in the backup; 0 = new and empty
	SizeBytes uint64 `json:"size_bytes,omitempty"` // 0 = as in the backup
	Grow      bool   `json:"grow,omitempty"`       // takes the rest of the disk (once)
	NewFS     string `json:"new_fs,omitempty"`     // for new partitions: "ntfs"
	NewLabel  string `json:"new_label,omitempty"`
}

// LayoutPair writes backup partition Source into the existing partition Target.
type LayoutPair struct {
	Source int `json:"source"`
	Target int `json:"target"`
}

// SourcePart is what the layout needs to know of a partition of the backup.
type SourcePart struct {
	Number   int
	Offset   uint64
	Length   uint64
	GPTType  string
	GPTID    string
	Attrs    uint64
	Name     string
	Included bool
}

// PlacedPart is a partition of the new table with its place on the disk.
type PlacedPart struct {
	Number   int    // in the new table, from 1
	Source   int    // backup partition; 0 = new
	Offset   uint64 // bytes
	Length   uint64 // bytes, final
	OrigLen  uint64 // bytes in the backup (0 for new ones)
	GPTType  string
	GPTID    string // empty: a new random one
	Attrs    uint64
	Name     string
	NewFS    string
	NewLabel string
}

// Resized tells whether the file system must be resized after writing.
func (p PlacedPart) Resized() bool { return p.Source > 0 && p.Length != p.OrigLen }

const (
	layoutAlign = 1 << 20 // 1 MiB, like Windows
	// gptTail: the backup GPT (33 sectors of 512 bytes, or 6 of 4096) at the end.
	gptTail = 1 << 20
)

// PlaceLayout puts the partitions of l on a GPT disk of diskSize bytes: from
// 1 MiB on, aligned to 1 MiB, in the given order. A partition that shrinks
// is first written at its old size, so the old size must fit from its
// start; FitsWhileWriting reports that.
func PlaceLayout(src []SourcePart, l Layout, diskSize uint64) ([]PlacedPart, error) {
	if len(l.Partitions) == 0 {
		return nil, errors.New("layout has no partitions")
	}
	if len(l.Partitions) > 128 {
		return nil, errors.New("too many partitions")
	}
	byNum := map[int]SourcePart{}
	for _, p := range src {
		byNum[p.Number] = p
	}
	usable := diskSize - gptTail
	if diskSize < 2*gptTail {
		return nil, errors.New("disk too small")
	}
	out := make([]PlacedPart, len(l.Partitions))
	used := map[int]bool{}
	grow := -1
	var fixed uint64
	for i, lp := range l.Partitions {
		pp := PlacedPart{Number: i + 1, Source: lp.Source}
		switch {
		case lp.Source == 0:
			if !strings.EqualFold(lp.NewFS, "ntfs") {
				return nil, fmt.Errorf("new partition %d: file system %q not supported", i+1, lp.NewFS)
			}
			if lp.SizeBytes == 0 && !lp.Grow {
				return nil, fmt.Errorf("new partition %d needs a size", i+1)
			}
			pp.GPTType, pp.NewFS, pp.NewLabel, pp.Name = GPTTypeBasicData, "ntfs", lp.NewLabel, "Basic data partition"
		default:
			sp, ok := byNum[lp.Source]
			if !ok || !sp.Included {
				return nil, fmt.Errorf("partition %d is not in the backup", lp.Source)
			}
			if used[lp.Source] {
				return nil, fmt.Errorf("partition %d is used twice", lp.Source)
			}
			used[lp.Source] = true
			pp.OrigLen, pp.GPTType, pp.GPTID, pp.Attrs, pp.Name = sp.Length, sp.GPTType, sp.GPTID, sp.Attrs, sp.Name
		}
		switch {
		case lp.Grow:
			if grow >= 0 {
				return nil, errors.New("only one partition can take the rest of the disk")
			}
			grow = i
		case lp.SizeBytes > 0:
			pp.Length = alignUp(lp.SizeBytes)
		default:
			pp.Length = alignUp(pp.OrigLen)
		}
		fixed += pp.Length
		out[i] = pp
	}
	if layoutAlign+fixed > usable {
		return nil, fmt.Errorf("the partitions need %d bytes, the disk has %d", layoutAlign+fixed, usable)
	}
	if grow >= 0 {
		rest := (usable - layoutAlign - fixed) / layoutAlign * layoutAlign
		if rest < layoutAlign {
			return nil, errors.New("no room left for the partition that takes the rest")
		}
		out[grow].Length = rest
	}
	off := uint64(layoutAlign)
	for i := range out {
		out[i].Offset = off
		off += out[i].Length
	}
	return out, nil
}

// FitsWhileWriting checks that every partition that shrinks can first be
// written at its old size from its new start.
func FitsWhileWriting(parts []PlacedPart, diskSize uint64) error {
	for _, p := range parts {
		if p.Source > 0 && p.Length < p.OrigLen && p.Offset+alignUp(p.OrigLen) > diskSize-gptTail {
			return fmt.Errorf("partition %d can only be made smaller on a disk with room for its old size (%d bytes from its start)", p.Source, p.OrigLen)
		}
	}
	return nil
}

func alignUp(n uint64) uint64 { return (n + layoutAlign - 1) / layoutAlign * layoutAlign }
