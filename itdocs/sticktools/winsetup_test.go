package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWinsetupActivate(t *testing.T) {
	root := t.TempDir()
	for _, id := range []string{"win11", "server2025"} {
		for _, f := range []string{"setup.exe", "sources/install.wim", "efi/boot/bootx64.efi", "boot/bcd"} {
			p := filepath.Join(root, id, f)
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			_ = os.WriteFile(p, []byte(id), 0o644)
		}
	}
	_ = os.MkdirAll(filepath.Join(root, "Treiber"), 0o755)
	_ = os.WriteFile(filepath.Join(root, winsetupIndex), []byte(`{"v":1,"versions":[{"id":"win11","title":"Windows 11","label":"CCCOMA_X64FRE_DE-DE_DV9","iso_date":"2026-11-12"}]}`), 0o644)
	v := winVersionsAt(root)
	if len(v) != 2 || v[0].ID != "win11" || v[0].Label != "CCCOMA_X64FRE_DE-DE_DV9" || v[0].Active {
		t.Fatalf("versions: %+v", v)
	}
	if err := activate(root, "win11"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "efi/boot/bootx64.efi")); string(b) != "win11" {
		t.Fatal("win11 not at the root")
	}
	if v := winVersionsAt(root); len(v) != 2 || !v[0].Active || v[0].Size == 0 {
		t.Fatalf("after activate: %+v", v)
	}
	if err := activate(root, "server2025"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "sources/install.wim")); string(b) != "server2025" {
		t.Fatal("server2025 not at the root")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "win11/sources/install.wim")); string(b) != "win11" {
		t.Fatal("win11 not back in its folder")
	}
	if _, err := os.Stat(filepath.Join(root, "Treiber")); err != nil {
		t.Fatal("drivers moved")
	}
	if err := activate(root, "server2022"); err == nil {
		t.Fatal("missing version activated")
	}
	if err := activate(root, "../x"); err == nil {
		t.Fatal("unknown id accepted")
	}
}

func TestGrubenv(t *testing.T) {
	b := grubenv(map[string]string{"itdocs_next": "winsetup"})
	if len(b) != 1024 || !strings.HasPrefix(string(b), "# GRUB Environment Block\nitdocs_next=winsetup\n#") {
		t.Fatalf("%q", b[:60])
	}
	if ed, err := exec.LookPath("grub-editenv"); err == nil {
		p := filepath.Join(t.TempDir(), "grubenv")
		_ = os.WriteFile(p, b, 0o644)
		out, err := exec.Command(ed, p, "list").Output()
		if err != nil || strings.TrimSpace(string(out)) != "itdocs_next=winsetup" {
			t.Fatalf("grub-editenv: %v %q", err, out)
		}
	}
}
