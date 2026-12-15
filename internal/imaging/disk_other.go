//go:build !windows

package imaging

import (
	"context"
	"errors"
	"time"

	"github.com/max-zit/backupzit/internal/repo"
)

// ErrUnsupported is returned on platforms without image support yet.
var ErrUnsupported = errors.New("disk imaging is currently only supported on Windows")

// BackupOptions configure an image backup.
type BackupOptions struct {
	Disk       int
	Partitions []int
	VSS        bool
	VSSTimeout time.Duration
	Hostname   string
	Version    string
	Tags       []string
	Progress   func(done, total uint64)
	Notice     func(string)
}

// Backup is not supported on this platform yet.
func Backup(context.Context, *repo.Repository, BackupOptions) (*repo.Snapshot, error) {
	return nil, ErrUnsupported
}
