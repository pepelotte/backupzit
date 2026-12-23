package main

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

func TestEraseCheckAndZeros(t *testing.T) {
	p := filepath.Join(t.TempDir(), "disk.img")
	const size = 64 << 20
	b := make([]byte, size)
	_, _ = rand.Read(b)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	offs := sampleOffsets(size)
	before := sampleHashes(p, offs)
	c := checkSamples(p, offs, before, "Test")
	if c.clean() || c.NotEmpty != len(offs) || c.Unchanged != len(offs) {
		t.Fatalf("random disk: %+v", c)
	}
	d := &Disk{Path: p, Size: size, Bus: "usb", Model: "Test"}
	rep := &eraseReport{}
	if err := eraseZeros(context.Background(), &Job{}, d, rep); err != nil {
		t.Fatal(err)
	}
	c = checkSamples(p, offs, before, "Nach dem Überschreiben")
	if !c.clean() || c.Unchanged != 0 || rep.Method != "zeros" {
		t.Fatalf("after zeros: %+v %+v", c, rep)
	}
	// a single changed byte is found
	f, _ := os.OpenFile(p, os.O_WRONLY, 0)
	_, _ = f.WriteAt([]byte{7}, int64(offs[0])+100)
	f.Close()
	if c = checkSamples(p, offs, before, "x"); c.NotEmpty < 1 || c.clean() {
		t.Fatalf("one dirty block: %+v", c)
	}
}
