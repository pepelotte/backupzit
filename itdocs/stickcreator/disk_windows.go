//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

func powershell(script string) ([]byte, error) {
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	return cmd.Output()
}

// ensureAdmin starts the program again with administrator rights (writing
// to a disk needs them) and reports false in the first instance.
func ensureAdmin() bool {
	ok, _, _ := syscall.NewLazyDLL("shell32.dll").NewProc("IsUserAnAdmin").Call()
	if ok != 0 {
		return true
	}
	exe, err := os.Executable()
	if err != nil {
		return true
	}
	args := strings.Join(os.Args[1:], " ")
	ps := fmt.Sprintf("Start-Process -FilePath '%s' -Verb RunAs", strings.ReplaceAll(exe, "'", "''"))
	if args != "" {
		ps += fmt.Sprintf(" -ArgumentList '%s'", strings.ReplaceAll(args, "'", "''"))
	}
	if _, err := powershell(ps); err != nil {
		fmt.Println("Das Programm braucht Administratorrechte. Bitte mit Rechtsklick „Als Administrator ausführen“ starten.")
		fmt.Scanln()
	}
	return false
}

// listDisks lists USB and SD disks, never the system or boot disk.
func listDisks() ([]usbDisk, error) {
	out, err := powershell(`@(Get-Disk | Where-Object { ($_.BusType -eq 'USB' -or $_.BusType -eq 'SD' -or $_.BusType -eq 'MMC') -and -not $_.IsSystem -and -not $_.IsBoot } | Select-Object Number,FriendlyName,Size) | ConvertTo-Json -Compress`)
	if err != nil {
		return nil, fmt.Errorf("USB-Sticks nicht lesbar: %v", err)
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return nil, nil
	}
	if !strings.HasPrefix(s, "[") {
		s = "[" + s + "]"
	}
	var l []struct {
		Number       int
		FriendlyName string
		Size         uint64
	}
	if err := json.Unmarshal([]byte(s), &l); err != nil {
		return nil, err
	}
	var outL []usbDisk
	for _, d := range l {
		outL = append(outL, usbDisk{Number: d.Number, Name: d.FriendlyName, Size: d.Size, Path: fmt.Sprintf(`\\.\PhysicalDrive%d`, d.Number)})
	}
	return outL, nil
}

// prepareDisk removes the stick's partitions, so Windows holds no volume
// on it while it is written.
func prepareDisk(d usbDisk) error {
	_, _ = powershell(fmt.Sprintf(`Set-Disk -Number %d -IsReadOnly $false -ErrorAction SilentlyContinue; Clear-Disk -Number %d -RemoveData -RemoveOEM -Confirm:$false -ErrorAction SilentlyContinue`, d.Number, d.Number))
	return nil
}

func openDisk(d usbDisk) (diskWriter, error) {
	p, err := syscall.UTF16PtrFromString(d.Path)
	if err != nil {
		return nil, err
	}
	const fileFlagWriteThrough = 0x80000000
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil,
		syscall.OPEN_EXISTING, fileFlagWriteThrough, 0)
	if err != nil {
		return nil, errors.New("der Stick lässt sich nicht öffnen. Ist er noch eingesteckt?")
	}
	return os.NewFile(uintptr(h), d.Path), nil
}
