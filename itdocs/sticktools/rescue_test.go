package main

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseBoot(t *testing.T) {
	s := make([]byte, 512)
	copy(s[3:], "NTFS    ")
	binary.LittleEndian.PutUint16(s[0x0B:], 512)
	s[0x0D] = 8
	binary.LittleEndian.PutUint64(s[0x28:], 204799)
	s[510], s[511] = 0x55, 0xAA
	bi := parseBoot(s)
	if bi == nil || bi.FS != "ntfs" || bi.Total != 204800*512 || bi.BackupAt != 204799*512 {
		t.Fatalf("ntfs: %+v", bi)
	}
	f := make([]byte, 512)
	copy(f[0x52:], "FAT32   ")
	binary.LittleEndian.PutUint16(f[0x0B:], 512)
	f[0x0D] = 8
	binary.LittleEndian.PutUint16(f[0x0E:], 32)
	binary.LittleEndian.PutUint32(f[0x20:], 1000000)
	binary.LittleEndian.PutUint16(f[0x32:], 6)
	f[510], f[511] = 0x55, 0xAA
	if bi := parseBoot(f); bi == nil || bi.FS != "fat32" || bi.BackupAt != 3072 {
		t.Fatalf("fat32: %+v", bi)
	}
	f[511] = 0
	if parseBoot(f) != nil {
		t.Fatal("without signature")
	}
}

func TestMapfile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "m.map")
	_ = os.WriteFile(p, []byte("# Mapfile\n# current_pos  current_status  current_pass\n0x00100000     ?               1\n"+
		"#      pos        size  status\n0x00000000  0x00100000  +\n0x00100000  0x00001000  -\n0x00101000  0x000FF000  *\n0x00200000  0x00200000  ?\n"), 0o644)
	m, err := readMapfile(p)
	if err != nil || len(m.Blocks) != 4 {
		t.Fatalf("%v %+v", err, m)
	}
	if m.count('+') != 1<<20 || m.count('-') != 4096 {
		t.Fatal("counts")
	}
	c := m.cells(4 << 20)
	if len(c) != mapCells || c[0] != 'g' || c[160] != 'r' || c[200] != 'y' || c[400] != '.' {
		t.Fatalf("cells %q", c[:10]+"…"+c[155:205])
	}
}

func TestBodyLine(t *testing.T) {
	e, ok := parseBodyLine("0|/Firma/gross.bin (deleted)|66-128-2|-/rrwxrwxrwx|48|0|209715200|1|1797879273|1|1")
	if !ok || !e.Deleted || e.Path != "Firma/gross.bin" || e.Size != 209715200 || e.Inode != "66-128-2" || e.MTime != 1797879273 {
		t.Fatalf("%+v", e)
	}
	if _, ok := parseBodyLine("0|/Firma|64-144-2|d/drwxrwxrwx|48|0|352|1|1|1|1"); ok {
		t.Fatal("folder")
	}
	if _, ok := parseBodyLine("0|/$MFT|0-128-1|r/rrwxrwxrwx|48|0|1|1|1|1|1"); ok {
		t.Fatal("meta file")
	}
	if _, ok := parseBodyLine("0|/a.txt:Zone.Identifier|68-128-4|r/rrwxrwxrwx|48|0|1|1|1|1|1"); ok {
		t.Fatal("stream")
	}
	e, _ = parseBodyLine("0|/x|y.txt (deleted-realloc)|70-128-2|r/rrwxrwxrwx|0|0|5|1|1|1|1")
	if !e.Realloc || e.Path != "x|y.txt" {
		t.Fatalf("%+v", e)
	}
}

// TestRescueOnImage runs the whole rescue on an image file (local only:
// needs the tools, ITDOCS_RESCUE_IMG = a GPT image whose NTFS partition at
// 1 MiB lost its table entry and boot sector).
func TestRescueOnImage(t *testing.T) {
	img := os.Getenv("ITDOCS_RESCUE_IMG")
	if img == "" {
		t.Skip("local test")
	}
	ctx := context.Background()
	fi, _ := os.Stat(img)
	o := &openedSource{Path: img, Size: uint64(fi.Size()), Label: "test"}
	j := &Job{}
	cands, err := scanPartitions(ctx, j, o)
	if err != nil {
		t.Fatal(err)
	}
	judge(ctx, o, cands)
	var c *foundPart
	for _, x := range cands {
		t.Logf("%+v", *x)
		if x.Start == 1<<20 {
			c = x
		}
	}
	if c == nil || c.State != "repair_both" {
		t.Fatalf("candidate at 1 MiB: %+v", c)
	}
	work := t.TempDir()
	m := &searchMeta{ID: "t", Work: work, SourceSize: o.Size, Engines: map[string]*engineState{"1": {}, "2": {}, "3": {}}}
	upd := func(k string, f func(*engineState)) { f(m.Engines[k]) }
	// before the repair: only the deep engines find the files
	if err := runRB(ctx, m, img, upd); err != nil {
		t.Fatal(err)
	}
	if err := runCarve(ctx, m, img, o.Size, upd); err != nil {
		t.Fatal(err)
	}
	done, err := recoverPartitionPath(ctx, o, recoverRequest{Start: 1 << 20, FS: "ntfs"})
	if err != nil {
		t.Fatal(err)
	}
	t.Log(done)
	if err := runTSK(ctx, m, img, false, upd); err != nil {
		t.Fatal(err)
	}
	m.Finished = true
	idx := searchIndex(m)
	l := idx.list(listQuery{View: "named", Part: "p2048", Path: "Firma"})
	t.Logf("parts %+v named %d carved %d", idx.parts, idx.named, idx.carved)
	var lex *rFile
	for _, f := range l["files"].([]*rFile) {
		t.Logf("file %+v", *f)
	}
	for _, f := range idx.files {
		if f.Name == "Lexware.mdf" {
			lex = f
		}
	}
	if lex == nil || len(lex.Engines) < 2 {
		t.Fatalf("Lexware: %+v", lex)
	}
	dst := filepath.Join(t.TempDir(), "out.mdf")
	if err := icat(ctx, img, lex.tsk, dst); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(dst); st == nil || st.Size() != 3000000 {
		t.Fatal("restored size")
	}
	out, _ := exec.Command("sfdisk", "-d", img).Output()
	if !strings.Contains(string(out), "start=        2048") {
		t.Fatalf("table: %s", out)
	}
}
