package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// Data rescue, part 3: searching and rescuing files. Three engines read
// the source (never write it):
//   1 RecuperaBit rebuilds NTFS folders from what is left of the MFT,
//   2 The Sleuth Kit lists named and deleted files of every file system,
//   3 PhotoRec recognises files by their content (deep search only).
// Their findings are merged: the file with a name wins, a carved file is
// hidden when a named file of the same size and type was found.

var rbHelper = envOr("ITDOCS_RB", "/usr/local/bin/itdocs-recuperabit")

type searchRequest struct {
	Source    rescueSource `json:"source"`
	Mode      string       `json:"mode"`       // deleted | deep
	TargetVol string       `json:"target_vol"` // work folder (deep search)
}

type engineState struct {
	State   string `json:"state"` // waiting | running | done | failed | skipped
	Percent int    `json:"percent"`
	Found   int    `json:"found"`
	Text    string `json:"text,omitempty"`
}

type searchMeta struct {
	ID          string                  `json:"id"`
	Created     string                  `json:"created_at"`
	Mode        string                  `json:"mode"`
	Source      rescueSource            `json:"source"`
	SourceLabel string                  `json:"source_label"`
	SourceSize  uint64                  `json:"size_bytes"`
	Engines     map[string]*engineState `json:"engines"` // "1", "2", "3"
	Finished    bool                    `json:"finished"`
	Work        string                  `json:"-"`
	WorkVol     string                  `json:"work_vol,omitempty"`
}

var (
	searchMu   sync.Mutex
	searchDirs = map[string]string{} // id -> work folder
)

func saveSearch(m *searchMeta) {
	searchMu.Lock()
	defer searchMu.Unlock()
	searchDirs[m.ID] = m.Work
	_ = writeJSON(filepath.Join(m.Work, "suche.json"), m)
}

// searches lists known searches: this run's and those in work folders on
// the mounted volumes.
func searches(ctx context.Context) []*searchMeta {
	searchMu.Lock()
	dirs := map[string]bool{}
	for _, d := range searchDirs {
		dirs[d] = true
	}
	searchMu.Unlock()
	vols, _ := volumes(ctx)
	for _, v := range vols {
		found, _ := filepath.Glob(filepath.Join("/mnt/itdocs", v.ID, rescueFolder, "Suche *", "suche.json"))
		for _, f := range found {
			dirs[filepath.Dir(f)] = true
		}
	}
	out := []*searchMeta{}
	for d := range dirs {
		if m := loadSearch(d); m != nil {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Created > out[k].Created })
	return out
}

func loadSearch(dir string) *searchMeta {
	b, err := os.ReadFile(filepath.Join(dir, "suche.json"))
	if err != nil {
		return nil
	}
	var m searchMeta
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	m.Work = dir
	searchMu.Lock()
	searchDirs[m.ID] = dir
	searchMu.Unlock()
	return &m
}

func findSearch(ctx context.Context, id string) (*searchMeta, error) {
	searchMu.Lock()
	dir, ok := searchDirs[id]
	searchMu.Unlock()
	if ok {
		if m := loadSearch(dir); m != nil {
			return m, nil
		}
	}
	for _, m := range searches(ctx) {
		if m.ID == id {
			return m, nil
		}
	}
	return nil, errors.New("Suche nicht gefunden. Ist die Platte mit dem Arbeitsordner eingesteckt?")
}

func runSearch(ctx context.Context, j *Job, r searchRequest) (any, error) {
	o, err := openSource(ctx, r.Source)
	if err != nil {
		return nil, err
	}
	if o.Disk != nil {
		r.Source.Serial = o.Disk.Serial
	}
	view, closeView, err := o.view(ctx, r.Source.Offset, r.Source.Size)
	if err != nil {
		return nil, err
	}
	defer closeView()
	size := o.Size
	if r.Source.Offset > 0 || r.Source.Size > 0 {
		size = r.Source.Size
	}
	m := &searchMeta{ID: newID()[:8], Created: time.Now().UTC().Format(time.RFC3339), Mode: r.Mode, Source: r.Source,
		SourceLabel: o.Label, SourceSize: size, Engines: map[string]*engineState{}}
	if r.Source.Offset > 0 {
		m.SourceLabel += fmt.Sprintf(" · Bereich ab %s", gb(r.Source.Offset, o.Size))
	}
	if r.Mode == "deep" {
		disks, _ := inventory(ctx, false)
		if (o.Disk != nil && volOnDisk(disks, r.TargetVol, o.Disk)) || (r.Source.BitLocker != "" && blOnDisk(disks, r.TargetVol, r.Source.BitLocker)) {
			return nil, errors.New("Der Arbeitsordner kann nicht auf der Platte liegen, die durchsucht wird")
		}
		if err := makeWritable(ctx, r.TargetVol, false); err != nil {
			if errors.Is(err, errHibernated) {
				return nil, errors.New("Das Ziel ist ein Windows im Ruhezustand. Bitte ein anderes Ziel wählen")
			}
			return nil, err
		}
		m.Work = filepath.Join("/mnt/itdocs", r.TargetVol, rescueFolder, "Suche "+time.Now().Format("2006-01-02 15-04"))
		m.WorkVol = r.TargetVol
		m.Engines["1"] = &engineState{State: "waiting"}
		m.Engines["3"] = &engineState{State: "waiting"}
	} else {
		m.Work = "/run/itdocs/rescue/suche-" + m.ID
	}
	m.Engines["2"] = &engineState{State: "waiting"}
	if err := os.MkdirAll(m.Work, 0o755); err != nil {
		return nil, err
	}
	saveSearch(m)
	res := map[string]any{"search_id": m.ID, "engines": m.Engines}
	j.setResult(res)
	update := func(key string, f func(e *engineState)) {
		j.mu.Lock()
		f(m.Engines[key])
		saveSearch(m)
		j.mu.Unlock()
		// overall progress: mean of the engines
		total, n := 0, 0
		var parts []string
		for _, k := range []string{"1", "2", "3"} {
			if e := m.Engines[k]; e != nil {
				total += e.Percent
				n++
				if e.State == "running" {
					parts = append(parts, engineNames[k])
				}
			}
		}
		j.progress(total/max(n, 1), strings.Join(parts, " · "), 0)
	}
	var firstErr error
	// 2: The Sleuth Kit (quick, gives named and deleted files first)
	if err := runTSK(ctx, m, view, r.Source.Offset > 0 || r.Source.Size > 0, update); err != nil && ctx.Err() == nil {
		update("2", func(e *engineState) { e.State, e.Text = "failed", err.Error() })
		firstErr = err
	}
	if ctx.Err() == nil && r.Mode == "deep" {
		if err := runRB(ctx, m, view, update); err != nil && ctx.Err() == nil {
			update("1", func(e *engineState) { e.State, e.Text = "failed", err.Error() })
		}
	}
	if ctx.Err() == nil && r.Mode == "deep" {
		if err := runCarve(ctx, m, view, size, update); err != nil && ctx.Err() == nil {
			update("3", func(e *engineState) { e.State, e.Text = "failed", err.Error() })
		}
	}
	if ctx.Err() != nil {
		for _, e := range m.Engines {
			if e.State == "running" || e.State == "waiting" {
				e.State = "stopped"
			}
		}
		saveSearch(m)
		return res, ctx.Err()
	}
	m.Finished = true
	saveSearch(m)
	idx := searchIndex(m)
	res["named"], res["carved"] = idx.named, idx.carved
	if firstErr != nil && r.Mode != "deep" {
		return res, firstErr
	}
	return res, nil
}

var engineNames = map[string]string{"1": "Ordner wieder aufbauen", "2": "Dateisystem-Analyse", "3": "Suche nach Dateiinhalt"}

// ---- 2: The Sleuth Kit

type tskEntry struct {
	Part    uint64 `json:"part"` // start sector
	Inode   string `json:"inode"`
	Path    string `json:"path"`
	Size    uint64 `json:"size"`
	MTime   int64  `json:"mtime"`
	Deleted bool   `json:"deleted"`
	Realloc bool   `json:"realloc"`
}

type tskPart struct {
	Start uint64 `json:"start"` // sector
	Label string `json:"label"`
	Num   int    `json:"number"`
}

func runTSK(ctx context.Context, m *searchMeta, view string, single bool, update func(string, func(*engineState))) error {
	update("2", func(e *engineState) { e.State = "running" })
	var parts []tskPart
	if !single {
		_, table := partTable(ctx, view)
		for _, t := range table {
			parts = append(parts, tskPart{Start: t.Start / 512, Num: t.Number})
		}
	}
	if len(parts) == 0 {
		parts = []tskPart{{Start: 0}}
	}
	out, err := os.Create(filepath.Join(m.Work, "tsk.jsonl"))
	if err != nil {
		return err
	}
	defer out.Close()
	enc := json.NewEncoder(out)
	found, okParts := 0, 0
	for i, p := range parts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if l, err := run(ctx, "fsstat", "-o", strconv.FormatUint(p.Start, 10), view); err == nil {
			if mm := regexp.MustCompile(`(?m)^Volume Name:\s*(.*)$`).FindSubmatch(l); mm != nil {
				p.Label = strings.TrimSpace(string(mm[1]))
			}
		} else {
			continue // no file system TSK knows here
		}
		parts[i] = p
		cmd := exec.CommandContext(ctx, "fls", "-r", "-m", "/", "-o", strconv.FormatUint(p.Start, 10), view)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		okParts++
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			e, ok := parseBodyLine(sc.Text())
			if !ok {
				continue
			}
			e.Part = p.Start
			_ = enc.Encode(e)
			found++
			if found%500 == 0 {
				update("2", func(es *engineState) { es.Found = found })
			}
		}
		_ = cmd.Wait()
		update("2", func(es *engineState) { es.Found, es.Percent = found, (i+1)*100/len(parts) })
	}
	_ = writeJSON(filepath.Join(m.Work, "tsk-parts.json"), parts)
	update("2", func(es *engineState) {
		es.State, es.Percent, es.Found = "done", 100, found
		if okParts == 0 {
			es.Text = "kein lesbares Dateisystem gefunden"
		}
	})
	return nil
}

// parseBodyLine reads one line of TSK's body file format:
// md5|name|inode|mode|uid|gid|size|atime|mtime|ctime|crtime
func parseBodyLine(l string) (tskEntry, bool) {
	f := strings.Split(l, "|")
	if len(f) < 11 {
		return tskEntry{}, false
	}
	tail := f[len(f)-9:]
	name := strings.Join(f[1:len(f)-9], "|")
	mode := tail[1]
	if strings.HasPrefix(mode, "d/") || strings.HasPrefix(mode, "-/d") {
		return tskEntry{}, false // folders come from the paths
	}
	e := tskEntry{Inode: tail[0]}
	switch {
	case strings.HasSuffix(name, " (deleted-realloc)"):
		e.Deleted, e.Realloc = true, true
		name = strings.TrimSuffix(name, " (deleted-realloc)")
	case strings.HasSuffix(name, " (deleted)"):
		e.Deleted = true
		name = strings.TrimSuffix(name, " (deleted)")
	}
	name = strings.TrimPrefix(name, "/")
	if strings.HasSuffix(name, " ($FILE_NAME)") {
		return tskEntry{}, false // the name attribute, not the file
	}
	base := name[strings.LastIndex(name, "/")+1:]
	if base == "" || base == "." || base == ".." || strings.Contains(base, ":") || strings.HasPrefix(name, "$") {
		return tskEntry{}, false // NTFS metadata files and streams
	}
	if strings.HasPrefix(name, "$OrphanFiles/") {
		name = "Verwaist/" + strings.TrimPrefix(name, "$OrphanFiles/")
	}
	e.Path = name
	e.Size, _ = strconv.ParseUint(tail[4], 10, 64)
	e.MTime, _ = strconv.ParseInt(tail[6], 10, 64)
	return e, true
}

// ---- 1: RecuperaBit

type rbEntry struct {
	Part    int64   `json:"part"`
	ID      int64   `json:"id"`
	Name    string  `json:"name"`
	Path    string  `json:"path"`
	Size    uint64  `json:"size"`
	MTime   *string `json:"mtime"`
	Dir     bool    `json:"dir"`
	Deleted bool    `json:"deleted"`
	Ghost   bool    `json:"ghost"`
}

var progressLine = regexp.MustCompile(`^PROGRESS (\d+)`)

func runRB(ctx context.Context, m *searchMeta, view string, update func(string, func(*engineState))) error {
	update("1", func(e *engineState) { e.State = "running" })
	cmd := exec.CommandContext(ctx, rbHelper, "scan", view, m.Work)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("RecuperaBit fehlt: %v", err)
	}
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		if mm := progressLine.FindStringSubmatch(sc.Text()); mm != nil {
			pct, _ := strconv.Atoi(mm[1])
			update("1", func(e *engineState) { e.Percent = min(pct, 99) })
		}
	}
	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[len(msg)-200:]
		}
		return fmt.Errorf("%v %s", err, msg)
	}
	n := 0
	if f, err := os.Open(filepath.Join(m.Work, "rb-files.jsonl")); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var e rbEntry
			if json.Unmarshal(sc.Bytes(), &e) == nil && !e.Dir && !strings.HasPrefix(e.Name, "$") && !strings.HasPrefix(e.Path, "Root/$") {
				n++
			}
		}
		f.Close()
	}
	update("1", func(e *engineState) { e.State, e.Percent, e.Found = "done", 100, n })
	return nil
}

// ---- 3: PhotoRec

var photorecProgress = regexp.MustCompile(`Reading sector\s+(\d+)\s*/\s*(\d+)`)

func runCarve(ctx context.Context, m *searchMeta, view string, size uint64, update func(string, func(*engineState))) error {
	update("3", func(e *engineState) { e.State = "running" })
	cmd := exec.CommandContext(ctx, "photorec", "/log", "/d", filepath.Join(m.Work, "Inhalt"), "/cmd", view,
		"partition_none,fileopt,everything,enable,wholespace,search")
	cmd.Dir = m.Work
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("PhotoRec fehlt: %v", err)
	}
	done := make(chan struct{})
	go func() { // count the files while it runs
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				n := len(carvedFiles(m.Work))
				update("3", func(e *engineState) { e.Found = n })
			}
		}
	}()
	rd := bufio.NewReader(stdout)
	buf := make([]byte, 0, 4096)
	for {
		b, err := rd.ReadByte()
		if err != nil {
			break
		}
		if b == '\r' || b == '\n' || b == 0x1b {
			if mm := photorecProgress.FindSubmatch(buf); mm != nil {
				a, _ := strconv.ParseUint(string(mm[1]), 10, 64)
				t, _ := strconv.ParseUint(string(mm[2]), 10, 64)
				if t > 0 {
					update("3", func(e *engineState) { e.Percent = min(int(a*100/t), 99) })
				}
			}
			buf = buf[:0]
			continue
		}
		if len(buf) < 4096 {
			buf = append(buf, b)
		}
	}
	close(done)
	err = cmd.Wait()
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("PhotoRec: %v", err)
	}
	n := len(carvedFiles(m.Work))
	update("3", func(e *engineState) { e.State, e.Percent, e.Found = "done", 100, n })
	return nil
}

type carved struct {
	Rel  string
	Size uint64
}

func carvedFiles(work string) []carved {
	var out []carved
	dirs, _ := filepath.Glob(filepath.Join(work, "Inhalt.*"))
	for _, d := range dirs {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if e.IsDir() || e.Name() == "report.xml" {
				continue
			}
			fi, err := e.Info()
			if err != nil {
				continue
			}
			rel, _ := filepath.Rel(work, filepath.Join(d, e.Name()))
			out = append(out, carved{rel, uint64(fi.Size())})
		}
	}
	return out
}

// ---- the merged index

type rFile struct {
	ID      int    `json:"id"`
	Part    string `json:"part"`
	Dir     string `json:"dir"`
	Name    string `json:"name"`
	Size    uint64 `json:"size_bytes"`
	MTime   string `json:"modified_at,omitempty"`
	Deleted bool   `json:"deleted"`
	State   string `json:"state"` // complete | partial | overwritten
	Engines []int  `json:"engines"`
	Type    string `json:"type"`
	Carved  bool   `json:"carved"`

	tsk    *tskEntry
	rb     *rbEntry
	carved string
	hidden bool
}

type rPart struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Count int    `json:"count"`
	start uint64
}

type rIndex struct {
	files  []*rFile
	parts  []*rPart
	named  int
	carved int
	at     time.Time
	sig    string
}

var (
	idxMu    sync.Mutex
	idxCache = map[string]*rIndex{}
)

func fileSig(work string) string {
	var b strings.Builder
	for _, f := range []string{"tsk.jsonl", "rb-files.jsonl"} {
		if fi, err := os.Stat(filepath.Join(work, f)); err == nil {
			fmt.Fprintf(&b, "%d-%d;", fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

// searchIndex merges the engines' findings (cached; rebuilt when the files
// changed, and at most every 10 s while carving runs).
func searchIndex(m *searchMeta) *rIndex {
	idxMu.Lock()
	defer idxMu.Unlock()
	sig := fileSig(m.Work)
	if c := idxCache[m.Work]; c != nil && c.sig == sig && (m.Finished || time.Since(c.at) < 10*time.Second) {
		return c
	}
	idx := buildIndex(m)
	idx.sig = sig
	idxCache[m.Work] = idx
	return idx
}

var fileTypes = []struct{ key, label, exts string }{
	{"db", "Datenbanken", "mdf ldf ndf accdb mdb sqlite sqlite3 db dbf fdb gdb frm ibd myd bak"},
	{"mail", "E-Mail", "pst ost eml msg mbox"},
	{"doc", "Dokumente", "pdf doc docx docm xls xlsx xlsm ppt pptx odt ods odp rtf txt csv xml one vsd vsdx"},
	{"img", "Bilder", "jpg jpeg png gif bmp tif tiff heic webp raw cr2 nef arw dng psd"},
	{"media", "Videos und Musik", "mp4 mov avi mkv wmv mpg mpeg mp3 wav wma m4a flac"},
	{"arc", "Archive", "zip rar 7z gz tar tgz cab iso"},
}

func typeOf(name string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	if ext == "" {
		return "other"
	}
	for _, t := range fileTypes {
		for _, e := range strings.Fields(t.exts) {
			if e == ext {
				return t.key
			}
		}
	}
	return "other"
}

func stateRank(s string) int {
	return map[string]int{"complete": 3, "partial": 2, "overwritten": 1}[s]
}

func buildIndex(m *searchMeta) *rIndex {
	idx := &rIndex{at: time.Now()}
	partByStart := map[uint64]*rPart{}
	var tparts []tskPart
	if b, err := os.ReadFile(filepath.Join(m.Work, "tsk-parts.json")); err == nil {
		_ = json.Unmarshal(b, &tparts)
	}
	partFor := func(start uint64, label string) *rPart {
		// RecuperaBit's partition start differs by a few sectors at times
		for s, p := range partByStart {
			if s == start || (s > start && s-start <= 64) || (start > s && start-s <= 64) {
				return p
			}
		}
		p := &rPart{Key: fmt.Sprintf("p%d", start), Label: label, start: start}
		partByStart[start] = p
		idx.parts = append(idx.parts, p)
		return p
	}
	for _, t := range tparts {
		l := "Partition"
		if t.Num > 0 {
			l = fmt.Sprintf("Partition %d", t.Num)
		}
		if t.Label != "" {
			l += " „" + t.Label + "“"
		}
		partFor(t.Start, l)
	}
	byKey := map[string]*rFile{}
	add := func(f *rFile, engine int) {
		k := f.Part + "|" + strings.ToLower(f.Dir+"/"+f.Name) + "|" + strconv.FormatUint(f.Size, 10)
		if x := byKey[k]; x != nil {
			x.Engines = append(x.Engines, engine)
			if stateRank(f.State) > stateRank(x.State) {
				x.State, x.Deleted = f.State, f.Deleted
			}
			if x.tsk == nil {
				x.tsk = f.tsk
			}
			if x.rb == nil {
				x.rb = f.rb
			}
			return
		}
		f.Engines = []int{engine}
		f.Type = typeOf(f.Name)
		byKey[k] = f
		idx.files = append(idx.files, f)
	}
	split := func(p string) (string, string) {
		i := strings.LastIndex(p, "/")
		if i < 0 {
			return "", p
		}
		return p[:i], p[i+1:]
	}
	if f, err := os.Open(filepath.Join(m.Work, "tsk.jsonl")); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var e tskEntry
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				continue
			}
			dir, name := split(e.Path)
			st := "complete"
			if e.Realloc {
				st = "overwritten"
			}
			mt := ""
			if e.MTime > 0 {
				mt = time.Unix(e.MTime, 0).UTC().Format(time.RFC3339)
			}
			ee := e
			add(&rFile{Part: partFor(e.Part, "Partition").Key, Dir: dir, Name: name, Size: e.Size, MTime: mt, Deleted: e.Deleted, State: st, tsk: &ee}, 2)
		}
		f.Close()
	}
	if f, err := os.Open(filepath.Join(m.Work, "rb-files.jsonl")); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var e rbEntry
			if json.Unmarshal(sc.Bytes(), &e) != nil || e.Dir {
				continue
			}
			p := e.Path
			switch {
			case strings.HasPrefix(p, "Root/"):
				p = strings.TrimPrefix(p, "Root/")
			case strings.HasPrefix(p, "LostFiles/"):
				p = "Verwaist/" + strings.TrimPrefix(p, "LostFiles/")
			default:
				p = "Verwaist/" + p
			}
			dir, name := split(p)
			if strings.HasPrefix(name, "$") || strings.HasPrefix(p, "$") {
				continue
			}
			st := "complete"
			if e.Ghost {
				st = "partial"
			}
			mt := ""
			if e.MTime != nil {
				if t, err := time.Parse("2006-01-02 15:04:05.999999-07:00", *e.MTime); err == nil {
					mt = t.UTC().Format(time.RFC3339)
				}
			}
			ee := e
			part := partFor(uint64(max(e.Part, 0)), fmt.Sprintf("Wieder aufgebaut (bei %s)", gb(uint64(max(e.Part, 0))*512, m.SourceSize)))
			add(&rFile{Part: part.Key, Dir: dir, Name: name, Size: e.Size, MTime: mt, Deleted: e.Deleted, State: st, rb: &ee}, 1)
		}
		f.Close()
	}
	// carved files: hidden when a named file of the same size and type exists
	named := map[string]*rFile{}
	for _, f := range idx.files {
		named[strconv.FormatUint(f.Size, 10)+"|"+strings.ToLower(filepath.Ext(f.Name))] = f
	}
	idx.named = len(idx.files)
	for _, c := range carvedFiles(m.Work) {
		k := strconv.FormatUint(c.Size, 10) + "|" + strings.ToLower(filepath.Ext(c.Rel))
		if x := named[k]; x != nil {
			if !containsInt(x.Engines, 3) {
				x.Engines = append(x.Engines, 3)
			}
			continue
		}
		f := &rFile{Part: "carved", Name: filepath.Base(c.Rel), Size: c.Size, State: "complete", Engines: []int{3}, Carved: true, carved: c.Rel}
		f.Type = typeOf(f.Name)
		idx.files = append(idx.files, f)
		idx.carved++
	}
	for i, f := range idx.files {
		f.ID = i + 1
		sort.Ints(f.Engines)
	}
	cnt := map[string]int{}
	for _, f := range idx.files {
		cnt[f.Part]++
	}
	var parts []*rPart
	for _, p := range idx.parts {
		p.Count = cnt[p.Key]
		if p.Count > 0 {
			parts = append(parts, p)
		}
	}
	sort.Slice(parts, func(i, k int) bool { return parts[i].start < parts[k].start })
	idx.parts = parts
	return idx
}

func containsInt(l []int, v int) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

// ---- listing for the rescue explorer

type listQuery struct {
	View   string // named | type
	Part   string
	Path   string
	Type   string
	Filter string // "" | complete | db
	Q      string
}

func (idx *rIndex) list(q listQuery) map[string]any {
	match := func(f *rFile) bool {
		switch q.Filter {
		case "complete":
			if f.State != "complete" {
				return false
			}
		case "db":
			if f.Type != "db" && f.Type != "mail" {
				return false
			}
		}
		return true
	}
	types := map[string]int{}
	for _, f := range idx.files {
		if match(f) {
			types[f.Type]++
		}
	}
	var typeList []map[string]any
	for _, t := range append(fileTypes, struct{ key, label, exts string }{"other", "Sonstige", ""}) {
		if types[t.key] > 0 {
			typeList = append(typeList, map[string]any{"key": t.key, "label": t.label, "count": types[t.key]})
		}
	}
	res := map[string]any{"parts": idx.parts, "types": typeList, "named": idx.named, "carved": idx.carved, "total": len(idx.files)}
	files := []*rFile{}
	const limit = 3000
	more := 0
	if q.Q != "" {
		needle := strings.ToLower(q.Q)
		for _, f := range idx.files {
			if match(f) && strings.Contains(strings.ToLower(f.Name), needle) {
				if len(files) < limit {
					files = append(files, f)
				} else {
					more++
				}
			}
		}
		res["files"], res["more"] = files, more
		return res
	}
	if q.View == "type" {
		for _, f := range idx.files {
			if match(f) && f.Type == q.Type {
				if len(files) < limit {
					files = append(files, f)
				} else {
					more++
				}
			}
		}
		res["files"], res["more"] = files, more
		return res
	}
	// named view: sub folders (with file counts) and the files of one folder
	folders := map[string]int{}
	prefix := q.Path
	if prefix != "" {
		prefix += "/"
	}
	for _, f := range idx.files {
		if f.Part != q.Part || f.Carved || !match(f) {
			continue
		}
		if f.Dir == q.Path {
			if len(files) < limit {
				files = append(files, f)
			} else {
				more++
			}
			continue
		}
		if strings.HasPrefix(f.Dir+"/", prefix) && (prefix != "" || f.Dir != "") {
			rest := strings.TrimPrefix(f.Dir, prefix)
			folders[strings.SplitN(rest, "/", 2)[0]]++
		}
	}
	fl := []map[string]any{}
	for n, c := range folders {
		fl = append(fl, map[string]any{"name": n, "count": c})
	}
	sort.Slice(fl, func(i, k int) bool {
		a, b := fl[i]["name"].(string), fl[k]["name"].(string)
		if (a == "Verwaist") != (b == "Verwaist") {
			return b == "Verwaist"
		}
		return strings.ToLower(a) < strings.ToLower(b)
	})
	if fl == nil {
		fl = []map[string]any{}
	}
	sort.Slice(files, func(i, k int) bool { return strings.ToLower(files[i].Name) < strings.ToLower(files[k].Name) })
	res["folders"], res["files"], res["more"] = fl, files, more
	return res
}

// ---- rescuing (copying out)

type rescueCopyRequest struct {
	Search  string `json:"search"`
	IDs     []int  `json:"ids"`
	Folders []struct {
		Part string `json:"part"`
		Path string `json:"path"`
	} `json:"folders"`
	TargetVol string `json:"target_vol"`
	Folder    string `json:"folder"`
}

func (idx *rIndex) pick(r rescueCopyRequest) []*rFile {
	want := map[int]bool{}
	for _, id := range r.IDs {
		want[id] = true
	}
	var out []*rFile
	for _, f := range idx.files {
		ok := want[f.ID]
		for _, d := range r.Folders {
			if f.Part == d.Part && (f.Dir == d.Path || strings.HasPrefix(f.Dir+"/", d.Path+"/") || d.Path == "") {
				ok = true
			}
		}
		if ok {
			out = append(out, f)
		}
	}
	return out
}

func safeName(s string) string {
	s = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"\|?*`, r) || r < 32 {
			return '_'
		}
		return r
	}, s)
	s = strings.Trim(s, " .")
	if s == "" {
		s = "_"
	}
	return s
}

func uniquePath(p string) string {
	if _, err := os.Lstat(p); err != nil {
		return p
	}
	ext := filepath.Ext(p)
	base := strings.TrimSuffix(p, ext)
	for i := 2; ; i++ {
		c := fmt.Sprintf("%s (%d)%s", base, i, ext)
		if _, err := os.Lstat(c); err != nil {
			return c
		}
	}
}

func runRescueCopy(ctx context.Context, j *Job, r rescueCopyRequest) (any, error) {
	m, err := findSearch(ctx, r.Search)
	if err != nil {
		return nil, err
	}
	idx := searchIndex(m)
	files := idx.pick(r)
	if len(files) == 0 {
		return nil, errors.New("Nichts ausgewählt")
	}
	o, err := openSource(ctx, m.Source)
	if err != nil {
		return nil, err
	}
	disks, _ := inventory(ctx, false)
	if (o.Disk != nil && volOnDisk(disks, r.TargetVol, o.Disk)) || (m.Source.BitLocker != "" && blOnDisk(disks, r.TargetVol, m.Source.BitLocker)) {
		return nil, errors.New("Gerettete Dateien können nicht auf die Platte, von der gerettet wird")
	}
	if err := makeWritable(ctx, r.TargetVol, false); err != nil {
		if errors.Is(err, errHibernated) {
			return nil, errors.New("Das Ziel ist ein Windows im Ruhezustand. Bitte ein anderes Ziel wählen")
		}
		return nil, err
	}
	folder := safeName(r.Folder)
	if r.Folder == "" {
		folder = "Gerettet " + time.Now().Format("2006-01-02 15-04")
	}
	root := filepath.Join("/mnt/itdocs", r.TargetVol, folder)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("Zielordner nicht angelegt: %v", err)
	}
	view, closeView, err := o.view(ctx, m.Source.Offset, m.Source.Size)
	if err != nil {
		return nil, err
	}
	defer closeView()
	labels := map[string]string{"carved": "Nach Dateityp"}
	for _, p := range idx.parts {
		labels[p.Key] = p.Label
	}
	var total, done uint64
	for _, f := range files {
		total += f.Size
	}
	dest := func(f *rFile) string {
		if f.Carved {
			return filepath.Join(root, "Nach Dateityp", typeLabel(f.Type), safeName(f.Name))
		}
		parts := []string{root, safeName(labels[f.Part])}
		for _, d := range strings.Split(f.Dir, "/") {
			if d != "" {
				parts = append(parts, safeName(d))
			}
		}
		return filepath.Join(append(parts, safeName(f.Name))...)
	}
	start := time.Now()
	failed := 0
	okCount := 0
	var rbBatch = map[int64][]*rFile{}
	report := func(name string) {
		pct := int(done * 100 / max64(total, 1))
		eta := 0
		if el := time.Since(start).Seconds(); el > 3 && done > 0 {
			eta = int(float64(total-done) / (float64(done) / el))
		}
		j.progress(min(pct, 99), fmt.Sprintf("%d von %d · %s", okCount+failed, len(files), name), eta)
	}
	for _, f := range files {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		report(f.Name)
		d := uniquePath(dest(f))
		if err := os.MkdirAll(filepath.Dir(d), 0o755); err != nil {
			return nil, err
		}
		var err error
		switch {
		case f.Carved:
			err = copyFile(filepath.Join(m.Work, f.carved), d)
		case f.tsk != nil && !(f.tsk.Realloc && f.rb != nil):
			err = icat(ctx, view, f.tsk, d)
		case f.rb != nil:
			rbBatch[f.rb.Part] = append(rbBatch[f.rb.Part], f)
			continue
		default:
			err = errors.New("keine Quelle")
		}
		done += f.Size
		if err != nil {
			failed++
			j.logf("%s: %v", f.Name, err)
		} else {
			okCount++
		}
	}
	for part, list := range rbBatch {
		tmp := filepath.Join(root, ".itdocs-rb")
		args := []string{"restore", view, m.Work, tmp, strconv.FormatInt(part, 10)}
		for _, f := range list {
			args = append(args, strconv.FormatInt(f.rb.ID, 10))
		}
		report("Ordner aus Resten")
		if _, err := run(ctx, rbHelper, args...); err != nil {
			j.logf("Wieder aufgebaute Dateien: %v", err)
		}
		for _, f := range list {
			done += f.Size
			src := filepath.Join(tmp, filepath.FromSlash(f.rb.Path))
			d := uniquePath(dest(f))
			_ = os.MkdirAll(filepath.Dir(d), 0o755)
			if err := os.Rename(src, d); err != nil {
				failed++
				j.logf("%s: nicht wiederhergestellt", f.Name)
			} else {
				okCount++
			}
		}
		_ = os.RemoveAll(tmp)
	}
	res := map[string]any{"copied": okCount, "failed": failed, "target": r.TargetVol, "folder": folder, "bytes": total}
	j.logf("%d Dateien gerettet nach „%s“%s", okCount, folder, map[bool]string{true: fmt.Sprintf(", %d nicht", failed), false: ""}[failed > 0])
	if okCount == 0 {
		return res, errors.New("Keine Datei gerettet")
	}
	return res, nil
}

func typeLabel(k string) string {
	for _, t := range fileTypes {
		if t.key == k {
			return t.label
		}
	}
	return "Sonstige"
}

func icat(ctx context.Context, view string, e *tskEntry, dst string) error {
	args := []string{"-o", strconv.FormatUint(e.Part, 10)}
	if e.Deleted {
		args = append(args, "-r")
	}
	args = append(args, view, e.Inode)
	cmd := exec.CommandContext(ctx, "icat", args...)
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	cmd.Stdout = out
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err = cmd.Run()
	cerr := out.Close()
	if err != nil {
		return fmt.Errorf("%v %s", err, strings.TrimSpace(stderr.String()))
	}
	if cerr != nil {
		return cerr
	}
	return nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
