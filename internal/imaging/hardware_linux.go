//go:build linux

package imaging

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// HardwareReport describes what PrepareForNewHardware changed.
type HardwareReport struct {
	WindowsVolume  string   `json:"windows_volume"`
	DriversEnabled []string `json:"drivers_enabled"`
	DriversAdded   int      `json:"drivers_added"`
	DriverSources  []string `json:"driver_sources,omitempty"`
	BootRebuilt    bool     `json:"boot_rebuilt"`
	Warnings       []string `json:"warnings,omitempty"`
}

// PrepareForNewHardware lets a restored Windows start on another disk
// controller: from the restore stick it sets the boot start of the common
// disk controller drivers in the offline registry (hivex). Adding drivers
// (DISM) and rebuilding boot files need Windows; extra driver folders are
// reported as a warning.
func PrepareForNewHardware(ctx context.Context, diskNumber int, driverDirs []string, log func(string)) (*HardwareReport, error) {
	dev, d, err := diskDevice(diskNumber)
	if err != nil {
		return nil, err
	}
	rep := &HardwareReport{DriversEnabled: []string{}}
	if len(driverDirs) > 0 {
		rep.Warnings = append(rep.Warnings, "extra drivers are not added from the restore stick: "+strings.Join(driverDirs, ";"))
	}
	mnt, err := os.MkdirTemp("", "bz-win-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(mnt)
	for _, p := range d.Partitions {
		if !strings.EqualFold(p.FileSystem, "NTFS") {
			continue
		}
		node := partDev(dev, p.Number)
		if err := run(ctx, nil, "ntfs-3g", "-o", "remove_hiberfile", node, mnt); err != nil {
			continue
		}
		hive := filepath.Join(mnt, "Windows", "System32", "config", "SYSTEM")
		if _, err := os.Stat(hive); err != nil {
			_ = run(ctx, nil, "umount", mnt)
			continue
		}
		rep.WindowsVolume = fmt.Sprintf("disk %d partition %d", diskNumber, p.Number)
		log("Windows gefunden auf Partition " + fmt.Sprint(p.Number))
		enabled, err := enableBootDriversHivex(ctx, hive)
		_ = run(ctx, nil, "umount", mnt)
		if err != nil {
			return rep, err
		}
		rep.DriversEnabled = enabled
		return rep, nil
	}
	return rep, fmt.Errorf("no Windows installation found on disk %d", diskNumber)
}

// enableBootDriversHivex sets Start=0 and removes StartOverride for the known
// disk controller drivers that exist in the hive.
func enableBootDriversHivex(ctx context.Context, hive string) ([]string, error) {
	cur, err := exec.CommandContext(ctx, "hivexget", hive, `\Select`, "Current").Output()
	if err != nil {
		return nil, fmt.Errorf("read the current control set: %w", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(cur)))
	if err != nil || n < 1 || n > 999 {
		return nil, fmt.Errorf("unexpected current control set %q", strings.TrimSpace(string(cur)))
	}
	cs := fmt.Sprintf("ControlSet%03d", n)
	var reg strings.Builder
	reg.WriteString("Windows Registry Editor Version 5.00\n\n")
	var enabled []string
	for _, name := range bootStorageDrivers {
		key := `\` + cs + `\Services\` + name
		start, err := exec.CommandContext(ctx, "hivexget", hive, key, "Start").Output()
		if err != nil {
			continue // driver not in this Windows
		}
		_, overrideErr := exec.CommandContext(ctx, "hivexget", hive, key+`\StartOverride`).Output()
		if strings.TrimSpace(string(start)) == "0" && overrideErr != nil {
			continue
		}
		fmt.Fprintf(&reg, "[HKEY_LOCAL_MACHINE\\SYSTEM%s]\n\"Start\"=dword:00000000\n\n", key)
		if overrideErr == nil {
			fmt.Fprintf(&reg, "[-HKEY_LOCAL_MACHINE\\SYSTEM%s\\StartOverride]\n\n", key)
		}
		enabled = append(enabled, name)
	}
	if len(enabled) == 0 {
		return enabled, nil
	}
	f, err := os.CreateTemp("", "bz-*.reg")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(reg.String()); err != nil {
		return nil, err
	}
	_ = f.Close()
	if err := run(ctx, nil, "hivexregedit", "--merge", "--prefix", `HKEY_LOCAL_MACHINE\SYSTEM`, hive, f.Name()); err != nil {
		return nil, fmt.Errorf("change the registry: %w", err)
	}
	return enabled, nil
}

// RecoveryDriverDirs: the restore stick has no driver folders.
func RecoveryDriverDirs() []string { return nil }
