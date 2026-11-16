package pgbranch

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
)

// A Tenant is one Neon project: a tree of timelines that all descend from
// the same root.
type Tenant struct {
	// mu plays the part of Neon's gc_cs lock, and more: branch creation, GC,
	// reads and writes never run at the same time.
	mu        sync.Mutex
	timelines map[string]*Timeline
}

// NewTenant returns an empty tenant.
func NewTenant() *Tenant {
	return &Tenant{timelines: map[string]*Timeline{}}
}

// CreateTimeline creates a root timeline with no ancestor, the way a new
// project starts with an empty "main".
func (tn *Tenant) CreateTimeline(id string) (*Timeline, error) {
	tn.mu.Lock()
	defer tn.mu.Unlock()
	if _, ok := tn.timelines[id]; ok {
		return nil, fmt.Errorf("timeline %q already exists", id)
	}
	t := &Timeline{ID: id, tenant: tn, history: map[Key][]version{}}
	tn.timelines[id] = t
	return t, nil
}

// Branch creates a timeline that starts as parent was at LSN at.
//
// It copies no data. The new timeline is empty, and every read on it falls
// through to the parent. Neon's version is branch_timeline_impl.
func (tn *Tenant) Branch(id string, parent *Timeline, at LSN) (*Timeline, error) {
	tn.mu.Lock()
	defer tn.mu.Unlock()

	if _, ok := tn.timelines[id]; ok {
		return nil, fmt.Errorf("timeline %q already exists", id)
	}
	if at > parent.lastLSN {
		return nil, fmt.Errorf("cannot branch %s at LSN %d: its last record is %d", parent.ID, at, parent.lastLSN)
	}
	// Before the parent's own branch point, the history belongs to the
	// grandparent. Branch from that instead.
	if parent.ancestor != nil && at < parent.ancestorLSN {
		return nil, fmt.Errorf("cannot branch %s at LSN %d: it starts at LSN %d; branch %s instead", parent.ID, at, parent.ancestorLSN, parent.ancestor.ID)
	}
	// History below the cutoff is gone, so the parent can't be rebuilt there.
	if at < parent.gcCutoff {
		return nil, fmt.Errorf("invalid branch start lsn %d: less than GC cutoff %d", at, parent.gcCutoff)
	}

	child := &Timeline{
		ID:          id,
		tenant:      tn,
		ancestor:    parent,
		ancestorLSN: at,
		lastLSN:     at, // the child's first record takes LSN at+1
		history:     map[Key][]version{},
	}
	parent.children = append(parent.children, child)
	tn.timelines[id] = child
	return child, nil
}

// GCStats describes one GC run.
type GCStats struct {
	Cutoff     LSN   // history below this is gone
	RetainLSNs []LSN // children's branch points that were kept
	Before     int   // page versions before the run
	After      int   // page versions after the run
	Images     int   // page images written
}

// GC throws away history this timeline no longer needs.
//
// It keeps:
//   - every version newer than the cutoff (lastLSN - horizon), which is
//     the restore window;
//   - enough to rebuild every page at each child's branch point, however old.
//     Neon calls these retain_lsns.
//
// Like Neon's bottom-most GC compaction, it does this by writing one page
// image at each point it must keep and dropping the deltas below the cutoff.
func (t *Timeline) GC(horizon LSN) GCStats {
	t.tenant.mu.Lock()
	defer t.tenant.mu.Unlock()

	stats := GCStats{Before: countVersions(t.history)}
	cutoff := t.lastLSN - min(horizon, t.lastLSN)
	if cutoff <= t.gcCutoff {
		stats.Cutoff, stats.After = t.gcCutoff, stats.Before
		return stats
	}

	// The points to keep below the cutoff: each child's branch point, then the
	// cutoff itself.
	var points []LSN
	for _, c := range t.children {
		if c.ancestorLSN < cutoff {
			points = append(points, c.ancestorLSN)
		}
	}
	slices.Sort(points)
	points = slices.Compact(points)
	stats.RetainLSNs = slices.Clone(points)
	points = append(points, cutoff)

	// Each page is rewritten separately. Pages are sorted only so runs are repeatable.
	newHistory := map[Key][]version{}
	for _, key := range slices.SortedFunc(maps.Keys(t.history), compareKeys) {
		hist := t.history[key]
		var kept []version
		prev := LSN(0)
		for _, p := range points {
			// Write an image at p only if the page changed on this timeline since
			// the previous point. Otherwise the earlier image already answers
			// reads at p, or the page still comes from the ancestor.
			if changedBetween(hist, prev, p) {
				kept = append(kept, version{LSN: p, Value: Value{Image: t.reconstruct(key, p, nil)}})
				stats.Images++
			}
			prev = p
		}
		// Everything above the cutoff stays as it is.
		for _, v := range hist {
			if v.LSN > cutoff {
				kept = append(kept, v)
			}
		}
		newHistory[key] = kept
	}

	t.history = newHistory
	t.gcCutoff = cutoff
	stats.Cutoff = cutoff
	stats.After = countVersions(t.history)
	return stats
}

// changedBetween reports whether hist has a version in (from, to].
func changedBetween(hist []version, from, to LSN) bool {
	return slices.ContainsFunc(hist, func(v version) bool { return v.LSN > from && v.LSN <= to })
}

func countVersions(h map[Key][]version) int {
	n := 0
	for _, hist := range h {
		n += len(hist)
	}
	return n
}

func compareKeys(a, b Key) int {
	return cmp.Or(strings.Compare(a.Rel, b.Rel), cmp.Compare(a.Block, b.Block))
}
