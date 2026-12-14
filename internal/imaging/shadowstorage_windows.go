//go:build windows

package imaging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/max-zit/backupzit/internal/winenc"
)

var volumeGUIDRe = regexp.MustCompile(`^\\\\\?\\Volume\{[0-9A-Fa-f-]{36}\}\\$`)

type shadowInfo struct {
	Capacity uint64 `json:"capacity"`
	Free     uint64 `json:"free"`
	Exists   bool   `json:"exists"`
	Used     uint64 `json:"used"`
	Max      uint64 `json:"max"`
}

// ensureShadowStorage raises a too small shadow copy storage of each volume
// (see shadowPlan). notice reports a change, addErr a problem; neither stops
// the backup.
func ensureShadowStorage(ctx context.Context, volumes []string, notice func(string), addErr func(string, error)) {
	for _, vol := range volumes {
		if !volumeGUIDRe.MatchString(vol) {
			continue
		}
		var info shadowInfo
		out, err := shadowPS(ctx, `$id=`+psQuote(vol)+`
$v=Get-CimInstance Win32_Volume | Where-Object { $_.DeviceID -eq $id } | Select-Object -First 1
$s=Get-CimInstance Win32_ShadowStorage | Where-Object { $_.Volume.DeviceID -eq $id -and $_.DiffVolume.DeviceID -eq $id } | Select-Object -First 1
[pscustomobject]@{capacity=[uint64]$v.Capacity; free=[uint64]$v.FreeSpace; exists=[bool]$s; used=[uint64]$s.UsedSpace; max=[uint64]$s.MaxSpace} | ConvertTo-Json -Compress`)
		if err == nil {
			err = json.Unmarshal(bytes.TrimSpace(out), &info)
		}
		if err != nil {
			addErr(vol, fmt.Errorf("checking the shadow copy storage: %w", err))
			continue
		}
		if !info.Exists {
			// Windows creates the storage with its default with the first
			// snapshot; create it with a sufficient maximum instead.
			info.Max = 0
		}
		target, raise, warning := shadowPlan(info.Capacity, info.Free, info.Used, info.Max)
		if warning != "" {
			addErr(vol, errors.New(warning))
		}
		if !raise {
			continue
		}
		if err := setShadowStorage(ctx, vol, info.Exists, target); err != nil {
			addErr(vol, fmt.Errorf("raising the shadow copy storage to %d MB: %w", target>>20, err))
			continue
		}
		pct := float64(target) * 100 / float64(info.Capacity)
		if info.Exists {
			notice(fmt.Sprintf("Shadow copy storage of %s raised from %d MB to %d MB (%.0f %%), so Windows does not abort the backup", vol, info.Max>>20, target>>20, pct))
		} else {
			notice(fmt.Sprintf("Shadow copy storage of %s set up with %d MB (%.0f %%)", vol, target>>20, pct))
		}
	}
}

func setShadowStorage(ctx context.Context, vol string, exists bool, target uint64) error {
	size := fmt.Sprintf("[uint64]%d", target)
	var err error
	if exists {
		_, err = shadowPS(ctx, `$id=`+psQuote(vol)+`
$s=Get-CimInstance Win32_ShadowStorage | Where-Object { $_.Volume.DeviceID -eq $id -and $_.DiffVolume.DeviceID -eq $id } | Select-Object -First 1
Set-CimInstance -InputObject $s -Property @{MaxSpace=`+size+`}`)
	} else {
		var out []byte
		out, err = shadowPS(ctx, `$r=Invoke-CimMethod -ClassName Win32_ShadowStorage -MethodName Create -Arguments @{Volume=`+psQuote(vol)+`; DiffVolume=`+psQuote(vol)+`; MaxSpace=`+size+`}
$r.ReturnValue`)
		if err == nil && strings.TrimSpace(string(out)) != "0" {
			err = fmt.Errorf("Win32_ShadowStorage.Create returned %s", strings.TrimSpace(string(out)))
		}
	}
	if err == nil {
		return nil
	}
	// Fallback: vssadmin (sizes without unit are bytes).
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	verb := "resize"
	if !exists {
		verb = "add"
	}
	cmd := exec.CommandContext(cctx, "vssadmin.exe", verb, "shadowstorage", "/For="+vol, "/On="+vol, fmt.Sprintf("/MaxSize=%d", target)) // #nosec G204 -- fixed program; volume checked against volumeGUIDRe
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, verr := cmd.CombinedOutput()
	if verr != nil {
		return fmt.Errorf("%v; vssadmin: %v: %s", err, verr, lastLine(winenc.Text(out)))
	}
	return nil
}

func shadowPS(ctx context.Context, script string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	// #nosec G204 -- PowerShell script built by the agent; values are quoted with psQuote
	cmd := exec.CommandContext(cctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command",
		"[Console]::OutputEncoding=New-Object System.Text.UTF8Encoding $false; $ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; "+script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%w: %s", err, lastLine(winenc.Text(stderr.Bytes())))
	}
	return out, nil
}

func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
