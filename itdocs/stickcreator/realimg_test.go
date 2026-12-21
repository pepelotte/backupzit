package main

import (
	"os"
	"testing"
)

// TestRealImage: the RCONFIG of a built stick image (local only).
func TestRealImage(t *testing.T) {
	p := os.Getenv("ITDOCS_STICK_IMG")
	if p == "" {
		t.Skip("local test")
	}
	conf, err := os.ReadFile(os.Getenv("ITDOCS_STICK_CONF"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	head := make([]byte, headSize)
	_, _ = f.ReadAt(head, 0)
	parts, err := gptParts(head)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range parts {
		t.Logf("%+v", x)
		if x.Name == "RCONFIG" {
			fs, err := fat16((x.End-x.Start+1)*512, uint32(x.Start), "RCONFIG", map[string][]byte{"restore.json": conf})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt(fs, int64(x.Start*512)); err != nil {
				t.Fatal(err)
			}
		}
	}
}
