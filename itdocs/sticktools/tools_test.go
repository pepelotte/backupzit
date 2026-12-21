package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestGUIDBytes(t *testing.T) {
	// Example from a real BCD: {C4C61C51-3456-4733-96AD-AE760A41C392}
	b, err := guidBytes("{C4C61C51-3456-4733-96AD-AE760A41C392}")
	if err != nil || hex.EncodeToString(b) != "511cc6c45634334796adae760a41c392" {
		t.Fatalf("%x %v", b, err)
	}
	d, _ := partitionDevice("c4c61c51-3456-4733-96ad-ae760a41c392", "759213b8-36c3-4761-8eb6-7111dc8b5c7b")
	if len(d) != 0x58 || d[0x10] != 6 || d[0x18] != 0x48 || !bytes.Equal(d[0x20:0x30], b) || !isGPTPartitionDevice(d) {
		t.Fatalf("%x", d)
	}
	if hex.EncodeToString(d[0x38:0x48]) != "b8139275c33661478eb67111dc8b5c7b" {
		t.Fatalf("disk guid %x", d[0x38:0x48])
	}
}

func TestBCDBuildAndPatch(t *testing.T) {
	if _, err := exec.LookPath("hivexregedit"); err != nil {
		t.Skip("hivex not installed")
	}
	tpl := "/tmp/hivex/images/minimal"
	if _, err := os.Stat(tpl); err != nil {
		t.Skip("no test hive")
	}
	dir := t.TempDir()
	bcd := filepath.Join(dir, "BCD")
	b, _ := os.ReadFile(tpl)
	_ = os.WriteFile(bcd, b, 0o644)
	ctx := context.Background()
	win, _ := partitionDevice("11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222")
	efi, _ := partitionDevice("33333333-3333-4333-8333-333333333333", "22222222-2222-4222-8222-222222222222")
	if err := buildBCD(ctx, bcd, win, efi, "Windows 11 Pro", "de-DE"); err != nil {
		t.Fatal(err)
	}
	objs, err := readBCD(ctx, bcd)
	if err != nil {
		t.Fatal(err)
	}
	bm := objs[guidBootmgr]
	if bm == nil || bm.Type != bcdTypeBootmgr || !bytes.Equal(bm.Elements["11000001"], efi) {
		t.Fatalf("bootmgr: %+v", bm)
	}
	var loader *bcdObject
	for _, o := range objs {
		if o.Type == bcdTypeOSLoader {
			loader = o
		}
	}
	if loader == nil || !bytes.Equal(loader.Elements["21000001"], win) || utf16String(loader.Elements["12000002"]) != `\Windows\system32\winload.efi` {
		t.Fatalf("loader: %+v", loader)
	}
	if def := utf16String(bm.Elements["23000003"]); def != loader.GUID {
		t.Fatalf("default %q, loader %q", def, loader.GUID)
	}
	// The disk was cloned: new GUIDs; patch sets them everywhere.
	win2, _ := partitionDevice("44444444-4444-4444-8444-444444444444", "55555555-5555-4555-8555-555555555555")
	efi2, _ := partitionDevice("66666666-6666-4666-8666-666666666666", "55555555-5555-4555-8555-555555555555")
	n, err := patchBCD(ctx, bcd, win2, efi2)
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	objs, _ = readBCD(ctx, bcd)
	if !bytes.Equal(objs[guidBootmgr].Elements["11000001"], efi2) || !bytes.Equal(objs[loader.GUID].Elements["11000001"], win2) ||
		!bytes.Equal(objs[loader.GUID].Elements["21000001"], win2) {
		t.Fatal("not patched")
	}
}

func TestPartmgrKeys(t *testing.T) {
	exp := []byte("Windows Registry Editor Version 5.00\n\n[\\ControlSet001\\Enum\\SCSI\\Disk\\1\\Device Parameters\\Partmgr]\n\"Attributes\"=dword:00000003\n\"DiskId\"=hex(1):00\n\n[\\ControlSet001\\Enum\\SCSI\\Disk\\2\\Device Parameters\\Partmgr]\n\"DiskId\"=hex(1):00\n")
	k := partmgrKeysWithAttributes(exp)
	if len(k) != 1 || k[0] != `\ControlSet001\Enum\SCSI\Disk\1\Device Parameters\Partmgr` {
		t.Fatal(k)
	}
}

func TestSecFlag(t *testing.T) {
	sec := "Security: \n\tMaster password revision code = 65534\n\t\tsupported\n\tnot\tenabled\n\tnot\tlocked\n\t\tfrozen\n\tnot\texpired: security count\n\t\tsupported: enhanced erase\n\t2min for SECURITY ERASE UNIT. 4min for ENHANCED SECURITY ERASE UNIT."
	if !secFlag(sec, "supported") || secFlag(sec, "enabled") || !secFlag(sec, "frozen") || !secFlag(sec, "supported: enhanced erase") {
		t.Fatal("flags")
	}
	if m := eraseMinEnhRe.FindStringSubmatch(sec); m == nil || m[1] != "4" {
		t.Fatal(m)
	}
	if m := eraseMinRe.FindStringSubmatch(sec); m == nil || m[1] != "2" {
		t.Fatal(m)
	}
}

func TestEraseZeros(t *testing.T) {
	f := filepath.Join(t.TempDir(), "disk.img")
	data := bytes.Repeat([]byte("altedaten"), 8<<20/9+1)
	_ = os.WriteFile(f, data[:8<<20], 0o644)
	d := &Disk{Path: f, Model: "Test", Serial: "SN1234", Size: 8 << 20, Bus: "other", Rotational: true}
	j := &Job{}
	res, err := eraseDisk(context.Background(), j, d, "Heiko Faiss")
	if err != nil {
		t.Fatal(err)
	}
	rep := res.(map[string]any)["report"].(*eraseReport)
	if !rep.VerifiedOK || rep.Method != "zeros" || rep.Operator != "Heiko Faiss" {
		t.Fatalf("%+v", rep)
	}
	b, _ := os.ReadFile(f)
	if !bytes.Equal(b, make([]byte, 8<<20)) {
		t.Fatal("not zero")
	}
}
