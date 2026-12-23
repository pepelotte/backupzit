package main

// Hardware facts and live measurements for the hardware tests (hwtests.go):
// what the computer is (dmidecode, lscpu, PCI), its sensors (hwmon), CPU
// clock, power (RAPL), throttling and the hardware error sources of the
// kernel (machine checks, EDAC, PCIe AER, GPU hangs). Every source is
// optional: a computer without it simply shows less.

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var sysRoot = "" // tests point this at a fake /sys

func readTrim(p string) string {
	b, err := os.ReadFile(sysRoot + p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readInt(p string) (int64, bool) {
	v, err := strconv.ParseInt(readTrim(p), 10, 64)
	return v, err == nil
}

func cmdOut(ctx context.Context, name string, args ...string) string {
	c, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	b, _ := exec.CommandContext(c, name, args...).Output()
	return string(b)
}

// ---------- what the computer is

type machineInfo struct {
	Vendor, Product, Serial, Family    string
	Board, BoardVendor, BIOS, BIOSDate string
	Chassis                            string
	CPU                                string
	Cores, Threads                     int
	MaxMHz                             int
	RAMBytes                           uint64
	DIMMs                              []dimm
	GPUs                               []gpuInfo
	NICs                               []nicInfo
	Disks                              []string
	SecureBoot, TPM                    string
	Battery                            *battery
	Kernel                             string
}

type dimm struct {
	Slot, Size, Type, Speed, Vendor, Part string
}

type gpuInfo struct {
	Name, Driver, Slot string
}

type nicInfo struct {
	Name, Kind, MAC, Driver, Model string
}

type battery struct {
	Name          string
	HealthPercent int // full / design
	ChargePercent int
	Cycles        int
	Status        string
	FullWh, DesWh float64
}

// dmiSections parses "dmidecode -t …" into sections of key/value lines.
func dmiSections(out string) []map[string]string {
	var res []map[string]string
	var cur map[string]string
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.HasPrefix(l, "Handle "):
			cur = map[string]string{}
			res = append(res, cur)
		case cur != nil && len(l) > 0 && l[0] != '\t' && cur["_title"] == "":
			cur["_title"] = strings.TrimSpace(l)
		case cur != nil && strings.HasPrefix(l, "\t") && !strings.HasPrefix(l, "\t\t"):
			if k, v, ok := strings.Cut(strings.TrimSpace(l), ":"); ok {
				cur[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
	}
	return res
}

func clean(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "to be filled by o.e.m.", "default string", "not specified", "system serial number", "system product name",
		"system manufacturer", "none", "unknown", "0123456789", "not applicable":
		return ""
	}
	return strings.TrimSpace(s)
}

func readMachine(ctx context.Context) machineInfo {
	m := machineInfo{}
	for _, s := range dmiSections(cmdOut(ctx, "dmidecode", "-t", "0,1,2,3,17")) {
		switch s["_title"] {
		case "BIOS Information":
			m.BIOS = clean(s["Vendor"] + " " + s["Version"])
			m.BIOSDate = clean(s["Release Date"])
		case "System Information":
			m.Vendor, m.Product, m.Serial, m.Family = clean(s["Manufacturer"]), clean(s["Product Name"]), clean(s["Serial Number"]), clean(s["Family"])
			if v := clean(s["Version"]); v != "" && m.Product != "" && !strings.Contains(m.Product, v) && len(v) < 30 {
				m.Product += " " + v
			}
		case "Base Board Information":
			m.Board, m.BoardVendor = clean(s["Product Name"]), clean(s["Manufacturer"])
		case "Chassis Information":
			m.Chassis = clean(s["Type"])
		case "Memory Device":
			sz := s["Size"]
			if sz == "" || strings.HasPrefix(sz, "No Module") {
				continue
			}
			sp := clean(s["Configured Memory Speed"])
			if sp == "" {
				sp = clean(s["Speed"])
			}
			m.DIMMs = append(m.DIMMs, dimm{Slot: clean(s["Locator"]), Size: sz, Type: clean(s["Type"]), Speed: sp,
				Vendor: clean(s["Manufacturer"]), Part: clean(s["Part Number"])})
		}
	}
	// CPU
	var ls struct {
		Lscpu []struct{ Field, Data string } `json:"lscpu"`
	}
	if json.Unmarshal([]byte(cmdOut(ctx, "lscpu", "-J")), &ls) == nil {
		f := map[string]string{}
		for _, x := range ls.Lscpu {
			f[strings.TrimSuffix(x.Field, ":")] = x.Data
		}
		m.CPU = strings.Join(strings.Fields(f["Model name"]), " ")
		m.Threads, _ = strconv.Atoi(f["CPU(s)"])
		cps, _ := strconv.Atoi(f["Core(s) per socket"])
		so, _ := strconv.Atoi(f["Socket(s)"])
		m.Cores = cps * max(so, 1)
		if v, err := strconv.ParseFloat(f["CPU max MHz"], 64); err == nil {
			m.MaxMHz = int(v)
		}
	}
	if mi := memInfo(); mi["MemTotal"] > 0 {
		m.RAMBytes = mi["MemTotal"]
	}
	m.GPUs = gpus(ctx)
	m.NICs = nics(ctx)
	// security
	m.SecureBoot = readSecureBoot()
	m.TPM = "keiner gefunden"
	if v := readTrim("/sys/class/tpm/tpm0/tpm_version_major"); v != "" {
		m.TPM = "TPM " + v + ".0"
	} else if _, err := os.Stat(sysRoot + "/sys/class/tpm/tpm0"); err == nil {
		m.TPM = "vorhanden"
	}
	m.Battery = readBattery()
	m.Kernel = strings.TrimSpace(cmdOut(ctx, "uname", "-r"))
	if ds, err := inventory(ctx, false); err == nil {
		for _, d := range ds {
			if !d.Stick {
				m.Disks = append(m.Disks, strings.TrimSpace(d.Model+" · "+gb(d.Size, d.Size)))
			}
		}
	}
	return m
}

// readSecureBoot: an | aus | kein UEFI (BIOS-Modus) | unbekannt
func readSecureBoot() string {
	if b, err := os.ReadFile(sysRoot + "/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c"); err == nil && len(b) > 0 {
		return map[bool]string{true: "an", false: "aus"}[b[len(b)-1] == 1]
	}
	if _, err := os.Stat(sysRoot + "/sys/firmware/efi"); err != nil {
		return "kein UEFI (BIOS-Modus)"
	}
	return "unbekannt"
}

func (m machineInfo) Name() string {
	n := strings.TrimSpace(m.Vendor + " " + m.Product)
	if n == "" {
		n = strings.TrimSpace(m.BoardVendor + " " + m.Board)
	}
	if n == "" {
		n = "Unbekannter Computer"
	}
	return n
}

func memInfo() map[string]uint64 {
	out := map[string]uint64{}
	f, err := os.Open(sysRoot + "/proc/meminfo")
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) >= 2 {
			v, _ := strconv.ParseUint(fs[1], 10, 64)
			out[strings.TrimSuffix(fs[0], ":")] = v * 1024
		}
	}
	return out
}

var pciLine = regexp.MustCompile(`^(\S+) "([^"]*)" "([^"]*)" "([^"]*)"`)

func pciDevices(ctx context.Context) []map[string]string {
	var res []map[string]string
	var cur map[string]string
	for _, l := range strings.Split(cmdOut(ctx, "lspci", "-mm", "-k"), "\n") {
		if m := pciLine.FindStringSubmatch(l); m != nil {
			cur = map[string]string{"slot": m[1], "class": m[2], "vendor": m[3], "device": m[4]}
			res = append(res, cur)
		} else if cur != nil && strings.HasPrefix(strings.TrimSpace(l), "Driver:") {
			cur["driver"] = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "Driver:"))
		}
	}
	return res
}

func gpus(ctx context.Context) []gpuInfo {
	var out []gpuInfo
	for _, d := range pciDevices(ctx) {
		c := strings.ToLower(d["class"])
		if strings.Contains(c, "vga") || strings.Contains(c, "3d") || strings.Contains(c, "display") {
			out = append(out, gpuInfo{Name: shortVendor(d["vendor"]) + " " + d["device"], Driver: d["driver"], Slot: d["slot"]})
		}
	}
	return out
}

func shortVendor(v string) string {
	for _, k := range []string{"Intel", "NVIDIA", "AMD", "Realtek", "Broadcom", "Qualcomm", "MediaTek", "Marvell", "Aquantia"} {
		if strings.Contains(v, k) {
			return k
		}
	}
	if strings.Contains(v, "Advanced Micro Devices") {
		return "AMD"
	}
	return v
}

func nics(ctx context.Context) []nicInfo {
	var out []nicInfo
	ents, _ := os.ReadDir(sysRoot + "/sys/class/net")
	for _, e := range ents {
		n := e.Name()
		if n == "lo" || strings.HasPrefix(n, "docker") || strings.HasPrefix(n, "veth") || strings.HasPrefix(n, "wg") {
			continue
		}
		base := "/sys/class/net/" + n
		if _, err := os.Stat(sysRoot + base + "/device"); err != nil {
			continue // virtual
		}
		kind := "Kabel"
		if _, err := os.Stat(sysRoot + base + "/wireless"); err == nil {
			kind = "WLAN"
		} else if strings.HasPrefix(n, "ww") {
			kind = "Mobilfunk"
		}
		drv := ""
		if l, err := os.Readlink(sysRoot + base + "/device/driver"); err == nil {
			drv = filepath.Base(l)
		}
		model := ""
		if l, err := os.Readlink(sysRoot + base + "/device"); err == nil {
			slot := filepath.Base(l)
			for _, d := range pciDevices(ctx) {
				if strings.HasSuffix(slot, d["slot"]) {
					model = shortVendor(d["vendor"]) + " " + d["device"]
				}
			}
			if model == "" && strings.Contains(l, "usb") {
				model = "USB-Adapter"
			}
		}
		out = append(out, nicInfo{Name: n, Kind: kind, MAC: readTrim(base + "/address"), Driver: drv, Model: model})
	}
	return out
}

func readBattery() *battery {
	ents, _ := filepath.Glob(sysRoot + "/sys/class/power_supply/BAT*")
	for _, p := range ents {
		p = strings.TrimPrefix(p, sysRoot)
		b := &battery{Name: strings.TrimSpace(readTrim(p+"/manufacturer") + " " + readTrim(p+"/model_name")), Status: readTrim(p + "/status")}
		full, ok1 := readInt(p + "/energy_full")
		des, ok2 := readInt(p + "/energy_full_design")
		if !ok1 || !ok2 {
			full, ok1 = readInt(p + "/charge_full")
			des, ok2 = readInt(p + "/charge_full_design")
		}
		if ok1 && ok2 && des > 0 {
			b.HealthPercent = int(full * 100 / des)
			b.FullWh, b.DesWh = float64(full)/1e6, float64(des)/1e6
		}
		if v, ok := readInt(p + "/capacity"); ok {
			b.ChargePercent = int(v)
		}
		if v, ok := readInt(p + "/cycle_count"); ok {
			b.Cycles = int(v)
		}
		return b
	}
	return nil
}

func onBattery() bool {
	ents, _ := filepath.Glob(sysRoot + "/sys/class/power_supply/*")
	hasAC, acOnline := false, false
	for _, p := range ents {
		p = strings.TrimPrefix(p, sysRoot)
		if readTrim(p+"/type") == "Mains" {
			hasAC = true
			if readTrim(p+"/online") == "1" {
				acOnline = true
			}
		}
	}
	return hasAC && !acOnline
}

// ---------- sensors

type sensor struct {
	Chip, Label, Kind string // kind: temp | fan | volt | power
	Value             float64
	Crit              float64
}

func readSensors() []sensor {
	var out []sensor
	chips, _ := filepath.Glob(sysRoot + "/sys/class/hwmon/hwmon*")
	for _, c := range chips {
		c = strings.TrimPrefix(c, sysRoot)
		name := readTrim(c + "/name")
		files, _ := filepath.Glob(sysRoot + c + "/*_input")
		sort.Strings(files)
		for _, f := range files {
			f = strings.TrimPrefix(f, sysRoot)
			base := strings.TrimSuffix(filepath.Base(f), "_input")
			v, ok := readInt(f)
			if !ok {
				continue
			}
			s := sensor{Chip: name, Label: readTrim(c + "/" + base + "_label")}
			if s.Label == "" {
				s.Label = base
			}
			switch {
			case strings.HasPrefix(base, "temp"):
				s.Kind, s.Value = "temp", float64(v)/1000
				if cr, ok := readInt(c + "/" + base + "_crit"); ok && cr > 0 {
					s.Crit = float64(cr) / 1000
				} else if mx, ok := readInt(c + "/" + base + "_max"); ok && mx > 0 {
					s.Crit = float64(mx) / 1000
				}
				if s.Value <= -40 || s.Value > 150 {
					continue
				}
			case strings.HasPrefix(base, "fan"):
				s.Kind, s.Value = "fan", float64(v)
			case strings.HasPrefix(base, "in"):
				s.Kind, s.Value = "volt", float64(v)/1000
			case strings.HasPrefix(base, "power"):
				s.Kind, s.Value = "power", float64(v)/1e6
			default:
				continue
			}
			out = append(out, s)
		}
		// amdgpu reports power as power1_average
		if v, ok := readInt(c + "/power1_average"); ok && name == "amdgpu" {
			out = append(out, sensor{Chip: name, Label: "GPU-Leistung", Kind: "power", Value: float64(v) / 1e6})
		}
	}
	return out
}

// cpuTemp: the CPU package temperature (or the hottest core), and its limit.
func cpuTemp(ss []sensor) (float64, float64, bool) {
	best, crit, found := 0.0, 0.0, false
	for _, prefer := range [][2]string{{"coretemp", "Package"}, {"k10temp", "Tctl"}, {"k10temp", "Tdie"}, {"zenpower", "Tdie"}, {"coretemp", ""}, {"k10temp", ""}, {"cpu_thermal", ""}, {"acpitz", ""}} {
		for _, s := range ss {
			if s.Kind == "temp" && s.Chip == prefer[0] && strings.Contains(s.Label, prefer[1]) {
				if !found || s.Value > best {
					best, crit, found = s.Value, s.Crit, true
				}
			}
		}
		if found {
			return best, crit, true
		}
	}
	return 0, 0, false
}

func gpuTemp(ss []sensor) (float64, bool) {
	for _, s := range ss {
		if s.Kind == "temp" && (s.Chip == "amdgpu" || s.Chip == "nouveau" || s.Chip == "radeon" || s.Chip == "nvidia") {
			return s.Value, true
		}
	}
	return 0, false
}

// ---------- CPU load, clock, power, throttling

type cpuStat struct{ busy, total uint64 }

func readCPUStat() cpuStat {
	f, err := os.Open(sysRoot + "/proc/stat")
	if err != nil {
		return cpuStat{}
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if sc.Scan() {
		fs := strings.Fields(sc.Text())
		var t, idle uint64
		for i, x := range fs[1:] {
			v, _ := strconv.ParseUint(x, 10, 64)
			t += v
			if i == 3 || i == 4 {
				idle += v
			}
		}
		return cpuStat{t - idle, t}
	}
	return cpuStat{}
}

func cpuMHz() float64 {
	fs, _ := filepath.Glob(sysRoot + "/sys/devices/system/cpu/cpu[0-9]*/cpufreq/scaling_cur_freq")
	sum, n := 0.0, 0
	for _, f := range fs {
		if v, ok := readInt(strings.TrimPrefix(f, sysRoot)); ok {
			sum += float64(v) / 1000
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

func throttleCount() int64 {
	var sum int64
	for _, pat := range []string{"core_throttle_count", "package_throttle_count"} {
		fs, _ := filepath.Glob(sysRoot + "/sys/devices/system/cpu/cpu[0-9]*/thermal_throttle/" + pat)
		for _, f := range fs {
			if v, ok := readInt(strings.TrimPrefix(f, sysRoot)); ok {
				sum += v
			}
		}
	}
	return sum
}

func raplEnergy() (int64, bool) {
	return readInt("/sys/class/powercap/intel-rapl:0/energy_uj")
}

// ---------- samples during a test

type sample struct {
	T       float64 `json:"t"`        // seconds since start
	CPUTemp float64 `json:"cpu_temp"` // °C, 0 = unknown
	GPUTemp float64 `json:"gpu_temp"`
	MHz     float64 `json:"mhz"`
	Load    float64 `json:"load"`  // %
	Watts   float64 `json:"watts"` // CPU package, 0 = unknown
	MemUsed float64 `json:"mem_used"`
	Fan     float64 `json:"fan"`
}

type sampler struct {
	mu       sync.Mutex
	samples  []sample
	start    time.Time
	thr0     int64
	errors0  hwErrors
	critTemp float64
}

func startSampler(ctx context.Context) *sampler {
	s := &sampler{start: time.Now(), thr0: throttleCount(), errors0: readHWErrors(ctx, time.Now())}
	go func() {
		prev := readCPUStat()
		e0, eok := raplEnergy()
		t0 := time.Now()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			ss := readSensors()
			cur := readCPUStat()
			x := sample{T: time.Since(s.start).Seconds(), MHz: cpuMHz()}
			if cur.total > prev.total {
				x.Load = float64(cur.busy-prev.busy) / float64(cur.total-prev.total) * 100
			}
			prev = cur
			if t, crit, ok := cpuTemp(ss); ok {
				x.CPUTemp = t
				if crit > 0 {
					s.mu.Lock()
					s.critTemp = crit
					s.mu.Unlock()
				}
			}
			if t, ok := gpuTemp(ss); ok {
				x.GPUTemp = t
			}
			for _, se := range ss {
				if se.Kind == "fan" && se.Value > x.Fan {
					x.Fan = se.Value
				}
			}
			if eok {
				if e1, ok := raplEnergy(); ok && e1 >= e0 {
					x.Watts = float64(e1-e0) / 1e6 / time.Since(t0).Seconds()
					e0, t0 = e1, time.Now()
				}
			}
			mi := memInfo()
			if mi["MemTotal"] > 0 {
				x.MemUsed = float64(mi["MemTotal"]-mi["MemAvailable"]) / float64(mi["MemTotal"]) * 100
			}
			s.mu.Lock()
			s.samples = append(s.samples, x)
			s.mu.Unlock()
		}
	}()
	return s
}

func (s *sampler) get() []sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sample(nil), s.samples...)
}

// tail: the last n samples (live view)
func (s *sampler) tail(n int) []sample {
	all := s.get()
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return all
}

type stats struct{ Min, Avg, Max float64 }

func statOf(ss []sample, f func(sample) float64) stats {
	var st stats
	n := 0
	for _, x := range ss {
		v := f(x)
		if v <= 0 {
			continue
		}
		if n == 0 || v < st.Min {
			st.Min = v
		}
		if v > st.Max {
			st.Max = v
		}
		st.Avg += v
		n++
	}
	if n > 0 {
		st.Avg /= float64(n)
	}
	return st
}

// ---------- hardware errors reported by the kernel

type hwErrors struct {
	MCE, EDACCorr, EDACUncorr, AER, GPU int
	Lines                               []string
}

var hwErrRe = regexp.MustCompile(`(?i)(mce: |machine check|hardware error|EDAC .*(CE|UE)|AER: .*error|GPU HANG|ring \S+ timeout|amdgpu.*(fault|timeout|hang)|nouveau.*(fault|timeout|error)|i915.*(hang|reset)|NVRM: Xid)`)

func readHWErrors(ctx context.Context, since time.Time) hwErrors {
	var e hwErrors
	args := []string{"-k", "-b", "--no-pager", "-o", "short-precise"}
	if !since.IsZero() {
		args = append(args, "--since", "@"+strconv.FormatInt(since.Unix(), 10))
	}
	out := cmdOut(ctx, "journalctl", args...)
	for _, l := range strings.Split(out, "\n") {
		if !hwErrRe.MatchString(l) {
			continue
		}
		ll := strings.ToLower(l)
		switch {
		case strings.Contains(ll, "mce") || strings.Contains(ll, "machine check") || strings.Contains(ll, "hardware error"):
			e.MCE++
		case strings.Contains(ll, "aer"):
			e.AER++
		case strings.Contains(ll, "edac"):
		default:
			e.GPU++
		}
		if len(e.Lines) < 30 {
			e.Lines = append(e.Lines, l)
		}
	}
	mcs, _ := filepath.Glob(sysRoot + "/sys/devices/system/edac/mc/mc*")
	for _, mc := range mcs {
		mc = strings.TrimPrefix(mc, sysRoot)
		if v, ok := readInt(mc + "/ce_count"); ok {
			e.EDACCorr += int(v)
		}
		if v, ok := readInt(mc + "/ue_count"); ok {
			e.EDACUncorr += int(v)
		}
	}
	return e
}

// sub: errors during the test (counters minus the start; lines are already
// only those since the start).
func (e hwErrors) sub(b hwErrors) hwErrors {
	e.EDACCorr -= b.EDACCorr
	e.EDACUncorr -= b.EDACUncorr
	return e
}
