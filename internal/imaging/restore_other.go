//go:build !windows && !linux

package imaging

import (
	"context"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// ListDisks returns all physical disks.
func ListDisks() ([]Disk, error) { return nil, ErrUnsupported }

// RestoreOptions configure an image restore.
type RestoreOptions struct {
	TargetDisk  int
	Image       int
	Progress    func(done, total uint64)
	KeepOffline bool
	// Layout is only written by the Linux restore stick.
	Layout *Layout
	// Log receives the steps (Linux restore stick).
	Log func(string)
}

// RestoreStats summarises an image restore.
type RestoreStats struct {
	Partitions   int
	BytesWritten uint64
	Duration     time.Duration
}

// Restore is not supported on this platform yet.
func Restore(context.Context, *repo.Repository, *repo.Snapshot, RestoreOptions) (*RestoreStats, error) {
	return nil, ErrUnsupported
}

// HardwareReport describes what PrepareForNewHardware changed.
type HardwareReport struct {
	WindowsVolume  string   `json:"windows_volume"`
	DriversEnabled []string `json:"drivers_enabled"`
	DriversAdded   int      `json:"drivers_added"`
	DriverSources  []string `json:"driver_sources,omitempty"`
	BootRebuilt    bool     `json:"boot_rebuilt"`
	Warnings       []string `json:"warnings,omitempty"`
}

// PrepareForNewHardware is Windows only.
func PrepareForNewHardware(context.Context, int, []string, func(string)) (*HardwareReport, error) {
	return nil, ErrUnsupported
}

// RecoveryDriverDirs is Windows only.
func RecoveryDriverDirs() []string { return nil }
