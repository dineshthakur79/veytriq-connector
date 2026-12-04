# Public datasets for certifying the door

`certify_test.go` reads these public sample databases through the door, on real engines, and sets every figure
beside what the database itself says. None of them was used to tune Veytriq. The datasets are not kept in this
repository: `.github/workflows/certify.yml` downloads each one, checks its SHA-256 against the value below, and
loads it. A file whose sum differs is not loaded and the run fails.

| Engine | Dataset | Source (pinned) | Licence | SHA-256 |
|---|---|---|---|---|
| PostgreSQL 17 | Pagila, schema | https://raw.githubusercontent.com/devrimgunduz/pagila/23f7fe7a1e9f5772f85fc14f530583ffa258c6d2/pagila-schema.sql | PostgreSQL Licence ([LICENSE.txt](https://github.com/devrimgunduz/pagila/blob/23f7fe7a1e9f5772f85fc14f530583ffa258c6d2/LICENSE.txt)) | `18de72ae8669a0099b47be6d54b60ca5334114f38db65bf21ae82b0fc752d1ad` |
| PostgreSQL 17 | Pagila, data | https://raw.githubusercontent.com/devrimgunduz/pagila/23f7fe7a1e9f5772f85fc14f530583ffa258c6d2/pagila-data.sql | PostgreSQL Licence | `2ca58493e45c01e0978ddf9a9e4796ef3acd3290ac0093b91a6d4e7b6b80d625` |
| MySQL 8.4 | Sakila 1.5 (schema and data) | https://downloads.mysql.com/docs/sakila-db.zip (linked from https://dev.mysql.com/doc/index-other.html) | New BSD licence, in the header of `sakila-schema.sql` | `1374949903c68593e809f369b2de754644f9fd53f8cc13006fe47007c5142821` |
| SQL Server 2022 | Chinook 1.4.5 | https://raw.githubusercontent.com/lerocha/chinook-database/7f67772503d71ba90f19283c38e93923addb43fa/ChinookDatabase/DataSources/Chinook_SqlServer.sql | MIT ([LICENSE.md](https://github.com/lerocha/chinook-database/blob/7f67772503d71ba90f19283c38e93923addb43fa/LICENSE.md)) | `5ea75c9e925ead917d3fabea6ed3cc8c1ff1d036b61e915c94631aafa2b0802b` |

Notes on the choices:

- Pagila is pinned to commit `23f7fe7` (July 2026), the last before the project's own files began to need
  PostgreSQL 18 (`uuidv7()`) and the `vector` extension. Its data file was dumped from PostgreSQL 17.
- Sakila is published by Oracle at one address with no version in it. When Oracle republishes the archive its sum
  changes and the run stops; check the new archive and update the sum here and in the workflow together.
- Chinook and Pagila are pinned by commit, so their sums do not change.

What each dataset gives the check, and which of its lists the test uses for each part:

| | Pagila | Sakila | Chinook |
|---|---|---|---|
| Lists (tables, views, a materialized view, partitions) | 78 | 23 | 11 |
| List not approved | `staff` | `store` | `Employee` |
| Detail withheld | `customer.email` | `customer.email` | `Customer.Email` |
| Grouped for the minimum group size | `film` by `length` | `film` by `length` | `Track` by `AlbumId` |
| Big list for the row cap and the time limit | `rental` | `rental` | `PlaylistTrack` |
| Awkward kinds in the data | numeric, timestamptz, date, boolean, arrays, enums, tsvector, jsonb, empty values | decimal, datetime, timestamp, year, enum, set, blob, geometry, tinyint(1), empty values | numeric, datetime, text beyond ASCII (nvarchar), empty values |

Kinds a dataset does not hold (uuid, binary, bit, money, zoned moments, text beyond ASCII where missing) are made
in the database from values sent and read back through the door in the same run.
