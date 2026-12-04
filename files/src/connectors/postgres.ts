import { sourceIdentSchema, type SourceStructure, type ValueType } from "../core/contracts/source";
import { postgresSelf } from "./self";
import pg from "pg";
import type { Driver, LoginFindings, Probe, TenantScope } from "./driver";
import { wallClock } from "./dates";
import type { ReadPlan } from "./plan-types";
import { zoneForSession } from "./zones";

/**
 * The PostgreSQL connector: the data-plane half of the read path. It holds no
 * logic about what may be read. It opens a connection with the customer's own
 * read-only login, binds it to one tenant, runs the one statement it is given
 * under limits, and hands the rows to the masking function.
 */

const types = new pg.TypeOverrides();
types.setTypeParser(20, (value) => Number(value)); // bigint
types.setTypeParser(1700, (value) => Number(value)); // numeric
types.setTypeParser(1082, (value) => value); // date: keep the calendar date, no time zone shift
// timestamp without time zone: the time on the wall in their system. The client library would read it as a
// moment in THIS machine's zone and so move it (midnight on 1 July became 30 June 18:30 UTC east of Greenwich).
// It stays the text the database wrote; midnight, how business systems keep a plain date, is a calendar date.
types.setTypeParser(1114, (value) => wallClock(value));
// timestamptz (1184) stays a moment: it is said in the reading company's time zone as it leaves (dates.ts).

export async function openSource(connectionString: string, connectTimeoutMs = 20_000): Promise<pg.Client> {
  const client = new pg.Client({
    connectionString,
    types,
    application_name: "veytriq-read",
    connectionTimeoutMillis: connectTimeoutMs,
  });
  // A dropped connection must never take the process down; the next read reopens it.
  client.on("error", () => undefined);
  await client.connect();
  // Belt and braces: even a login that could write opens every transaction read-only.
  await client.query("set default_transaction_read_only = on");
  return client;
}

const USER_SCHEMA = "n.nspname not in ('pg_catalog', 'information_schema') and n.nspname !~ '^pg_'";

/**
 * Only the parts (schemas) named for the system, matched without regard to case, as the rest of the read path
 * matches them. Narrowed inside the catalogue statement itself, so what a connection costs follows the size of the
 * system and not of the database it lives in (seen 2026-11-27: 9,833 lists in 110 parts, seven seconds to read
 * them all, to keep the 20 of one part).
 */
const IN_PARTS = (param: number) => `($${param}::text[] is null or lower(n.nspname) = any($${param}::text[]))`;
const partsParam = (schemas?: readonly string[] | null) =>
  schemas?.length ? schemas.map((schema) => schema.toLowerCase()) : null;

const valueType = (category: string, name: string): ValueType => {
  if (name === "uuid") return "uuid";
  if (name === "json" || name === "jsonb") return "json";
  if (name === "bytea") return "binary";
  if (name === "date") return "date";
  if (name === "timestamp" || name === "timestamptz") return "datetime";
  if (category === "B") return "boolean";
  if (category === "N") return "number";
  if (category === "S") return "text";
  return "other";
};

/**
 * Reads the catalogue and nothing else: tables, columns, types and keys the
 * login can see. No row is read and no statistics are touched, so this works
 * identically on an empty, structure-only copy.
 */
export async function readStructure(client: pg.Client, schemas?: readonly string[] | null): Promise<SourceStructure> {
  const ident = (name: string) => sourceIdentSchema.safeParse(name).success;
  const tables = (
    await client.query<{ schema: string; name: string; oid: number }>(
      `select n.nspname as schema, c.relname as name, c.oid::int as oid
       from pg_class c join pg_namespace n on n.oid = c.relnamespace
       where c.relkind in ('r', 'p', 'v', 'm') and ${USER_SCHEMA} and ${IN_PARTS(1)}
         and has_schema_privilege(n.oid, 'USAGE') and has_table_privilege(c.oid, 'SELECT')
       order by 1, 2`,
      [partsParam(schemas)],
    )
  ).rows.filter((table) => ident(table.schema) && ident(table.name));
  const oids = tables.map((table) => table.oid);

  const columns = (
    await client.query<{ oid: number; name: string; native: string; notnull: boolean; cat: string; typname: string }>(
      `select a.attrelid::int as oid, a.attname as name, format_type(a.atttypid, a.atttypmod) as native,
         a.attnotnull as notnull, t.typcategory as cat, t.typname
       from pg_attribute a join pg_type t on t.oid = a.atttypid
       where a.attrelid = any($1::oid[]) and a.attnum > 0 and not a.attisdropped
         and has_column_privilege(a.attrelid, a.attnum, 'SELECT')
       order by a.attrelid, a.attnum`,
      [oids],
    )
  ).rows;

  const constraints = (
    await client.query<{
      oid: number;
      contype: "p" | "f";
      cols: string[];
      ref_schema: string | null;
      ref_table: string | null;
      ref_cols: string[] | null;
    }>(
      `select con.conrelid::int as oid, con.contype,
         (select array_agg(att.attname::text order by k.ord) from unnest(con.conkey) with ordinality k(num, ord)
            join pg_attribute att on att.attrelid = con.conrelid and att.attnum = k.num) as cols,
         fn.nspname::text as ref_schema, fc.relname::text as ref_table,
         (select array_agg(att.attname::text order by k.ord) from unnest(con.confkey) with ordinality k(num, ord)
            join pg_attribute att on att.attrelid = con.confrelid and att.attnum = k.num) as ref_cols
       from pg_constraint con
       left join pg_class fc on fc.oid = con.confrelid
       left join pg_namespace fn on fn.oid = fc.relnamespace
       where con.conrelid = any($1::oid[]) and con.contype in ('p', 'f')
       order by con.conrelid, con.conname`,
      [oids],
    )
  ).rows;

  return {
    engine: "postgresql",
    tables: tables.map((table) => ({
      schema: table.schema,
      name: table.name,
      columns: columns
        .filter((column) => column.oid === table.oid && ident(column.name))
        .map((column) => ({
          name: column.name,
          type: valueType(column.cat, column.typname),
          nativeType: column.native.slice(0, 100),
          nullable: !column.notnull,
        })),
      primaryKey: constraints.find((c) => c.oid === table.oid && c.contype === "p")?.cols ?? [],
      foreignKeys: constraints
        .filter((c) => c.oid === table.oid && c.contype === "f" && c.ref_schema && c.ref_table && c.ref_cols)
        .filter((c) => [...c.cols, c.ref_schema!, c.ref_table!, ...c.ref_cols!].every(ident))
        .map((c) => ({ columns: c.cols, refSchema: c.ref_schema!, refTable: c.ref_table!, refColumns: c.ref_cols! })),
    })),
  };
}

/**
 * The parts of the database the login can read lists in, each with how many: names and counts only, from the
 * catalogue. Asked before anything else is read, so a person can say which part is the system.
 */
export async function listParts(client: pg.Client): Promise<{ name: string; lists: number }[]> {
  return (
    await client.query<{ name: string; lists: number }>(
      `select n.nspname as name, count(*)::int as lists
       from pg_class c join pg_namespace n on n.oid = c.relnamespace
       where c.relkind in ('r', 'p', 'v', 'm') and ${USER_SCHEMA}
         and has_schema_privilege(n.oid, 'USAGE') and has_table_privilege(c.oid, 'SELECT')
       group by n.nspname order by 2 desc, 1`,
    )
  ).rows.filter((part) => sourceIdentSchema.safeParse(part.name).success);
}

/**
 * Checks what the login is able to do, from the catalogue. It never attempts a write.
 *
 * Whether the login could WRITE is always asked of the whole database, whatever part was chosen: a login that can
 * change any list there can change the customer's system. That is one pass with a few privilege checks per list
 * (about 60 ms over 9,800 lists here), and only two counts come back. What is said per list (which ones the
 * database itself keeps no row policy on, and how many can be read) is about what will be read, so it is the
 * chosen parts only.
 */
export async function inspectLogin(client: pg.Client, schemas?: readonly string[] | null): Promise<LoginFindings> {
  const role = (
    await client.query<{
      rolsuper: boolean;
      rolbypassrls: boolean;
      rolcreaterole: boolean;
      rolcreatedb: boolean;
      replica: boolean;
      version: string;
      db_create: boolean;
      schema_create: boolean;
    }>(
      `select r.rolsuper, r.rolbypassrls, r.rolcreaterole, r.rolcreatedb, pg_is_in_recovery() as replica,
         current_setting('server_version') as version,
         has_database_privilege(current_database(), 'CREATE') as db_create,
         exists (select 1 from pg_namespace n where ${USER_SCHEMA} and has_schema_privilege(n.oid, 'CREATE')) as schema_create
       from pg_roles r where r.rolname = current_user`,
    )
  ).rows[0]!;
  // Over the whole database, as before: the same lists (every readable one) and the same rights are counted.
  const rights = (
    await client.query<{ writable: number; owned: number }>(
      `select count(*) filter (where has_table_privilege(c.oid, 'INSERT') or has_table_privilege(c.oid, 'UPDATE')
                 or has_table_privilege(c.oid, 'DELETE') or has_table_privilege(c.oid, 'TRUNCATE'))::int as writable,
              count(*) filter (where pg_get_userbyid(c.relowner) = current_user)::int as owned
       from pg_class c join pg_namespace n on n.oid = c.relnamespace
       where c.relkind in ('r', 'p') and ${USER_SCHEMA}
         and has_schema_privilege(n.oid, 'USAGE') and has_table_privilege(c.oid, 'SELECT')`,
    )
  ).rows[0]!;
  const tables = (
    await client.query<{ name: string; rls: boolean }>(
      `select n.nspname || '.' || c.relname as name, c.relrowsecurity as rls
       from pg_class c join pg_namespace n on n.oid = c.relnamespace
       where c.relkind in ('r', 'p') and ${USER_SCHEMA} and ${IN_PARTS(1)}
         and has_schema_privilege(n.oid, 'USAGE') and has_table_privilege(c.oid, 'SELECT')
       order by 1`,
      [partsParam(schemas)],
    )
  ).rows;
  const writableTables = rights.writable;
  const ownedTables = rights.owned;
  const canCreate = role.db_create || role.schema_create || role.rolcreatedb;
  return {
    superuser: role.rolsuper,
    bypassRls: role.rolbypassrls,
    createRole: role.rolcreaterole,
    canCreate,
    writableTables,
    ownedTables,
    readableTables: tables.length,
    tablesWithoutRowSecurity: tables.filter((t) => !t.rls).map((t) => t.name),
    replica: role.replica,
    serverVersion: role.version,
    canWrite: role.rolsuper || role.rolcreaterole || canCreate || writableTables > 0 || ownedTables > 0,
  };
}

export { zoneForSession };

/**
 * Steps 4 and 5 of the guarded read path: runs the one compiled statement in a
 * read-only transaction bound to one tenant, with a statement timeout. The
 * tenant value is set here, from the binding, and nowhere else. With the company's time zone, the
 * transaction reads dates in it (set for this transaction only, so nothing is left on the connection).
 */
export async function runPlan(
  client: pg.Client,
  scope: TenantScope,
  plan: ReadPlan,
): Promise<unknown[][]> {
  const values = [...plan.params];
  if (plan.scopeParam !== null) values[plan.scopeParam - 1] = scope.scopeValue;
  const zone = zoneForSession(scope.timeZone);
  await client.query("begin transaction read only");
  try {
    if (zone) await client.query("select set_config('TimeZone', $1, true)", [zone]);
    await client.query(`set local statement_timeout = ${Math.max(1, Math.floor(plan.timeoutMs))}`);
    if (scope.level === "B") await client.query("select set_config($1, $2, true)", [scope.setting, scope.scopeValue]);
    return (await client.query({ text: plan.text, values, rowMode: "array" })).rows as unknown[][];
  } finally {
    await client.query("rollback").catch(() => undefined);
  }
}

/** GRD-015: after a transaction ends, nothing of its tenant scope may remain on the connection. */
export async function scopeLeftBehind(client: pg.Client, setting: string): Promise<string | null> {
  const value = (await client.query<{ v: string | null }>("select current_setting($1, true) as v", [setting])).rows[0]!
    .v;
  return value ? value : null;
}

/** The PostgreSQL implementation of the driver contract, over one open connection. */
export function pgDriver(client: pg.Client): Driver {
  return {
    engine: "postgresql",
    end: () => client.end(),
    ping: async () => void (await client.query("select 1")),
    readStructure: (schemas) => readStructure(client, schemas),
    listParts: () => listParts(client),
    async readSelf(schemas) {
      // One read-only transaction, each statement under a time limit.
      await client.query("begin transaction read only");
      try {
        await client.query("set local statement_timeout = 15000");
        // Each statement behind its own savepoint: a part the login may not see leaves the rest readable.
        return await postgresSelf(async (text, values) => {
          await client.query("savepoint self_part");
          try {
            const rows = (await client.query(text, values as unknown[])).rows;
            await client.query("release savepoint self_part");
            return rows;
          } catch (error) {
            await client.query("rollback to savepoint self_part").catch(() => undefined);
            throw error;
          }
        }, schemas);
      } finally {
        await client.query("rollback").catch(() => undefined);
      }
    },
    inspectLogin: (schemas) => inspectLogin(client, schemas),
    // The scope may carry the reading company's time zone (read.ts knows it); see runPlan.
    runPlan: (scope, plan) => runPlan(client, scope, plan),
    scopeLeftBehind: (setting) => scopeLeftBehind(client, setting),
    async probe(scope: TenantScope, timeoutMs: number, probes: Probe[]): Promise<number[]> {
      const counts: number[] = [];
      await client.query("begin transaction read only");
      try {
        await client.query(`set local statement_timeout = ${Math.max(1, Math.floor(timeoutMs))}`);
        if (scope.level === "B")
          await client.query("select set_config($1, $2, true)", [scope.setting, scope.scopeValue]);
        for (const probe of probes) {
          const quoted = [probe.schema, probe.table, probe.column].map((name) => `"${name.replace(/"/g, '""')}"`);
          const { rows } = await client.query<{ n: number }>(
            `select count(*)::float8 as n from ${quoted[0]}.${quoted[1]} where ${quoted[2]}::text ${probe.op === "eq" ? "=" : "<>"} $1`,
            [probe.value],
          );
          counts.push(Number(rows[0]!.n));
        }
      } finally {
        await client.query("rollback").catch(() => undefined);
      }
      return counts;
    },
  };
}

/**
 * One dedicated connection per tenant and source, never pooled across tenants
 * (technical design 4.2, change 4). Work on a connection is serialised, and a
 * per-source cap bounds how many statements run at once.
 */
export class TenantConnections {
  private readonly slots = new Map<
    string,
    { client: Promise<Driver>; tail: Promise<unknown>; busy: number; idle?: ReturnType<typeof setTimeout> }
  >();
  /**
   * A connection nobody has used for this long is closed, so a provider with many companies never holds one
   * open per company against a customer's system (found 2026-11-25: 80 idle connections, one per test company,
   * left none for anyone else). The next read opens a fresh one.
   */
  constructor(private readonly idleMs = Number(process.env.SOURCE_IDLE_CLOSE_MS ?? 30_000)) {}
  private readonly running = new Map<string, { active: number; waiting: (() => void)[] }>();

  async use<T>(
    source: string,
    tenant: string,
    cap: number,
    open: () => Promise<Driver>,
    work: (client: Driver) => Promise<T>,
  ): Promise<T> {
    const key = `${source}:${tenant}`;
    const gate = this.running.get(source) ?? { active: 0, waiting: [] };
    this.running.set(source, gate);
    if (gate.active >= Math.max(1, cap)) await new Promise<void>((resolve) => gate.waiting.push(resolve));
    else gate.active += 1;

    let slot = this.slots.get(key);
    if (!slot) {
      slot = { client: open(), tail: Promise.resolve(), busy: 0 };
      this.slots.set(key, slot);
    }
    const current = slot;
    current.busy += 1;
    if (current.idle) clearTimeout(current.idle);
    current.idle = undefined;
    const run = current.tail.then(async () => work(await current.client));
    current.tail = run.catch(() => undefined);
    try {
      return await run;
    } catch (error) {
      // A connection that failed is not reused: the next read opens a fresh one.
      if (this.slots.get(key) === current) await this.drop(source, tenant);
      throw error;
    } finally {
      current.busy -= 1;
      if (current.busy === 0 && this.slots.get(key) === current && this.idleMs > 0) {
        current.idle = setTimeout(() => {
          if (current.busy === 0 && this.slots.get(key) === current) void this.drop(source, tenant);
        }, this.idleMs);
        current.idle.unref?.();
      }
      const next = gate.waiting.shift();
      if (next) next();
      else gate.active -= 1;
    }
  }

  async drop(source: string, tenant?: string): Promise<void> {
    for (const [key, slot] of [...this.slots]) {
      if (tenant ? key === `${source}:${tenant}` : key.startsWith(`${source}:`)) {
        this.slots.delete(key);
        if (slot.idle) clearTimeout(slot.idle);
        await slot.client.then((client) => client.end()).catch(() => undefined);
      }
    }
  }

  async closeAll(): Promise<void> {
    const slots = [...this.slots.values()];
    for (const slot of slots) if (slot.idle) clearTimeout(slot.idle);
    this.slots.clear();
    await Promise.all(slots.map((slot) => slot.client.then((client) => client.end()).catch(() => undefined)));
  }
}
