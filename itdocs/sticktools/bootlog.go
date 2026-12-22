package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

// bootLog is the start protocol of the stick: warnings and errors of this
// start (all lines with all=1), casper's own log from the initramfs, and the
// state of the stick's services. Shown under "Startprotokoll".
func bootLog(ctx context.Context, all bool) map[string]any {
	args := []string{"-b", "-o", "short-precise", "--no-pager", "-n", "3000"}
	if !all {
		args = append(args, "-p", "warning")
	}
	journal := lines(ctx, "journalctl", args...)
	casper := []string{}
	if b, err := os.ReadFile("/var/log/casper.log"); err == nil {
		casper = tail(strings.Split(strings.TrimRight(string(b), "\n"), "\n"), 1000)
	}
	services := []map[string]string{}
	for _, u := range []string{"itdocs-rconfig", "itdocs-tools", "itdocs-gui", "backupzit-restore", "itdocs-mesh", "itdocs-stick-screen", "NetworkManager"} {
		st := strings.TrimSpace(out(ctx, "systemctl", "is-active", u+".service"))
		services = append(services, map[string]string{"unit": u, "state": st})
	}
	failed := lines(ctx, "systemctl", "--failed", "--no-legend", "--plain", "--no-pager")
	cmdline, _ := os.ReadFile("/proc/cmdline")
	return map[string]any{"journal": journal, "casper": casper, "services": services, "failed_units": failed,
		"cmdline": strings.TrimSpace(string(cmdline)), "kernel": strings.TrimSpace(out(ctx, "uname", "-r")), "all": all}
}

func out(ctx context.Context, name string, args ...string) string {
	b, _ := exec.CommandContext(ctx, name, args...).Output()
	return string(b)
}

func lines(ctx context.Context, name string, args ...string) []string {
	s := strings.TrimRight(out(ctx, name, args...), "\n")
	if s == "" {
		return []string{}
	}
	return strings.Split(s, "\n")
}

func tail(l []string, n int) []string {
	if len(l) > n {
		return l[len(l)-n:]
	}
	return l
}
