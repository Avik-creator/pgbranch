package pgbranch

import (
	"cmp"
	"fmt"
	"slices"
)

// LSN is a position in the WAL. In Postgres it is a byte offset; in this toy
// every record simply takes the next number.
type LSN uint64

// A Key names one page: which relation, which block. Neon packs the same
// information (tablespace, database, relation, fork, block) into an 18-byte key.
type Key struct {
	Rel   string
	Block uint32
}

func (k Key) String() string { return fmt.Sprintf("%s/%d", k.Rel, k.Block) }

// A Value is what is stored at key@LSN: either a full page image, or one WAL
// record to apply on top of the version before it (a delta).
type Value struct {
	Image  Page    // set when this is an image
	Record *Record // set when this is a delta
}

func (v Value) isImage() bool { return v.Record == nil }

type version struct {
	LSN   LSN
	Value Value
}

// A Timeline is what Neon's users call a branch.
//
// It owns only the page versions written on it. Everything older is read
// from its ancestor, as of ancestorLSN.
type Timeline struct {
	ID string

	tenant      *Tenant
	ancestor    *Timeline // nil for the root timeline
	ancestorLSN LSN       // the branch point on the ancestor
	children    []*Timeline

	lastLSN  LSN // the last record written on this timeline
	gcCutoff LSN // history below this has been garbage collected

	// history holds every page version written on this timeline, per page,
	// sorted by LSN. Neon keeps the same thing in immutable layer files.
	history map[Key][]version
}

// LastLSN is the LSN of the last record written on the timeline.
func (t *Timeline) LastLSN() LSN {
	t.tenant.mu.Lock()
	defer t.tenant.mu.Unlock()
	return t.lastLSN
}

// Versions counts the page versions this timeline stores itself.
func (t *Timeline) Versions() int {
	t.tenant.mu.Lock()
	defer t.tenant.mu.Unlock()
	n := 0
	for _, hist := range t.history {
		n += len(hist)
	}
	return n
}

// Write appends one WAL record for a page at the timeline's next LSN.
func (t *Timeline) Write(key Key, rec Record) (LSN, error) {
	t.tenant.mu.Lock()
	defer t.tenant.mu.Unlock()

	// Postgres always has the page in its buffer before changing it, so an
	// update can be checked against the current version.
	if rec.Op == OpUpdate {
		page := t.reconstruct(key, t.lastLSN, nil)
		if rec.Slot < 0 || rec.Slot >= len(page) {
			return 0, fmt.Errorf("%s: %s: page %s has %d rows", t.ID, rec, key, len(page))
		}
	}

	t.lastLSN++
	t.history[key] = append(t.history[key], version{LSN: t.lastLSN, Value: Value{Record: &rec}})
	return t.lastLSN, nil
}

// GetPage returns a page as it was at lsn on this timeline. It is the toy
// version of the GetPage@LSN request a Neon compute sends to the pageserver.
func (t *Timeline) GetPage(key Key, lsn LSN) (Page, error) {
	return t.read(key, lsn, nil)
}

// Explain does the same read as GetPage and also says, step by step, where
// each piece of the page came from.
func (t *Timeline) Explain(key Key, lsn LSN) (Page, []string, error) {
	var steps []string
	page, err := t.read(key, lsn, &steps)
	return page, steps, err
}

func (t *Timeline) read(key Key, lsn LSN, steps *[]string) (Page, error) {
	t.tenant.mu.Lock()
	defer t.tenant.mu.Unlock()

	if lsn > t.lastLSN {
		// The real pageserver waits here until the WAL arrives (wait_lsn).
		return nil, fmt.Errorf("%s: LSN %d is ahead of the last record (%d)", t.ID, lsn, t.lastLSN)
	}
	if lsn < t.gcCutoff {
		return nil, fmt.Errorf("%s: LSN %d is below the GC cutoff (%d); that history is gone", t.ID, lsn, t.gcCutoff)
	}
	// Before the branch point, the history is the parent's, and the parent
	// only promises to keep the branch point itself. Read the parent instead.
	if t.ancestor != nil && lsn < t.ancestorLSN {
		return nil, fmt.Errorf("%s: LSN %d is before the branch point (%d); read %s instead", t.ID, lsn, t.ancestorLSN, t.ancestor.ID)
	}
	return t.reconstruct(key, lsn, steps), nil
}

// reconstruct is the read path. It walks down this timeline's versions of
// the page, newest first, collecting deltas until it reaches an image. If the
// page's history runs out before that, it moves to the ancestor and keeps
// going there, but only as of the branch point.
//
// Neon does the same in Timeline::get_vectored_reconstruct_data.
func (t *Timeline) reconstruct(key Key, lsn LSN, steps *[]string) Page {
	note := func(format string, args ...any) {
		if steps != nil {
			*steps = append(*steps, fmt.Sprintf(format, args...))
		}
	}

	var deltas []Record // newest first
	for tl := t; ; tl = tl.ancestor {
		hist := tl.history[key]
		// Everything before index i has LSN <= lsn.
		i, _ := slices.BinarySearchFunc(hist, lsn+1, func(v version, target LSN) int {
			return cmp.Compare(v.LSN, target)
		})

		found := 0
		for _, v := range slices.Backward(hist[:i]) {
			if v.Value.isImage() {
				note("%-6s %s at LSN <= %d: %d delta(s), then an image at LSN %d. Done.", tl.ID, key, lsn, found, v.LSN)
				return replay(v.Value.Image, deltas)
			}
			deltas = append(deltas, *v.Value.Record)
			found++
		}

		if tl.ancestor == nil {
			note("%-6s %s at LSN <= %d: %d delta(s), no image, no ancestor. Start from an empty page.", tl.ID, key, lsn, found)
			return replay(nil, deltas)
		}

		// The page isn't complete yet. Continue on the ancestor, but lower the
		// LSN to the branch point, so the ancestor's later writes stay invisible.
		// Neon: query.lower(timeline.ancestor_lsn)
		note("%-6s %s at LSN <= %d: %d delta(s), no image. Go to %s at LSN %d.", tl.ID, key, lsn, found, tl.ancestor.ID, min(lsn, tl.ancestorLSN))
		lsn = min(lsn, tl.ancestorLSN)
	}
}
