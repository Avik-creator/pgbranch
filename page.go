package pgbranch

import (
	"fmt"
	"slices"
)

// A Page stands in for one 8 KB Postgres page. Here it is just a list of rows,
// and a row's slot number is its index, like a line pointer in a heap page.
type Page []string

// Op is the kind of change a WAL record makes.
type Op int

const (
	OpInsert Op = iota // append a row to the page
	OpUpdate           // replace the row in one slot
)

// A Record is one WAL record. Like most real WAL records, it changes exactly
// one page, and it only makes sense applied on top of the page it came from.
type Record struct {
	Op   Op
	Slot int    // OpUpdate only
	Row  string // the new row
}

// Insert builds a record that appends row to a page.
func Insert(row string) Record { return Record{Op: OpInsert, Row: row} }

// Update builds a record that replaces the row in slot.
func Update(slot int, row string) Record { return Record{Op: OpUpdate, Slot: slot, Row: row} }

func (r Record) String() string {
	switch r.Op {
	case OpInsert:
		return fmt.Sprintf("insert %q", r.Row)
	case OpUpdate:
		return fmt.Sprintf("update slot %d = %q", r.Slot, r.Row)
	}
	return "unknown record"
}

// redo applies one record to a page and returns the new page. It is the toy
// version of Neon's walredo process, which runs Postgres's own redo code.
//
// It never changes the page it is given: that page may be a stored image that
// other reads, and other branches, still use.
func redo(p Page, r Record) Page {
	next := slices.Clone(p)
	switch r.Op {
	case OpInsert:
		next = append(next, r.Row)
	case OpUpdate:
		next[r.Slot] = r.Row
	}
	return next
}

// replay rebuilds a page from a base image and the records above it. The
// records arrive newest first, because that is the order the read path finds
// them in, so they are applied in reverse.
func replay(base Page, newestFirst []Record) Page {
	page := slices.Clone(base)
	for _, r := range slices.Backward(newestFirst) {
		page = redo(page, r)
	}
	return page
}
