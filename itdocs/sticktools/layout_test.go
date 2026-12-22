package main

import "testing"

// simulate applies the ops one by one and checks that no step overlaps.
func simulate(t *testing.T, segs []*seg, ops []partOp, limit uint64) map[int][2]uint64 {
	t.Helper()
	pos := map[int][2]uint64{}
	for _, s := range segs {
		pos[s.num] = [2]uint64{s.offset, s.size}
	}
	for i, o := range ops {
		for n, p := range pos {
			if n != o.Partition && o.Offset < p[0]+p[1] && p[0] < o.Offset+o.Size {
				t.Fatalf("step %d (%+v) overlaps partition %d", i, o, n)
			}
		}
		if o.Offset < mib || o.Offset+o.Size > limit || o.Offset%mib != 0 {
			t.Fatalf("step %d out of disk or unaligned: %+v", i, o)
		}
		pos[o.Partition] = [2]uint64{o.Offset, o.Size}
	}
	return pos
}

func TestLayoutOps(t *testing.T) {
	limit := uint64(1000 * mib)
	mk := func() []*seg {
		return []*seg{{num: 1, offset: 1 * mib, size: 100 * mib}, {num: 2, offset: 101 * mib, size: 16 * mib},
			{num: 3, offset: 117 * mib, size: 600 * mib}, {num: 4, offset: 717 * mib, size: 50 * mib}}
	}
	// Swap EFI (1) and MSR (2): needs parking in the free area.
	want := []layoutEntry{{2, 1 * mib, 16 * mib}, {1, 17 * mib, 100 * mib}}
	ops, err := layoutOps(mk(), want, limit)
	if err != nil {
		t.Fatal(err)
	}
	got := simulate(t, mk(), ops, limit)
	if got[1] != [2]uint64{17 * mib, 100 * mib} || got[2] != [2]uint64{1 * mib, 16 * mib} {
		t.Fatalf("swap: %v via %+v", got, ops)
	}
	// Shrink 3 and put 4 right after it, then grow nothing.
	want = []layoutEntry{{3, 117 * mib, 300 * mib}, {4, 417 * mib, 50 * mib}}
	ops, err = layoutOps(mk(), want, limit)
	if err != nil {
		t.Fatal(err)
	}
	if got := simulate(t, mk(), ops, limit); got[4] != [2]uint64{417 * mib, 50 * mib} || got[3][1] != 300*mib {
		t.Fatalf("shrink and move: %v", got)
	}
	// Grow 3 into the place of 4 while 4 goes to the end.
	want = []layoutEntry{{3, 117 * mib, 800 * mib}, {4, 917 * mib, 50 * mib}}
	ops, err = layoutOps(mk(), want, limit)
	if err != nil {
		t.Fatal(err)
	}
	simulate(t, mk(), ops, limit)
	// Overlap in the end state is refused.
	if _, err := layoutOps(mk(), []layoutEntry{{1, 1 * mib, 200 * mib}}, limit); err == nil {
		t.Fatal("overlap accepted")
	}
	// Full disk: swapping without free space is refused.
	full := []*seg{{num: 1, offset: 1 * mib, size: 500 * mib}, {num: 2, offset: 501 * mib, size: 498 * mib}}
	if _, err := layoutOps(full, []layoutEntry{{2, 1 * mib, 498 * mib}, {1, 499 * mib, 500 * mib}}, 999*mib); err == nil {
		t.Fatal("swap without room accepted")
	}
}
