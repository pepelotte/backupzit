package imaging

// Shadow copy storage ("Schattenkopiespeicher"): VSS keeps the old content of
// changed blocks in a diff area on the volume while a backup reads the
// snapshot. When the diff area reaches its maximum, Windows deletes the
// snapshot and the backup fails in the middle with "device not ready"
// (Volsnap event 36). Client Windows often has 2–5 %, too little for a first
// image of a large disk while people keep working. Before an image backup the
// agent therefore raises a too small maximum.

const (
	shadowMinPercent    = 10 // below this the maximum is raised
	shadowTargetPercent = 15 // raised to this
	shadowKeepFree      = 5  // percent of the volume that stays free for files
)

// shadowUnbounded is MaxSpace of an unlimited diff area.
const shadowUnbounded = ^uint64(0)

// shadowPlan decides the new maximum of a diff area. capacity and free are the
// volume's size and free space, used and max the diff area's current use and
// maximum. It returns raise = false if nothing needs to change, and a warning
// if the volume is too full for a sufficient diff area.
func shadowPlan(capacity, free, used, max uint64) (target uint64, raise bool, warning string) {
	if capacity == 0 || max == shadowUnbounded || max >= capacity/100*shadowMinPercent {
		return 0, false, ""
	}
	target = capacity / 100 * shadowTargetPercent
	// The diff area grows into free space; leave some for files.
	room := used + free
	if keep := capacity / 100 * shadowKeepFree; room > keep {
		room -= keep
	} else {
		room = 0
	}
	if target > room {
		target = room
	}
	if target <= max {
		return 0, false, "too little free space for shadow copies: a long backup may be aborted by Windows (free up space on the volume)"
	}
	if target < capacity/100*shadowMinPercent {
		warning = "little free space for shadow copies: a long backup may be aborted by Windows (free up space on the volume)"
	}
	return target, true, warning
}
