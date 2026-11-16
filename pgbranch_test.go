package pgbranch

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

var (
	ordersKey    = Key{Rel: "orders", Block: 0}
	customersKey = Key{Rel: "customers", Block: 0}
)

func mustWrite(t *testing.T, tl *Timeline, key Key, rec Record) LSN {
	t.Helper()
	lsn, err := tl.Write(key, rec)
	if err != nil {
		t.Fatal(err)
	}
	return lsn
}

func mustRead(t *testing.T, tl *Timeline, key Key, lsn LSN) Page {
	t.Helper()
	page, err := tl.GetPage(key, lsn)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestBranchCopiesNothing(t *testing.T) {
	tn := NewTenant()
	main, _ := tn.CreateTimeline("main")
	mustWrite(t, main, ordersKey, Insert("a"))
	dev, err := tn.Branch("dev", main, main.LastLSN())
	if err != nil {
		t.Fatal(err)
	}
	if n := dev.Versions(); n != 0 {
		t.Fatalf("new branch stores %d versions, want 0", n)
	}
	if got := mustRead(t, dev, ordersKey, dev.LastLSN()); !slices.Equal(got, Page{"a"}) {
		t.Fatalf("dev sees %v, want [a]", got)
	}
}

func TestBranchesAreIsolated(t *testing.T) {
	tn := NewTenant()
	main, _ := tn.CreateTimeline("main")
	mustWrite(t, main, ordersKey, Insert("a"))
	dev, _ := tn.Branch("dev", main, main.LastLSN())

	mustWrite(t, main, ordersKey, Insert("main only"))
	mustWrite(t, dev, ordersKey, Update(0, "dev only"))

	if got := mustRead(t, main, ordersKey, main.LastLSN()); !slices.Equal(got, Page{"a", "main only"}) {
		t.Errorf("main sees %v", got)
	}
	if got := mustRead(t, dev, ordersKey, dev.LastLSN()); !slices.Equal(got, Page{"dev only"}) {
		t.Errorf("dev sees %v", got)
	}
}

func TestBranchOfABranch(t *testing.T) {
	tn := NewTenant()
	main, _ := tn.CreateTimeline("main")
	mustWrite(t, main, customersKey, Insert("alice"))
	dev, _ := tn.Branch("dev", main, main.LastLSN())
	mustWrite(t, dev, customersKey, Insert("bob"))
	feature, _ := tn.Branch("feature", dev, dev.LastLSN())
	mustWrite(t, main, customersKey, Insert("carol")) // after both branch points

	if got := mustRead(t, feature, customersKey, feature.LastLSN()); !slices.Equal(got, Page{"alice", "bob"}) {
		t.Fatalf("feature sees %v, want [alice bob]", got)
	}
}

func TestBranchRejectsBadLSNs(t *testing.T) {
	tn := NewTenant()
	main, _ := tn.CreateTimeline("main")
	for i := range 10 {
		mustWrite(t, main, ordersKey, Insert(fmt.Sprint(i)))
	}
	if _, err := tn.Branch("future", main, 11); err == nil {
		t.Error("branching ahead of the last record succeeded")
	}
	main.GC(3)
	if _, err := tn.Branch("old", main, 2); err == nil {
		t.Error("branching below the GC cutoff succeeded")
	}
	if _, err := main.GetPage(ordersKey, 2); err == nil {
		t.Error("reading below the GC cutoff succeeded")
	}
}

func TestUpdateOfMissingSlotFails(t *testing.T) {
	tn := NewTenant()
	main, _ := tn.CreateTimeline("main")
	if _, err := main.Write(ordersKey, Update(0, "x")); err == nil {
		t.Fatal("update of an empty page succeeded")
	}
}

// TestAgainstNaiveModel runs random writes, branches and GC runs, and checks
// every read against a model that rebuilds pages from the full, never collected
// record log of each branch.
func TestAgainstNaiveModel(t *testing.T) {
	for seed := range uint64(200) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { runRandom(t, seed) })
	}
}

type logged struct {
	lsn LSN
	key Key
	rec Record
}

type model struct {
	parent    *model
	branchLSN LSN
	log       []logged
}

// read rebuilds a page from scratch: the parent's page at the branch point,
// then this branch's own records.
func (m *model) read(key Key, lsn LSN) Page {
	var page Page
	if m.parent != nil {
		page = m.parent.read(key, min(lsn, m.branchLSN))
	}
	for _, l := range m.log {
		if l.key == key && l.lsn <= lsn {
			page = redo(page, l.rec)
		}
	}
	return page
}

func runRandom(t *testing.T, seed uint64) {
	r := rand.New(rand.NewPCG(seed, 1))
	tn := NewTenant()
	root, _ := tn.CreateTimeline("t0")
	tls := []*Timeline{root}
	models := map[*Timeline]*model{root: {}}
	keys := []Key{{"a", 0}, {"a", 1}, {"b", 0}}

	for step := range 300 {
		tl := tls[r.IntN(len(tls))]
		m := models[tl]
		switch n := r.IntN(100); {
		case n < 70: // write
			key := keys[r.IntN(len(keys))]
			page := mustRead(t, tl, key, tl.LastLSN())
			rec := Insert(fmt.Sprintf("s%d", step))
			if len(page) > 0 && r.IntN(2) == 0 {
				rec = Update(r.IntN(len(page)), fmt.Sprintf("u%d", step))
			}
			lsn := mustWrite(t, tl, key, rec)
			m.log = append(m.log, logged{lsn, key, rec})
		case n < 85: // branch at a random LSN that is still allowed
			lo, hi := max(tl.gcCutoff, tl.ancestorLSN), tl.LastLSN()
			at := lo + LSN(r.IntN(int(hi-lo)+1))
			child, err := tn.Branch(fmt.Sprintf("t%d", len(tls)), tl, at)
			if err != nil {
				t.Fatal(err)
			}
			tls = append(tls, child)
			models[child] = &model{parent: m, branchLSN: at}
		default: // GC
			tl.GC(LSN(r.IntN(8)))
		}

		// Every readable LSN on every timeline must match the model.
		for _, tl := range tls {
			for lsn := max(tl.gcCutoff, tl.ancestorLSN); lsn <= tl.LastLSN(); lsn++ {
				for _, key := range keys {
					got := mustRead(t, tl, key, lsn)
					want := models[tl].read(key, lsn)
					if !slices.Equal(got, want) {
						t.Fatalf("step %d: %s %s at LSN %d = [%s], model says [%s]",
							step, tl.ID, key, lsn, strings.Join(got, " "), strings.Join(want, " "))
					}
				}
			}
		}
	}
}
