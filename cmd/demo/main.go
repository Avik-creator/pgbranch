// Command demo walks through branching, reads across branches, time travel
// and garbage collection on a toy Neon-style page store.
package main

import (
	"fmt"
	"log"
	"strings"

	"github.com/Avik-creator/pgbranch"
)

var (
	orders    = pgbranch.Key{Rel: "orders", Block: 0}
	customers = pgbranch.Key{Rel: "customers", Block: 0}
)

func main() {
	tenant := pgbranch.NewTenant()
	mainTL, err := tenant.CreateTimeline("main")
	check(err)

	section("1. Write three records on main")
	write(mainTL, customers, pgbranch.Insert("alice"))
	write(mainTL, orders, pgbranch.Insert("#1 alice 20.00"))
	write(mainTL, orders, pgbranch.Insert("#2 alice 35.00"))

	section("2. Branch dev from main at its current LSN")
	at := mainTL.LastLSN()
	dev, err := tenant.Branch("dev", mainTL, at)
	check(err)
	fmt.Printf("dev branched at LSN %d\n", at)
	fmt.Printf("page versions stored: main=%d dev=%d (branching copied nothing)\n", mainTL.Versions(), dev.Versions())

	section("3. Write different things on each branch")
	write(mainTL, orders, pgbranch.Insert("#3 alice 12.50"))
	write(dev, orders, pgbranch.Update(0, "#1 alice 20.00 REFUNDED"))
	write(dev, orders, pgbranch.Insert("#99 test order"))
	fmt.Println("LSN 4 exists on both timelines and means something different on each.")

	section("4. Read orders/0 at the tip of each branch")
	explain(mainTL, orders, mainTL.LastLSN())
	explain(dev, orders, dev.LastLSN())

	section("5. Read customers/0 on dev, a page dev never wrote")
	explain(dev, customers, dev.LastLSN())

	section("6. Time travel: orders/0 on main as of LSN 2")
	explain(mainTL, orders, 2)

	section("7. Branch from the past: audit, from main at LSN 2")
	audit, err := tenant.Branch("audit", mainTL, 2)
	check(err)
	explain(audit, orders, audit.LastLSN())

	section("8. Keep writing on main, then garbage collect it")
	for i := range 4 {
		write(mainTL, orders, pgbranch.Update(2, fmt.Sprintf("#3 alice 12.50 (status change %d)", i+1)))
	}
	devBefore := read(dev, orders)
	auditBefore := read(audit, orders)

	stats := mainTL.GC(2) // keep only the last 2 LSNs of history
	fmt.Printf("cutoff LSN %d, branch points kept %v\n", stats.Cutoff, stats.RetainLSNs)
	fmt.Printf("main page versions: %d before, %d after (%d page images written)\n", stats.Before, stats.After, stats.Images)

	fmt.Printf("dev still reads the same page:   %v\n", equal(devBefore, read(dev, orders)))
	fmt.Printf("audit still reads the same page: %v\n", equal(auditBefore, read(audit, orders)))
	explain(dev, customers, dev.LastLSN())

	section("9. What GC took away")
	if _, err := mainTL.GetPage(orders, 5); err != nil {
		fmt.Println("read main at LSN 5:", err)
	}
	if _, err := tenant.Branch("too-old", mainTL, 1); err != nil {
		fmt.Println("branch main at LSN 1:", err)
	}
}

func write(t *pgbranch.Timeline, key pgbranch.Key, rec pgbranch.Record) {
	lsn, err := t.Write(key, rec)
	check(err)
	fmt.Printf("%-5s LSN %d  %s  %s\n", t.ID, lsn, key, rec)
}

func read(t *pgbranch.Timeline, key pgbranch.Key) pgbranch.Page {
	page, err := t.GetPage(key, t.LastLSN())
	check(err)
	return page
}

func explain(t *pgbranch.Timeline, key pgbranch.Key, lsn pgbranch.LSN) {
	page, steps, err := t.Explain(key, lsn)
	check(err)
	fmt.Printf("\nGetPage(%s, LSN %d) on %s\n", key, lsn, t.ID)
	for _, s := range steps {
		fmt.Println("  ", s)
	}
	for slot, row := range page {
		fmt.Printf("   slot %d: %s\n", slot, row)
	}
}

func equal(a, b pgbranch.Page) bool {
	return strings.Join(a, "\x00") == strings.Join(b, "\x00")
}

func section(title string) {
	fmt.Printf("\n== %s\n", title)
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
