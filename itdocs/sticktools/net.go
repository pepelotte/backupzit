package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type netInfo struct {
	Kind      string `json:"kind"` // cable | wifi | mobile | none
	IP        string `json:"ip"`
	Interface string `json:"interface"`
	NICs      int    `json:"nics"`
}

func currentNetwork() netInfo {
	n := netInfo{Kind: "none"}
	ents, _ := os.ReadDir("/sys/class/net")
	for _, e := range ents {
		if _, err := os.Stat(filepath.Join("/sys/class/net", e.Name(), "device")); err == nil {
			n.NICs++
		}
	}
	out, err := exec.Command("ip", "-o", "route", "get", "1.1.1.1").Output()
	if err != nil {
		return n
	}
	f := strings.Fields(string(out))
	for i := 0; i+1 < len(f); i++ {
		switch f[i] {
		case "dev":
			n.Interface = f[i+1]
		case "src":
			n.IP = f[i+1]
		}
	}
	if n.IP == "" {
		return n
	}
	n.Kind = "cable"
	if _, err := os.Stat("/sys/class/net/" + n.Interface + "/wireless"); err == nil {
		n.Kind = "wifi"
	} else if strings.HasPrefix(n.Interface, "wwan") || strings.HasPrefix(n.Interface, "usb") {
		n.Kind = "mobile"
	}
	return n
}

type wifiNet struct {
	SSID     string `json:"ssid"`
	Signal   int    `json:"signal"`
	Secure   bool   `json:"secure"`
	Active   bool   `json:"active"`
	Security string `json:"security"`
}

func wifiList(ctx context.Context) ([]wifiNet, error) {
	_, _ = run(ctx, "nmcli", "device", "wifi", "rescan")
	time.Sleep(1500 * time.Millisecond)
	out, err := run(ctx, "nmcli", "-t", "-f", "ACTIVE,SSID,SIGNAL,SECURITY", "device", "wifi", "list")
	if err != nil {
		return nil, errors.New("Kein WLAN-Adapter gefunden")
	}
	seen := map[string]bool{}
	list := []wifiNet{}
	for _, l := range strings.Split(string(out), "\n") {
		f := splitNmcli(l)
		if len(f) < 4 || f[1] == "" || seen[f[1]] {
			continue
		}
		seen[f[1]] = true
		sig, _ := strconv.Atoi(f[2])
		list = append(list, wifiNet{SSID: f[1], Signal: sig, Secure: f[3] != "" && f[3] != "--", Active: f[0] == "yes", Security: f[3]})
	}
	return list, nil
}

// splitNmcli splits nmcli's terse output (":" separated, "\:" escaped).
func splitNmcli(l string) []string {
	out := []string{}
	var cur strings.Builder
	for i := 0; i < len(l); i++ {
		switch {
		case l[i] == '\\' && i+1 < len(l):
			i++
			cur.WriteByte(l[i])
		case l[i] == ':':
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(l[i])
		}
	}
	return append(out, cur.String())
}

func wifiConnect(ctx context.Context, ssid, password string) error {
	if ssid == "" {
		return errors.New("Bitte ein WLAN wählen")
	}
	args := []string{"device", "wifi", "connect", ssid}
	if password != "" {
		args = append(args, "password", password)
	}
	cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if _, err := run(cctx, "nmcli", args...); err != nil {
		return errors.New("Verbindung fehlgeschlagen. Kennwort prüfen")
	}
	return nil
}

// staticIP sets a fixed address on a cable interface (the first one if empty).
func staticIP(ctx context.Context, iface, cidr, gw, dns string) error {
	if _, _, err := net.ParseCIDR(cidr); err != nil {
		return errors.New("Adresse bitte als 192.168.1.50/24")
	}
	if net.ParseIP(gw) == nil {
		return errors.New("Gateway ungültig")
	}
	for _, d := range strings.Fields(strings.ReplaceAll(dns, ",", " ")) {
		if net.ParseIP(d) == nil {
			return errors.New("DNS ungültig")
		}
	}
	if iface == "" {
		ents, _ := os.ReadDir("/sys/class/net")
		for _, e := range ents {
			n := e.Name()
			if _, err := os.Stat("/sys/class/net/" + n + "/device"); err != nil {
				continue
			}
			if _, err := os.Stat("/sys/class/net/" + n + "/wireless"); err == nil {
				continue
			}
			iface = n
			break
		}
	}
	if iface == "" || strings.ContainsAny(iface, "/ ") {
		return errors.New("Keine Netzwerkkarte für Kabel gefunden")
	}
	if dns == "" {
		dns = gw
	}
	_, _ = run(ctx, "nmcli", "connection", "delete", "itdocs-static")
	if _, err := run(ctx, "nmcli", "connection", "add", "type", "ethernet", "ifname", iface, "con-name", "itdocs-static",
		"ipv4.method", "manual", "ipv4.addresses", cidr, "ipv4.gateway", gw, "ipv4.dns", strings.ReplaceAll(dns, ",", " ")); err != nil {
		return err
	}
	_, err := run(ctx, "nmcli", "connection", "up", "itdocs-static")
	return err
}

// loadFirmware copies the folder "firmware" from USB sticks to /lib/firmware.
func loadFirmware(ctx context.Context) (bool, error) {
	out, err := run(ctx, "lsblk", "-rpno", "NAME,TRAN,TYPE")
	if err != nil {
		return false, err
	}
	usb := []string{}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && f[1] == "usb" {
			usb = append(usb, f[0])
		}
	}
	found := false
	for _, dev := range usb {
		parts, _ := run(ctx, "lsblk", "-rpno", "NAME", dev)
		for _, p := range strings.Fields(string(parts)) {
			m := "/run/itdocs/usb/" + filepath.Base(p)
			_ = os.MkdirAll(m, 0o755)
			if _, err := run(ctx, "mount", "-o", "ro", p, m); err != nil {
				continue
			}
			if st, err := os.Stat(m + "/firmware"); err == nil && st.IsDir() {
				if _, err := run(ctx, "cp", "-rn", m+"/firmware/.", "/lib/firmware/"); err == nil {
					found = true
				}
			}
			_, _ = run(ctx, "umount", m)
		}
	}
	if found {
		_, _ = run(ctx, "udevadm", "trigger", "--subsystem-match=net", "--subsystem-match=pci", "--subsystem-match=usb", "--action=add")
	}
	return found, nil
}
