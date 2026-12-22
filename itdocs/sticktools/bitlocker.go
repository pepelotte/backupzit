package main

import (
	"context"
	"os"
	"path/filepath"
)

// BitLocker partitions of the computer: locked ones can be opened with the
// recovery key (fs/unlock); opened ones are volume "bitlocker-<dev>" for the
// Windows tools and a source "bitlocker" for data rescue.
type blVol struct {
	Dev       string `json:"dev"`
	Vol       string `json:"vol"`
	Disk      int    `json:"disk"`
	Partition int    `json:"partition"`
	Size      uint64 `json:"size_bytes"`
	State     string `json:"state"` // locked | unlocked
	Windows   string `json:"windows,omitempty"`
}

func blFile(dev string) string  { return "/run/itdocs/bl/" + dev + "/dislocker-file" }
func blMount(dev string) string { return "/mnt/itdocs/bitlocker-" + dev }

func bitlockerVols(ctx context.Context) []blVol {
	out := []blVol{}
	disks, err := inventory(ctx, false)
	if err != nil {
		return out
	}
	for _, d := range disks {
		if d.Stick {
			continue
		}
		for _, p := range d.Partitions {
			if p.BitLocker != "locked" {
				continue
			}
			dev := filepath.Base(p.Path)
			v := blVol{Dev: dev, Vol: "bitlocker-" + dev, Disk: d.Number, Partition: p.Number, Size: p.Size, State: "locked"}
			if _, err := os.Stat(blFile(dev)); err == nil && isMounted(blMount(dev)) {
				v.State, v.Windows = "unlocked", windowsName(blMount(dev))
			}
			out = append(out, v)
		}
	}
	return out
}

// blOnDisk: is vol (a target folder's volume) on the disk of the BitLocker
// partition dev, or that partition itself?
func blOnDisk(disks []*Disk, vol, dev string) bool {
	if vol == "bitlocker-"+dev || vol == dev {
		return true
	}
	for _, d := range disks {
		for _, p := range d.Partitions {
			if filepath.Base(p.Path) == dev {
				return volOnDisk(disks, vol, d)
			}
		}
	}
	return false
}
