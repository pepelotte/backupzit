// itdocs-tools: the screen and the tools of the IT DOCS restore stick.
//
// It serves the stick's user interface (shown full screen by the kiosk
// browser, and through MeshCentral to a technician) and the tool engine
// behind it on 127.0.0.1 only. A customer stick shows only the restore;
// a technician stick, signed by the backup server, unlocks the tools.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

type server struct {
	st          *stickState
	jobs        *jobManager
	remoteToken string
	remoteAt    time.Time // last request of the app (under st.mu)
}

func main() {
	addr := flag.String("listen", "127.0.0.1:8080", "address of the user interface (local only)")
	flag.Parse()
	if flag.Arg(0) == "kind" { // for the stick's scripts
		s := &stickState{}
		s.reload()
		fmt.Println(s.view()["kind"])
		return
	}
	s := &server{st: &stickState{}, jobs: &jobManager{jobs: map[string]*Job{}}, remoteToken: newRemoteToken()}
	s.st.reload()
	go func() {
		for range time.Tick(2 * time.Second) {
			s.maintenanceTick()
		}
	}()
	go func() {
		for range time.Tick(10 * time.Second) {
			s.st.reload()
		}
	}()
	go func() { // the disks are read once at start, so the first screen is quick
		if disks, err := inventory(context.Background(), true); err == nil {
			for _, d := range disks {
				if !d.Stick {
					_, _ = readHealth(context.Background(), d.Path)
				}
			}
		}
	}()
	sub, _ := fs.Sub(webFS, "web")
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(sub)))
	mux.HandleFunc("/api/", s.api)
	mux.HandleFunc("/api/remote", s.remote)
	mux.HandleFunc("/api/remote/state", s.remote)
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("itdocs-tools listening on %s", *addr)
	log.Fatal(srv.ListenAndServe())
}

type apiErr struct {
	status int
	msg    string
}

func (e apiErr) Error() string { return e.msg }

func bad(msg string) error { return apiErr{http.StatusBadRequest, msg} }

// rawHTML is answered as a page, not as JSON.
type rawHTML []byte

func (s *server) api(w http.ResponseWriter, r *http.Request) {
	// Only the local kiosk may call: refuse requests made for other hosts
	// (DNS rebinding) and from other origins.
	if h := r.Host; !strings.HasPrefix(h, "127.0.0.1:") && !strings.HasPrefix(h, "localhost:") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if o := r.Header.Get("Origin"); o != "" && !strings.HasPrefix(o, "http://127.0.0.1:") && !strings.HasPrefix(o, "http://localhost:") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	res, err := s.route(r)
	if page, ok := res.(rawHTML); ok && err == nil {
		// a report page: no scripts, shown in the kiosk
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:")
		_, _ = w.Write(page)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		code := http.StatusInternalServerError
		var ae apiErr
		if errors.As(err, &ae) {
			code = ae.status
		}
		if errors.Is(err, errHibernated) {
			code = http.StatusConflict
			err = errors.New("Windows wurde nur in den Ruhezustand bzw. per Schnellstart beendet. Schreiben geht erst, wenn dieser Zustand verworfen wird")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "hibernated": true})
			return
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(res)
}

func body[T any](r *http.Request) (T, error) {
	var v T
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxEdit+1<<20))
	if err := dec.Decode(&v); err != nil {
		return v, bad("ungültige Anfrage")
	}
	return v, nil
}

// techOnly refuses the tools on a customer stick.
func (s *server) techOnly() error {
	s.st.mu.Lock()
	defer s.st.mu.Unlock()
	if !s.st.tech {
		return apiErr{http.StatusForbidden, "Nur mit einem Techniker-Stick"}
	}
	return nil
}

func (s *server) route(r *http.Request) (any, error) {
	ctx := r.Context()
	p := strings.TrimPrefix(r.URL.Path, "/api/")
	q := r.URL.Query()
	get, post := r.Method == http.MethodGet, r.Method == http.MethodPost
	if !get && !post {
		return nil, apiErr{http.StatusMethodNotAllowed, "method"}
	}
	switch {
	case p == "state" && get:
		v := s.st.view()
		if j := s.jobs.running(); j != nil {
			v["running_job"] = j.view()
		}
		return v, nil

	case p == "power" && post:
		b, err := body[struct{ Action string }](r)
		if err != nil {
			return nil, err
		}
		if j := s.jobs.running(); j != nil && !j.safeCancel {
			return nil, bad("Erst den laufenden Vorgang abwarten: " + j.Title)
		}
		switch b.Action {
		case "reboot":
			go func() { time.Sleep(time.Second); _ = exec.Command("systemctl", "reboot").Run() }()
		case "poweroff":
			go func() { time.Sleep(time.Second); _ = exec.Command("systemctl", "poweroff").Run() }()
		default:
			return nil, bad("unbekannt")
		}
		return map[string]any{}, nil

	case p == "hw/start" && post:
		b, err := body[hwRequest](r)
		if err != nil {
			return nil, err
		}
		j, err := s.startHWTest(b)
		if err != nil {
			return nil, err
		}
		return j.view(), nil

	case p == "hw/memtest" && post:
		if j := s.jobs.running(); j != nil {
			return nil, bad("Es läuft noch ein Vorgang: " + j.Title)
		}
		return map[string]any{}, startMemtest(ctx)

	case p == "hw/memtest" && get:
		return map[string]any{"secure_boot": readSecureBoot()}, nil

	case p == "hw/reports" && get:
		return listReports(), nil

	case strings.HasPrefix(p, "hw/report/") && get:
		b, err := reportHTML(strings.TrimPrefix(p, "hw/report/"))
		if err != nil {
			return nil, bad("Bericht nicht gefunden")
		}
		return rawHTML(b), nil

	case p == "net/diag" && get:
		return netDiag(ctx), nil

	case p == "bitlocker" && get:
		return bitlockerVols(ctx), nil

	case p == "bootlog" && get:
		return bootLog(ctx, q.Get("all") == "1"), nil

	case p == "maintenance/end" && post:
		_ = os.WriteFile(maintEndedPath, []byte(time.Now().UTC().Format(time.RFC3339)), 0o644)
		_ = exec.Command("systemctl", "stop", "itdocs-mesh.service", "meshagent.service").Run()
		if j := s.jobs.running(); j != nil && j.Origin == "app" {
			j.requestCancel() // at once or at the next safe point
		}
		s.st.reload()
		s.maintenanceTick()
		return map[string]any{}, nil

	// --- network ---
	case p == "net/wifi" && get:
		l, err := wifiList(ctx)
		if err != nil {
			return nil, bad(err.Error())
		}
		return l, nil
	case p == "net/wifi" && post:
		b, err := body[struct{ SSID, Password string }](r)
		if err != nil {
			return nil, err
		}
		if err := wifiConnect(ctx, b.SSID, b.Password); err != nil {
			return nil, bad(err.Error())
		}
		return map[string]any{}, nil
	case p == "net/static" && post:
		b, err := body[struct{ Interface, Address, Gateway, DNS string }](r)
		if err != nil {
			return nil, err
		}
		if err := staticIP(ctx, b.Interface, b.Address, b.Gateway, b.DNS); err != nil {
			return nil, bad(err.Error())
		}
		return map[string]any{}, nil
	case p == "net/firmware" && post:
		ok, err := loadFirmware(ctx)
		return map[string]any{"found": ok}, err
	}

	// Everything below is a tool: technician sticks only.
	if err := s.techOnly(); err != nil {
		return nil, err
	}
	switch {
	case p == "disks" && get:
		return inventory(ctx, q.Get("fresh") == "1")

	case strings.HasPrefix(p, "disks/") && strings.HasSuffix(p, "/health") && post:
		d, err := s.disk(ctx, strings.TrimSuffix(strings.TrimPrefix(p, "disks/"), "/health"))
		if err != nil {
			return nil, err
		}
		return readHealth(ctx, d.Path)

	case p == "jobs" && get:
		return s.jobs.list(), nil
	case strings.HasPrefix(p, "jobs/") && strings.HasSuffix(p, "/cancel") && post:
		j := s.jobs.get(strings.TrimSuffix(strings.TrimPrefix(p, "jobs/"), "/cancel"))
		if j == nil {
			return nil, apiErr{http.StatusNotFound, "Vorgang nicht gefunden"}
		}
		j.requestCancel()
		return j.view(), nil
	case strings.HasPrefix(p, "jobs/") && get:
		j := s.jobs.get(strings.TrimPrefix(p, "jobs/"))
		if j == nil {
			return nil, apiErr{http.StatusNotFound, "Vorgang nicht gefunden"}
		}
		return j.view(), nil
	case p == "jobs" && post:
		return s.startJob(r)

	// --- explorer ---
	case p == "fs/volumes" && get:
		return volumes(ctx)
	case p == "fs/list" && get:
		l, err := listDir(q.Get("vol"), q.Get("path"))
		if err != nil {
			return nil, bad(err.Error())
		}
		return l, nil
	case p == "fs/read" && get:
		t, enc, err := readText(q.Get("vol"), q.Get("path"))
		if err != nil {
			return nil, bad(err.Error())
		}
		return map[string]any{"text": t, "encoding": enc}, nil
	case p == "fs/write" && post:
		b, err := body[struct {
			Vol, Path, Text, Encoding string
			DropHiber                 bool `json:"drop_hiber"`
		}](r)
		if err != nil {
			return nil, err
		}
		return map[string]any{}, wrapBad(writeText(ctx, b.Vol, b.Path, b.Text, b.Encoding, b.DropHiber))
	case p == "fs/change" && post:
		b, err := body[struct {
			Op, Vol, Path, Arg string
			DropHiber          bool `json:"drop_hiber"`
		}](r)
		if err != nil {
			return nil, err
		}
		return map[string]any{}, wrapBad(fsChange(ctx, b.Op, b.Vol, b.Path, b.Arg, b.DropHiber))
	case p == "fs/unlock" && post:
		b, err := body[struct{ Vol, Key string }](r)
		if err != nil {
			return nil, err
		}
		return map[string]any{}, wrapBad(unlockBitLocker(ctx, b.Vol, b.Key))

	// --- Windows repairs ---
	case p == "windows" && get:
		return windowsInstalls(ctx)
	case p == "accounts" && get:
		l, err := listAccounts(ctx, q.Get("vol"))
		if err != nil {
			return nil, bad(err.Error())
		}
		return map[string]any{"accounts": l}, nil
	case p == "accounts/change" && post:
		b, err := body[struct {
			Vol       string `json:"vol"`
			RID       uint32 `json:"rid"`
			Action    string `json:"action"`
			DropHiber bool   `json:"drop_hiber"`
		}](r)
		if err != nil {
			return nil, err
		}
		if j := s.jobs.running(); j != nil {
			return nil, bad("Es läuft schon ein Vorgang: " + j.Title)
		}
		msg, err := changeAccount(ctx, b.Vol, b.RID, b.Action, b.DropHiber)
		if err != nil {
			return nil, wrapBad(err)
		}
		return map[string]any{"done": msg}, nil
	case p == "winsetup" && get:
		v, drivers, err := winVersions(ctx)
		if err != nil {
			return nil, bad(err.Error())
		}
		return map[string]any{"versions": v, "drivers": drivers}, nil
	case p == "winsetup/start" && post:
		b, err := body[struct {
			ID string `json:"id"`
		}](r)
		if err != nil {
			return nil, err
		}
		if j := s.jobs.running(); j != nil {
			return nil, bad("Es läuft schon ein Vorgang: " + j.Title)
		}
		if err := startWindowsSetup(ctx, b.ID); err != nil {
			return nil, bad(err.Error())
		}
		return map[string]any{}, nil
	case p == "drivers" && get:
		d, _, err := storageDrivers(ctx, q.Get("vol"))
		if err != nil {
			return nil, bad(err.Error())
		}
		return map[string]any{"drivers": d, "controllers": storageControllers(ctx)}, nil
	case p == "uefi/check" && get:
		r := uefiRequest{WinVol: q.Get("win_vol")}
		wd, wp, ed, ep, err := uefiPlan(ctx, r)
		res := map[string]any{"ok": err == nil, "uefi_boot": isUEFIBoot()}
		if err != nil {
			res["error"] = err.Error()
		}
		if wp != nil {
			res["windows"] = map[string]any{"disk": wd.Number, "partition": wp.Number, "name": wp.Windows}
		}
		if ep != nil {
			res["efi"] = map[string]any{"disk": ed.Number, "partition": ep.Number, "fs": ep.FS, "readable": ep.FS == "fat32"}
		}
		return res, nil
	case p == "clone/check" && post:
		req, err := body[cloneRequest](r)
		if err != nil {
			return nil, err
		}
		pl, err := planClone(ctx, req)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		return map[string]any{"ok": true, "plan": pl}, nil
	case p == "partitions/check" && post:
		req, err := body[partRequest](r)
		if err != nil {
			return nil, err
		}
		_, sum, warn, err := planPartitions(ctx, &req)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		return map[string]any{"ok": true, "summary": sum, "warnings": warn}, nil
	case p == "minsize" && get:
		d, err := s.disk(ctx, q.Get("disk"))
		if err != nil {
			return nil, err
		}
		out := map[string]uint64{}
		for _, x := range d.Partitions {
			out[strconv.Itoa(x.Number)] = minPartSize(ctx, x)
		}
		return out, nil
	case p == "attributes" && post:
		b, err := body[struct {
			Disk      int      `json:"disk"`
			Partition int      `json:"partition"`
			Set       []string `json:"set"`
			Clear     []string `json:"clear"`
		}](r)
		if err != nil {
			return nil, err
		}
		disks, err := inventory(ctx, true)
		if err != nil {
			return nil, err
		}
		d := findDisk(disks, b.Disk)
		if d == nil || d.Stick {
			return nil, bad("Platte nicht gefunden")
		}
		var part *Partition
		for _, x := range d.Partitions {
			if x.Number == b.Partition {
				part = x
			}
		}
		if part == nil {
			return nil, bad("Partition nicht gefunden")
		}
		done, err := partAttrs(ctx, d, part, b.Set, b.Clear)
		if err != nil {
			return nil, bad(err.Error())
		}
		invMu.Lock()
		invCache = nil
		invMu.Unlock()
		return map[string]any{"done": done}, nil
	case p == "fs/savefile" && post:
		b, err := body[struct{ Vol, Name, Text string }](r)
		if err != nil {
			return nil, err
		}
		return map[string]any{}, wrapBad(saveNewFile(ctx, b.Vol, b.Name, b.Text))

	// --- data rescue ---
	case p == "rescue/sources" && get:
		disks, err := inventory(ctx, q.Get("fresh") == "1")
		if err != nil {
			return nil, err
		}
		ds := []*Disk{}
		for _, d := range disks {
			if !d.Stick {
				ds = append(ds, d)
			}
		}
		return map[string]any{"disks": ds, "images": images(ctx), "searches": searches(ctx), "bitlocker": bitlockerVols(ctx)}, nil
	case p == "rescue/image/check" && post:
		req, err := body[imageRequest](r)
		if err != nil {
			return nil, err
		}
		pl, err := planImage(ctx, req)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}, nil
		}
		res := map[string]any{"ok": true, "resume": pl.Resume, "target": pl.Display, "size_bytes": pl.Src.Size}
		if pl.Dst != nil {
			res["confirm_hint"] = len(pl.Dst.Serial) >= 4
		}
		return res, nil
	case p == "rescue/recover" && post:
		req, err := body[recoverRequest](r)
		if err != nil {
			return nil, err
		}
		if j := s.jobs.running(); j != nil {
			return nil, bad("Es läuft schon ein Vorgang: " + j.Title)
		}
		done, err := recoverPartition(ctx, req)
		if err != nil {
			return nil, bad(err.Error())
		}
		return map[string]any{"done": done}, nil
	case p == "rescue/list" && get:
		m, err := findSearch(ctx, q.Get("search"))
		if err != nil {
			return nil, bad(err.Error())
		}
		idx := searchIndex(m)
		res := idx.list(listQuery{View: q.Get("view"), Part: q.Get("part"), Path: q.Get("path"), Type: q.Get("type"), Filter: q.Get("filter"), Q: q.Get("q")})
		res["search"] = m
		return res, nil

	// --- registry ---
	case p == "reg/hives" && get:
		h, err := hives(q.Get("vol"))
		if err != nil {
			return nil, bad(err.Error())
		}
		return h, nil
	case p == "reg/key" && get:
		keys, vals, err := readKey(ctx, q.Get("vol"), q.Get("hive"), q.Get("path"))
		if err != nil {
			return nil, bad(err.Error())
		}
		return map[string]any{"keys": keys, "values": vals}, nil
	case p == "reg/set" && post:
		b, err := body[struct {
			Vol, Hive, Path, Name, Type, Value string
			DropHiber                          bool `json:"drop_hiber"`
		}](r)
		if err != nil {
			return nil, err
		}
		return map[string]any{}, wrapBad(setValue(ctx, b.Vol, b.Hive, b.Path, b.Name, b.Type, b.Value, b.DropHiber))
	}
	return nil, apiErr{http.StatusNotFound, "unbekannt"}
}

func wrapBad(err error) error {
	if err == nil || errors.Is(err, errHibernated) {
		return err
	}
	var ae apiErr
	if errors.As(err, &ae) {
		return err
	}
	return bad(err.Error())
}

func (s *server) disk(ctx context.Context, num string) (*Disk, error) {
	n, err := strconv.Atoi(num)
	if err != nil {
		return nil, bad("ungültige Platte")
	}
	disks, err := inventory(ctx, false)
	if err != nil {
		return nil, err
	}
	d := findDisk(disks, n)
	if d == nil {
		return nil, bad("Platte nicht gefunden")
	}
	return d, nil
}

type jobRequest struct {
	Tool        string            `json:"tool"`
	Disk        *int              `json:"disk"`
	Vol         string            `json:"vol"`
	Paths       []string          `json:"paths"`
	TargetVol   string            `json:"target_vol"`
	Target      string            `json:"target_path"`
	DropHiber   bool              `json:"drop_hiber"`
	SANOnline   bool              `json:"san_online"`
	SerialLast4 string            `json:"serial_last4"`
	UEFI        uefiRequest       `json:"uefi"`
	Clone       cloneRequest      `json:"clone"`
	Parts       partRequest       `json:"parts"`
	Image       imageRequest      `json:"image"`
	Rescue      searchRequest     `json:"rescue"`
	RescueCopy  rescueCopyRequest `json:"rescue_copy"`
}

func (s *server) startJob(r *http.Request) (any, error) {
	b, err := body[jobRequest](r)
	if err != nil {
		return nil, err
	}
	if j := s.jobs.running(); j != nil {
		return nil, bad("Es läuft schon ein Vorgang: " + j.Title)
	}
	ctx := r.Context()
	switch b.Tool {
	case "surface_scan":
		if b.Disk == nil {
			return nil, bad("Platte fehlt")
		}
		d, err := s.disk(ctx, strconv.Itoa(*b.Disk))
		if err != nil {
			return nil, err
		}
		dev, size := d.Path, d.Size
		j := s.jobs.start("surface_scan", "Oberflächentest "+d.Model, "stick", true, func(ctx context.Context, j *Job) (any, error) {
			return surfaceScan(ctx, j, dev, size)
		})
		return j.view(), nil
	case "copy":
		vol, paths, tvol, target, drop := b.Vol, b.Paths, b.TargetVol, b.Target, b.DropHiber
		if len(paths) == 0 || tvol == "" {
			return nil, bad("Was und wohin fehlt")
		}
		j := s.jobs.start("copy", "Dateien werden kopiert", "stick", true, func(ctx context.Context, j *Job) (any, error) {
			return copyTo(ctx, j, vol, paths, tvol, target, drop)
		})
		return j.view(), nil
	case "clone":
		req := b.Clone
		if _, err := planClone(ctx, req); err != nil {
			return nil, bad(err.Error())
		}
		j := s.jobs.start("clone", "Platte wird geklont", "stick", false, func(ctx context.Context, j *Job) (any, error) {
			return runClone(ctx, j, req)
		})
		return j.view(), nil
	case "partitions":
		req := b.Parts
		if _, _, _, err := planPartitions(ctx, &req); err != nil {
			return nil, bad(err.Error())
		}
		j := s.jobs.start("partitions", "Partitionen werden geändert", "stick", false, func(ctx context.Context, j *Job) (any, error) {
			return runPartitions(ctx, j, req)
		})
		return j.view(), nil
	case "rescue_image":
		req := b.Image
		pl, err := planImage(ctx, req)
		if err != nil {
			return nil, bad(err.Error())
		}
		if pl.Dst != nil && strings.ToUpper(strings.TrimSpace(req.SerialLast4)) != confirmWord(pl.Dst) {
			return nil, bad("Die Eingabe passt nicht zur Seriennummer der Zielplatte")
		}
		j := s.jobs.start("rescue_image", "Abbild von "+pl.Src.Model, "stick", true, func(ctx context.Context, j *Job) (any, error) {
			return runImage(ctx, j, req)
		})
		return j.view(), nil
	case "partition_scan":
		src := b.Rescue.Source
		if _, err := openSource(ctx, src); err != nil {
			return nil, bad(err.Error())
		}
		j := s.jobs.start("partition_scan", "Partitionen werden gesucht", "stick", true, func(ctx context.Context, j *Job) (any, error) {
			return runPartitionScan(ctx, j, src)
		})
		return j.view(), nil
	case "rescue_search":
		req := b.Rescue
		if _, err := openSource(ctx, req.Source); err != nil {
			return nil, bad(err.Error())
		}
		title := "Gelöschte Dateien werden gesucht"
		switch req.Mode {
		case "deleted":
		case "deep":
			title = "Tiefensuche"
			if req.TargetVol == "" {
				return nil, bad("Für die Tiefensuche wird ein Arbeitsordner auf einer anderen Platte gebraucht")
			}
		default:
			return nil, bad("unbekannte Suche")
		}
		j := s.jobs.start("rescue_search", title, "stick", true, func(ctx context.Context, j *Job) (any, error) {
			return runSearch(ctx, j, req)
		})
		return j.view(), nil
	case "rescue_copy":
		req := b.RescueCopy
		if req.TargetVol == "" {
			return nil, bad("Ziel fehlt")
		}
		j := s.jobs.start("rescue_copy", "Dateien werden gerettet", "stick", true, func(ctx context.Context, j *Job) (any, error) {
			return runRescueCopy(ctx, j, req)
		})
		return j.view(), nil
	case "drivers_reset":
		vol, drop := b.Vol, b.DropHiber
		j := s.jobs.start("drivers_reset", "Festplatten-Treiber werden zurückgesetzt", "stick", false, func(ctx context.Context, j *Job) (any, error) {
			return resetStorageDrivers(ctx, j, vol, drop)
		})
		return j.view(), nil
	case "disk_flags":
		vol, san, drop := b.Vol, b.SANOnline, b.DropHiber
		j := s.jobs.start("disk_flags", "Schreibschutz der Platten wird aufgehoben", "stick", false, func(ctx context.Context, j *Job) (any, error) {
			return clearDiskFlags(ctx, j, vol, san, drop)
		})
		return j.view(), nil
	case "uefi_repair":
		req := b.UEFI
		if _, _, _, _, err := uefiPlan(ctx, req); err != nil {
			return nil, bad(err.Error())
		}
		j := s.jobs.start("uefi_repair", "Windows-Start wird repariert", "stick", false, func(ctx context.Context, j *Job) (any, error) {
			return uefiRepair(ctx, j, req)
		})
		return j.view(), nil
	case "erase":
		if b.Disk == nil {
			return nil, bad("Platte fehlt")
		}
		disks, err := inventory(ctx, true)
		if err != nil {
			return nil, err
		}
		d := findDisk(disks, *b.Disk)
		if d == nil || d.Stick {
			return nil, bad("Diese Platte kann nicht gelöscht werden")
		}
		want := "LÖSCHEN"
		if len(d.Serial) >= 4 {
			want = strings.ToUpper(d.Serial[len(d.Serial)-4:])
		}
		if strings.ToUpper(strings.TrimSpace(b.SerialLast4)) != want {
			return nil, bad("Die Eingabe passt nicht zur Seriennummer der Platte")
		}
		s.st.mu.Lock()
		operator := ""
		if s.st.cfg.Technician != nil {
			operator = s.st.cfg.Technician.Name
		}
		s.st.mu.Unlock()
		dd := *d
		safe := !(d.Bus == "nvme" || d.Bus == "sata" || d.Bus == "sas")
		j := s.jobs.start("erase", "Platte "+d.Model+" wird gelöscht", "stick", safe, func(ctx context.Context, j *Job) (any, error) {
			return eraseDisk(ctx, j, &dd, operator)
		})
		return j.view(), nil
	}
	return nil, bad("Dieses Werkzeug kommt mit einer der nächsten Versionen")
}
