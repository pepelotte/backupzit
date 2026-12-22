package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The tools from the management app. The BackupZit agent on the stick
// brings the app's requests (through the backup server, which checked the
// technician's second factor) to /api/remote and reports /api/remote/state
// with its polls. Only the agent knows the token in remoteTokenPath.

const remoteTokenPath = "/run/itdocs/remote-token"

// remoteIdle: the stick shows the maintenance screen this long after the
// last request of the app.
const remoteIdle = 15 * time.Minute

func newRemoteToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	t := hex.EncodeToString(b)
	_ = os.MkdirAll(filepath.Dir(remoteTokenPath), 0o755)
	_ = os.WriteFile(remoteTokenPath, []byte(t), 0o600)
	return t
}

type remoteRequest struct {
	Op        string            `json:"op"` // inspect | check | run | cancel | rescue_list
	Plan      string            `json:"plan"`
	Confirmed bool              `json:"confirmed"` // the server checked the second factor
	By        string            `json:"by"`        // technician (name or e-mail)
	Serials   map[string]string `json:"serials"`   // disk number -> serial the app saw
	JobID     string            `json:"job_id"`
	List      rescueListRequest `json:"list"`
	Windows   planRef           `json:"windows"` // op accounts
}

func (s *server) remote(w http.ResponseWriter, r *http.Request) {
	tok := r.Header.Get("X-Itdocs-Agent")
	if tok == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(s.remoteToken)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	var res any
	var err error
	if r.Method == http.MethodGet && r.URL.Path == "/api/remote/state" {
		res = s.remoteState(r.Context())
	} else if r.Method == http.MethodPost && r.URL.Path == "/api/remote" {
		var req remoteRequest
		if err = json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err == nil {
			res, err = s.remoteDo(r.Context(), req)
		}
	} else {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		res = map[string]any{"error": err.Error()}
	}
	_ = json.NewEncoder(w).Encode(res)
}

func (s *server) touchRemote(by, title string) {
	s.st.mu.Lock()
	defer s.st.mu.Unlock()
	s.remoteAt = time.Now()
	if !s.st.maint.Active {
		s.st.maint.Active = true
		s.st.maint.Since = time.Now().UTC().Format(time.RFC3339)
	}
	if by != "" {
		s.st.maint.By = by
	}
	if title != "" {
		s.st.maint.Title = title
	}
}

// maintenanceTick keeps the maintenance screen up to date: the running job
// of the app, and off after a while without requests.
func (s *server) maintenanceTick() {
	j := s.jobs.running()
	s.st.mu.Lock()
	defer s.st.mu.Unlock()
	if s.st.maint.Ended != "" {
		s.st.maint.Active = false
		return
	}
	if j != nil && j.Origin == "app" {
		v := j.view()
		s.st.maint.Active = true
		s.st.maint.Title = j.Title
		pr, _ := v["progress"].(map[string]any)
		s.st.maint.Percent, _ = pr["percent"].(*int)
		s.remoteAt = time.Now()
		return
	}
	s.st.maint.Percent = nil
	if s.st.maint.Active && time.Since(s.remoteAt) > remoteIdle {
		s.st.maint = maintenance{}
	}
}

func (s *server) remoteDo(ctx context.Context, req remoteRequest) (any, error) {
	s.st.mu.Lock()
	ended := s.st.maint.Ended
	s.st.mu.Unlock()
	if ended != "" && req.Op != "rescue_list" {
		return nil, errors.New("Der Kunde hat die Wartung am Gerät beendet. Werkzeuge gehen erst nach einem Neustart des Sticks wieder")
	}
	switch req.Op {
	case "inspect":
		s.touchRemote(req.By, "Platten werden eingelesen")
		disks, err := inventory(ctx, true)
		if err != nil {
			return nil, err
		}
		for _, d := range disks {
			if !d.Stick {
				_, _ = readHealth(ctx, d.Path)
			}
		}
		forgetInventory()
		return map[string]any{}, nil
	case "check", "run":
		var p appPlan
		if err := json.Unmarshal([]byte(req.Plan), &p); err != nil {
			return nil, errors.New("Plan ist kein gültiges JSON")
		}
		ex, err := s.translate(ctx, p, req)
		if err != nil {
			return nil, err
		}
		if req.Op == "check" {
			s.touchRemote(req.By, "")
			return map[string]any{"ok": true, "summary": ex.summary, "warnings": nonNil(ex.warnings), "seconds": ex.seconds}, nil
		}
		if !ex.readOnly && !req.Confirmed {
			return nil, errors.New("Dieses Werkzeug braucht die Bestätigung mit dem zweiten Faktor")
		}
		if j := s.jobs.running(); j != nil {
			return nil, errors.New("Am Stick läuft schon ein Vorgang: " + j.Title)
		}
		s.touchRemote(req.By, ex.title)
		j := s.jobs.startAs(req.JobID, ex.tool, ex.title, "app", req.By, ex.safe, ex.run)
		return map[string]any{"job_id": j.ID}, nil
	case "cancel":
		j := s.jobs.get(req.JobID)
		if j == nil {
			return nil, errors.New("Vorgang nicht gefunden")
		}
		j.requestCancel()
		return map[string]any{}, nil
	case "rescue_list":
		return rescueListForApp(ctx, req.List)
	case "accounts":
		vol, err := s.winVolFor(ctx, req.Windows)
		if err != nil {
			return nil, err
		}
		l, err := listAccounts(ctx, vol)
		if err != nil {
			return nil, err
		}
		return map[string]any{"accounts": l}, nil
	}
	return nil, errors.New("unbekannter Auftrag")
}

func nonNil(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

// ---- the app's plans (interface section 5.2)

type planRef struct {
	Disk      *int   `json:"disk"`
	Partition *int   `json:"partition"`
	ImageID   string `json:"image_id"`
}

type appPlan struct {
	Tool      string          `json:"tool"`
	Source    planRef         `json:"source"`
	Target    json.RawMessage `json:"target"`
	NewIDs    *bool           `json:"new_ids"`
	Disk      *int            `json:"disk"`
	Partition *int            `json:"partition"`
	Ops       []partOp        `json:"ops"`
	Windows   planRef         `json:"windows"`
	EFI       *planRef        `json:"efi"`
	BootEntry *bool           `json:"boot_entry"`
	FormatEFI bool            `json:"format_efi"`
	Mode      string          `json:"mode"`
	Set       []string        `json:"set"`
	Clear     []string        `json:"clear"`
	Serial4   string          `json:"serial_last4"`
	Candidate string          `json:"candidate_id"`
	RID       uint32          `json:"rid"`
	Action    string          `json:"action"`
	SearchID  string          `json:"search_id"`
	Items     []string        `json:"items"`
}

type execPlan struct {
	tool     string
	title    string
	summary  []string
	warnings []string
	seconds  int
	readOnly bool
	safe     bool
	run      func(ctx context.Context, j *Job) (any, error)
}

func (s *server) translate(ctx context.Context, p appPlan, req remoteRequest) (*execPlan, error) {
	disks, err := inventory(ctx, true)
	if err != nil {
		return nil, err
	}
	disk := func(n *int, what string) (*Disk, error) {
		if n == nil {
			return nil, fmt.Errorf("%s fehlt", what)
		}
		d := findDisk(disks, *n)
		if d == nil {
			return nil, fmt.Errorf("%s (Platte %d) nicht gefunden. Bitte neu einlesen", what, *n)
		}
		if want, ok := req.Serials[strconv.Itoa(*n)]; ok && want != d.Serial {
			return nil, errors.New("Die Platten am Gerät haben sich geändert. Bitte neu einlesen")
		}
		if d.Stick {
			return nil, errors.New("Der Stick selbst kann nicht gewählt werden")
		}
		return d, nil
	}
	part := func(d *Disk, n *int) (*Partition, error) {
		if n == nil {
			return nil, nil
		}
		for _, x := range d.Partitions {
			if x.Number == *n {
				return x, nil
			}
		}
		return nil, fmt.Errorf("Partition %d auf Platte %d nicht gefunden", *n, d.Number)
	}
	source := func(r planRef) (rescueSource, string, error) {
		if r.ImageID != "" {
			im, err := findImage(ctx, r.ImageID)
			if err != nil {
				return rescueSource{}, "", err
			}
			return rescueSource{Image: im.ID}, "Abbild von " + im.Model, nil
		}
		d, err := disk(r.Disk, "Quelle")
		if err != nil {
			return rescueSource{}, "", err
		}
		src := rescueSource{Disk: &d.Number, Serial: d.Serial}
		label := diskLabel(d)
		if r.Partition != nil {
			p, err := part(d, r.Partition)
			if err != nil {
				return rescueSource{}, "", err
			}
			src.Offset, src.Size = p.Offset, p.Size
			label += fmt.Sprintf(" · Partition %d", p.Number)
		}
		return src, label, nil
	}
	winVol := func(r planRef) (string, error) {
		d, err := disk(r.Disk, "Windows")
		if err != nil {
			return "", err
		}
		p, err := part(d, r.Partition)
		if err != nil || p == nil {
			return "", errors.New("Windows-Partition fehlt")
		}
		if p.Windows == "" {
			return "", errors.New("Auf dieser Partition wurde kein Windows gefunden")
		}
		return filepath.Base(p.Path), nil
	}
	hiberNote := "War Windows im Ruhezustand oder per Schnellstart beendet, wird dieser Zustand verworfen."
	ex := &execPlan{tool: p.Tool}
	switch p.Tool {
	case "clone":
		if p.Source.ImageID != "" {
			return nil, errors.New("Klonen aus einem Abbild geht in dieser Version nur am Stick")
		}
		src, err := disk(p.Source.Disk, "Quelle")
		if err != nil {
			return nil, err
		}
		var t struct {
			Disk      *int   `json:"disk"`
			Mode      string `json:"mode"`
			Partition *int   `json:"partition"`
			Offset    uint64 `json:"offset_bytes"`
			Size      uint64 `json:"size_bytes"`
		}
		_ = json.Unmarshal(p.Target, &t)
		dst, err := disk(t.Disk, "Ziel")
		if err != nil {
			return nil, err
		}
		cr := cloneRequest{SrcDisk: src.Number, SrcSerial: src.Serial, DstDisk: dst.Number, DstSerial: dst.Serial,
			Mode: t.Mode, Offset: t.Offset, Size: t.Size, NewIDs: p.NewIDs == nil || *p.NewIDs}
		if p.Source.Partition != nil {
			cr.SrcPartition = *p.Source.Partition
		}
		if t.Partition != nil {
			cr.DstPartition = *t.Partition
		}
		pl, err := planClone(ctx, cr)
		if err != nil {
			return nil, err
		}
		ex.title, ex.summary, ex.warnings = "Platte wird geklont", pl.Summary, pl.Warnings
		ex.seconds = int(pl.CopyBytes / (150 << 20))
		ex.run = func(ctx context.Context, j *Job) (any, error) { return runClone(ctx, j, cr) }
	case "partition":
		d, err := disk(p.Disk, "Platte")
		if err != nil {
			return nil, err
		}
		pr := partRequest{Disk: d.Number, Serial: d.Serial, Ops: p.Ops}
		_, sum, warn, err := planPartitions(ctx, &pr)
		if err != nil {
			return nil, err
		}
		ex.title, ex.summary, ex.warnings = "Partitionen werden geändert", sum, warn
		ex.run = func(ctx context.Context, j *Job) (any, error) { return runPartitions(ctx, j, pr) }
	case "uefi_repair":
		vol, err := winVol(p.Windows)
		if err != nil {
			return nil, err
		}
		ur := uefiRequest{WinVol: vol, FormatEFI: p.FormatEFI, BootEntry: p.BootEntry == nil || *p.BootEntry, DropHiber: true}
		if p.EFI != nil {
			ur.EFIDisk, ur.EFIPart = p.EFI.Disk, p.EFI.Partition
		}
		wd, wp, ed, ep, err := uefiPlan(ctx, ur)
		if err != nil {
			return nil, err
		}
		ex.title = "Windows-Start wird repariert"
		ex.summary = []string{fmt.Sprintf("Startdateien von %s (Platte %d, Partition %d) werden auf die EFI-Startpartition (Platte %d, Partition %d) geschrieben", wp.Windows, wd.Number, wp.Number, ed.Number, ep.Number)}
		if ur.FormatEFI {
			ex.summary = append(ex.summary, "Die EFI-Startpartition wird vorher neu formatiert (FAT32)")
		}
		if ur.BootEntry {
			ex.summary = append(ex.summary, "Starteintrag „Windows Boot Manager“ im UEFI wird neu angelegt")
		}
		ex.warnings = []string{hiberNote}
		ex.run = func(ctx context.Context, j *Job) (any, error) { return uefiRepair(ctx, j, ur) }
	case "account":
		vol, err := winVol(p.Windows)
		if err != nil {
			return nil, err
		}
		a, err := findAccount(ctx, vol, p.RID)
		if err != nil {
			return nil, err
		}
		text, ok := accountActionText[p.Action]
		if !ok || !contains(a.Actions, p.Action) {
			return nil, fmt.Errorf("„%s“ passt nicht zum Konto %s", text, a.Name)
		}
		ex.title = "Konto " + a.Name + ": " + text
		ex.summary = []string{fmt.Sprintf("%s für das Konto „%s“ in %s. Die Kontodatei (SAM) wird vorher gesichert", text, a.Name, p.Windows.desc(disks))}
		if p.Action == "clear_password" || p.Action == "enable_admin" {
			ex.warnings = append(ex.warnings, "Mit Windows verschlüsselte Daten des Kontos gehen verloren: gespeicherte Browser-, WLAN- und Netzlaufwerk-Passwörter, EFS-Dateien. Die Windows-Hello-PIN muss neu eingerichtet werden")
		}
		ex.warnings = append(ex.warnings, hiberNote)
		rid, action := p.RID, p.Action
		ex.run = func(ctx context.Context, j *Job) (any, error) {
			msg, err := changeAccount(ctx, vol, rid, action, true)
			if err == nil {
				j.logf("%s", msg)
			}
			return map[string]any{"done": msg}, err
		}
	case "storage_driver":
		vol, err := winVol(p.Windows)
		if err != nil {
			return nil, err
		}
		if p.Mode != "" && p.Mode != "standard" {
			return nil, errors.New("Aus der App geht nur „standard“")
		}
		ex.title = "Festplatten-Treiber werden zurückgesetzt"
		ex.summary = []string{"Die Standardtreiber für AHCI, NVMe und RAID werden in Windows wieder eingeschaltet. Die Registry wird vorher gesichert"}
		ex.warnings = []string{hiberNote}
		ex.run = func(ctx context.Context, j *Job) (any, error) { return resetStorageDrivers(ctx, j, vol, true) }
	case "attributes":
		d, err := disk(p.Disk, "Platte")
		if err != nil {
			return nil, err
		}
		if p.Partition == nil {
			// whole disk: Windows' "read-only" and "offline" for its disks
			wins, _ := windowsInstalls(ctx)
			if len(wins) == 0 {
				return nil, errors.New("Kein Windows gefunden, in dem der Schreibschutz der Platten steht")
			}
			vol := wins[0].Vol
			ex.title = "Schreibschutz der Platten wird aufgehoben"
			ex.summary = []string{fmt.Sprintf("In %s werden „schreibgeschützt“ und „offline“ für die Platten aufgehoben", wins[0].Name)}
			ex.warnings = []string{hiberNote}
			ex.run = func(ctx context.Context, j *Job) (any, error) { return clearDiskFlags(ctx, j, vol, true, true) }
			break
		}
		pt, err := part(d, p.Partition)
		if err != nil {
			return nil, err
		}
		set, clear := p.Set, p.Clear
		ex.title = "Merkmale der Partition werden geändert"
		ex.summary = []string{fmt.Sprintf("Platte %d, Partition %d: setzen %s, aufheben %s", d.Number, pt.Number, joinOr(set), joinOr(clear))}
		dd, pp := *d, *pt
		ex.run = func(ctx context.Context, j *Job) (any, error) {
			done, err := partAttrs(ctx, &dd, &pp, set, clear)
			forgetInventory()
			return map[string]any{"done": done}, err
		}
	case "disk_check":
		d, err := disk(p.Disk, "Platte")
		if err != nil {
			return nil, err
		}
		ex.readOnly, ex.safe, ex.title = true, true, "Zustand von "+d.Model
		ex.summary = []string{"Zustand der Platte wird gelesen (S.M.A.R.T.)"}
		dev := d.Path
		ex.run = func(ctx context.Context, j *Job) (any, error) {
			h, err := readHealth(ctx, dev)
			if err != nil {
				return nil, err
			}
			return map[string]any{"health": h, "model": d.Model, "firmware": h.Firmware, "attributes": h.Attributes, "self_test": h.SelfTest}, nil
		}
	case "surface_scan":
		d, err := disk(p.Disk, "Platte")
		if err != nil {
			return nil, err
		}
		ex.readOnly, ex.safe, ex.title = true, true, "Oberflächentest "+d.Model
		ex.summary = []string{"Die ganze Platte wird einmal gelesen, nichts wird geschrieben"}
		ex.seconds = int(d.Size / (150 << 20))
		dev, size := d.Path, d.Size
		ex.run = func(ctx context.Context, j *Job) (any, error) { return surfaceScan(ctx, j, dev, size) }
	case "erase":
		d, err := disk(p.Disk, "Platte")
		if err != nil {
			return nil, err
		}
		if strings.ToUpper(strings.TrimSpace(p.Serial4)) != confirmWord(d) {
			return nil, errors.New("Die Eingabe passt nicht zur Seriennummer der Platte")
		}
		for _, x := range d.Partitions {
			if x.Windows != "" {
				ex.warnings = append(ex.warnings, "Auf dieser Platte ist ein Windows ("+x.Windows+")")
			}
		}
		ex.title = "Platte " + d.Model + " wird gelöscht"
		ex.summary = []string{fmt.Sprintf("Alles auf %s wird unwiederbringlich gelöscht, danach Stichproben und Löschprotokoll", diskLabel(d))}
		ex.safe = !(d.Bus == "nvme" || d.Bus == "sata" || d.Bus == "sas")
		dd, by := *d, req.By
		ex.run = func(ctx context.Context, j *Job) (any, error) { return eraseDisk(ctx, j, &dd, by) }
	case "rescue_image":
		d, err := disk(p.Disk, "Quelle")
		if err != nil {
			return nil, err
		}
		var t struct {
			Disk *int   `json:"disk"`
			Kind string `json:"kind"`
		}
		_ = json.Unmarshal(p.Target, &t)
		td, err := disk(t.Disk, "Ziel")
		if err != nil {
			return nil, err
		}
		ir := imageRequest{Disk: d.Number}
		if t.Kind == "disk" {
			n := td.Number
			ir.TargetDisk = &n
		} else {
			vol, err := bestVolume(ctx, td, d.Size)
			if err != nil {
				return nil, err
			}
			ir.TargetVol = vol
		}
		pl, err := planImage(ctx, ir)
		if err != nil {
			return nil, err
		}
		ex.title, ex.safe = "Abbild von "+d.Model, true
		ex.summary = []string{fmt.Sprintf("Abbild von %s nach %s", diskLabel(d), pl.Display)}
		if pl.Dst != nil {
			ex.summary = append(ex.summary, "Die Zielplatte wird komplett überschrieben")
		}
		if pl.Resume {
			ex.summary = append(ex.summary, "Ein früher begonnenes Abbild wird fortgesetzt")
		}
		ex.seconds = int(d.Size / (100 << 20))
		ex.run = func(ctx context.Context, j *Job) (any, error) { return runImage(ctx, j, ir) }
	case "partition_scan":
		src, label, err := source(p.Source)
		if err != nil {
			return nil, err
		}
		src.Offset, src.Size = 0, 0
		ex.readOnly, ex.safe, ex.title = true, true, "Partitionen werden gesucht"
		ex.summary = []string{"Verlorene Partitionen werden auf " + label + " gesucht, nur lesend"}
		ex.run = func(ctx context.Context, j *Job) (any, error) { return runPartitionScan(ctx, j, src) }
	case "partition_recover":
		src, label, err := source(p.Source)
		if err != nil {
			return nil, err
		}
		src.Offset, src.Size = 0, 0
		start, fs, ok := parseCandidate(p.Candidate)
		if !ok {
			return nil, errors.New("Unbekannte Partition. Bitte zuerst die Suche nach Partitionen ausführen")
		}
		ex.title = "Partition wird wiederhergestellt"
		ex.summary = []string{fmt.Sprintf("%s-Partition bei %s auf %s: Startbereich aus der Sicherung und Eintrag in der Partitionstabelle, keine Dateien werden geändert", strings.ToUpper(fs), gb(start, start), label)}
		rr := recoverRequest{Source: src, Start: start, FS: fs}
		ex.run = func(ctx context.Context, j *Job) (any, error) {
			done, err := recoverPartition(ctx, rr)
			for _, d := range done {
				j.logf("%s", d)
			}
			return map[string]any{"done": done}, err
		}
	case "rescue_search":
		src, label, err := source(p.Source)
		if err != nil {
			return nil, err
		}
		sr := searchRequest{Source: src, Mode: p.Mode}
		switch p.Mode {
		case "copy", "deleted":
			sr.Mode = "deleted"
			ex.title = "Gelöschte Dateien werden gesucht"
			if p.Mode == "copy" {
				ex.title = "Dateien werden gelesen"
			}
		case "deep":
			ex.title = "Tiefensuche"
			size := uint64(0)
			if src.Disk != nil {
				size = findDisk(disks, *src.Disk).Size
			}
			vol, err := workVolume(ctx, disks, src, size/20)
			if err != nil {
				return nil, err
			}
			sr.TargetVol = vol
			ex.summary = append(ex.summary, "Arbeitsordner für Funde ohne Namen: „IT DOCS Rettung“ auf "+vol)
		default:
			return nil, errors.New("unbekannte Suche")
		}
		ex.readOnly, ex.safe = true, true
		ex.summary = append([]string{ex.title + " auf " + label + ", nur lesend"}, ex.summary...)
		ex.run = func(ctx context.Context, j *Job) (any, error) { return runSearch(ctx, j, sr) }
	case "rescue_copy":
		var t struct {
			Disk   *int   `json:"disk"`
			Folder string `json:"folder"`
		}
		_ = json.Unmarshal(p.Target, &t)
		td, err := disk(t.Disk, "Ziel")
		if err != nil {
			return nil, err
		}
		cr := rescueCopyRequest{Search: p.SearchID, Folder: t.Folder}
		for _, it := range p.Items {
			switch {
			case strings.HasPrefix(it, "f:"):
				n, _ := strconv.Atoi(it[2:])
				cr.IDs = append(cr.IDs, n)
			case strings.HasPrefix(it, "d:"):
				part, path, ok := decodeFolder(it)
				if ok {
					cr.Folders = append(cr.Folders, struct {
						Part string `json:"part"`
						Path string `json:"path"`
					}{part, path})
				}
			}
		}
		if len(cr.IDs) == 0 && len(cr.Folders) == 0 {
			return nil, errors.New("Nichts ausgewählt")
		}
		m, err := findSearch(ctx, p.SearchID)
		if err != nil {
			return nil, err
		}
		files := searchIndex(m).pick(cr)
		var total uint64
		for _, f := range files {
			total += f.Size
		}
		vol, err := bestVolume(ctx, td, total)
		if err != nil {
			return nil, err
		}
		cr.TargetVol = vol
		ex.title, ex.safe = "Dateien werden gerettet", true
		ex.summary = []string{fmt.Sprintf("%d Dateien (%s) werden nach %s gerettet", len(files), gb(total, total), diskLabel(td))}
		ex.run = func(ctx context.Context, j *Job) (any, error) { return runRescueCopy(ctx, j, cr) }
	default:
		return nil, errors.New("Unbekanntes Werkzeug")
	}
	if ex.summary == nil {
		ex.summary = []string{}
	}
	return ex, nil
}

func joinOr(l []string) string {
	if len(l) == 0 {
		return "nichts"
	}
	return strings.Join(l, ", ")
}

// bestVolume picks the volume on disk d with the most free space.
func bestVolume(ctx context.Context, d *Disk, need uint64) (string, error) {
	vols, _ := volumes(ctx)
	best, free := "", uint64(0)
	for _, v := range vols {
		if v.DiskNum != d.Number || v.Locked || v.Stick || v.FS == "bitlocker" {
			continue
		}
		f := v.Size - v.Used
		if st, err := statfs(filepath.Join("/mnt/itdocs", v.ID)); err == nil {
			f = st
		}
		if f > free {
			best, free = v.ID, f
		}
	}
	if best == "" {
		return "", fmt.Errorf("Auf %s ist kein beschreibbares Laufwerk", diskLabel(d))
	}
	if free < need {
		return "", fmt.Errorf("Auf %s ist zu wenig Platz: gebraucht %s, frei %s", diskLabel(d), gb(need, need), gb(free, need))
	}
	return best, nil
}

// workVolume picks the work folder of a deep search: another disk with the
// most free space.
func workVolume(ctx context.Context, disks []*Disk, src rescueSource, need uint64) (string, error) {
	var best string
	var free uint64
	for _, d := range disks {
		if d.Stick || (src.Disk != nil && d.Number == *src.Disk) {
			continue
		}
		if v, err := bestVolume(ctx, d, 0); err == nil {
			f, _ := statfs(filepath.Join("/mnt/itdocs", v))
			if f > free {
				best, free = v, f
			}
		}
	}
	if best == "" || free < need {
		return "", errors.New("Für die Tiefensuche wird eine zweite Platte (z. B. USB) mit freiem Platz gebraucht")
	}
	return best, nil
}

func candidateID(c *foundPart) string { return fmt.Sprintf("c%d-%s", c.Start, c.FS) }

func parseCandidate(id string) (uint64, string, bool) {
	id = strings.TrimPrefix(id, "c")
	i := strings.LastIndex(id, "-")
	if i < 0 {
		return 0, "", false
	}
	n, err := strconv.ParseUint(id[:i], 10, 64)
	fs := id[i+1:]
	return n, fs, err == nil && (fs == "ntfs" || fs == "fat32" || fs == "exfat")
}

func encodeFolder(part, path string) string {
	return "d:" + base64.RawURLEncoding.EncodeToString([]byte(part+"\x00"+path))
}

func decodeFolder(id string) (string, string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, "d:"))
	if err != nil {
		return "", "", false
	}
	part, path, ok := strings.Cut(string(b), "\x00")
	return part, path, ok
}

// ---- the rescue explorer for the app (interface section 6.6)

type rescueListRequest struct {
	SearchID string  `json:"search_id"`
	View     string  `json:"view"` // named | by_type
	FolderID *string `json:"folder_id"`
	Filter   struct {
		Q             string `json:"q"`
		OnlyComplete  bool   `json:"only_complete"`
		OnlyDatabases bool   `json:"only_databases"`
	} `json:"filter"`
	Offset int `json:"offset"`
	Limit  int `json:"limit"`
}

var appTypeNames = map[string]string{"db": "databases", "mail": "mail", "doc": "documents", "img": "pictures", "media": "media", "arc": "archives", "other": "other"}

func fileForApp(f *rFile) map[string]any {
	return map[string]any{"id": "f:" + strconv.Itoa(f.ID), "name": f.Name, "size_bytes": f.Size, "modified_at": nullable(f.MTime),
		"state": f.State, "found_by": f.Engines, "type": appTypeNames[f.Type], "deleted": f.Deleted}
}

func rescueListForApp(ctx context.Context, r rescueListRequest) (any, error) {
	m, err := findSearch(ctx, r.SearchID)
	if err != nil {
		return nil, err
	}
	idx := searchIndex(m)
	q := listQuery{View: "named", Q: r.Filter.Q}
	if r.Filter.OnlyComplete {
		q.Filter = "complete"
	}
	if r.Filter.OnlyDatabases {
		q.Filter = "db"
	}
	if r.Limit <= 0 || r.Limit > 1000 {
		r.Limit = 200
	}
	folders := []map[string]any{}
	path := []map[string]any{}
	files := []*rFile{}
	switch {
	case q.Q != "":
		files, _ = idx.list(q)["files"].([]*rFile)
	case r.View == "by_type":
		res := idx.list(listQuery{View: "type", Filter: q.Filter})
		types, _ := res["types"].([]map[string]any)
		if r.FolderID == nil {
			for _, t := range types {
				folders = append(folders, map[string]any{"id": "t:" + t["key"].(string), "name": t["label"], "count": t["count"]})
			}
			break
		}
		key := strings.TrimPrefix(*r.FolderID, "t:")
		path = append(path, map[string]any{"id": *r.FolderID, "name": typeLabel(key)})
		files, _ = idx.list(listQuery{View: "type", Type: key, Filter: q.Filter})["files"].([]*rFile)
	default:
		if r.FolderID == nil {
			for _, p := range idx.parts {
				folders = append(folders, map[string]any{"id": encodeFolder(p.Key, ""), "name": p.Label, "count": p.Count})
			}
			break
		}
		part, dir, ok := decodeFolder(*r.FolderID)
		if !ok {
			return nil, errors.New("Unbekannter Ordner")
		}
		label := part
		for _, p := range idx.parts {
			if p.Key == part {
				label = p.Label
			}
		}
		path = append(path, map[string]any{"id": encodeFolder(part, ""), "name": label})
		if dir != "" {
			segs := strings.Split(dir, "/")
			for i := range segs {
				path = append(path, map[string]any{"id": encodeFolder(part, strings.Join(segs[:i+1], "/")), "name": segs[i]})
			}
		}
		res := idx.list(listQuery{View: "named", Part: part, Path: dir, Filter: q.Filter})
		fl, _ := res["folders"].([]map[string]any)
		for _, f := range fl {
			sub := f["name"].(string)
			if dir != "" {
				sub = dir + "/" + sub
			}
			folders = append(folders, map[string]any{"id": encodeFolder(part, sub), "name": f["name"], "count": f["count"]})
		}
		files, _ = res["files"].([]*rFile)
	}
	total := len(files)
	if r.Offset > len(files) {
		r.Offset = len(files)
	}
	files = files[r.Offset:]
	if len(files) > r.Limit {
		files = files[:r.Limit]
	}
	out := []map[string]any{}
	for _, f := range files {
		out = append(out, fileForApp(f))
	}
	return map[string]any{"folders": folders, "files": out, "total": total, "path": path}, nil
}

// ---- the state for the app (interface section 3.2 and 3.3)

func (s *server) remoteState(ctx context.Context) map[string]any {
	s.maintenanceTick()
	disks, _ := inventory(ctx, false)
	ds := []map[string]any{}
	for _, d := range disks {
		if d.Stick {
			continue
		}
		parts := []map[string]any{}
		for _, p := range d.Partitions {
			var win any
			if p.Windows != "" {
				win = map[string]any{"name": p.Windows}
			}
			parts = append(parts, map[string]any{"number": p.Number, "offset_bytes": p.Offset, "size_bytes": p.Size, "kind": p.Kind,
				"fs": p.FS, "label": p.Label, "letter": p.Letter, "used_bytes": p.Used, "type_guid": p.TypeGUID,
				"attributes": nonNil(p.Attrs), "bitlocker": p.BitLocker, "windows": win, "readable": p.Readable})
		}
		var health any
		if d.Health != nil {
			h := d.Health
			// life_left_percent: what the apps show (remaining life, 100 = new)
			var left *int
			if h.WearPercent != nil {
				v := max(0, 100-*h.WearPercent)
				left = &v
			}
			health = map[string]any{"state": h.State, "temperature_c": h.Temperature, "power_on_hours": h.PowerOnHours,
				"wear_percent": h.WearPercent, "life_left_percent": left, "reallocated": h.Reallocated, "pending": h.Pending, "checked_at": nullable(h.CheckedAt)}
		}
		ds = append(ds, map[string]any{"number": d.Number, "model": d.Model, "serial": d.Serial, "bus": d.Bus, "rotational": d.Rotational,
			"size_bytes": d.Size, "style": d.Style, "removable": d.Removable, "health": health, "partitions": parts})
	}
	ims := []map[string]any{}
	for _, im := range images(ctx) {
		dn := -1
		for _, d := range disks {
			for _, p := range d.Partitions {
				if filepath.Base(p.Path) == im.Vol {
					dn = d.Number
				}
			}
		}
		ims = append(ims, map[string]any{"image_id": im.ID, "disk_number": dn, "size_bytes": im.Size, "source_model": im.Model,
			"source_serial": im.Serial, "complete": im.Finished, "unreadable_bytes": im.BadBytes})
	}
	jobs := []map[string]any{}
	busy := any(nil)
	for _, v := range s.jobs.list() {
		if len(jobs) >= 20 {
			break
		}
		jobs = append(jobs, jobForApp(v))
		if v["state"] == "running" {
			busy = v["job_id"]
		}
	}
	s.st.mu.Lock()
	maint := s.st.maint
	kind := "customer"
	if s.st.tech {
		kind = "technician"
	}
	s.st.mu.Unlock()
	return map[string]any{"v": 1, "kind": kind, "disks": ds, "images": ims, "tool_jobs": jobs, "busy_tool_job_id": busy,
		"maintenance": map[string]any{"active": maint.Active, "by": nullable(maint.By), "since": nullable(maint.Since),
			"ended_by_customer_at": nullable(maint.Ended)}, "network": currentNetwork()}
}

// jobForApp gives a job in the shape of interface section 3.3, the result
// as in section 6.
func jobForApp(v map[string]any) map[string]any {
	tool, _ := v["tool"].(string)
	out := map[string]any{"job_id": v["job_id"], "tool": appToolName(tool), "title": v["title"], "origin": v["origin"],
		"state": v["state"], "started_by": nullable(fmt.Sprint(v["started_by"])), "started_at": v["started_at"],
		"finished_at": nullable(fmt.Sprint(v["finished_at"])), "progress": v["progress"], "error": v["error"],
		"safe_cancel": v["safe_cancel"], "stop_requested": v["stop_requested"]}
	log, _ := v["log"].([]logEntry)
	if len(log) > 10 {
		log = log[len(log)-10:]
	}
	out["log"] = log
	res, _ := v["result"].(map[string]any)
	steps := []map[string]any{}
	if res != nil {
		if st, ok := res["steps"].([]uefiStep); ok {
			for _, x := range st {
				steps = append(steps, map[string]any{"name": x.Name, "state": x.State})
			}
		}
	}
	out["steps"] = steps
	out["result"] = resultForApp(tool, v["result"])
	return out
}

func appToolName(t string) string {
	switch t {
	case "partitions":
		return "partition"
	case "drivers_reset":
		return "storage_driver"
	case "disk_flags":
		return "attributes"
	}
	return t
}

func resultForApp(tool string, r any) any {
	m, ok := r.(map[string]any)
	if !ok {
		return r
	}
	switch tool {
	case "rescue_image":
		return map[string]any{"map": m["map"], "map_cells": m["map_cells"], "bad_bytes": m["bad_bytes"], "pass": m["pass"], "passes": 3, "image_id": m["image"]}
	case "partition_scan":
		cl, _ := m["candidates"].([]*foundPart)
		out := []map[string]any{}
		for _, c := range cl {
			st := map[string]string{"ok": "ok", "leftover": "overlap"}[c.State]
			if st == "" {
				st = "repairable"
			}
			out = append(out, map[string]any{"candidate_id": candidateID(c), "fs": c.FS, "offset_bytes": c.Start, "size_bytes": c.Size,
				"label": c.Label, "state": st, "files_visible": c.Files, "note": c.Text, "in_table": c.InTable})
		}
		return map[string]any{"candidates": out}
	case "rescue_search":
		eng, _ := m["engines"].(map[string]*engineState)
		keys := make([]string, 0, len(eng))
		for k := range eng {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		list := []map[string]any{}
		for _, k := range keys {
			e := eng[k]
			n, _ := strconv.Atoi(k)
			list = append(list, map[string]any{"engine": n, "name": engineNames[k], "percent": e.Percent, "found": e.Found, "state": e.State, "text": e.Text})
		}
		return map[string]any{"search_id": m["search_id"], "engines": list, "found_named": m["named"], "found_by_type": m["carved"]}
	}
	return m
}

// winVolFor finds the Windows partition of a plan reference.
func (s *server) winVolFor(ctx context.Context, r planRef) (string, error) {
	disks, err := inventory(ctx, false)
	if err != nil {
		return "", err
	}
	if r.Disk == nil || r.Partition == nil {
		return "", errors.New("Windows fehlt")
	}
	d := findDisk(disks, *r.Disk)
	if d == nil || d.Stick {
		return "", errors.New("Platte nicht gefunden")
	}
	for _, p := range d.Partitions {
		if p.Number == *r.Partition && p.Windows != "" {
			return filepath.Base(p.Path), nil
		}
	}
	return "", errors.New("Auf dieser Partition wurde kein Windows gefunden")
}

func (r planRef) desc(disks []*Disk) string {
	if r.Disk == nil || r.Partition == nil {
		return "Windows"
	}
	if d := findDisk(disks, *r.Disk); d != nil {
		for _, p := range d.Partitions {
			if p.Number == *r.Partition && p.Windows != "" {
				return fmt.Sprintf("%s (Platte %d, Partition %d)", p.Windows, d.Number, p.Number)
			}
		}
	}
	return fmt.Sprintf("Windows auf Platte %d, Partition %d", *r.Disk, *r.Partition)
}
