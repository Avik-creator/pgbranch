# pgbranch

A toy, in-memory version of how [Neon](https://github.com/neondatabase/neon) branches a Postgres database without copying it. I wrote it to understand the mechanism.

The write-up explains it step by step: [How Neon Branches a Postgres Database Without Copying It](https://avikmukherjee.com/blog/how-neon-branches-postgres).

Postgres has no branch command. Neon branches below Postgres, in its storage layer:

- Every page version is stored under **key@LSN**, as a full page image or as a WAL record (a delta) to apply on top of the previous version.
- A branch is a **timeline**: an empty set of page versions plus a pointer to its parent at the **branch LSN**. Creating one copies no data.
- A read walks the branch's own versions, newest first, until it finds an image. If the branch has no image of that page, the read continues on the parent, **with the LSN lowered to the branch point**, so the parent's later writes stay invisible.
- Garbage collection drops old history but keeps each page readable at every child's branch point.

## Run it

```
go run ./cmd/demo
go test ./...
```

The demo branches `dev` off `main` and writes different things on each. It shows a read that combines both branches, then reads `main` at an earlier LSN and branches from that point. Last, it garbage-collects `main` and checks that the branches still read the same pages. Every read prints where each piece of the page came from:

```
GetPage(orders/0, LSN 5) on dev
   dev    orders/0 at LSN <= 5: 2 delta(s), no image. Go to main at LSN 3.
   main   orders/0 at LSN <= 3: 2 delta(s), no image, no ancestor. Start from an empty page.
   slot 0: #1 alice 20.00 REFUNDED
   slot 1: #2 alice 35.00
   slot 2: #99 test order
```

`TestAgainstNaiveModel` checks every read against a naive model. It runs 200 seeds of random writes, branches and GC runs. After each step it reads every page at every readable LSN on every branch, and compares the result with a model that rebuilds pages from a full log that is never collected.

## Map to Neon

| Here | In Neon |
| --- | --- |
| `Timeline` with `ancestor`, `ancestorLSN` | timeline with `ancestor_timeline`, `ancestor_lsn` |
| `Tenant.Branch` | `branch_timeline_impl` in `pageserver/src/tenant.rs` |
| `Timeline.reconstruct`, `lsn = min(lsn, tl.ancestorLSN)` | `get_vectored_reconstruct_data`, `query.lower(timeline.ancestor_lsn)` in `pageserver/src/tenant/timeline.rs` |
| `redo` | the sandboxed walredo process, which runs Postgres's own redo code |
| `Timeline.GC` writing images at branch points | GC with `retain_lsns` and bottom-most GC compaction (RFC 043) |

## What it leaves out

- **Storage engine:** history is a sorted slice per page. Neon uses an LSM tree: an in-memory layer, L0 and L1 delta layers, and image layers, all in immutable files on S3.
- **Images:** here they are written only by GC. Neon's compaction also creates them to keep reads short.
- **Concurrency:** one mutex covers everything. Neon runs ingest, reads and GC concurrently.
- **WAL path:** writes are direct calls. In Neon, WAL goes from compute to the safekeepers (a Paxos quorum) and then to the pageserver.
- **LSNs:** here every record takes the next number. In Postgres an LSN is a byte offset into the WAL.
- **Not included at all:** sharding, LSN leases, detaching a branch from its ancestor, size accounting.

This is a learning project. It is not affiliated with Neon.

## License

MIT
