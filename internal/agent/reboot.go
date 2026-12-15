package agent

import (
	"context"
	"os/exec"
	"runtime"
	"time"
)

// rebootLater restarts the machine 30 seconds after a restore asked for it
// (the Linux restore stick), once the result has been reported.
func (a *Agent) rebootLater() {
	if runtime.GOOS != "linux" {
		return
	}
	a.log.Info("restarting in 30 seconds, as the restore asked")
	go func() {
		time.Sleep(30 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := exec.CommandContext(ctx, "systemctl", "reboot").Run(); err != nil {
			a.log.Error("restart failed", "err", err)
		}
	}()
}
