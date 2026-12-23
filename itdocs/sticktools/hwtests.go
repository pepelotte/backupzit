package main

// Hardware tests of the stick: memory, processor, graphics, network,
// mainboard and a stress test of the whole computer. Each runs as a job,
// shows live values and ends with a report (hwreport.go): findings, charts
// and the PDF in RCONFIG\Berichte.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// hwMinute is one minute of test time (tests shorten it).
var hwMinute = time.Minute

type hwRequest struct {
	Test    string `json:"test"`    // ram | cpu | gpu | net | board | stress
	Minutes int    `json:"minutes"` // length of ram, cpu, gpu and stress
}

var hwTests = map[string]struct {
	Title       string
	Min, Max, D int // minutes: allowed range and default; 0 = fixed length
}{
	"ram":    {"Arbeitsspeicher-Test", 2, 240, 15},
	"cpu":    {"Prozessor-Test", 2, 120, 10},
	"gpu":    {"Grafik-Test", 2, 60, 5},
	"net":    {"Netzwerk-Test", 0, 0, 0},
	"board":  {"Mainboard und Sensoren", 0, 0, 0},
	"stress": {"Stresstest", 5, 240, 30},
}

func (s *server) startHWTest(r hwRequest) (*Job, error) {
	t, ok := hwTests[r.Test]
	if !ok {
		return nil, bad("unbekannter Test")
	}
	if t.Max > 0 {
		if r.Minutes == 0 {
			r.Minutes = t.D
		}
		if r.Minutes < t.Min || r.Minutes > t.Max {
			return nil, bad(fmt.Sprintf("Dauer %d bis %d Minuten", t.Min, t.Max))
		}
	}
	if j := s.jobs.running(); j != nil {
		return nil, bad("Es läuft schon ein Vorgang: " + j.Title)
	}
	title := t.Title
	if r.Minutes > 0 {
		title += fmt.Sprintf(" (%d min)", r.Minutes)
	}
	return s.jobs.start("hw_"+r.Test, title, "stick", true, func(ctx context.Context, j *Job) (any, error) {
		return runHWTest(ctx, j, r, t.Title)
	}), nil
}

func runHWTest(ctx context.Context, j *Job, r hwRequest, title string) (any, error) {
	rep := &hwReport{ID: newID(), Test: r.Test, Title: title, Started: time.Now(), Version: strings.TrimSpace(readFile(versionPath))}
	rep.Technician, rep.Stick = stickWho()
	j.progress(0, "Computer wird erfasst …", 0)
	loadSensorModules(ctx)
	rep.Machine = readMachine(ctx)
	sctx, stop := context.WithCancel(ctx)
	smp := startSampler(sctx)
	dur := time.Duration(r.Minutes) * hwMinute
	// live values for the screen every 2 s
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-sctx.Done():
				return
			case <-t.C:
				j.setResult(map[string]any{"live": smp.tail(600), "report": nil})
			}
		}
	}()
	var err error
	switch r.Test {
	case "cpu":
		err = testCPU(ctx, j, rep, dur, smp)
	case "ram":
		err = testRAM(ctx, j, rep, dur)
	case "gpu":
		err = testGPU(ctx, j, rep, dur)
	case "net":
		err = testNet(ctx, j, rep)
	case "board":
		err = testBoard(ctx, j, rep)
	case "stress":
		err = testStress(ctx, j, rep, dur, smp)
	}
	stop()
	ss := smp.get()
	if ctx.Err() != nil || j.stopRequested() {
		rep.Verdict, rep.Headline = "cancelled", "Abgebrochen nach "+fmtDur(time.Since(rep.Started).Seconds())
		rep.add("info", "Der Test wurde abgebrochen. Die Werte bis dahin stehen unten.")
		err = nil
	} else if err != nil {
		rep.add("fail", "Der Test konnte nicht laufen: %s", err.Error())
	}
	// errors the kernel reported while the test ran
	if r.Test != "board" && r.Test != "net" {
		he := readHWErrors(context.Background(), rep.Started).sub(smp.errors0)
		hwErrorFindings(rep, he)
		smp.mu.Lock()
		crit := smp.critTemp
		smp.mu.Unlock()
		thermalFindings(rep, ss, crit, throttleCount()-smp.thr0)
		rep.Charts = append(chartsFromSamples(ss, crit), rep.Charts...)
	}
	rep.Sections = append(rep.Sections, machineSection(rep.Machine))
	rep.Finished = time.Now()
	rep.decide()
	j.progress(99, "Bericht wird erstellt …", 0)
	saveReport(context.Background(), rep)
	res := map[string]any{"report": map[string]any{"id": rep.ID, "verdict": rep.Verdict, "headline": rep.Headline, "pdf": rep.PDF,
		"pdf_error": rep.PDFError, "findings": rep.Findings, "facts": rep.Facts, "folder": reportFolder}, "live": ss}
	j.setResult(res)
	return res, nil
}

// stickWho: technician and stick name for the report header.
func stickWho() (string, string) {
	var c stickConfig
	if b, err := os.ReadFile(configPath); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	tech := ""
	if c.Technician != nil {
		tech = c.Technician.Name
	}
	name := c.StickName
	if name == "" {
		name = c.Label
	}
	return tech, name
}

func hwErrorFindings(rep *hwReport, e hwErrors) {
	if e.MCE > 0 {
		rep.add("fail", "Der Prozessor hat %d Hardwarefehler gemeldet (Machine Check). Häufige Ursachen: Prozessor, Arbeitsspeicher oder Mainboard defekt, Übertaktung, zu schwaches Netzteil.", e.MCE)
	}
	if e.EDACUncorr > 0 {
		rep.add("fail", "Der Arbeitsspeicher hat %d nicht korrigierbare Fehler gemeldet (ECC).", e.EDACUncorr)
	}
	if e.EDACCorr > 0 {
		rep.add("warn", "Der Arbeitsspeicher hat %d korrigierte Fehler gemeldet (ECC). Ein Modul wird schwach.", e.EDACCorr)
	}
	if e.AER > 0 {
		rep.add("warn", "%d Fehler auf dem PCIe-Bus (AER): Steckkarte, NVMe-Platte oder Mainboard prüfen.", e.AER)
	}
	if e.GPU > 0 {
		rep.add("fail", "Der Grafiktreiber hat %d Fehler gemeldet (Absturz oder Zeitüberschreitung der Grafik).", e.GPU)
	}
	if len(e.Lines) > 0 {
		rep.Sections = append(rep.Sections, section{Title: "Meldungen des Systems", Lines: e.Lines})
	}
}

func thermalFindings(rep *hwReport, ss []sample, crit float64, throttles int64) {
	t := statOf(ss, func(x sample) float64 { return x.CPUTemp })
	if t.Max == 0 {
		rep.add("info", "Die Temperatur des Prozessors lässt sich auf diesem Gerät nicht auslesen.")
	} else {
		limit := crit
		if limit <= 0 {
			limit = 100
		}
		switch {
		case t.Max >= limit-3:
			rep.add("warn", "Der Prozessor erreichte %.0f °C, fast seine Grenze von %.0f °C. Kühlung prüfen: Lüfter, Staub, Wärmeleitpaste.", t.Max, limit)
		case t.Max >= 90:
			rep.add("warn", "Der Prozessor wurde sehr heiß (%.0f °C). Bei Notebooks unter Volllast nicht ungewöhnlich, sonst Kühlung prüfen.", t.Max)
		default:
			rep.add("ok", "Temperatur des Prozessors in Ordnung: höchstens %.0f °C, im Mittel %.0f °C.", t.Max, t.Avg)
		}
	}
	if throttles > 0 {
		rep.add("warn", "Der Prozessor hat %d-mal wegen Hitze den Takt gesenkt (Drosselung). Kühlung prüfen.", throttles)
	}
	if g := statOf(ss, func(x sample) float64 { return x.GPUTemp }); g.Max >= 95 {
		rep.add("warn", "Die Grafik wurde sehr heiß (%.0f °C).", g.Max)
	}
}

// ---------- processor

var bogoRe = regexp.MustCompile(`bogo-ops-per-second-real-time:\s*([0-9.]+)`)

func stressNG(ctx context.Context, j *Job, args ...string) (float64, int, []string, error) {
	y := filepath.Join(os.TempDir(), "itdocs-stress-"+newID()+".yaml")
	defer os.Remove(y)
	args = append(args, "--metrics-brief", "--yaml", y)
	cmd := exec.CommandContext(ctx, "stress-ng", args...)
	out, err := cmd.CombinedOutput()
	var fails []string
	for _, l := range strings.Split(string(out), "\n") {
		if strings.Contains(l, "fail:") || strings.Contains(l, "verification failed") {
			fails = append(fails, strings.TrimSpace(l))
		}
	}
	bogo := 0.0
	if b, e := os.ReadFile(y); e == nil {
		for _, m := range bogoRe.FindAllStringSubmatch(string(b), -1) {
			v, _ := strconv.ParseFloat(m[1], 64)
			bogo += v
		}
	}
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
		err = nil
	}
	if err != nil && ctx.Err() == nil {
		return 0, 0, nil, fmt.Errorf("stress-ng: %v", err)
	}
	return bogo, code, fails, nil
}

// tick shows progress over a fixed time while fn runs.
func tick(ctx context.Context, j *Job, from, to int, d, after time.Duration, text string) func() {
	c, cancel := context.WithCancel(ctx)
	start := time.Now()
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-c.Done():
				return
			case <-t.C:
				el := time.Since(start)
				p := from + int(float64(to-from)*math.Min(1, el.Seconds()/d.Seconds()))
				j.progress(p, text, int(math.Max(0, (d-el+after).Seconds())))
			}
		}
	}()
	return cancel
}

func testCPU(ctx context.Context, j *Job, rep *hwReport, dur time.Duration, smp *sampler) error {
	single := 30 * time.Second
	if dur < 3*time.Minute {
		single = 15 * time.Second
	}
	done := tick(ctx, j, 1, 8, single, dur-single, "Ein Kern: Rechenleistung")
	b1, _, f1, err := stressNG(ctx, j, "--cpu", "1", "--cpu-method", "matrixprod", "-t", fmt.Sprintf("%ds", int(single.Seconds())))
	done()
	if err != nil || ctx.Err() != nil {
		return err
	}
	rest := dur - single
	done = tick(ctx, j, 8, 98, rest, 0, "Alle Kerne: Volllast mit Prüfung der Ergebnisse")
	t0 := time.Now()
	bn, code, fn, err := stressNG(ctx, j, "--cpu", "0", "--cpu-method", "all", "--verify", "-t", fmt.Sprintf("%ds", int(rest.Seconds())))
	done()
	if err != nil || ctx.Err() != nil {
		return err
	}
	fails := append(f1, fn...)
	ss := smp.get()
	var under []sample
	for _, x := range ss {
		if x.T >= t0.Sub(rep.Started).Seconds()+5 {
			under = append(under, x)
		}
	}
	mhz := statOf(under, func(x sample) float64 { return x.MHz })
	w := statOf(under, func(x sample) float64 { return x.Watts })
	rep.Facts = []kv{
		{Label: "Rechenfehler", Value: strconv.Itoa(len(fails)), Level: map[bool]string{true: "ok", false: "fail"}[len(fails) == 0 && code == 0]},
		{Label: "Leistung ein Kern", Value: fmt.Sprintf("%.0f", b1), Sub: "Operationen/s (matrixprod)"},
		{Label: "Leistung alle Kerne", Value: fmt.Sprintf("%.0f", bn), Sub: "Operationen/s (gemischt)"},
		{Label: "Takt unter Last", Value: mhzText(mhz.Avg), Sub: maxMHzText(rep.Machine.MaxMHz)},
	}
	if w.Avg > 0 {
		rep.Facts[3].Sub += fmt.Sprintf(" · %.0f W", w.Avg)
	}
	if len(fails) > 0 || code == 2 {
		rep.add("fail", "Der Prozessor hat unter Last falsch gerechnet (%d Prüffehler). Das deutet auf einen defekten Prozessor, instabile Spannung oder Übertaktung.", max(len(fails), 1))
		rep.Sections = append(rep.Sections, section{Title: "Prüffehler", Lines: fails})
	} else {
		rep.add("ok", "Alle Rechenergebnisse unter Volllast waren richtig (%s geprüft).", fmtDur(rest.Seconds()))
	}
	if rep.Machine.MaxMHz > 0 && mhz.Avg > 0 && mhz.Avg < 0.5*float64(rep.Machine.MaxMHz) {
		rep.add("warn", "Der Takt unter Last lag nur bei %.0f %% des Höchsttakts. Ursache meist Hitze, Energiesparmodus im BIOS oder Betrieb am Akku.", mhz.Avg/float64(rep.Machine.MaxMHz)*100)
	}
	if onBattery() {
		rep.add("info", "Das Gerät lief am Akku: Notebooks drosseln dann oft den Takt.")
	}
	return nil
}

func mhzText(v float64) string {
	if v <= 0 {
		return "–"
	}
	return fmt.Sprintf("%.0f MHz", v)
}

func maxMHzText(m int) string {
	if m <= 0 {
		return ""
	}
	return fmt.Sprintf("Höchsttakt %d MHz", m)
}

// ---------- memory

var (
	satCopyRe = regexp.MustCompile(`Memory Copy: ([0-9.]+)M at ([0-9.]+)MB/s`)
	satDoneRe = regexp.MustCompile(`with (\d+) hardware incidents, (\d+) errors`)
)

func testRAM(ctx context.Context, j *Job, rep *hwReport, dur time.Duration) error {
	mi := memInfo()
	total, avail := mi["MemTotal"], mi["MemAvailable"]
	mb := int(float64(avail) * 0.80 / (1 << 20))
	if mb < 256 {
		return errors.New("zu wenig freier Arbeitsspeicher")
	}
	done := tick(ctx, j, 1, 98, dur, 0, fmt.Sprintf("%.1f GB werden mit Mustern beschrieben und geprüft", float64(mb)/1024))
	cmd := exec.CommandContext(ctx, "stressapptest", "-s", strconv.Itoa(int(dur.Seconds())), "-M", strconv.Itoa(mb), "-W", "--cc_test", "-m", strconv.Itoa(max(2, rep.Machine.Threads)))
	out, err := cmd.CombinedOutput()
	done()
	if ctx.Err() != nil {
		return nil
	}
	text := string(out)
	if err != nil && !strings.Contains(text, "Status:") {
		// --cc_test is not on every CPU: once more without
		cmd = exec.CommandContext(ctx, "stressapptest", "-s", strconv.Itoa(int(dur.Seconds())), "-M", strconv.Itoa(mb), "-W", "-m", strconv.Itoa(max(2, rep.Machine.Threads)))
		out, _ = cmd.CombinedOutput()
		text = string(out)
	}
	errs, incidents := 0, 0
	if m := satDoneRe.FindStringSubmatch(text); m != nil {
		incidents, _ = strconv.Atoi(m[1])
		errs, _ = strconv.Atoi(m[2])
	}
	pass := strings.Contains(text, "Status: PASS")
	speed := ""
	if m := satCopyRe.FindStringSubmatch(text); m != nil {
		v, _ := strconv.ParseFloat(m[2], 64)
		speed = fmt.Sprintf("%.1f GB/s", v/1024)
	}
	share := float64(mb) * (1 << 20) / float64(total) * 100
	rep.Facts = []kv{
		{Label: "Fehler", Value: strconv.Itoa(errs + incidents), Level: map[bool]string{true: "ok", false: "fail"}[pass && errs+incidents == 0]},
		{Label: "Geprüft", Value: fmt.Sprintf("%.1f GB", float64(mb)/1024), Sub: fmt.Sprintf("%.0f %% von %.1f GB", share, float64(total)/(1<<30))},
		{Label: "Durchsatz", Value: orStr(speed, "–"), Sub: "Kopieren im Speicher"},
		{Label: "Module", Value: strconv.Itoa(len(rep.Machine.DIMMs))},
	}
	switch {
	case !pass || errs+incidents > 0:
		rep.add("fail", "Der Arbeitsspeicher hat Fehler (%d). Module einzeln testen und das fehlerhafte tauschen.", max(errs+incidents, 1))
		var bad []string
		for _, l := range strings.Split(text, "\n") {
			if strings.Contains(l, "rror") && len(bad) < 30 {
				bad = append(bad, strings.TrimSpace(l))
			}
		}
		rep.Sections = append(rep.Sections, section{Title: "Fehlermeldungen des Tests", Lines: bad})
	default:
		rep.add("ok", "Keine Fehler im Arbeitsspeicher (%.1f GB, %s lang mit wechselnden Mustern).", float64(mb)/1024, fmtDur(dur.Seconds()))
	}
	rep.add("info", "Getestet wird der freie Arbeitsspeicher (%.0f %%). Den Rest belegt das System des Sticks.", share)
	if len(rep.Machine.DIMMs) > 0 {
		t := &table{Head: []string{"Steckplatz", "Größe", "Typ", "Takt", "Hersteller", "Teilenummer"}}
		for _, d := range rep.Machine.DIMMs {
			t.Rows = append(t.Rows, []string{d.Slot, d.Size, d.Type, d.Speed, d.Vendor, d.Part})
		}
		rep.Sections = append(rep.Sections, section{Title: "Speichermodule", Table: t})
	}
	return nil
}

// ---------- graphics

func glEnv() []string {
	return append(os.Environ(), "DISPLAY=:0", "HOME=/root")
}

type glInfo struct {
	Renderer, Vendor, Version string
	Accel                     bool
}

func readGL(ctx context.Context) (glInfo, error) {
	cmd := exec.CommandContext(ctx, "glxinfo", "-B")
	cmd.Env = glEnv()
	out, err := cmd.Output()
	if err != nil {
		return glInfo{}, errors.New("die grafische Oberfläche läuft nicht (Textmodus), der Grafiktest braucht sie")
	}
	g := glInfo{}
	for _, l := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch k {
		case "OpenGL renderer string":
			g.Renderer = v
		case "OpenGL vendor string":
			g.Vendor = v
		case "OpenGL version string":
			g.Version = v
		case "Accelerated":
			g.Accel = v == "yes"
		}
	}
	if strings.Contains(g.Renderer, "llvmpipe") || strings.Contains(g.Renderer, "softpipe") {
		g.Accel = false
	}
	return g, nil
}

var glmarkScore = regexp.MustCompile(`glmark2 Score:\s*(\d+)`)

var glmarkScenes = []string{"build:use-vbo=true", "texture:texture-filter=linear", "shading:shading=phong", "bump:bump-render=normals",
	"effect2d:kernel=0,1,0;1,-4,1;0,1,0;", "pulsar:light=false:quads=5:texture=false", "desktop:effect=blur:windows=4",
	"jellyfish", "refract"}

func testGPU(ctx context.Context, j *Job, rep *hwReport, dur time.Duration) error {
	g, err := readGL(ctx)
	if err != nil {
		return err
	}
	// 1) benchmark for a score, 2) load until the time is up
	// a fixed set of scenes, 8 s each (about 75 s), so scores compare
	bench := 75 * time.Second
	done := tick(ctx, j, 1, 40, bench, max(0, dur-bench), "Leistungstest der Grafik")
	bctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	args := []string{"--off-screen", "-s", "1280x720"}
	for _, b := range glmarkScenes {
		args = append(args, "-b", b+":duration=8.0")
	}
	cmd := exec.CommandContext(bctx, "glmark2", args...)
	cmd.Env = glEnv()
	out, _ := cmd.CombinedOutput()
	cancel()
	done()
	if ctx.Err() != nil {
		return nil
	}
	score := 0
	if m := glmarkScore.FindStringSubmatch(string(out)); m != nil {
		score, _ = strconv.Atoi(m[1])
	}
	rest := dur - time.Since(rep.Started)
	if rest > 10*time.Second {
		done = tick(ctx, j, 40, 98, rest, 0, "Dauerlast auf der Grafik")
		lctx, cancel := context.WithTimeout(ctx, rest)
		cmd = exec.CommandContext(lctx, "glmark2", "--off-screen", "-s", "1920x1080", "--run-forever")
		cmd.Env = glEnv()
		_ = cmd.Run()
		cancel()
		done()
	}
	var names []string
	for _, x := range rep.Machine.GPUs {
		names = append(names, x.Name+" ("+orStr(x.Driver, "ohne Treiber")+")")
	}
	rep.Facts = []kv{
		{Label: "Beschleunigung", Value: map[bool]string{true: "ja", false: "nein"}[g.Accel], Level: map[bool]string{true: "ok", false: "warn"}[g.Accel]},
		{Label: "Leistung", Value: map[bool]string{true: strconv.Itoa(score), false: "–"}[score > 0], Sub: "glmark2-Punkte (9 Szenen, 1280×720)"},
		{Label: "Grafikchips", Value: strconv.Itoa(len(rep.Machine.GPUs))},
		{Label: "Dauerlast", Value: fmtDur(math.Max(0, rest.Seconds()))},
	}
	if !g.Accel {
		rep.add("warn", "Die Grafik läuft ohne Hardware-Beschleunigung (%s). Für diesen Chip fehlt auf dem Stick ein Treiber (häufig bei neuen NVIDIA-Karten). Der Test belastet dann nur den Prozessor und sagt über die Grafikkarte wenig aus.", g.Renderer)
	} else if score > 0 {
		rep.add("ok", "Die Grafik lief stabil mit Hardware-Beschleunigung (%s).", g.Renderer)
	}
	if score == 0 {
		rep.add("warn", "Der Leistungstest lieferte kein Ergebnis.")
	}
	rep.Sections = append(rep.Sections, section{Title: "Grafik", Rows: []kv{{Label: "Chip", Value: strings.Join(names, "; ")},
		{Label: "Renderer", Value: g.Renderer}, {Label: "OpenGL", Value: g.Version}}})
	return nil
}

// ---------- network

var (
	pingLoss = regexp.MustCompile(`(\d+(?:\.\d+)?)% packet loss`)
	pingRTT  = regexp.MustCompile(`= ([0-9.]+)/([0-9.]+)/([0-9.]+)/([0-9.]+) ms`)
)

type pingRes struct {
	Loss, Min, Avg, Max, Jitter float64
	OK                          bool
}

func ping(ctx context.Context, host string, n int) pingRes {
	out, _ := exec.CommandContext(ctx, "ping", "-n", "-c", strconv.Itoa(n), "-i", "0.2", "-W", "2", host).CombinedOutput()
	r := pingRes{Loss: 100}
	if m := pingLoss.FindStringSubmatch(string(out)); m != nil {
		r.Loss, _ = strconv.ParseFloat(m[1], 64)
	}
	if m := pingRTT.FindStringSubmatch(string(out)); m != nil {
		r.Min, _ = strconv.ParseFloat(m[1], 64)
		r.Avg, _ = strconv.ParseFloat(m[2], 64)
		r.Max, _ = strconv.ParseFloat(m[3], 64)
		r.Jitter, _ = strconv.ParseFloat(m[4], 64)
		r.OK = true
	}
	return r
}

func defaultRoute(ctx context.Context) (gw, dev string) {
	f := strings.Fields(cmdOut(ctx, "ip", "-4", "route", "show", "default"))
	for i := 0; i+1 < len(f); i++ {
		switch f[i] {
		case "via":
			gw = f[i+1]
		case "dev":
			dev = f[i+1]
		}
	}
	return
}

type linkStats struct{ RxErr, TxErr, RxDrop, RxBytes uint64 }

func readLinkStats(dev string) linkStats {
	g := func(n string) uint64 { v, _ := readInt("/sys/class/net/" + dev + "/statistics/" + n); return uint64(v) }
	return linkStats{g("rx_errors") + g("rx_crc_errors"), g("tx_errors"), g("rx_dropped"), g("rx_bytes")}
}

func ethtoolInfo(ctx context.Context, dev string) (speed, duplex string, supports1G, supports2G5 bool) {
	out := cmdOut(ctx, "ethtool", dev)
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "Speed:"):
			speed = strings.TrimSpace(strings.TrimPrefix(l, "Speed:"))
		case strings.HasPrefix(l, "Duplex:"):
			duplex = strings.TrimSpace(strings.TrimPrefix(l, "Duplex:"))
		}
		if strings.Contains(l, "1000baseT/Full") {
			supports1G = true
		}
		if strings.Contains(l, "2500baseT/Full") {
			supports2G5 = true
		}
	}
	return
}

func speedTest(ctx context.Context, up bool) (float64, error) {
	c, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	var req *http.Request
	var err error
	size := int64(25_000_000)
	if up {
		size = 10_000_000
		req, err = http.NewRequestWithContext(c, http.MethodPost, "https://speed.cloudflare.com/__up", io.LimitReader(zeroReader{}, size))
	} else {
		req, err = http.NewRequestWithContext(c, http.MethodGet, "https://speed.cloudflare.com/__down?bytes="+strconv.FormatInt(size, 10), nil)
	}
	if err != nil {
		return 0, err
	}
	req.ContentLength = map[bool]int64{true: size, false: 0}[up]
	t0 := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	n, _ := io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if up {
		n = size
	}
	sec := time.Since(t0).Seconds()
	if sec <= 0 || n < 1_000_000 {
		return 0, errors.New("zu wenig Daten")
	}
	return float64(n) * 8 / sec / 1e6, nil
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func testNet(ctx context.Context, j *Job, rep *hwReport) error {
	j.progress(5, "Netzwerkkarten werden geprüft", 60)
	gw, dev := defaultRoute(ctx)
	t := &table{Head: []string{"Karte", "Art", "Modell", "Treiber", "Verbindung", "Geschwindigkeit"}}
	for _, n := range rep.Machine.NICs {
		state := readTrim("/sys/class/net/" + n.Name + "/operstate")
		sp := ""
		if n.Kind == "Kabel" {
			s, d, _, _ := ethtoolInfo(ctx, n.Name)
			if s != "" && !strings.Contains(s, "Unknown") {
				sp = s + " " + strings.ToLower(d)
			}
		}
		t.Rows = append(t.Rows, []string{n.Name, n.Kind, n.Model, n.Driver, map[string]string{"up": "verbunden", "down": "kein Kabel / getrennt"}[state], sp})
	}
	rep.Sections = append(rep.Sections, section{Title: "Netzwerkkarten", Table: t})
	if len(rep.Machine.NICs) == 0 {
		rep.add("fail", "Keine Netzwerkkarte gefunden. Fehlt ein Treiber, hilft oft ein USB-Netzwerkadapter.")
		return nil
	}
	if dev == "" {
		rep.add("fail", "Keine Netzwerkverbindung (keine Standardroute). Kabel einstecken oder WLAN wählen, dann den Test erneut starten.")
		return nil
	}
	nic := nicInfo{Name: dev}
	for _, n := range rep.Machine.NICs {
		if n.Name == dev {
			nic = n
		}
	}
	rows := []kv{{Label: "Getestete Karte", Value: dev, Sub: strings.TrimSpace(nic.Kind + " · " + nic.Model)}}
	if nic.Kind == "Kabel" {
		s, d, g1, g25 := ethtoolInfo(ctx, dev)
		rows = append(rows, kv{Label: "Verbindung", Value: s + " " + strings.ToLower(d)})
		mb, _ := strconv.Atoi(strings.TrimSuffix(s, "Mb/s"))
		if mb > 0 && mb < 1000 && g1 {
			rep.add("warn", "Die Karte kann 1 GBit/s, verbunden ist sie nur mit %d MBit/s. Kabel, Dose oder Switch-Port prüfen (oft ein Kabel mit nur 4 Adern oder ein Wackelkontakt).", mb)
		} else if mb >= 1000 {
			rep.add("ok", "Kabelverbindung mit %s.", s)
		}
		if mb > 0 && mb < 2500 && g25 {
			rep.add("info", "Die Karte könnte 2,5 GBit/s, die Gegenstelle bietet weniger.")
		}
		if strings.EqualFold(d, "half") {
			rep.add("warn", "Halbduplex: Die Verbindung ist falsch ausgehandelt. Switch-Port oder Kabel prüfen.")
		}
	} else if nic.Kind == "WLAN" {
		out := cmdOut(ctx, "iw", "dev", dev, "link")
		sig, rate := "", ""
		for _, l := range strings.Split(out, "\n") {
			l = strings.TrimSpace(l)
			if strings.HasPrefix(l, "signal:") {
				sig = strings.TrimSpace(strings.TrimPrefix(l, "signal:"))
			}
			if strings.HasPrefix(l, "tx bitrate:") {
				rate = strings.TrimSpace(strings.TrimPrefix(l, "tx bitrate:"))
			}
		}
		rows = append(rows, kv{Label: "WLAN-Signal", Value: sig}, kv{Label: "Funkrate", Value: rate})
		if f := strings.Fields(sig); len(f) > 0 {
			if v, err := strconv.Atoi(f[0]); err == nil && v < -75 {
				rep.add("warn", "Schwaches WLAN-Signal (%d dBm). Messwerte unten sind dadurch begrenzt.", v)
			}
		}
	}
	before := readLinkStats(dev)
	j.progress(15, "Gateway wird angepingt", 50)
	pg := ping(ctx, gw, 50)
	j.progress(35, "Internet wird angepingt", 40)
	pi := ping(ctx, "1.1.1.1", 30)
	j.progress(50, "Namensauflösung", 35)
	t0 := time.Now()
	_, dnsErr := net.DefaultResolver.LookupHost(ctx, "www.microsoft.com")
	dnsMs := time.Since(t0).Seconds() * 1000
	j.progress(55, "Download wird gemessen", 30)
	down, dErr := speedTest(ctx, false)
	j.progress(75, "Upload wird gemessen", 15)
	upl, uErr := speedTest(ctx, true)
	after := readLinkStats(dev)
	rows = append(rows,
		kv{Label: "Gateway " + gw, Value: pingText(pg)},
		kv{Label: "Internet (1.1.1.1)", Value: pingText(pi)},
		kv{Label: "Namensauflösung", Value: map[bool]string{true: fmt.Sprintf("%.0f ms", dnsMs), false: "geht nicht"}[dnsErr == nil]},
		kv{Label: "Fehler der Karte im Test", Value: fmt.Sprintf("%d empfangen, %d gesendet, %d verworfen", after.RxErr-before.RxErr, after.TxErr-before.TxErr, after.RxDrop-before.RxDrop)})
	rep.Sections = append([]section{{Title: "Messung", Rows: rows}}, rep.Sections...)
	mbit := func(v float64, err error) string {
		if err != nil {
			return "–"
		}
		return fmt.Sprintf("%.0f MBit/s", v)
	}
	rep.Facts = []kv{
		{Label: "Download", Value: mbit(down, dErr)},
		{Label: "Upload", Value: mbit(upl, uErr)},
		{Label: "Ping Gateway", Value: map[bool]string{true: fmt.Sprintf("%.1f ms", pg.Avg), false: "–"}[pg.OK], Sub: fmt.Sprintf("Verlust %.0f %%", pg.Loss), Level: lossLevel(pg)},
		{Label: "Ping Internet", Value: map[bool]string{true: fmt.Sprintf("%.0f ms", pi.Avg), false: "–"}[pi.OK], Sub: fmt.Sprintf("Verlust %.0f %%", pi.Loss), Level: lossLevel(pi)},
	}
	switch {
	case !pg.OK:
		rep.add("fail", "Das Gateway %s antwortet nicht. Verbindung zum Router gestört.", gw)
	case pg.Loss > 5:
		rep.add("fail", "%.0f %% Paketverlust zum Gateway: Kabel, Port oder WLAN-Empfang prüfen.", pg.Loss)
	case pg.Loss > 0:
		rep.add("warn", "%.0f %% Paketverlust zum Gateway.", pg.Loss)
	default:
		rep.add("ok", "Verbindung zum Gateway ohne Verlust (Ø %.1f ms, max %.1f ms).", pg.Avg, pg.Max)
	}
	if pg.OK && pg.Max > 50 && nic.Kind == "Kabel" {
		rep.add("warn", "Einzelne Antworten des Gateways dauerten lange (%.0f ms). Im Kabelnetz ungewöhnlich.", pg.Max)
	}
	if !pi.OK {
		rep.add("warn", "Das Internet (1.1.1.1) antwortet nicht auf Ping. Manche Netze sperren Ping, dann ist das kein Fehler.")
	}
	if dnsErr != nil {
		rep.add("warn", "Die Namensauflösung (DNS) funktioniert nicht.")
	}
	if e := after.RxErr - before.RxErr + after.TxErr - before.TxErr; e > 0 {
		rep.add("warn", "Die Netzwerkkarte hat während des Tests %d Übertragungsfehler gezählt: Kabel oder Karte prüfen.", e)
	}
	if dErr == nil && down < 5 {
		rep.add("warn", "Langsamer Download (%.1f MBit/s).", down)
	}
	if dErr != nil {
		rep.add("info", "Download nicht gemessen: %s", dErr.Error())
	}
	j.progress(95, "Auswertung", 2)
	return nil
}

func pingText(p pingRes) string {
	if !p.OK {
		return "keine Antwort"
	}
	return fmt.Sprintf("Ø %.1f ms (min %.1f, max %.1f), Verlust %.0f %%", p.Avg, p.Min, p.Max, p.Loss)
}

func lossLevel(p pingRes) string {
	switch {
	case !p.OK || p.Loss > 5:
		return "fail"
	case p.Loss > 0:
		return "warn"
	}
	return "ok"
}

// ---------- mainboard and sensors

func testBoard(ctx context.Context, j *Job, rep *hwReport) error {
	j.progress(10, "Sensoren werden gelesen", 10)
	m := rep.Machine
	ss := readSensors()
	time.Sleep(2 * time.Second)
	// sensors
	t := &table{Head: []string{"Baustein", "Sensor", "Wert", "Grenze"}}
	fansSeen, fansZero := 0, 0
	maxIdle := 0.0
	for _, s := range ss {
		v, lim := "", ""
		switch s.Kind {
		case "temp":
			v = fmt.Sprintf("%.0f °C", s.Value)
			if s.Crit > 0 {
				lim = fmt.Sprintf("%.0f °C", s.Crit)
			}
			if s.Chip == "coretemp" || s.Chip == "k10temp" {
				maxIdle = math.Max(maxIdle, s.Value)
			}
		case "fan":
			v = fmt.Sprintf("%.0f U/min", s.Value)
			fansSeen++
			if s.Value == 0 {
				fansZero++
			}
		case "volt":
			v = fmt.Sprintf("%.3f V", s.Value)
			checkVolt(rep, s)
		case "power":
			v = fmt.Sprintf("%.1f W", s.Value)
		}
		t.Rows = append(t.Rows, []string{s.Chip, s.Label, v, lim})
	}
	if len(t.Rows) > 0 {
		rep.Sections = append(rep.Sections, section{Title: "Sensoren", Table: t})
	} else {
		rep.add("info", "Das Mainboard stellt keine Sensoren bereit, die der Stick lesen kann.")
	}
	if maxIdle >= 70 {
		rep.add("warn", "Der Prozessor ist schon ohne Last %.0f °C warm. Kühlung prüfen.", maxIdle)
	} else if maxIdle > 0 {
		rep.add("ok", "Temperatur ohne Last in Ordnung (%.0f °C).", maxIdle)
	}
	if fansSeen > 0 && fansZero == fansSeen {
		rep.add("info", "Alle gemeldeten Lüfter stehen (0 U/min). Ohne Last ist das bei vielen Geräten normal; unter Last (Stresstest) müssen sie anlaufen.")
	}
	j.progress(40, "Fehlerspeicher wird gelesen", 6)
	// errors since the stick started (whole boot)
	he := readHWErrors(ctx, time.Time{})
	hwErrorFindings(rep, he)
	if he.MCE == 0 && he.AER == 0 && he.EDACCorr == 0 && he.EDACUncorr == 0 && he.GPU == 0 {
		rep.add("ok", "Seit dem Start des Sticks keine Hardwarefehler gemeldet (Prozessor, Speicher, PCIe).")
	}
	// clock / CMOS battery
	if v, ok := readInt("/sys/class/rtc/rtc0/since_epoch"); ok {
		rtc := time.Unix(v, 0)
		if rtc.Year() < 2022 {
			rep.add("warn", "Die Uhr des Mainboards steht auf %s. Die CMOS-Batterie ist vermutlich leer.", rtc.Format("02.01.2006"))
		}
	}
	// BIOS age
	if bd, err := time.Parse("01/02/2006", m.BIOSDate); err == nil {
		if age := time.Since(bd); age > 5*365*24*time.Hour {
			rep.add("info", "Das BIOS ist vom %s, also über %d Jahre alt. Ein Update beim Hersteller prüfen.", bd.Format("02.01.2006"), int(age.Hours()/24/365))
		}
	}
	if m.SecureBoot == "aus" {
		rep.add("info", "Secure Boot ist aus.")
	}
	if m.TPM == "keiner gefunden" {
		rep.add("info", "Kein TPM gefunden (für Windows 11 und BitLocker nötig). Evtl. im BIOS abgeschaltet.")
	}
	// battery
	if b := m.Battery; b != nil && b.HealthPercent > 0 {
		lvl := "ok"
		switch {
		case b.HealthPercent < 50:
			lvl = "fail"
			rep.add("warn", "Der Akku hat nur noch %d %% seiner ursprünglichen Kapazität. Tausch empfohlen.", b.HealthPercent)
		case b.HealthPercent < 75:
			lvl = "warn"
			rep.add("warn", "Der Akku hat noch %d %% seiner ursprünglichen Kapazität.", b.HealthPercent)
		default:
			rep.add("ok", "Akku in Ordnung (%d %% der ursprünglichen Kapazität).", b.HealthPercent)
		}
		rep.Facts = append(rep.Facts, kv{Label: "Akku-Zustand", Value: fmt.Sprintf("%d %%", b.HealthPercent), Sub: fmt.Sprintf("%.0f von %.0f Wh · %d Ladezyklen", b.FullWh, b.DesWh, b.Cycles), Level: lvl})
	}
	// PCIe links running narrower than they can
	j.progress(70, "Steckplätze werden geprüft", 3)
	var lanes []string
	devs, _ := filepath.Glob(sysRoot + "/sys/bus/pci/devices/*")
	pci := pciDevices(ctx)
	for _, d := range devs {
		d = strings.TrimPrefix(d, sysRoot)
		cw, mw := readTrim(d+"/current_link_width"), readTrim(d+"/max_link_width")
		if cw == "" || mw == "" || cw == mw || cw == "0" {
			continue
		}
		c, _ := strconv.Atoi(cw)
		mx, _ := strconv.Atoi(mw)
		if c > 0 && mx > 0 && c < mx {
			name := filepath.Base(d)
			for _, p := range pci {
				if strings.HasSuffix(name, p["slot"]) {
					name = shortVendor(p["vendor"]) + " " + p["device"]
				}
			}
			lanes = append(lanes, fmt.Sprintf("%s: x%d statt x%d", name, c, mx))
		}
	}
	if len(lanes) > 0 {
		rep.add("info", "Steckkarten mit weniger Leitungen als möglich (bei manchen Steckplätzen normal): %s", strings.Join(lanes, "; "))
	}
	// facts
	rep.Facts = append([]kv{
		{Label: "Mainboard", Value: orStr(m.Board, "–"), Sub: m.BoardVendor},
		{Label: "BIOS", Value: orStr(m.BIOSDate, "–"), Sub: m.BIOS},
		{Label: "Secure Boot", Value: m.SecureBoot, Sub: m.TPM},
	}, rep.Facts...)
	// inventory tables
	if len(m.DIMMs) > 0 {
		t := &table{Head: []string{"Steckplatz", "Größe", "Typ", "Takt", "Hersteller", "Teilenummer"}}
		for _, d := range m.DIMMs {
			t.Rows = append(t.Rows, []string{d.Slot, d.Size, d.Type, d.Speed, d.Vendor, d.Part})
		}
		rep.Sections = append(rep.Sections, section{Title: "Speichermodule", Table: t})
	}
	pt := &table{Head: []string{"Steckplatz", "Art", "Gerät", "Treiber"}}
	for _, p := range pci {
		pt.Rows = append(pt.Rows, []string{p["slot"], p["class"], shortVendor(p["vendor"]) + " " + p["device"], p["driver"]})
	}
	rep.Sections = append(rep.Sections, section{Title: "Bausteine am PCI-Bus", Table: pt})
	if u := strings.TrimSpace(cmdOut(ctx, "lsusb")); u != "" {
		rep.Sections = append(rep.Sections, section{Title: "USB-Geräte", Lines: strings.Split(u, "\n")})
	}
	j.progress(95, "Auswertung", 1)
	return nil
}

var voltRe = regexp.MustCompile(`(?i)(\+?\s*12\s*v|\+?\s*5\s*v|3\.3\s*v|vbat|3vsb)`)

func checkVolt(rep *hwReport, s sensor) {
	m := voltRe.FindString(s.Label)
	if m == "" {
		return
	}
	l := strings.ToLower(strings.ReplaceAll(m, " ", ""))
	nom := 0.0
	switch {
	case strings.Contains(l, "12"):
		nom = 12
	case strings.Contains(l, "vbat"):
		if s.Value > 0 && s.Value < 2.8 {
			rep.add("warn", "Die CMOS-Batterie hat nur %.2f V (neu etwa 3 V). Bald tauschen.", s.Value)
		}
		return
	case strings.Contains(l, "3vsb"), strings.Contains(l, "3.3"):
		nom = 3.3
	case strings.Contains(l, "5"):
		nom = 5
	}
	if nom > 0 && s.Value > 0 && math.Abs(s.Value-nom)/nom > 0.05 {
		rep.add("warn", "Spannung %s liegt bei %.2f V, mehr als 5 %% neben %.1f V. Netzteil prüfen (oder der Sensor ist falsch eingestellt).", s.Label, s.Value, nom)
	}
}

// ---------- stress test of the whole computer

func testStress(ctx context.Context, j *Job, rep *hwReport, dur time.Duration, smp *sampler) error {
	done := tick(ctx, j, 1, 98, dur, 0, "Volllast: Prozessor, Arbeitsspeicher und Grafik gleichzeitig")
	defer done()
	g, gerr := readGL(ctx)
	gpuLoad := gerr == nil && g.Accel
	lctx, cancel := context.WithTimeout(ctx, dur)
	defer cancel()
	if gpuLoad {
		go func() {
			cmd := exec.CommandContext(lctx, "glmark2", "--off-screen", "-s", "1920x1080", "--run-forever")
			cmd.Env = glEnv()
			_ = cmd.Run()
		}()
	}
	_, code, fails, err := stressNG(ctx, j, "--cpu", "0", "--cpu-method", "all", "--vm", "2", "--vm-bytes", "60%", "--vm-method", "all",
		"--verify", "-t", fmt.Sprintf("%ds", int(dur.Seconds())))
	cancel()
	if err != nil || ctx.Err() != nil {
		return err
	}
	ss := smp.get()
	t := statOf(ss, func(x sample) float64 { return x.CPUTemp })
	w := statOf(ss, func(x sample) float64 { return x.Watts })
	mhz := statOf(ss, func(x sample) float64 { return x.MHz })
	rep.Facts = []kv{
		{Label: "Rechen- und Speicherfehler", Value: strconv.Itoa(len(fails)), Level: map[bool]string{true: "ok", false: "fail"}[len(fails) == 0 && code != 2]},
		{Label: "Temperatur max", Value: map[bool]string{true: fmt.Sprintf("%.0f °C", t.Max), false: "–"}[t.Max > 0], Sub: map[bool]string{true: fmt.Sprintf("Ø %.0f °C", t.Avg), false: ""}[t.Max > 0]},
		{Label: "Takt Ø", Value: mhzText(mhz.Avg), Sub: maxMHzText(rep.Machine.MaxMHz)},
		{Label: "Leistung Ø", Value: map[bool]string{true: fmt.Sprintf("%.0f W", w.Avg), false: "–"}[w.Avg > 0], Sub: "Prozessor"},
	}
	if len(fails) > 0 || code == 2 {
		rep.add("fail", "Unter Volllast gab es %d Rechen- oder Speicherfehler. Der Computer ist unter Last nicht stabil (Netzteil, Speicher, Prozessor, Kühlung).", max(1, len(fails)))
		rep.Sections = append(rep.Sections, section{Title: "Prüffehler", Lines: fails})
	} else {
		rep.add("ok", "Der Computer lief %s unter Volllast stabil, ohne Rechen- oder Speicherfehler.", fmtDur(dur.Seconds()))
	}
	if gpuLoad {
		rep.add("ok", "Die Grafik wurde gleichzeitig belastet (%s).", g.Renderer)
	} else {
		rep.add("info", "Die Grafik wurde nicht belastet (keine Hardware-Beschleunigung auf dem Stick).")
	}
	if onBattery() {
		rep.add("warn", "Das Gerät lief am Akku. Für einen aussagekräftigen Stresstest das Netzteil anschließen.")
	}
	if rep.Machine.MaxMHz > 0 && mhz.Avg > 0 && mhz.Avg < 0.5*float64(rep.Machine.MaxMHz) {
		rep.add("warn", "Der Takt lag im Mittel nur bei %.0f %% des Höchsttakts (Hitze, Netzteil oder Energiesparmodus).", mhz.Avg/float64(rep.Machine.MaxMHz)*100)
	}
	return nil
}

// loadSensorModules: CPU temperatures load by themselves; the chips on the
// mainboard for fans and voltages (Super-I/O) and disk temperatures do not.
// The drivers only attach where they find their chip.
func loadSensorModules(ctx context.Context) {
	for _, m := range []string{"coretemp", "k10temp", "nct6775", "it87", "drivetemp", "dell_smm_hwmon", "thinkpad_acpi"} {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = exec.CommandContext(c, "modprobe", "-q", m).Run()
		cancel()
	}
}
