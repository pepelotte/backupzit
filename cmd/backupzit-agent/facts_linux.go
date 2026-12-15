//go:build linux

package main

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// machineFacts describes the machine started from the restore stick for the
// management tools: model, firmware, memory, network. "image-layout" tells
// the console that this agent writes changed partition layouts.
func machineFacts() json.RawMessage {
	dmi := func(f string) string {
		b, _ := os.ReadFile("/sys/class/dmi/id/" + f) // #nosec G304 -- sysfs
		s := strings.TrimSpace(string(b))
		if strings.EqualFold(s, "To Be Filled By O.E.M.") || strings.EqualFold(s, "System Product Name") || strings.EqualFold(s, "Default string") {
			return ""
		}
		return s
	}
	f := map[string]any{"capabilities": []string{"image-layout"}, "vendor": dmi("sys_vendor"), "firmware": "bios"}
	model := dmi("product_name")
	// Lenovo keeps the marketing name in product_version.
	if v := dmi("product_version"); strings.EqualFold(dmi("sys_vendor"), "LENOVO") && v != "" {
		model = v
	}
	if model != "" && f["vendor"] != "" && !strings.HasPrefix(strings.ToLower(model), strings.ToLower(f["vendor"].(string))) {
		model = titleVendor(f["vendor"].(string)) + " " + model
	}
	f["model"] = model
	if _, err := os.Stat("/sys/firmware/efi"); err == nil {
		f["firmware"] = "uefi"
		if m, _ := filepath.Glob("/sys/firmware/efi/efivars/SecureBoot-*"); len(m) > 0 {
			if b, err := os.ReadFile(m[0]); err == nil && len(b) >= 5 { // #nosec G304 -- efivarfs
				f["secure_boot"] = b[4] == 1
			}
		}
	}
	if mf, err := os.Open("/proc/meminfo"); err == nil {
		sc := bufio.NewScanner(mf)
		for sc.Scan() {
			if fields := strings.Fields(sc.Text()); len(fields) >= 2 && fields[0] == "MemTotal:" {
				kb, _ := strconv.ParseInt(fields[1], 10, 64)
				f["ram_bytes"] = kb * 1024
			}
		}
		_ = mf.Close()
	}
	f["network"] = network()
	if b, err := os.ReadFile("/run/itdocs/measured.json"); err == nil && json.Valid(b) {
		f["measured"] = json.RawMessage(b)
	}
	b, _ := json.Marshal(f)
	return b
}

func titleVendor(v string) string {
	switch strings.ToUpper(v) {
	case "LENOVO":
		return "Lenovo"
	case "HP", "HEWLETT-PACKARD":
		return "HP"
	case "DELL INC.":
		return "Dell"
	}
	return v
}

// network is the interface of the default route: cable, wifi or none.
func network() map[string]any {
	out, err := exec.Command("ip", "-o", "route", "get", "1.1.1.1").Output()
	if err != nil {
		return map[string]any{"kind": "none", "ip": "", "interface": ""}
	}
	fields := strings.Fields(string(out))
	dev, src := "", ""
	for i := 0; i+1 < len(fields); i++ {
		switch fields[i] {
		case "dev":
			dev = fields[i+1]
		case "src":
			src = fields[i+1]
		}
	}
	kind := "cable"
	if _, err := os.Stat("/sys/class/net/" + dev + "/wireless"); err == nil {
		kind = "wifi"
	}
	name := dev
	if b, err := exec.Command("udevadm", "info", "-q", "property", "-p", "/sys/class/net/"+dev).Output(); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(l, "ID_MODEL_FROM_DATABASE="); ok && v != "" {
				name = v
			}
		}
	}
	return map[string]any{"kind": kind, "ip": src, "interface": name}
}
