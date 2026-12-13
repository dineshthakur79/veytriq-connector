# Release notes

## 1.0.2 (2026-12-13)

**Upgrade:** recommended for everyone running the connector for databases.

### Privacy

- **Sizes of whole lists are no longer sent from a database that holds several companies.** In 1.0.1 and earlier, when Veytriq asked what the database says about itself, the answer could include the database's own count of the entries in each whole list, which counts every company's entries together. Those counts left this computer only if you had chosen on the connector's page to let sizes leave, rounded to two figures (with the year each list was last written, on MySQL, if you also let ranges leave). From 1.0.2 none are sent when your Veytriq says the database holds several companies. The program does not work this out itself: it acts on what Veytriq says. Nothing changes for a database that holds one company.

- **A list your login may not read is no longer named.** In 1.0.1 and earlier, a link from a list you could read could name the list it pointed at, and on PostgreSQL the database's description of itself (sizes, comments, rules, indexes, views, routines) included lists the login could not read. From 1.0.2 those links and items are left out. On PostgreSQL, a view, routine, rule or comment whose text names such a list is not sent at all. SQL Server and MySQL give a view's or routine's text only to a login you have separately allowed to see it; from 1.0.2 such text is not sent where it reads from a list the login cannot read. A name written there only in a comment, or put together while a routine runs, is not detected.
- **Security updates in Go.** Built with go1.26.12, which fixes three faults in Go's network code that 1.0.1 reaches (GO-2026-7049, GO-2026-7051, GO-2026-7052).

### Newly sent to Veytriq

With the structure of the database (names of lists and details), the program now also says:

- whether each list is a kept list or a saved view (PostgreSQL, MySQL and SQL Server);
- on PostgreSQL, which lists your login may read only in part (a yes or no for each; the details it may not read are not named), and how many lists it may not read at all (a number; they are not named).

No entry is read to say any of this.

### Evidence

- Built with the Go named on `go.mod`'s toolchain line (go1.26.12); `govulncheck` reports no vulnerability reached, with and without `-tags files`.
- Reading only what the login may read, and naming nothing else, was checked against PostgreSQL 17 and MySQL 26.10 holding invented data; SQL Server was checked by unit test only.
- `CHECKSUMS.txt` holds the SHA-256 of the six programs built from this source; `sh reproduce.sh` builds twice and checks against it.
- The certification against public datasets reported for 1.0.1 was not run again for this release.

### Compatibility

No change to settings, the policy format or the link. Supported engines: PostgreSQL, MySQL and SQL Server, as in 1.0.0. **The part that reads Access, Excel, FoxPro and CSV files is unchanged from 1.0.1**, and so is what it sends: the change under Privacy does not apply to it.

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
