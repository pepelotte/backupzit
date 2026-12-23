package main

// Reports of the hardware tests: one HTML page (A4, charts as inline SVG),
// printed to PDF by the stick's WebKit (itdocs-html2pdf) and kept on the
// stick's RCONFIG partition in the folder "Berichte". That partition is the
// one Windows shows, so the PDFs can be copied off at any Windows PC.

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	reportsDir   = "/run/itdocs/reports"
	rconfigDir   = "/run/itdocs/rconfig"
	reportFolder = "Berichte"
	html2pdf     = "/usr/local/bin/itdocs-html2pdf"
	reportMu     sync.Mutex
)

type hwReport struct {
	ID         string      `json:"id"`
	Test       string      `json:"test"`
	Title      string      `json:"title"`
	Started    time.Time   `json:"started"`
	Finished   time.Time   `json:"finished"`
	Verdict    string      `json:"verdict"` // ok | warn | fail | cancelled
	Headline   string      `json:"headline"`
	Findings   []finding   `json:"findings"`
	Facts      []kv        `json:"facts"`
	Sections   []section   `json:"sections"`
	Charts     []chart     `json:"charts"`
	Machine    machineInfo `json:"machine"`
	Technician string      `json:"technician"`
	Stick      string      `json:"stick"`
	Version    string      `json:"version"`
	PDF        string      `json:"pdf"`       // file name in Berichte
	PDFError   string      `json:"pdf_error"` // why there is no PDF
}

type finding struct {
	Level string `json:"level"` // ok | info | warn | fail
	Text  string `json:"text"`
}

type kv struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Sub   string `json:"sub,omitempty"`
	Level string `json:"level,omitempty"`
}

type section struct {
	Title string   `json:"title"`
	Rows  []kv     `json:"rows,omitempty"`
	Table *table   `json:"table,omitempty"`
	Note  string   `json:"note,omitempty"`
	Lines []string `json:"lines,omitempty"` // monospace (log lines)
}

type table struct {
	Head []string   `json:"head"`
	Rows [][]string `json:"rows"`
}

type chart struct {
	Title  string   `json:"title"`
	Unit   string   `json:"unit"`
	Series []series `json:"series"`
	Limit  float64  `json:"limit,omitempty"` // red line (e.g. critical temperature)
}

type series struct {
	Name   string       `json:"name"`
	Color  string       `json:"color"`
	Points [][2]float64 `json:"points"` // seconds, value
}

func (r *hwReport) add(level, format string, a ...any) {
	r.Findings = append(r.Findings, finding{level, fmt.Sprintf(format, a...)})
}

// verdict: the worst finding decides.
func (r *hwReport) decide() {
	if r.Verdict == "cancelled" {
		return
	}
	r.Verdict = "ok"
	for _, f := range r.Findings {
		if f.Level == "fail" {
			r.Verdict = "fail"
		} else if f.Level == "warn" && r.Verdict == "ok" {
			r.Verdict = "warn"
		}
	}
	if r.Headline == "" {
		r.Headline = map[string]string{"ok": "Bestanden", "warn": "Bestanden mit Hinweisen", "fail": "Nicht bestanden"}[r.Verdict]
	}
}

// chartsFromSamples: the usual charts of a load test.
func chartsFromSamples(ss []sample, crit float64) []chart {
	pts := func(f func(sample) float64) [][2]float64 {
		var p [][2]float64
		for _, x := range ss {
			if v := f(x); v > 0 {
				p = append(p, [2]float64{x.T, v})
			}
		}
		return p
	}
	var out []chart
	temps := []series{}
	if p := pts(func(x sample) float64 { return x.CPUTemp }); len(p) > 0 {
		temps = append(temps, series{"Prozessor", "#F28C1B", p})
	}
	if p := pts(func(x sample) float64 { return x.GPUTemp }); len(p) > 0 {
		temps = append(temps, series{"Grafik", "#4F7DF3", p})
	}
	if len(temps) > 0 {
		out = append(out, chart{Title: "Temperatur", Unit: "°C", Series: temps, Limit: crit})
	}
	if p := pts(func(x sample) float64 { return x.MHz }); len(p) > 0 {
		out = append(out, chart{Title: "Takt des Prozessors (Mittel aller Kerne)", Unit: "MHz", Series: []series{{"Takt", "#2FA36B", p}}})
	}
	load := []series{{"Prozessor", "#F28C1B", pts(func(x sample) float64 { return x.Load })}}
	if p := pts(func(x sample) float64 { return x.MemUsed }); len(p) > 0 {
		load = append(load, series{"Arbeitsspeicher belegt", "#8C6CF2", p})
	}
	out = append(out, chart{Title: "Auslastung", Unit: "%", Series: load})
	if p := pts(func(x sample) float64 { return x.Watts }); len(p) > 0 {
		out = append(out, chart{Title: "Leistungsaufnahme des Prozessors", Unit: "W", Series: []series{{"Leistung", "#D64545", p}}})
	}
	if p := pts(func(x sample) float64 { return x.Fan }); len(p) > 0 {
		out = append(out, chart{Title: "Lüfter (schnellster)", Unit: "U/min", Series: []series{{"Lüfter", "#7A8699", p}}})
	}
	return out
}

// ---------- SVG charts

func niceMax(v float64) float64 {
	if v <= 0 {
		return 1
	}
	e := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 1.2, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10} {
		if m*e >= v {
			return m * e
		}
	}
	return 10 * e
}

func fmtDur(sec float64) string {
	if sec < 120 {
		return fmt.Sprintf("%.0f s", sec)
	}
	return fmt.Sprintf("%.0f min", sec/60)
}

func svgChart(c chart) template.HTML {
	const W, H, L, R, T, B = 680.0, 170.0, 46.0, 12.0, 10.0, 24.0
	maxX, maxY := 1.0, 0.0
	for _, s := range c.Series {
		for _, p := range s.Points {
			maxX = math.Max(maxX, p[0])
			maxY = math.Max(maxY, p[1])
		}
	}
	if c.Limit > 0 {
		maxY = math.Max(maxY, c.Limit)
	}
	maxY = niceMax(maxY * 1.05)
	if c.Unit == "%" {
		maxY = 100
	}
	x := func(v float64) float64 { return L + v/maxX*(W-L-R) }
	y := func(v float64) float64 { return T + (1-v/maxY)*(H-T-B) }
	var b strings.Builder
	fmt.Fprintf(&b, `<svg viewBox="0 0 %.0f %.0f" width="100%%" xmlns="http://www.w3.org/2000/svg" font-family="RepSans" font-size="10">`, W, H)
	for i := 0; i <= 4; i++ {
		v := maxY * float64(i) / 4
		fmt.Fprintf(&b, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" stroke="#E4E7EC" stroke-width="1"/>`, L, W-R, y(v), y(v))
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" fill="#6B7280">%s</text>`, L-6, y(v)+3, trimNum(v))
	}
	for i := 0; i <= 4; i++ {
		v := maxX * float64(i) / 4
		anchor := map[int]string{0: "start", 4: "end"}[i]
		if anchor == "" {
			anchor = "middle"
		}
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="%s" fill="#6B7280">%s</text>`, x(v), H-6, anchor, fmtDur(v))
	}
	if c.Limit > 0 {
		fmt.Fprintf(&b, `<line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f" stroke="#D64545" stroke-dasharray="5 4" stroke-width="1.2"/>`, L, W-R, y(c.Limit), y(c.Limit))
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="end" fill="#D64545">Grenze %s %s</text>`, W-R-4, y(c.Limit)-4, trimNum(c.Limit), c.Unit)
	}
	for _, s := range c.Series {
		pts := s.Points
		// at most ~600 points per line
		if step := len(pts)/600 + 1; step > 1 {
			var thin [][2]float64
			for i := 0; i < len(pts); i += step {
				thin = append(thin, pts[i])
			}
			pts = thin
		}
		var p strings.Builder
		for _, q := range pts {
			fmt.Fprintf(&p, "%.1f,%.1f ", x(q[0]), y(q[1]))
		}
		fmt.Fprintf(&b, `<polyline points="%s" fill="none" stroke="%s" stroke-width="1.8" stroke-linejoin="round"/>`, p.String(), s.Color)
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String()) // #nosec G203 -- built here from numbers
}

func trimNum(v float64) string {
	if v >= 100 || v == math.Trunc(v) {
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.1f", v)
}

func chartStats(c chart) string {
	var parts []string
	for _, s := range c.Series {
		mn, mx, sum := math.Inf(1), 0.0, 0.0
		for _, p := range s.Points {
			mn, mx, sum = math.Min(mn, p[1]), math.Max(mx, p[1]), sum+p[1]
		}
		if len(s.Points) == 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: Ø %s, max %s %s", s.Name, trimNum(sum/float64(len(s.Points))), trimNum(mx), c.Unit))
		_ = mn
	}
	return strings.Join(parts, " · ")
}

// ---------- HTML

var (
	//go:embed fonts/DejaVuSans.ttf
	fontRegular []byte
	//go:embed fonts/DejaVuSans-Bold.ttf
	fontBold []byte
	//go:embed fonts/DejaVuSansMono.ttf
	fontMono []byte
)

// fontCSS: small font subsets in the page, so the PDF embeds only these.
func fontCSS() template.CSS {
	f := func(fam, weight string, b []byte) string {
		return fmt.Sprintf("@font-face{font-family:%s;font-weight:%s;src:url(data:font/ttf;base64,%s) format(\"truetype\")}", fam, weight, base64.StdEncoding.EncodeToString(b))
	}
	return template.CSS(f("RepSans", "normal", fontRegular) + f("RepSans", "bold", fontBold) + f("RepMono", "normal", fontMono)) // #nosec G203 -- own fonts
}

var reportTpl = template.Must(template.New("r").Funcs(template.FuncMap{
	"svg": svgChart, "stats": chartStats, "fonts": fontCSS,
	"date": func(t time.Time) string { return t.Local().Format("02.01.2006 15:04") },
	"dur": func(a, b time.Time) string {
		d := b.Sub(a).Round(time.Second)
		if d < time.Minute {
			return fmt.Sprintf("%d s", int(d.Seconds()))
		}
		return fmt.Sprintf("%d min %02d s", int(d.Minutes()), int(d.Seconds())%60)
	},
	"icon": func(l string) string {
		return map[string]string{"ok": "✓", "info": "i", "warn": "!", "fail": "✕"}[l]
	},
}).Parse(`<!DOCTYPE html><html lang="de"><head><meta charset="utf-8"><title>{{.Title}}</title><style>
{{fonts}}
@page{size:A4;margin:0}
*{box-sizing:border-box}
body{margin:0;font-family:RepSans,sans-serif;font-size:10.5px;color:#1F2430;background:#fff}
.page{padding:14mm 14mm 12mm;max-width:210mm;margin:0 auto}
.head{display:flex;justify-content:space-between;align-items:flex-start;border-bottom:3px solid #F28C1B;padding-bottom:10px}
.logo{font-size:22px;font-weight:bold;letter-spacing:.5px}.logo b{color:#F28C1B}
.head .t{font-size:18px;font-weight:bold;margin-top:4px}
.head .m{color:#6B7280;text-align:right;line-height:1.55}
.verdict{display:flex;gap:14px;align-items:center;margin:14px 0 10px;padding:12px 16px;border-radius:10px}
.verdict.ok{background:#E8F6EE;border:1px solid #2FA36B}.verdict.warn{background:#FFF4E5;border:1px solid #F28C1B}
.verdict.fail{background:#FDECEC;border:1px solid #D64545}.verdict.cancelled{background:#F1F2F4;border:1px solid #9AA0AC}
.badge{width:40px;height:40px;border-radius:20px;color:#fff;font-size:22px;font-weight:bold;display:flex;align-items:center;justify-content:center;flex-shrink:0}
.ok .badge{background:#2FA36B}.warn .badge{background:#F28C1B}.fail .badge{background:#D64545}.cancelled .badge{background:#9AA0AC}
.verdict .h{font-size:17px;font-weight:bold}.verdict .s{color:#4B5563;margin-top:2px}
.facts{display:grid;grid-template-columns:repeat(4,1fr);gap:8px;margin:10px 0}
.fact{border:1px solid #E4E7EC;border-radius:8px;padding:8px 10px}
.fact .l{color:#6B7280;font-size:9px;text-transform:uppercase;letter-spacing:.4px}
.fact .v{font-size:15px;font-weight:bold;margin-top:3px}.fact .u{color:#6B7280;font-size:9px;margin-top:2px}
.fact.warn .v{color:#C26A00}.fact.fail .v{color:#C03030}.fact.ok .v{color:#1E7E50}
h2{font-size:12.5px;margin:16px 0 6px;padding-bottom:3px;border-bottom:1px solid #E4E7EC}
.find{display:flex;gap:8px;align-items:flex-start;margin:4px 0}
.find .i{width:16px;height:16px;border-radius:8px;color:#fff;font-size:10px;font-weight:bold;display:flex;align-items:center;justify-content:center;flex-shrink:0}
.find.ok .i{background:#2FA36B}.find.info .i{background:#7A8699}.find.warn .i{background:#F28C1B}.find.fail .i{background:#D64545}
table{width:100%;border-collapse:collapse}td,th{padding:3px 6px;text-align:left;vertical-align:top;border-bottom:1px solid #F0F1F3}
th{color:#6B7280;font-weight:normal;font-size:9.5px}
.kv td:first-child{color:#6B7280;width:34%}
.kv td.warn{color:#C26A00;font-weight:bold}.kv td.fail{color:#C03030;font-weight:bold}.kv td.ok{color:#1E7E50}
.chart{break-inside:avoid;margin:8px 0 10px}.chart .ct{font-weight:bold;margin-bottom:2px}.chart .cs{color:#6B7280;font-size:9.5px}
.legend span{display:inline-block;margin-right:12px;color:#4B5563}.legend i{display:inline-block;width:14px;height:3px;margin-right:4px;vertical-align:middle}
.note{color:#4B5563;margin:4px 0}.mono{font-family:RepMono,monospace;font-size:8.5px;color:#4B5563;white-space:pre-wrap;word-break:break-all}
.sec{break-inside:avoid}
.foot{margin-top:16px;padding-top:6px;border-top:1px solid #E4E7EC;color:#9AA0AC;font-size:8.5px;display:flex;justify-content:space-between}
</style></head><body><div class="page">
<div class="head"><div><div class="logo"><b>IT</b> DOCS</div><div class="t">{{.Title}}</div></div>
<div class="m">{{date .Started}} · Dauer {{dur .Started .Finished}}<br>{{.Machine.Name}}{{if .Machine.Serial}} · SN {{.Machine.Serial}}{{end}}<br>
{{if .Technician}}Techniker: {{.Technician}}{{end}}{{if .Stick}} · {{.Stick}}{{end}}</div></div>
<div class="verdict {{.Verdict}}"><div class="badge">{{icon (or (and (eq .Verdict "cancelled") "info") .Verdict)}}</div><div><div class="h">{{.Headline}}</div>
<div class="s">{{len .Findings}} Feststellung(en) · Test „{{.Title}}“</div></div></div>
{{if .Facts}}<div class="facts">{{range .Facts}}<div class="fact {{.Level}}"><div class="l">{{.Label}}</div><div class="v">{{.Value}}</div>{{if .Sub}}<div class="u">{{.Sub}}</div>{{end}}</div>{{end}}</div>{{end}}
{{if .Findings}}<h2>Auswertung</h2>{{range .Findings}}<div class="find {{.Level}}"><div class="i">{{icon .Level}}</div><div>{{.Text}}</div></div>{{end}}{{end}}
{{range .Charts}}<div class="chart"><div class="ct">{{.Title}} <span class="cs">({{.Unit}}) · {{stats .}}</span></div>
<div class="legend">{{range .Series}}<span><i style="background:{{.Color}}"></i>{{.Name}}</span>{{end}}</div>{{svg .}}</div>{{end}}
{{range .Sections}}<div class="sec"><h2>{{.Title}}</h2>{{if .Note}}<div class="note">{{.Note}}</div>{{end}}
{{if .Rows}}<table class="kv">{{range .Rows}}<tr><td>{{.Label}}</td><td class="{{.Level}}">{{.Value}}{{if .Sub}} <span style="color:#6B7280">· {{.Sub}}</span>{{end}}</td></tr>{{end}}</table>{{end}}
{{with .Table}}<table><tr>{{range .Head}}<th>{{.}}</th>{{end}}</tr>{{range .Rows}}<tr>{{range .}}<td>{{.}}</td>{{end}}</tr>{{end}}</table>{{end}}
{{if .Lines}}<div class="mono">{{range .Lines}}{{.}}
{{end}}</div>{{end}}</div>{{end}}
<div class="foot"><span>IT DOCS Restore-Stick {{.Version}} · Bericht {{.ID}}</span><span>Erstellt {{date .Finished}}</span></div>
</div></body></html>`))

// machineSection: the computer in short, in every report.
func machineSection(m machineInfo) section {
	s := section{Title: "Computer"}
	add := func(l, v string) {
		if strings.TrimSpace(v) != "" {
			s.Rows = append(s.Rows, kv{Label: l, Value: v})
		}
	}
	add("Gerät", m.Name())
	add("Seriennummer", m.Serial)
	add("Mainboard", strings.TrimSpace(m.BoardVendor+" "+m.Board))
	add("BIOS", strings.TrimSpace(m.BIOS+" "+m.BIOSDate))
	cpu := m.CPU
	if m.Cores > 0 {
		cpu += fmt.Sprintf(" · %d Kerne / %d Threads", m.Cores, m.Threads)
	}
	add("Prozessor", cpu)
	if m.RAMBytes > 0 {
		add("Arbeitsspeicher", fmt.Sprintf("%.1f GB", float64(m.RAMBytes)/(1<<30)))
	}
	var g []string
	for _, x := range m.GPUs {
		g = append(g, x.Name)
	}
	add("Grafik", strings.Join(g, "; "))
	add("Platten", strings.Join(m.Disks, "; "))
	add("Secure Boot / TPM", m.SecureBoot+" · "+m.TPM)
	return s
}

// ---------- files and PDF

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func (r *hwReport) fileBase() string {
	n := unsafeName.ReplaceAllString(r.Machine.Name(), "-")
	if len(n) > 40 {
		n = n[:40]
	}
	t := unsafeName.ReplaceAllString(strings.NewReplacer("ä", "ae", "ö", "oe", "ü", "ue", "ß", "ss", " ", "-").Replace(r.Title), "-")
	return fmt.Sprintf("%s_%s_%s", r.Started.Local().Format("2006-01-02_1504"), strings.Trim(n, "-"), strings.Trim(t, "-"))
}

// saveReport writes HTML and JSON (in RAM) and the PDF onto the stick.
func saveReport(ctx context.Context, r *hwReport) {
	reportMu.Lock()
	defer reportMu.Unlock()
	_ = os.MkdirAll(reportsDir, 0o755)
	htmlPath := filepath.Join(reportsDir, r.ID+".html")
	var buf bytes.Buffer
	if err := reportTpl.Execute(&buf, r); err != nil {
		r.PDFError = "Bericht nicht erstellt: " + err.Error()
	} else if err := os.WriteFile(htmlPath, buf.Bytes(), 0o644); err != nil { // #nosec G306 -- report, no secret
		r.PDFError = err.Error()
	}
	if r.PDFError == "" {
		name := r.fileBase() + ".pdf"
		if err := writePDF(ctx, htmlPath, name); err != nil {
			r.PDFError = err.Error()
		} else {
			r.PDF = name
		}
	}
	b, _ := json.MarshalIndent(r, "", " ")
	_ = os.WriteFile(filepath.Join(reportsDir, r.ID+".json"), b, 0o644) // #nosec G306 -- report, no secret
}

func renderPDF(ctx context.Context, htmlPath, out string) error {
	c, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(c, html2pdf, htmlPath, out)
	cmd.Env = append(os.Environ(), "DISPLAY=:0", "HOME=/root", "LANG=de_DE.UTF-8", "WEBKIT_DISABLE_SANDBOX_THIS_IS_DANGEROUS=1", "WEBKIT_DISABLE_COMPOSITING_MODE=1")
	if b, err := cmd.CombinedOutput(); err == nil {
		return nil
	} else if _, e2 := exec.LookPath("xvfb-run"); e2 != nil {
		return fmt.Errorf("PDF nicht erstellt: %v %s", err, lastLine(string(b)))
	}
	// no screen (text mode): a virtual one
	cmd = exec.CommandContext(c, "xvfb-run", "-a", html2pdf, htmlPath, out)
	cmd.Env = append(os.Environ(), "HOME=/root", "LANG=de_DE.UTF-8", "WEBKIT_DISABLE_SANDBOX_THIS_IS_DANGEROUS=1")
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("PDF nicht erstellt: %v %s", err, lastLine(string(b)))
	}
	return nil
}

func lastLine(s string) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return l[len(l)-1]
}

// writePDF prints the report and stores it in RCONFIG\Berichte. RCONFIG is
// mounted read-only; it is writable only for the copy.
func writePDF(ctx context.Context, htmlPath, name string) error {
	tmp := filepath.Join(reportsDir, name)
	if err := renderPDF(ctx, htmlPath, tmp); err != nil {
		return err
	}
	if err := exec.CommandContext(ctx, "mountpoint", "-q", rconfigDir).Run(); err != nil {
		return errors.New("PDF erstellt, aber der Stick-Bereich RCONFIG ist nicht eingebunden")
	}
	if err := exec.CommandContext(ctx, "mount", "-o", "remount,rw", rconfigDir).Run(); err != nil {
		return fmt.Errorf("RCONFIG nicht beschreibbar: %v", err)
	}
	defer func() {
		_ = exec.Command("sync").Run()
		_ = exec.Command("mount", "-o", "remount,ro", rconfigDir).Run()
	}()
	dir := filepath.Join(rconfigDir, reportFolder)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := os.ReadFile(tmp)
	if err != nil {
		return err
	}
	// room: keep 1 MB free; the oldest reports go first
	for i := 0; i < 50 && freeBytes(rconfigDir) < uint64(len(b))+(1<<20); i++ {
		old := oldestFile(dir)
		if old == "" {
			return errors.New("Auf dem Stick ist kein Platz für den Bericht")
		}
		_ = os.Remove(old)
	}
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil { // #nosec G306 -- report, no secret
		return fmt.Errorf("Bericht nicht auf den Stick geschrieben: %v", err)
	}
	return nil
}

func freeBytes(p string) uint64 {
	var st syscall.Statfs_t
	if syscall.Statfs(p, &st) != nil {
		return 0
	}
	return st.Bavail * uint64(st.Bsize)
}

func oldestFile(dir string) string {
	ents, _ := os.ReadDir(dir)
	type f struct {
		p string
		t time.Time
	}
	var fs []f
	for _, e := range ents {
		if i, err := e.Info(); err == nil && !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".pdf") {
			fs = append(fs, f{filepath.Join(dir, e.Name()), i.ModTime()})
		}
	}
	sort.Slice(fs, func(a, b int) bool { return fs[a].t.Before(fs[b].t) })
	if len(fs) == 0 {
		return ""
	}
	return fs[0].p
}

// listReports: reports of this start (with HTML) and PDFs already on the stick.
func listReports() map[string]any {
	var now []map[string]any
	ents, _ := os.ReadDir(reportsDir)
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var r hwReport
		if b, err := os.ReadFile(filepath.Join(reportsDir, e.Name())); err == nil && json.Unmarshal(b, &r) == nil {
			now = append(now, map[string]any{"id": r.ID, "test": r.Test, "title": r.Title, "verdict": r.Verdict, "headline": r.Headline,
				"started": r.Started, "pdf": r.PDF, "pdf_error": r.PDFError, "machine": r.Machine.Name()})
		}
	}
	sort.Slice(now, func(a, b int) bool { return fmt.Sprint(now[a]["started"]) > fmt.Sprint(now[b]["started"]) })
	var onStick []map[string]any
	ents, _ = os.ReadDir(filepath.Join(rconfigDir, reportFolder))
	for _, e := range ents {
		if i, err := e.Info(); err == nil && strings.HasSuffix(strings.ToLower(e.Name()), ".pdf") {
			onStick = append(onStick, map[string]any{"name": e.Name(), "size_bytes": i.Size(), "modified": i.ModTime().UTC()})
		}
	}
	sort.Slice(onStick, func(a, b int) bool { return fmt.Sprint(onStick[a]["name"]) > fmt.Sprint(onStick[b]["name"]) })
	if now == nil {
		now = []map[string]any{}
	}
	if onStick == nil {
		onStick = []map[string]any{}
	}
	return map[string]any{"session": now, "on_stick": onStick, "folder": reportFolder, "free_bytes": freeBytes(rconfigDir)}
}

func reportHTML(id string) ([]byte, error) {
	if !regexp.MustCompile(`^[0-9a-f-]{36}$`).MatchString(id) {
		return nil, errors.New("unbekannter Bericht")
	}
	return os.ReadFile(filepath.Join(reportsDir, id+".html"))
}
