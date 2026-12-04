import { sourceIdentSchema, type SourceStructure, type ValueType } from "../core/contracts/source";
import { sqlServerSelf } from "./self";
import sql from "mssql";
import { wallClockOfUtc } from "./dates";
import type { DatabasePart, Driver, LoginFindings, Probe, TenantScope } from "./driver";
import type { ReadPlan } from "./plan-types";
import { windowsZone } from "./zones";

/**
 * The SQL Server connector: the same contract as the PostgreSQL one. It opens
 * one connection with the customer's own read-only login, binds it to one
 * tenant, runs the one statement it is given under a time limit, and returns
 * rows. It holds no logic about what may be read.
 *
 * Binding levels on SQL Server:
 *  A. a login per tenant;
 *  B. one login, and the database's own security policy reads the tenant from
 *     SESSION_CONTEXT. The value is set for one statement and cleared after it;
 *  C. Veytriq's filter alone, never permitted for health data.
 */

/** Accepts `sqlserver://user:password@host:1433/database?encrypt=true` or an ADO-style connection string. */
function configOf(connectionString: string, connectTimeoutMs: number): sql.config {
  let config: sql.config;
  if (/^(sqlserver|mssql):\/\//i.test(connectionString)) {
    const url = new URL(connectionString);
    const flag = (name: string, fallback: boolean) => {
      const value = url.searchParams.get(name);
      return value === null ? fallback : value.toLowerCase() !== "false";
    };
    config = {
      server: url.hostname,
      port: url.port ? Number(url.port) : 1433,
      database: decodeURIComponent(url.pathname.replace(/^\//, "")) || undefined,
      user: decodeURIComponent(url.username),
      password: decodeURIComponent(url.password),
      options: {
        encrypt: flag("encrypt", true),
        trustServerCertificate: flag("trustServerCertificate", false),
        ...(url.searchParams.get("instanceName") ? { instanceName: url.searchParams.get("instanceName")! } : {}),
      },
    };
  } else {
    config = sql.ConnectionPool.parseConnectionString(connectionString) as sql.config;
  }
  return {
    ...config,
    connectionTimeout: connectTimeoutMs,
    // The real limit is applied per statement, from the plan; this is only a backstop.
    requestTimeout: 120_000,
    // Exactly one connection: a tenant's connection is never shared or pooled across tenants.
    pool: { max: 1, min: 0, idleTimeoutMillis: 300_000 },
    options: {
      ...config.options,
      appName: "veytriq-read",
      useUTC: true,
      // On an availability group this routes to a readable secondary where there is one.
      readOnlyIntent: true,
    },
  };
}

const quote = (name: string) => `[${name.replace(/]/g, "]]")}]`;

/**
 * Only the parts (schemas) named for the system, in the catalogue statement itself, each name a parameter and
 * matched without regard to case. Expects the schema joined as `s`. Nothing named: every part.
 */
export function inParts(schemas?: readonly string[] | null): { sql: string; inputs: Record<string, string> } {
  if (!schemas?.length) return { sql: "", inputs: {} };
  const inputs = Object.fromEntries(schemas.map((schema, i) => [`part${i}`, schema.toLowerCase()]));
  return { sql: `and lower(s.name) in (${Object.keys(inputs).map((name) => `@${name}`).join(", ")})`, inputs };
}

const valueType = (name: string): ValueType => {
  switch (name) {
    case "uniqueidentifier":
      return "uuid";
    case "bit":
      return "boolean";
    case "date":
      return "date";
    case "datetime":
    case "datetime2":
    case "smalldatetime":
    case "datetimeoffset":
      return "datetime";
    case "tinyint":
    case "smallint":
    case "int":
    case "bigint":
    case "decimal":
    case "numeric":
    case "money":
    case "smallmoney":
    case "float":
    case "real":
      return "number";
    case "char":
    case "varchar":
    case "nchar":
    case "nvarchar":
    case "text":
    case "ntext":
    case "sysname":
      return "text";
    case "binary":
    case "varbinary":
    case "image":
    case "timestamp":
      return "binary";
    default:
      return "other";
  }
};

/**
 * Values as the rest of the read path expects them: dates as text, whole-number text as numbers.
 * The client is told to fill a date's UTC parts with the time as the server wrote it, so a date, datetime or
 * datetime2 is read back from those parts and never moved. A datetimeoffset is a true moment and stays one.
 */
function plain(value: unknown, big: boolean, moment: boolean): unknown {
  if (value instanceof Date) return moment ? value : wallClockOfUtc(value);
  if (big && typeof value === "string" && /^-?\d+$/.test(value)) return Number(value);
  return value;
}

export async function openSqlServer(connectionString: string, connectTimeoutMs = 20_000): Promise<Driver> {
  const pool = new sql.ConnectionPool(configOf(connectionString, connectTimeoutMs));
  // A dropped connection must never take the process down; the next read reopens it.
  pool.on("error", () => undefined);
  await pool.connect();

  /** Runs one statement and gives up at the time limit, cancelling it in the database. */
  const run = async (request: sql.Request, text: string, timeoutMs: number) => {
    let timedOut = false;
    const timer = setTimeout(
      () => {
        timedOut = true;
        request.cancel();
      },
      Math.max(1, timeoutMs),
    );
    try {
      return await request.query(text);
    } catch (error) {
      if (timedOut) throw Object.assign(new Error("statement timed out"), { code: "VQ_TIMEOUT" });
      throw error;
    } finally {
      clearTimeout(timer);
    }
  };

  /**
   * Runs work inside one transaction, so every statement uses the same
   * connection, with the tenant set for the database's own policies at level B
   * and cleared again before the connection is used for anything else.
   */
  const scoped = async <T>(scope: TenantScope, timeoutMs: number, work: (tx: sql.Transaction) => Promise<T>) => {
    const tx = new sql.Transaction(pool);
    await tx.begin(sql.ISOLATION_LEVEL.READ_COMMITTED);
    const context = (value: string | null) =>
      run(
        new sql.Request(tx).input("k", sql.NVarChar(128), scope.setting).input("v", sql.NVarChar(200), value),
        "exec sp_set_session_context @key = @k, @value = @v",
        timeoutMs,
      );
    try {
      // A reader that waits on a writer's lock gives up rather than queueing behind production work.
      await run(new sql.Request(tx), `set lock_timeout ${Math.max(1, Math.floor(timeoutMs))}`, timeoutMs);
      if (scope.level === "B") await context(scope.scopeValue);
      return await work(tx);
    } finally {
      if (scope.level === "B") await context(null).catch(() => undefined);
      await tx.rollback().catch(() => undefined);
    }
  };

  const rows = async <T>(text: string, inputs: Record<string, unknown> = {}): Promise<T[]> => {
    const request = pool.request();
    for (const [name, value] of Object.entries(inputs)) request.input(name, value);
    return (await run(request, text, 30_000)).recordset as unknown as T[];
  };

  return {
    engine: "sqlserver",
    end: () => pool.close(),
    ping: async () => void (await rows("select 1 as ok")),

    async runPlan(scope: TenantScope, plan: ReadPlan): Promise<unknown[][]> {
      return scoped(scope, plan.timeoutMs, async (tx) => {
        const request = new sql.Request(tx);
        request.arrayRowMode = true;
        // The tenant value and the company's time zone (by the name SQL Server knows it) come from the scope only.
        plan.params.forEach((value, i) =>
          request.input(
            `p${i + 1}`,
            plan.scopeParam === i + 1 ? scope.scopeValue : plan.zoneParam === i + 1 ? windowsZone(scope.timeZone) : value,
          ),
        );
        const result = await run(request, plan.text, plan.timeoutMs);
        const columns = (result as unknown as { columns?: { type?: unknown }[][] }).columns?.[0] ?? [];
        const big = columns.map((column) => column?.type === sql.BigInt);
        const moment = columns.map((column) => column?.type === sql.DateTimeOffset);
        return (result.recordset as unknown as unknown[][]).map((row) =>
          row.map((value, i) => plain(value, big[i] ?? false, moment[i] ?? false)),
        );
      });
    },

    async scopeLeftBehind(setting: string): Promise<string | null> {
      const [row] = await rows<{ v: string | null }>("select cast(session_context(@k) as nvarchar(200)) as v", {
        k: setting,
      });
      return row?.v ? row.v : null;
    },

    async probe(scope: TenantScope, timeoutMs: number, probes: Probe[]): Promise<number[]> {
      return scoped(scope, timeoutMs, async (tx) => {
        const counts: number[] = [];
        for (const probe of probes) {
          const request = new sql.Request(tx).input("v", sql.NVarChar(400), probe.value);
          const result = await run(
            request,
            `select count_big(*) as n from ${quote(probe.schema)}.${quote(probe.table)}
             where cast(${quote(probe.column)} as nvarchar(400)) ${probe.op === "eq" ? "=" : "<>"} @v`,
            timeoutMs,
          );
          counts.push(Number((result.recordset[0] as { n: number | string }).n));
        }
        return counts;
      });
    },

    /** What the system says of itself (self.ts), from the catalogue, each part under the usual time limit. */
    readSelf: () => sqlServerSelf((text) => rows(text)),

    /** Reads the catalogue and nothing else: tables, columns, types and keys the login can see. */
    async readStructure(schemas?: readonly string[] | null): Promise<SourceStructure> {
      const ident = (name: string) => sourceIdentSchema.safeParse(name).success;
      const only = inParts(schemas);
      const tables = (
        await rows<{ schema: string; name: string; id: number }>(
          `select s.name as [schema], o.name as name, o.object_id as id
           from sys.objects o join sys.schemas s on s.schema_id = o.schema_id
           where o.type in ('U', 'V') and o.is_ms_shipped = 0 ${only.sql}
             and has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'SELECT') = 1
           order by s.name, o.name`,
          only.inputs,
        )
      ).filter((table) => ident(table.schema) && ident(table.name));
      const known = new Set(tables.map((table) => table.id));

      const columns = (
        await rows<{ id: number; name: string; type: string; native: string; nullable: boolean }>(
          `select c.object_id as id, c.name as name, bt.name as [type],
                  t.name + case when bt.name in ('varchar', 'nvarchar', 'char', 'nchar', 'varbinary')
                    then '(' + case when c.max_length = -1 then 'max' else cast(c.max_length as varchar(10)) end + ')'
                    else '' end as native,
                  c.is_nullable as nullable
           from sys.columns c
           join sys.objects o on o.object_id = c.object_id
           join sys.schemas s on s.schema_id = o.schema_id
           join sys.types t on t.user_type_id = c.user_type_id
           join sys.types bt on bt.user_type_id = t.system_type_id
           where o.type in ('U', 'V') and o.is_ms_shipped = 0 ${only.sql}
             and has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'SELECT', c.name, 'COLUMN') = 1
           order by c.object_id, c.column_id`,
          only.inputs,
        )
      ).filter((column) => known.has(column.id));

      const primary = await rows<{ id: number; name: string }>(
        `select i.object_id as id, c.name as name
         from sys.indexes i
         join sys.index_columns ic on ic.object_id = i.object_id and ic.index_id = i.index_id
         join sys.columns c on c.object_id = ic.object_id and c.column_id = ic.column_id
         join sys.objects o on o.object_id = i.object_id
         join sys.schemas s on s.schema_id = o.schema_id
         where i.is_primary_key = 1 ${only.sql} order by i.object_id, ic.key_ordinal`,
        only.inputs,
      );
      const foreign = await rows<{
        fk: number;
        id: number;
        col: string;
        ref_schema: string;
        ref_table: string;
        ref_col: string;
      }>(
        `select fk.object_id as fk, fk.parent_object_id as id, pc.name as col,
                rs.name as ref_schema, ro.name as ref_table, rc.name as ref_col
         from sys.foreign_keys fk
         join sys.foreign_key_columns k on k.constraint_object_id = fk.object_id
         join sys.columns pc on pc.object_id = k.parent_object_id and pc.column_id = k.parent_column_id
         join sys.columns rc on rc.object_id = k.referenced_object_id and rc.column_id = k.referenced_column_id
         join sys.objects ro on ro.object_id = fk.referenced_object_id
         join sys.schemas rs on rs.schema_id = ro.schema_id
         join sys.objects o on o.object_id = fk.parent_object_id
         join sys.schemas s on s.schema_id = o.schema_id
         where 1 = 1 ${only.sql}
         order by fk.object_id, k.constraint_column_id`,
        only.inputs,
      );

      return {
        engine: "sqlserver",
        tables: tables.map((table) => {
          const keys = new Map<number, typeof foreign>();
          for (const row of foreign.filter((f) => f.id === table.id))
            keys.set(row.fk, [...(keys.get(row.fk) ?? []), row]);
          return {
            schema: table.schema,
            name: table.name,
            columns: columns
              .filter((column) => column.id === table.id && ident(column.name))
              .map((column) => ({
                name: column.name,
                type: valueType(column.type),
                nativeType: column.native.slice(0, 100),
                nullable: Boolean(column.nullable),
              })),
            primaryKey: primary.filter((p) => p.id === table.id).map((p) => p.name),
            foreignKeys: [...keys.values()]
              .filter((parts) => parts.every((p) => [p.col, p.ref_schema, p.ref_table, p.ref_col].every(ident)))
              .map((parts) => ({
                columns: parts.map((p) => p.col),
                refSchema: parts[0]!.ref_schema,
                refTable: parts[0]!.ref_table,
                refColumns: parts.map((p) => p.ref_col),
              })),
          };
        }),
      };
    },

    /** The parts (schemas) the login can read lists in, each with how many: names and counts only. */
    async listParts(): Promise<DatabasePart[]> {
      return (
        await rows<{ name: string; lists: number }>(
          `select s.name as name, count(*) as lists
           from sys.objects o join sys.schemas s on s.schema_id = o.schema_id
           where o.type in ('U', 'V') and o.is_ms_shipped = 0
             and has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'SELECT') = 1
           group by s.name order by count(*) desc, s.name`,
        )
      )
        .map((part) => ({ name: part.name, lists: Number(part.lists) }))
        .filter((part) => sourceIdentSchema.safeParse(part.name).success);
    },

    /**
     * Checks what the login is able to do, from the catalogue. It never attempts a write. Whether it could write is
     * asked of the whole database; with `schemas`, what is said list by list is said of those parts only.
     */
    async inspectLogin(schemas?: readonly string[] | null): Promise<LoginFindings> {
      const [role] = await rows<{
        sysadmin: number | null;
        owner: number | null;
        create_table: number | null;
        alter_role: number | null;
        alter_policy: number | null;
        updateability: string;
        version: string;
      }>(
        `select is_srvrolemember('sysadmin') as sysadmin, is_member('db_owner') as owner,
                has_perms_by_name(db_name(), 'DATABASE', 'CREATE TABLE') as create_table,
                has_perms_by_name(db_name(), 'DATABASE', 'ALTER ANY ROLE') as alter_role,
                has_perms_by_name(db_name(), 'DATABASE', 'ALTER ANY SECURITY POLICY') as alter_policy,
                cast(databasepropertyex(db_name(), 'Updateability') as nvarchar(20)) as updateability,
                cast(serverproperty('ProductVersion') as nvarchar(40)) as version`,
      );
      // Whether the login could write: over the whole database, whatever part was chosen, counts only.
      const [rights] = await rows<{ writable: number; alterable: number }>(
        `select coalesce(sum(case when has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'INSERT') = 1
                       or has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'UPDATE') = 1
                       or has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'DELETE') = 1
                     then 1 else 0 end), 0) as writable,
                coalesce(sum(case when has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'ALTER') = 1
                     then 1 else 0 end), 0) as alterable
         from sys.objects o join sys.schemas s on s.schema_id = o.schema_id
         where o.type = 'U' and o.is_ms_shipped = 0
           and has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'SELECT') = 1`,
      );
      // What is said list by list is about what will be read: the chosen parts only.
      const only = inParts(schemas);
      const tables = await rows<{ name: string; rls: number }>(
        `select s.name + '.' + o.name as name,
                case when exists (select 1 from sys.security_predicates p
                                  join sys.security_policies sp on sp.object_id = p.object_id
                                  where p.target_object_id = o.object_id and sp.is_enabled = 1)
                     then 1 else 0 end as rls
         from sys.objects o join sys.schemas s on s.schema_id = o.schema_id
         where o.type = 'U' and o.is_ms_shipped = 0 ${only.sql}
           and has_perms_by_name(quotename(s.name) + '.' + quotename(o.name), 'OBJECT', 'SELECT') = 1
         order by 1`,
        only.inputs,
      );
      const superuser = role?.sysadmin === 1 || role?.owner === 1;
      const canCreate = role?.create_table === 1;
      const createRole = role?.alter_role === 1;
      const writableTables = Number(rights?.writable ?? 0);
      const ownedTables = Number(rights?.alterable ?? 0);
      return {
        superuser,
        // Someone who can alter the security policy can switch the database's own tenant boundary off.
        bypassRls: role?.alter_policy === 1,
        createRole,
        canCreate,
        writableTables,
        ownedTables,
        readableTables: tables.length,
        tablesWithoutRowSecurity: tables.filter((t) => t.rls !== 1).map((t) => t.name),
        replica: role?.updateability === "READ_ONLY",
        serverVersion: role?.version ?? "unknown",
        canWrite: superuser || createRole || canCreate || writableTables > 0 || ownedTables > 0,
      };
    },
  };
}
