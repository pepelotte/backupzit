package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

const mapCells = 640

// surfaceScan reads the whole disk once (read only) and builds the map:
// g read, y slow, r not readable, . not yet read.
func surfaceScan(ctx context.Context, j *Job, dev string, size uint64) (any, error) {
	f, err := os.Open(dev)
	if err != nil {
		return nil, fmt.Errorf("Platte nicht lesbar: %v", err)
	}
	defer f.Close()
	cells := []byte(strings.Repeat(".", mapCells))
	cellSize := (size + mapCells - 1) / mapCells
	const block = 4 << 20
	buf := make([]byte, block)
	var badBytes uint64
	slow := 0
	start := time.Now()
	res := map[string]any{"map": string(cells), "map_cells": mapCells, "bad_bytes": uint64(0), "slow_cells": 0}
	for c := 0; c < mapCells; c++ {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		off := uint64(c) * cellSize
		end := off + cellSize
		if end > size {
			end = size
		}
		cellStart := time.Now()
		state := byte('g')
		for pos := off; pos < end; {
			n := uint64(block)
			if end-pos < n {
				n = end - pos
			}
			_, err := f.ReadAt(buf[:n], int64(pos))
			if err != nil && !errors.Is(err, io.EOF) {
				// Find the unreadable part in 64 KiB steps, then go on.
				bad := badInRange(f, pos, n)
				badBytes += bad
				if bad > 0 {
					state = 'r'
				}
			}
			pos += n
		}
		// Slower than 2 s for a cell of up to a few GB on top of normal speed
		// is what HD Tune shows as a yellow block.
		if state == 'g' && cellSize > 0 {
			rate := float64(end-off) / time.Since(cellStart).Seconds()
			if rate < 5e6 {
				state, slow = 'y', slow+1
			}
		}
		cells[c] = state
		done := c + 1
		el := time.Since(start).Seconds()
		eta := 0
		if done > 0 {
			eta = int(el / float64(done) * float64(mapCells-done))
		}
		j.progress(done*100/mapCells, fmt.Sprintf("%s von %s gelesen", gb(uint64(done)*cellSize, size), gb(size, size)), eta)
		res = map[string]any{"map": string(cells), "map_cells": mapCells, "bad_bytes": badBytes, "slow_cells": slow}
		j.setResult(res)
	}
	if badBytes > 0 {
		j.logf("Nicht lesbar: %s", gb(badBytes, badBytes))
	} else {
		j.logf("Alle Bereiche lesbar")
	}
	return res, nil
}

func badInRange(f *os.File, off, n uint64) uint64 {
	const step = 64 << 10
	buf := make([]byte, step)
	var bad uint64
	for p := off; p < off+n; p += step {
		k := uint64(step)
		if off+n-p < k {
			k = off + n - p
		}
		if _, err := f.ReadAt(buf[:k], int64(p)); err != nil && !errors.Is(err, io.EOF) {
			bad += k
		}
	}
	return bad
}

// gb writes a size in German style, in the unit fitting the reference size.
func gb(v, ref uint64) string {
	switch {
	case ref >= 1000e9 && v >= 100e9:
		return strings.Replace(fmt.Sprintf("%.2f TB", float64(v)/1e12), ".", ",", 1)
	case v >= 100e9:
		return fmt.Sprintf("%d GB", v/1e9)
	case v >= 1e9:
		return strings.Replace(fmt.Sprintf("%.1f GB", float64(v)/1e9), ".", ",", 1)
	case ref >= 1e9 && v >= 1e8:
		return strings.Replace(fmt.Sprintf("%.1f GB", float64(v)/1e9), ".", ",", 1)
	case v >= 1e6:
		return fmt.Sprintf("%d MB", v/1e6)
	}
	return fmt.Sprintf("%d KB", v/1e3)
}
