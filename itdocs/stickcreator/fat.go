package main

import (
	"encoding/binary"
	"errors"
	"strings"
	"unicode/utf16"
)

// fat16 builds a FAT16 file system of size bytes (a multiple of 512) with
// the given files in its root folder, for the stick's RCONFIG partition.
// hidden is the partition's start sector. Names are 8.3, shown in lower
// case (as mkfs.vfat + mcopy would).
func fat16(size uint64, hidden uint32, label string, files map[string][]byte) ([]byte, error) {
	const bps, spc, reserved, fats, rootEntries = 512, 4, 4, 2, 512
	total := size / bps
	if total < 8400 || total > 0xFFFF*64 {
		return nil, errors.New("RCONFIG: unpassende Größe")
	}
	rootSecs := uint64(rootEntries * 32 / bps)
	// FAT size: enough entries for all clusters.
	fatSecs := uint64(1)
	for {
		data := total - reserved - fats*fatSecs - rootSecs
		clusters := data / spc
		if (clusters+2)*2 <= fatSecs*bps {
			if clusters < 4085 || clusters >= 65525 {
				return nil, errors.New("RCONFIG: kein FAT16")
			}
			break
		}
		fatSecs++
	}
	img := make([]byte, size)
	bs := img[:512]
	copy(bs, []byte{0xEB, 0x3C, 0x90})
	copy(bs[3:], "MSWIN4.1")
	binary.LittleEndian.PutUint16(bs[0x0B:], bps)
	bs[0x0D] = spc
	binary.LittleEndian.PutUint16(bs[0x0E:], reserved)
	bs[0x10] = fats
	binary.LittleEndian.PutUint16(bs[0x11:], rootEntries)
	if total < 0x10000 {
		binary.LittleEndian.PutUint16(bs[0x13:], uint16(total))
	} else {
		binary.LittleEndian.PutUint32(bs[0x20:], uint32(total))
	}
	bs[0x15] = 0xF8
	binary.LittleEndian.PutUint16(bs[0x16:], uint16(fatSecs))
	binary.LittleEndian.PutUint16(bs[0x18:], 32)
	binary.LittleEndian.PutUint16(bs[0x1A:], 64)
	binary.LittleEndian.PutUint32(bs[0x1C:], hidden)
	bs[0x24] = 0x80
	bs[0x26] = 0x29
	binary.LittleEndian.PutUint32(bs[0x27:], 0x1D0C5EED)
	lbl := padName(label, 11)
	copy(bs[0x2B:], lbl)
	copy(bs[0x36:], "FAT16   ")
	bs[510], bs[511] = 0x55, 0xAA

	fat := make([]uint16, fatSecs*bps/2)
	fat[0], fat[1] = 0xFFF8, 0xFFFF
	root := img[(reserved+fats*fatSecs)*bps:]
	dataStart := (reserved + fats*fatSecs + rootSecs) * bps
	copy(root[0:11], lbl)
	root[11] = 0x08 // volume label
	entry := 1
	next := uint16(2)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	for _, name := range sorted(names) {
		data := files[name]
		short, lfn, err := shortName(name)
		if err != nil {
			return nil, err
		}
		if lfn {
			// long name entries before the short one (FAT long file names)
			ents := lfnEntries(name, short)
			if entry+len(ents)+1 > rootEntries {
				return nil, errors.New("RCONFIG: zu viele Dateien")
			}
			for _, le := range ents {
				copy(root[entry*32:], le)
				entry++
			}
		}
		e := root[entry*32 : entry*32+32]
		copy(e[0:11], short)
		e[11] = 0x20
		if !lfn {
			e[12] = 0x18 // base and extension in lower case
		}
		first := uint16(0)
		if len(data) > 0 {
			first = next
			n := (len(data) + spc*bps - 1) / (spc * bps)
			for i := 0; i < n; i++ {
				c := next + uint16(i)
				if int(c) >= len(fat) {
					return nil, errors.New("RCONFIG: zu wenig Platz")
				}
				if i == n-1 {
					fat[c] = 0xFFFF
				} else {
					fat[c] = c + 1
				}
			}
			copy(img[dataStart+uint64(first-2)*spc*bps:], data)
			next += uint16(n)
		}
		binary.LittleEndian.PutUint16(e[26:], first)
		binary.LittleEndian.PutUint32(e[28:], uint32(len(data)))
		entry++
	}
	for k := 0; k < fats; k++ {
		off := (reserved + uint64(k)*fatSecs) * bps
		for i, v := range fat {
			binary.LittleEndian.PutUint16(img[off+uint64(i)*2:], v)
		}
	}
	return img, nil
}

func padName(s string, n int) []byte {
	b := []byte(strings.ToUpper(s))
	if len(b) > n {
		b = b[:n]
	}
	for len(b) < n {
		b = append(b, ' ')
	}
	return b
}

// shortName gives the 8.3 name and whether a long name is needed.
func shortName(name string) ([]byte, bool, error) {
	if name == "" || len(name) > 255 || strings.ContainsAny(name, "/\\:*?\"<>|") {
		return nil, false, errors.New("RCONFIG: ungültiger Dateiname " + name)
	}
	base, ext, _ := strings.Cut(name, ".")
	if base != "" && len(base) <= 8 && len(ext) <= 3 && !strings.Contains(ext, ".") && !strings.Contains(name, " ") {
		return append(padName(base, 8), padName(ext, 3)...), false, nil
	}
	b := strings.ToUpper(strings.NewReplacer(" ", "", ".", "").Replace(base))
	if len(b) > 6 {
		b = b[:6]
	}
	e := ext
	if i := strings.LastIndex(name, "."); i >= 0 {
		e = name[i+1:]
	}
	return append(padName(b+"~1", 8), padName(e, 3)...), true, nil
}

// lfnEntries are the long-name entries for name, last part first.
func lfnEntries(name string, short []byte) [][]byte {
	var sum byte
	for _, c := range short {
		sum = (sum>>1 | sum<<7) + c
	}
	u := utf16.Encode([]rune(name))
	n := (len(u) + 12) / 13
	out := make([][]byte, 0, n)
	for i := n; i >= 1; i-- {
		e := make([]byte, 32)
		e[0] = byte(i)
		if i == n {
			e[0] |= 0x40
		}
		e[11], e[13] = 0x0F, sum
		pos := []int{1, 3, 5, 7, 9, 14, 16, 18, 20, 22, 24, 28, 30}
		for k, p := range pos {
			idx := (i-1)*13 + k
			var c uint16 = 0xFFFF
			switch {
			case idx < len(u):
				c = u[idx]
			case idx == len(u):
				c = 0
			}
			binary.LittleEndian.PutUint16(e[p:], c)
		}
		out = append(out, e)
	}
	return out
}

func sorted(l []string) []string {
	for i := 1; i < len(l); i++ {
		for k := i; k > 0 && l[k] < l[k-1]; k-- {
			l[k], l[k-1] = l[k-1], l[k]
		}
	}
	return l
}
