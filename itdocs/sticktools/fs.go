package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// The explorer works on the Windows partitions (and USB disks) mounted
// under /mnt/itdocs/<device>. Read-only until something is changed; then
// the partition is mounted again writable. Before any change the original
// goes to the folder "IT DOCS Wartung" on the same partition.

const backupFolder = "IT DOCS Wartung"

type volume struct {
	ID       string `json:"id"` // device name, e.g. nvme0n1p3
	Name     string `json:"name"`
	Disk     string `json:"disk"`
	DiskNum  int    `json:"disk_number"`
	FS       string `json:"fs"`
	Size     uint64 `json:"size_bytes"`
	Used     uint64 `json:"used_bytes"`
	Windows  string `json:"windows,omitempty"`
	Locked   bool   `json:"locked"`
	Writable bool   `json:"writable"`
	Stick    bool   `json:"stick"`
}

func volumes(ctx context.Context) ([]volume, error) {
	disks, err := inventory(ctx, false)
	if err != nil {
		return nil, err
	}
	out := []volume{}
	for _, d := range disks {
		for _, p := range d.Partitions {
			if d.Stick {
				continue
			}
			if p.BitLocker == "locked" && isMounted("/mnt/itdocs/bitlocker-"+filepath.Base(p.Path)) {
				mp := "/mnt/itdocs/bitlocker-" + filepath.Base(p.Path)
				out = append(out, volume{ID: "bitlocker-" + filepath.Base(p.Path), Name: "BitLocker (entsperrt)", DiskNum: d.Number, Disk: fmt.Sprintf("%s · %s", d.Model, gb(d.Size, d.Size)),
					FS: "ntfs", Size: p.Size, Windows: windowsName(mp), Writable: isMountedRW(mp)})
				continue
			}
			if !p.Readable && p.BitLocker != "locked" {
				continue
			}
			name := p.Label
			switch {
			case p.Windows != "":
				name = "Windows (" + p.Windows + ")"
			case p.Kind == "efi":
				name = "EFI-Startpartition"
			case p.Kind == "recovery":
				name = "Wiederherstellung"
			case name == "":
				name = fmt.Sprintf("Partition %d", p.Number)
			}
			mp := mountDir(p.Path)
			out = append(out, volume{ID: filepath.Base(p.Path), Name: name, DiskNum: d.Number, Disk: fmt.Sprintf("%s · %s", d.Model, gb(d.Size, d.Size)),
				FS: p.FS, Size: p.Size, Used: p.Used, Windows: p.Windows, Locked: p.BitLocker == "locked",
				Writable: isMountedRW(mp), Stick: d.Stick})
		}
	}
	return out, nil
}

func isMountedRW(mp string) bool {
	b, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) > 3 && strings.ReplaceAll(f[1], `\040`, " ") == mp {
			return strings.HasPrefix(f[3], "rw")
		}
	}
	return false
}

// volPath resolves a path inside a volume; it never leaves the volume.
func volPath(vol, rel string) (string, string, error) {
	if vol == "" || strings.ContainsAny(vol, "/\\") || strings.HasPrefix(vol, ".") {
		return "", "", errors.New("ungültiges Laufwerk")
	}
	root := "/mnt/itdocs/" + vol
	if !isMounted(root) {
		return "", "", errors.New("Laufwerk ist nicht eingebunden")
	}
	clean := filepath.Clean("/" + strings.ReplaceAll(rel, "\\", "/"))
	full := filepath.Join(root, clean)
	if full != root && !strings.HasPrefix(full, root+"/") {
		return "", "", errors.New("ungültiger Pfad")
	}
	return root, full, nil
}

type fileEntry struct {
	Name     string `json:"name"`
	Dir      bool   `json:"dir"`
	Size     int64  `json:"size_bytes"`
	Modified string `json:"modified_at"`
	Hidden   bool   `json:"hidden"`
}

func listDir(vol, rel string) ([]fileEntry, error) {
	_, full, err := volPath(vol, rel)
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(full)
	if err != nil {
		return nil, fmt.Errorf("Ordner nicht lesbar: %v", err)
	}
	out := []fileEntry{}
	for _, e := range ents {
		info, err := e.Info()
		if err != nil {
			continue
		}
		n := e.Name()
		out = append(out, fileEntry{Name: n, Dir: e.IsDir(), Size: info.Size(), Modified: info.ModTime().UTC().Format(time.RFC3339),
			Hidden: strings.HasPrefix(n, "$") || strings.EqualFold(n, "System Volume Information") || strings.HasPrefix(n, ".")})
	}
	sort.Slice(out, func(i, k int) bool {
		if out[i].Dir != out[k].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[k].Name)
	})
	return out, nil
}

const maxEdit = 5 << 20

// readText returns a text file for the editor (UTF-8 or UTF-16 with BOM).
func readText(vol, rel string) (string, string, error) {
	_, full, err := volPath(vol, rel)
	if err != nil {
		return "", "", err
	}
	st, err := os.Stat(full)
	if err != nil || st.IsDir() {
		return "", "", errors.New("Datei nicht gefunden")
	}
	if st.Size() > maxEdit {
		return "", "", errors.New("Datei ist größer als 5 MB")
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return "", "", err
	}
	if len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE {
		return decodeUTF16LE(b[2:]), "utf16le", nil
	}
	if !utf8.Valid(b) {
		// Windows-1252 text files: show them as Latin-1, write them back the same way.
		r := make([]rune, len(b))
		for i, c := range b {
			r[i] = rune(c)
		}
		return string(r), "latin1", nil
	}
	return string(b), "utf8", nil
}

func decodeUTF16LE(b []byte) string {
	u := make([]rune, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		u = append(u, rune(uint16(b[i])|uint16(b[i+1])<<8))
	}
	return string(u)
}

func encode(text, enc string) []byte {
	switch enc {
	case "utf16le":
		out := []byte{0xFF, 0xFE}
		for _, r := range text {
			if r > 0xFFFF {
				r = '?'
			}
			out = append(out, byte(r), byte(r>>8))
		}
		return out
	case "latin1":
		out := make([]byte, 0, len(text))
		for _, r := range text {
			if r > 0xFF {
				r = '?'
			}
			out = append(out, byte(r))
		}
		return out
	}
	return []byte(text)
}

// makeWritable mounts the volume again with write access. A Windows that was
// hibernated or shut down with fast startup blocks this unless the caller
// agrees to discard that state (dropHiber).
func makeWritable(ctx context.Context, vol string, dropHiber bool) error {
	root := "/mnt/itdocs/" + vol
	if isMountedRW(root) {
		return nil
	}
	dev := "/dev/" + vol
	disks, _ := inventory(ctx, false)
	fs := ""
	for _, d := range disks {
		for _, p := range d.Partitions {
			if filepath.Base(p.Path) == vol {
				fs = p.FS
			}
		}
	}
	if _, err := os.Stat(dev); err != nil {
		if strings.HasPrefix(vol, "bitlocker-") {
			dev = "/run/itdocs/bl/" + strings.TrimPrefix(vol, "bitlocker-") + "/dislocker-file"
			fs = "ntfs"
		} else {
			return errors.New("Laufwerk nicht gefunden")
		}
	}
	if _, err := run(ctx, "umount", root); err != nil {
		return fmt.Errorf("Laufwerk ist belegt: %v", err)
	}
	var err error
	switch fs {
	case "ntfs":
		opts := "rw,windows_names"
		if dropHiber {
			opts += ",remove_hiberfile"
		}
		_, err = run(ctx, "ntfs-3g", "-o", opts, dev, root)
	case "fat32":
		_, err = run(ctx, "mount", "-t", "vfat", "-o", "rw,utf8", dev, root)
	default:
		_, err = run(ctx, "mount", "-o", "rw", dev, root)
	}
	if err != nil {
		_, _ = mountRO(ctx, dev, fs) // back to read-only
		if strings.Contains(err.Error(), "hibernat") || strings.Contains(err.Error(), "Windows is hibernated") ||
			strings.Contains(err.Error(), "unclean") || strings.Contains(err.Error(), "fast restart") {
			return errHibernated
		}
		return fmt.Errorf("Schreiben nicht möglich: %v", err)
	}
	return nil
}

var errHibernated = errors.New("hibernated")

// backupOriginal copies a file or folder to "IT DOCS Wartung/<time>/<path>".
func backupOriginal(root, full string) error {
	if _, err := os.Lstat(full); err != nil {
		return nil // nothing to keep
	}
	rel, _ := filepath.Rel(root, full)
	dst := filepath.Join(root, backupFolder, time.Now().Format("2006-01-02 15-04-05"), rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return exec.Command("cp", "-a", full, dst).Run()
}

func writeText(ctx context.Context, vol, rel, text, enc string, dropHiber bool) error {
	if err := makeWritable(ctx, vol, dropHiber); err != nil {
		return err
	}
	root, full, err := volPath(vol, rel)
	if err != nil {
		return err
	}
	if err := backupOriginal(root, full); err != nil {
		return fmt.Errorf("Sicherung des Originals fehlgeschlagen: %v", err)
	}
	return os.WriteFile(full, encode(text, enc), 0o644)
}

func fsChange(ctx context.Context, op, vol, rel, arg string, dropHiber bool) error {
	if err := makeWritable(ctx, vol, dropHiber); err != nil {
		return err
	}
	root, full, err := volPath(vol, rel)
	if err != nil {
		return err
	}
	if full == root {
		return errors.New("nicht am Laufwerk selbst")
	}
	switch op {
	case "mkdir":
		if arg == "" || strings.ContainsAny(arg, `/\:*?"<>|`) {
			return errors.New("ungültiger Name")
		}
		return os.Mkdir(filepath.Join(full, arg), 0o755)
	case "rename":
		if arg == "" || strings.ContainsAny(arg, `/\:*?"<>|`) {
			return errors.New("ungültiger Name")
		}
		return os.Rename(full, filepath.Join(filepath.Dir(full), arg))
	case "delete":
		// Deleting moves into the backup folder; nothing is lost.
		rel, _ := filepath.Rel(root, full)
		dst := filepath.Join(root, backupFolder, time.Now().Format("2006-01-02 15-04-05"), "gelöscht", rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.Rename(full, dst)
	}
	return errors.New("unbekannte Aktion")
}

// copyTo copies files or folders to another volume (e.g. a USB disk) as a job.
func copyTo(ctx context.Context, j *Job, vol string, rels []string, tvol, trel string, dropHiber bool) (any, error) {
	if err := makeWritable(ctx, tvol, dropHiber); err != nil {
		return nil, err
	}
	_, target, err := volPath(tvol, trel)
	if err != nil {
		return nil, err
	}
	var total int64
	var srcs []string
	for _, r := range rels {
		_, full, err := volPath(vol, r)
		if err != nil {
			return nil, err
		}
		srcs = append(srcs, full)
		_ = filepath.Walk(full, func(_ string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				total += info.Size()
			}
			return nil
		})
	}
	var done int64
	files, failed := 0, 0
	for _, src := range srcs {
		base := filepath.Dir(src)
		err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				failed++
				return nil
			}
			rel, _ := filepath.Rel(base, p)
			dst := filepath.Join(target, rel)
			if info.IsDir() {
				return os.MkdirAll(dst, 0o755)
			}
			if err := copyFile(p, dst); err != nil {
				failed++
				j.logf("Nicht kopiert: %s (%v)", rel, err)
				return nil
			}
			files++
			done += info.Size()
			if total > 0 {
				j.progress(int(done*100/total), fmt.Sprintf("%d Dateien · %s von %s", files, gb(uint64(done), uint64(total)), gb(uint64(total), uint64(total))), 0)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"files": files, "failed": failed, "bytes": done}, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// unlockBitLocker opens a BitLocker partition with the recovery key and
// mounts it read-only like any other partition (as volume "bitlocker-<dev>").
func unlockBitLocker(ctx context.Context, vol, key string) error {
	key = strings.TrimSpace(key)
	if len(key) != 55 || strings.Count(key, "-") != 7 {
		return errors.New("Der Wiederherstellungsschlüssel hat 48 Ziffern in 8 Blöcken (z. B. 123456-123456-…)")
	}
	dev := "/dev/" + vol
	dir := "/run/itdocs/bl/" + vol
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if _, err := run(ctx, "dislocker-fuse", "-V", dev, "-p"+key, "--", dir); err != nil {
		return errors.New("Schlüssel passt nicht oder Partition nicht lesbar")
	}
	mp := "/mnt/itdocs/bitlocker-" + vol
	_ = os.MkdirAll(mp, 0o755)
	if _, err := run(ctx, "ntfs-3g", "-o", "ro,windows_names", dir+"/dislocker-file", mp); err != nil {
		return fmt.Errorf("entschlüsselt, aber nicht lesbar: %v", err)
	}
	return nil
}

// saveNewFile writes a new text file (e.g. an erase report) to a volume.
func saveNewFile(ctx context.Context, vol, name, text string) error {
	if name == "" || strings.ContainsAny(name, `/\:*?"<>|`) {
		return errors.New("ungültiger Name")
	}
	if err := makeWritable(ctx, vol, false); err != nil {
		return err
	}
	_, full, err := volPath(vol, name)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("Datei nicht angelegt: %v", err)
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
