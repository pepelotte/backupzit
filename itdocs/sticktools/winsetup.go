package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Windows setup from the technician stick. The management agent copies the
// contents of the Windows ISOs into folders on the stick's partition
// WINSETUP (NTFS): win11/, server2025/, server2022/, plus Treiber/ and
// itdocs-winsetup.json. Windows setup only starts from the partition's
// root, so before the restart the chosen folder's entries are moved to the
// root (and the previous ones back into their folder). GRUB on the stick
// then starts the setup once (grubenv on the stick's EFI partition).

const (
	winsetupLabel = "WINSETUP"
	winsetupMount = "/run/itdocs/winsetup"
	winsetupState = "itdocs-active.json"
	winsetupIndex = "itdocs-winsetup.json"
	grubenvRel    = "EFI/itdocs/grubenv"
	grubenvSize   = 1024
	grubenvHeader = "# GRUB Environment Block\n"
)

var winsetupKnown = []struct{ ID, Title string }{
	{"win11", "Windows 11"},
	{"server2025", "Windows Server 2025"},
	{"server2022", "Windows Server 2022"},
}

type winVersion struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Label   string `json:"label,omitempty"`    // volume label of the ISO
	ISODate string `json:"iso_date,omitempty"` // date of the ISO file
	Size    uint64 `json:"size_bytes"`
	Active  bool   `json:"active"` // its files are at the root right now
}

type winsetupIndexFile struct {
	V        int `json:"v"`
	Versions []struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		Label   string `json:"label"`
		ISODate string `json:"iso_date"`
	} `json:"versions"`
}

type winsetupActive struct {
	ID      string   `json:"id"`
	Entries []string `json:"entries"`
}

// stickPartition finds a partition of the stick by its label.
func stickPartition(ctx context.Context, label string) (string, error) {
	out, err := run(ctx, "lsblk", "-J", "-o", "NAME,PATH,LABEL")
	if err != nil {
		return "", err
	}
	var l struct {
		Blockdevices []struct {
			Name     string `json:"name"`
			Children []struct {
				Path  string `json:"path"`
				Label string `json:"label"`
			} `json:"children"`
		} `json:"blockdevices"`
	}
	if json.Unmarshal(out, &l) != nil {
		return "", errors.New("Platten nicht lesbar")
	}
	for _, d := range l.Blockdevices {
		stick := false
		for _, c := range d.Children {
			stick = stick || c.Label == "RCONFIG"
		}
		if !stick {
			continue
		}
		for _, c := range d.Children {
			if c.Label == label {
				return c.Path, nil
			}
		}
	}
	return "", fmt.Errorf("Partition %s auf dem Stick nicht gefunden", label)
}

func mountWinsetup(ctx context.Context, rw bool) (string, func(), error) {
	dev, err := stickPartition(ctx, winsetupLabel)
	if err != nil {
		return "", nil, errors.New("Auf diesem Stick sind keine Windows-Setups. Sie kommen beim Schreiben eines Techniker-Sticks mit drauf")
	}
	_ = os.MkdirAll(winsetupMount, 0o755)
	_, _ = run(ctx, "umount", winsetupMount)
	// mounted elsewhere (older versions mounted it read-only): unmount
	if out, err := run(ctx, "findmnt", "-n", "-o", "TARGET", "--source", dev); err == nil {
		for _, t := range strings.Fields(string(out)) {
			_, _ = run(ctx, "umount", t)
		}
	}
	opt := "ro"
	if rw {
		opt = "rw"
	}
	// After an unmount, ntfs-3g may hold the device for a moment.
	var err2 error
	for i := 0; i < 20; i++ {
		if _, err2 = run(ctx, "ntfs-3g", "-o", opt, dev, winsetupMount); err2 == nil || !strings.Contains(err2.Error(), "exclusively opened") {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err2 != nil {
		return "", nil, fmt.Errorf("Windows-Setups nicht lesbar: %v", err2)
	}
	return winsetupMount, func() { _, _ = run(context.Background(), "umount", winsetupMount) }, nil
}

func dirSize(p string) uint64 {
	var n uint64
	_ = filepath.Walk(p, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			n += uint64(fi.Size())
		}
		return nil
	})
	return n
}

func readActive(root string) winsetupActive {
	var a winsetupActive
	if b, err := os.ReadFile(filepath.Join(root, winsetupState)); err == nil {
		_ = json.Unmarshal(b, &a)
	}
	return a
}

// winVersionsAt lists the setups found under root.
func winVersionsAt(root string) []winVersion {
	var idx winsetupIndexFile
	if b, err := os.ReadFile(filepath.Join(root, winsetupIndex)); err == nil {
		_ = json.Unmarshal(b, &idx)
	}
	active := readActive(root)
	out := []winVersion{}
	for _, k := range winsetupKnown {
		v := winVersion{ID: k.ID, Title: k.Title, Active: active.ID == k.ID}
		for _, x := range idx.Versions {
			if x.ID == k.ID {
				v.Label, v.ISODate = x.Label, x.ISODate
				if x.Title != "" {
					v.Title = x.Title
				}
			}
		}
		if v.Active {
			for _, e := range active.Entries {
				v.Size += dirSize(filepath.Join(root, e))
			}
		} else {
			dir := filepath.Join(root, k.ID)
			if ciPath(dir, "sources/install.wim") == "" && ciPath(dir, "sources/install.esd") == "" && ciPath(dir, "sources/install.swm") == "" {
				continue
			}
			v.Size = dirSize(dir)
		}
		out = append(out, v)
	}
	return out
}

func winVersions(ctx context.Context) ([]winVersion, bool, error) {
	root, done, err := mountWinsetup(ctx, false)
	if err != nil {
		return []winVersion{}, false, nil
	}
	defer done()
	drivers := ciPath(root, "Treiber") != ""
	return winVersionsAt(root), drivers, nil
}

// activate moves the chosen setup to the partition's root.
func activate(root, id string) error {
	known := false
	for _, k := range winsetupKnown {
		known = known || k.ID == id
	}
	if !known {
		return errors.New("Unbekannte Windows-Version")
	}
	cur := readActive(root)
	if cur.ID == id {
		return nil
	}
	if cur.ID != "" {
		// the root holds another version: back into its folder
		dir := filepath.Join(root, cur.ID)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		for _, e := range cur.Entries {
			if err := os.Rename(filepath.Join(root, e), filepath.Join(dir, e)); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("Aufräumen fehlgeschlagen: %v", err)
			}
		}
		_ = os.Remove(filepath.Join(root, winsetupState))
	}
	dir := filepath.Join(root, id)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("%s fehlt auf dem Stick", id)
	}
	var moved []string
	for _, e := range ents {
		if _, err := os.Lstat(filepath.Join(root, e.Name())); err == nil {
			return fmt.Errorf("„%s“ liegt schon im Hauptordner des Sticks. Bitte den Stick neu schreiben", e.Name())
		}
	}
	for _, e := range ents {
		if err := os.Rename(filepath.Join(dir, e.Name()), filepath.Join(root, e.Name())); err != nil {
			return fmt.Errorf("Vorbereiten fehlgeschlagen: %v", err)
		}
		moved = append(moved, e.Name())
	}
	sort.Strings(moved)
	b, _ := json.Marshal(winsetupActive{ID: id, Entries: moved})
	return os.WriteFile(filepath.Join(root, winsetupState), b, 0o644)
}

// grubenv builds GRUB's environment block (exactly 1 KiB).
func grubenv(vars map[string]string) []byte {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	s := grubenvHeader
	for _, k := range keys {
		s += k + "=" + vars[k] + "\n"
	}
	if len(s) > grubenvSize {
		s = s[:grubenvSize]
	}
	return []byte(s + strings.Repeat("#", grubenvSize-len(s)))
}

// setNextBoot writes the GRUB environment on the stick's EFI partition, so
// the next start goes into the Windows setup once.
func setNextBoot(ctx context.Context, next string) error {
	dev, err := stickPartition(ctx, "RESTORE")
	if err != nil {
		return err
	}
	mp := ""
	if out, err := run(ctx, "findmnt", "-n", "-o", "TARGET", "--source", dev); err == nil {
		mp = strings.TrimSpace(strings.Split(string(out), "\n")[0])
	}
	remount := false
	if mp == "" {
		mp = "/run/itdocs/esp"
		_ = os.MkdirAll(mp, 0o755)
		if _, err := run(ctx, "mount", "-t", "vfat", dev, mp); err != nil {
			return fmt.Errorf("Startpartition nicht beschreibbar: %v", err)
		}
		defer func() { _, _ = run(context.Background(), "umount", mp) }()
	} else if !isMountedRW(mp) {
		if _, err := run(ctx, "mount", "-o", "remount,rw", mp); err != nil {
			return fmt.Errorf("Startpartition nicht beschreibbar: %v", err)
		}
		remount = true
	}
	p := filepath.Join(mp, grubenvRel)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	err = os.WriteFile(p, grubenv(map[string]string{"itdocs_next": next}), 0o644)
	_ = exec.Command("sync").Run()
	if remount {
		_, _ = run(ctx, "mount", "-o", "remount,ro", mp)
	}
	return err
}

// startWindowsSetup prepares the chosen version and restarts the computer.
func startWindowsSetup(ctx context.Context, id string) error {
	root, done, err := mountWinsetup(ctx, true)
	if err != nil {
		return err
	}
	err = activate(root, id)
	_ = exec.Command("sync").Run()
	done()
	if err != nil {
		return err
	}
	if err := setNextBoot(ctx, "winsetup"); err != nil {
		return err
	}
	go func() {
		time.Sleep(2 * time.Second)
		_ = exec.Command("systemctl", "reboot").Run()
	}()
	return nil
}

// startMemtest restarts the computer once into Memtest86+ (boot menu entry
// "memtest" of the stick). Memtest86+ is not signed for Secure Boot.
func startMemtest(ctx context.Context) error {
	if readSecureBoot() == "an" {
		return bad("Secure Boot ist an: Memtest86+ startet dann nicht. Secure Boot im BIOS ausschalten, testen, danach wieder einschalten.")
	}
	if err := setNextBoot(ctx, "memtest"); err != nil {
		return err
	}
	go func() {
		time.Sleep(2 * time.Second)
		_ = exec.Command("systemctl", "reboot").Run()
	}()
	return nil
}
