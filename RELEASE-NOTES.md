# Release notes

## 1.0.1 — security release (2026-12-05)

**Upgrade:** recommended for everyone running the connector for databases.

### Security

- **A login that may change data is refused on PostgreSQL and SQL Server, even when it may change only one detail.** In 1.0.0 the check that a login can only read looked at whole lists, so a login allowed to insert, update or delete a single detail of a list could still be used. Such a login is now refused as able to write, with a plain reason, before anything is read. MySQL already refused it.
- **A login granted reading by detail can read.** The grants script grants reading detail by detail. In 1.0.0, on PostgreSQL and SQL Server such a login was shown none of its lists. It now sees exactly the lists and details it was granted, and nothing else.
- **The grants script tells the owner how to close the public create right** on PostgreSQL (`REVOKE CREATE ON SCHEMA ... FROM PUBLIC`), which a read-only login would otherwise keep.

Who is affected: an installation whose connector login on PostgreSQL or SQL Server has a write right on any single detail. Nothing was written by the connector, which only ever sends reads, but the login did not meet the connector's own read-only rule.

### Correctness

- PostgreSQL `money` is read as a number, whatever the server's money setting.
- A PostgreSQL moment with no time zone keeps its wall-clock time instead of being moved to the computer's zone.
- A SQL Server moment at midnight is sent as a moment, not as a date.
- MySQL `tinyint(1)` is sent as yes or no.
- A map shape (geometry) is refused with a plain reason instead of being sent as raw bytes.

### Evidence

- Certified on real engines holding public datasets the connector was never tuned on: Pagila on PostgreSQL 17, Sakila on MySQL 8.4, Chinook on SQL Server 2022 (`certify_test.go`, `testdata/certify/DATASETS.md` with each dataset's source, licence and SHA-256). Every list is read through the connector's own paths with counts equal to the database's; refusals hold in the connector and in the database; small groups are withheld and not revealed by asking twice; limits hold.
- The grants script is tested on real PostgreSQL 17, MySQL 8.4 and SQL Server 2022 (`grants_test.go`).
- Built with the Go named on `go.mod`'s toolchain line (go1.26.11); `govulncheck` reports no vulnerability reached, with and without `-tags files`.
- `CHECKSUMS.txt` holds the SHA-256 of the six programs built from this source; `sh reproduce.sh` builds twice and checks against it.

### Compatibility

No change to settings, the policy format or the link. Supported engines: PostgreSQL, MySQL and SQL Server, as in 1.0.0.

## 1.0.0

First public release.
