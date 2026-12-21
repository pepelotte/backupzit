package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"unicode/utf16"
)

type gptPart struct {
	Name       string
	Start, End uint64 // sectors (inclusive end)
}

// gptParts reads the partitions of a GPT from the first MiB of a disk image.
func gptParts(head []byte) ([]gptPart, error) {
	if len(head) < 34*512 || !bytes.Equal(head[512:520], []byte("EFI PART")) {
		return nil, errors.New("Abbild hat keine GPT-Partitionstabelle")
	}
	h := head[512:]
	lba := binary.LittleEndian.Uint64(h[72:])
	n := binary.LittleEndian.Uint32(h[80:])
	size := binary.LittleEndian.Uint32(h[84:])
	if size < 128 || n > 256 || lba*512+uint64(n)*uint64(size) > uint64(len(head)) {
		return nil, errors.New("Abbild: GPT unlesbar")
	}
	var out []gptPart
	for i := uint32(0); i < n; i++ {
		e := head[lba*512+uint64(i)*uint64(size):]
		if bytes.Equal(e[:16], make([]byte, 16)) {
			continue
		}
		u := make([]uint16, 36)
		for k := range u {
			u[k] = binary.LittleEndian.Uint16(e[56+2*k:])
		}
		name := string(utf16.Decode(u))
		if i := bytes.IndexByte([]byte(name), 0); i >= 0 {
			name = name[:i]
		}
		out = append(out, gptPart{Name: name, Start: binary.LittleEndian.Uint64(e[32:]), End: binary.LittleEndian.Uint64(e[40:])})
	}
	return out, nil
}
