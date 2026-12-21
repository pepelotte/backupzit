//go:build !windows

package main

import (
	"errors"
	"os"
)

// Outside Windows only for tests: ITDOCS_CREATOR_TARGET is a file that
// plays the USB stick.

func ensureAdmin() bool { return true }

func listDisks() ([]usbDisk, error) {
	p := os.Getenv("ITDOCS_CREATOR_TARGET")
	if p == "" {
		return nil, errors.New("nur unter Windows")
	}
	return []usbDisk{{Name: "Test-Stick", Size: 32e9, Path: p}}, nil
}

func prepareDisk(d usbDisk) error { return nil }

func openDisk(d usbDisk) (diskWriter, error) {
	return os.OpenFile(d.Path, os.O_RDWR|os.O_CREATE, 0o644)
}
