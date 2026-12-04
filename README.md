# The Veytriq connector

The connector runs on a computer of the customer's, next to their database. Veytriq's cloud asks it to read; the
connector decides, on that computer, what it will read and what may leave. This folder is its whole source, so the
customer, or anyone they ask, can read what it does and check that the program they run was built from it.

It is written in Go and talks to SQL Server, PostgreSQL and MySQL. The connector for files (Access, Excel,
FoxPro/dBASE, CSV) is the same program built with `-tags files`, with a part that reads files: its source is in `files/`
(TypeScript, run by Node), and `cd files && npm ci` before `sh build.sh` builds both. That part holds the same rules
on what may leave as the connector's (`files/src/agent/disclosure.ts`, from the same `disclosure.json`).

## What it enforces on its own

Everything below is held on the customer's computer. Veytriq's cloud cannot loosen any of it; a change that would
let it read or send more waits until a person approves it on the connector's own page.

| What | Where in the source |
| --- | --- |
| Reads only: one reading statement at a time, in a read-only transaction under a time limit; a login that can change data is refused | `agent.go` (`readOnlyStatement`, `loginCanWrite`), `pg.go`, `mysql.go`, `mssql.go` |
| The companies it reads for, the lists and details approved, details whose values never leave, and a row cap: from a policy approved on this computer, checked on every read | `policy.go` |
| A script for the database administrator: a login that can read only what was approved, so the database itself refuses the rest | `grants.go`, `GET /grants` |
| How many reads run at once, and quiet hours in which heavy work is refused | `limits.go`, `limits.json` |
| What may leave: every result checked against what it says it holds; entries kept here if the customer chooses; totals over small groups withheld, with any groups that would reveal them, and any that set beside one already sent would show fewer entries than the group size; what the system says of itself by class (sizes rounded, years only, code lists and written text only as ticked, secrets written in its code never); personal values indexed as fingerprints for screening text. Inside a private install, beside its own runtime, figures stay exact | `disclosure.go`, `disclosure.json`, `totals-sent.json`; for files, `files/src/agent/disclosure.ts` |
| One way out (for a private install): an encrypted tunnel to Veytriq's own address and the customer's own approved services only, every sending recorded | `egress.go`, `what-was-sent.jsonl` |
| Talks to Veytriq only over HTTPS (plain HTTP only on this machine or a private network) | `main.go` |

## What it keeps on the computer

In its own folder (`VEYTRIQ_CONNECTOR_HOME`, or the user's `.veytriq` folder): its settings (`connector.dat`, holding the
database password: sealed by Windows on Windows, elsewhere in a file closed to every other user), the approved policy and any waiting one (`policy.json`,
`policy-proposed.json`), `limits.json`, `disclosure.json`, `personal-index.json` (fingerprints only, never values),
a record of every read (`what-was-read.jsonl`) and of every sending through the way out (`what-was-sent.jsonl`), and
its own notes (`connector-events.log`). Removing the connector deletes these and nothing else.

## Building it

```sh
sh build.sh   # the connector for databases, for every machine; writes dist/ and dist/SHA256SUMS
```

Nothing is signed yet: there are no certificates.

## Checking a build

```sh
sh reproduce.sh
```

builds each program of the connector for databases twice, the second time from a copy of the source in another folder
with an empty build cache, and compares the SHA-256 of each. Not covered: the Mac `.zip` (a zip keeps file times, and
an ad-hoc mark is added after), and the connector for files.

The Go version is fixed: `build.sh` and `reproduce.sh` use the one on `go.mod`'s `toolchain` line, which Go fetches
by itself when it is not installed. With it, the same source gives the same bytes on any machine; built on macOS and
on Linux x86-64, all six programs came out the same. That version is a patch release with no known vulnerability
reached by the connector, checked with Go's own scanner:

```sh
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
go run golang.org/x/vuln/cmd/govulncheck@latest -tags files ./...
```

`CHECKSUMS.txt` holds the SHA-256 of the six programs built from this commit; `reproduce.sh` also checks each program
it builds against it, and fails on one that differs. To check a program you were given, compare its SHA-256 with the
line of the same name (a `.exe` is the Windows line of that name). The Mac `.zip` is not covered: on a Mac its program is
given an ad-hoc mark after it is built, which changes its bytes.

## Tests

```sh
go test ./...
```

`testdata/plans.json` holds every read Veytriq's compiler writes for a test system, for each kind of database, and
the policy Veytriq would send with its fingerprint. It is written by Veytriq's compiler, whose source is not published.
The tests check that the connector allows exactly those reads, refuses what a hostile cloud could send, works out the
same fingerprint, and that every result fits its contract. The real-database test of the grants script runs when
`VEYTRIQ_GRANTS_DB` names a PostgreSQL database.

## Settings it reads

| Setting | What it does |
| --- | --- |
| `VEYTRIQ_CONNECTOR_HOME` | The folder it keeps everything in |
| `VEYTRIQ_EGRESS_LISTEN` | Opens the way out on this address (this machine or a private network only), for a private install |
| `VEYTRIQ_WORKER`, `VEYTRIQ_WORKER_TOKEN` | Passed between the connector and its part that reads files; not set by hand |

## Licence

Copyright 2026 Ditstek Innovations Private Limited. Licensed under the Apache License, Version 2.0: see `LICENSE`
and `NOTICE`.
