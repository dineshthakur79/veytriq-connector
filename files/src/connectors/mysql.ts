import { sourceIdentSchema, type SourceStructure, type ValueType } from "../core/contracts/source";
import { mySqlSelf } from "./self";
import mysql from "mysql2/promise";
import { wallClock, wallClockOfUtc } from "./dates";
import type { DatabasePart, Driver, LoginFindings, Probe, TenantScope } from "./driver";
import type { ReadPlan } from "./plan-types";
import { offsetOf, zoneForSession } from "./zones";

/**
 * The MySQL connector (and MariaDB, which speaks the same language): the same contract as the PostgreSQL and
 * SQL Server ones. It opens one connection with the customer's own read-only login, runs the one statement it
 * is given in a read-only transaction under a time limit, and returns rows. It holds no logic about what may
 * be read.
 *
 * What MySQL calls a database is what the others call a schema: the lists of the one database the login was
 * pointed at are the system.
 *
 * MySQL has no policies of its own that keep one company's rows from another's, so a system that holds several
 * companies is kept apart by a login per company (level A) or by Veytriq's own filter (level C). Level B, where
 * the database itself reads the company from the session, does not exist here and is refused.
 */

const valueType = (name: string): ValueType => {
  switch (name) {
    case "date":
      return "date";
    case "datetime":
    case "timestamp":
      return "datetime";
    case "tinyint":
    case "smallint":
    case "mediumint":
    case "int":
    case "bigint":
    case "decimal":
    case "float":
    case "double":
    case "year":
      return "number";
    case "char":
    case "varchar":
    case "tinytext":
    case "text":
    case "mediumtext":
    case "longtext":
    case "enum":
    case "set":
      return "text";
    case "json":
      return "json";
    case "bit":
      return "boolean";
    case "binary":
    case "varbinary":
    case "tinyblob":
    case "blob":
    case "mediumblob":
    case "longblob":
      return "binary";
    default:
      return "other";
  }
};

/**
 * A statement is written with its values named `:p1`, `:p2` and so on, some of them more than once. MySQL takes
 * values by position only, so they are laid out here in the order the statement uses them.
 */
export function positional(text: string, values: unknown[]): { text: string; values: unknown[] } {
  const ordered: unknown[] = [];
  const rewritten = text.replace(/:p(\d+)\b/g, (_, n: string) => {
    ordered.push(values[Number(n) - 1] ?? null);
    return "?";
  });
  return { text: rewritten, values: ordered };
}

const quote = (name: string) => `\`${name.replace(/`/g, "``")}\``;

/** Accepts `mysql://user:password@host:3306/database`. */
function configOf(connectionString: string, connectTimeoutMs: number): mysql.ConnectionOptions {
  const url = new URL(connectionString);
  const flag = (name: string, fallback: boolean) => {
    const value = url.searchParams.get(name);
    return value === null ? fallback : value.toLowerCase() !== "false";
  };
  return {
    host: url.hostname,
    port: url.port ? Number(url.port) : 3306,
    database: decodeURIComponent(url.pathname.replace(/^\//, "")) || undefined,
    user: decodeURIComponent(url.username),
    password: decodeURIComponent(url.password),
    connectTimeout: connectTimeoutMs,
    // Values as the rest of the read path expects them.
    decimalNumbers: true,
    supportBigNumbers: true,
    bigNumberStrings: false,
    // DATE, DATETIME and TIMESTAMP all arrive as the text the server wrote: none of them carries a zone, so
    // none is ever turned into a moment on this machine (dates.ts).
    dateStrings: true,
    timezone: "Z",
    multipleStatements: false,
    ...(flag("encrypt", true) ? { ssl: { rejectUnauthorized: !flag("trustServerCertificate", false) } } : {}),
  };
}

/** The server's own codes for DATE, DATETIME, TIMESTAMP and their newer forms. */
const DATE_TYPES = new Set([7, 10, 12, 14, 17, 18]);

/** Values as the rest of the read path expects them: a date as its calendar date, a yes/no bit as true or false. */
function plain(value: unknown, dated: boolean): unknown {
  // A zero date is how MySQL writes "none".
  if (dated && typeof value === "string") return /^0000-00-00/.test(value) ? null : wallClock(value);
  if (value instanceof Date) return wallClockOfUtc(value);
  if (typeof value === "bigint") return Number(value);
  if (Buffer.isBuffer(value) && value.length === 1) return value[0] === 1;
  return value;
}

export async function openMySql(connectionString: string, connectTimeoutMs = 20_000): Promise<Driver> {
  const connection = await mysql.createConnection(configOf(connectionString, connectTimeoutMs));
  // A dropped connection must never take the process down; the next read reopens it.
  connection.on("error", () => undefined);
  // Belt and braces: even a login that could write opens every transaction read-only.
  await connection.query("set session transaction read only");

  const rows = async <T>(text: string, values: unknown[] = []): Promise<T[]> =>
    (await connection.query({ sql: text, values, timeout: 30_000 }))[0] as unknown as T[];

  /** Runs work in one read-only transaction with a limit on how long any statement in it may take. */
  const limited = async <T>(scope: TenantScope, timeoutMs: number, work: () => Promise<T>): Promise<T> => {
    if (scope.level === "B")
      throw Object.assign(new Error("MySQL has no policies of its own to keep companies apart"), {
        code: "VQ_UNSUPPORTED",
      });
    const limit = Math.max(1, Math.floor(timeoutMs));
    await connection.query("start transaction read only");
    try {
      // MySQL's own limit on a reading statement. MariaDB names it differently and counts in seconds.
      await connection
        .query(`set session max_execution_time = ${limit}`)
        .catch(() => connection.query(`set session max_statement_time = ${Math.max(1, Math.ceil(limit / 1000))}`))
        .catch(() => undefined);
      return await work();
    } finally {
      await connection.query("rollback").catch(() => undefined);
    }
  };

  return {
    engine: "mysql",
    end: () => connection.end(),
    ping: async () => void (await rows("select 1 as ok")),

    async runPlan(scope: TenantScope, plan: ReadPlan): Promise<unknown[][]> {
      const values = [...plan.params];
      if (plan.scopeParam !== null) values[plan.scopeParam - 1] = scope.scopeValue;
      const statement = positional(plan.text, values);
      return limited(scope, plan.timeoutMs, async () => {
        // The company's zone for this read: by name where the server has its zone lists, else by its offset now.
        // It decides CURDATE() and what a TIMESTAMP reads as; a DATETIME has no zone and is never moved.
        const zone = zoneForSession(scope.timeZone);
        if (zone)
          await connection
            .query("set time_zone = ?", [zone])
            .catch(() => connection.query("set time_zone = ?", [offsetOf(zone, new Date())]));
        try {
          return await readRows();
        } finally {
          if (zone) await connection.query("set time_zone = default").catch(() => undefined);
        }
      });
      async function readRows() {
        const [result, fields] = await connection.query({
          sql: statement.text,
          values: statement.values,
          rowsAsArray: true,
          // A backstop on this side too, a little after the database's own limit.
          timeout: Math.max(1, Math.floor(plan.timeoutMs)) + 2000,
        });
        const dated = ((fields ?? []) as unknown as { type?: number; columnType?: number }[]).map((field) =>
          DATE_TYPES.has(Number(field?.columnType ?? field?.type)),
        );
        return (result as unknown as unknown[][]).map((row) => row.map((value, i) => plain(value, dated[i] ?? false)));
      }
    },

    /** There is nothing a read could leave behind: MySQL holds no company on the connection. */
    async scopeLeftBehind(): Promise<string | null> {
      return null;
    },

    async probe(scope: TenantScope, timeoutMs: number, probes: Probe[]): Promise<number[]> {
      return limited(scope, timeoutMs, async () => {
        const counts: number[] = [];
        for (const probe of probes) {
          const [row] = await rows<{ n: number | string }>(
            `select count(*) as n from ${quote(probe.schema)}.${quote(probe.table)}
             where cast(${quote(probe.column)} as char) ${probe.op === "eq" ? "=" : "<>"} ?`,
            [probe.value],
          );
          counts.push(Number(row?.n ?? 0));
        }
        return counts;
      });
    },

    /** What the system says of itself (self.ts), from the catalogue of the one database it was pointed at. */
    readSelf: () => mySqlSelf((text) => rows(text)),

    /**
     * On MySQL a part is a database, and a connection is made to one: that one is the only part, already narrowed
     * in every catalogue statement below (`table_schema = database()`), whatever else the login could see.
     */
    async listParts(): Promise<DatabasePart[]> {
      const [part] = await rows<{ name: string | null; lists: number | string }>(
        `select database() as name, count(*) as lists from information_schema.tables
         where table_schema = database() and table_type in ('BASE TABLE', 'VIEW')`,
      );
      return part?.name && sourceIdentSchema.safeParse(part.name).success
        ? [{ name: part.name, lists: Number(part.lists) }]
        : [];
    },

    /** Reads the catalogue and nothing else: the lists, details, kinds and keys of the one database it was pointed at. */
    async readStructure(): Promise<SourceStructure> {
      const ident = (name: string) => sourceIdentSchema.safeParse(name).success;
      const tables = (
        await rows<{ schema: string; name: string }>(
          `select table_schema as \`schema\`, table_name as name from information_schema.tables
           where table_schema = database() and table_type in ('BASE TABLE', 'VIEW')
           order by table_schema, table_name`,
        )
      ).filter((table) => ident(table.schema) && ident(table.name));
      const columns = await rows<{ table: string; name: string; type: string; native: string; nullable: string }>(
        `select table_name as \`table\`, column_name as name, data_type as type, column_type as native,
                is_nullable as nullable
         from information_schema.columns where table_schema = database()
         order by table_name, ordinal_position`,
      );
      const keys = await rows<{
        table: string;
        constraint: string;
        col: string;
        ref_schema: string | null;
        ref_table: string | null;
        ref_col: string | null;
      }>(
        `select table_name as \`table\`, constraint_name as \`constraint\`, column_name as col,
                referenced_table_schema as ref_schema, referenced_table_name as ref_table,
                referenced_column_name as ref_col
         from information_schema.key_column_usage where table_schema = database()
         order by table_name, constraint_name, ordinal_position`,
      );
      return {
        engine: "mysql",
        tables: tables.map((table) => {
          const own = keys.filter((key) => key.table === table.name);
          const foreign = new Map<string, typeof own>();
          for (const key of own.filter((k) => k.ref_table))
            foreign.set(key.constraint, [...(foreign.get(key.constraint) ?? []), key]);
          return {
            schema: table.schema,
            name: table.name,
            columns: columns
              .filter((column) => column.table === table.name && ident(column.name))
              .map((column) => ({
                name: column.name,
                // A one-digit whole number is how MySQL keeps a yes/no.
                type: column.native.toLowerCase() === "tinyint(1)" ? "boolean" : valueType(column.type.toLowerCase()),
                nativeType: column.native.slice(0, 100),
                nullable: column.nullable === "YES",
              })),
            primaryKey: own.filter((key) => key.constraint === "PRIMARY").map((key) => key.col),
            foreignKeys: [...foreign.values()]
              .filter((parts) => parts.every((p) => [p.col, p.ref_schema!, p.ref_table!, p.ref_col!].every(ident)))
              .map((parts) => ({
                columns: parts.map((p) => p.col),
                refSchema: parts[0]!.ref_schema!,
                refTable: parts[0]!.ref_table!,
                refColumns: parts.map((p) => p.ref_col!),
              })),
          };
        }),
      };
    },

    /**
     * Checks what the login is able to do, from what the database says it was granted. It never attempts a
     * write. MySQL keeps no ownership of a table, so nothing is counted as owned.
     */
    async inspectLogin(): Promise<LoginFindings> {
      const grants = (await rows<Record<string, string>>("show grants")).map((row) =>
        String(Object.values(row)[0] ?? "").toUpperCase(),
      );
      const [facts] = await rows<{ version: string; read_only: number; db: string | null }>(
        "select version() as version, @@global.read_only as read_only, database() as db",
      );
      const database = (facts?.db ?? "").toUpperCase();
      // A grant covers this database when it is on everything, on this database, or on one of its tables.
      const covers = (grant: string) =>
        / ON \*\.\* /.test(grant) ||
        grant.includes(` ON \`${database}\`.`) ||
        grant.includes(` ON \`${database.replace(/_/g, "\\_")}\`.`);
      const here = grants.filter(covers);
      const has = (words: RegExp) => here.some((grant) => words.test(grant.split(" ON ")[0] ?? ""));
      const everything = has(/\bALL PRIVILEGES\b/);
      const writes = everything || has(/\b(INSERT|UPDATE|DELETE|DROP|ALTER|TRIGGER|REFERENCES|INDEX)\b/);
      const canCreate = everything || has(/\bCREATE( VIEW| ROUTINE| TEMPORARY TABLES)?\b/);
      const createRole = grants.some((grant) => /\b(CREATE USER|CREATE ROLE|GRANT OPTION)\b/.test(grant));
      const superuser = grants.some((grant) => /\b(SUPER|SYSTEM_USER)\b/.test(grant.split(" ON ")[0] ?? ""));
      const tables = await rows<{ name: string }>(
        `select concat(table_schema, '.', table_name) as name from information_schema.tables
         where table_schema = database() and table_type = 'BASE TABLE' order by 1`,
      );
      // Where the right to write is on some tables only, those are the ones counted.
      const named = new Set(
        here
          .filter((grant) => /\b(INSERT|UPDATE|DELETE|ALL PRIVILEGES)\b/.test(grant.split(" ON ")[0] ?? ""))
          .map((grant) => /ON `[^`]+`\.`([^`]+)`/.exec(grant)?.[1])
          .filter((name): name is string => Boolean(name)),
      );
      const wide = here.some(
        (grant) =>
          /\b(INSERT|UPDATE|DELETE|ALL PRIVILEGES)\b/.test(grant.split(" ON ")[0] ?? "") &&
          / ON (\*|`[^`]+`)\.\* /.test(grant),
      );
      const writableTables = wide ? tables.length : named.size;
      return {
        superuser,
        bypassRls: false,
        createRole,
        canCreate,
        writableTables,
        ownedTables: 0,
        readableTables: tables.length,
        // MySQL has no policies of its own between companies: every list is without one.
        tablesWithoutRowSecurity: tables.map((table) => table.name),
        replica: Number(facts?.read_only ?? 0) === 1,
        serverVersion: facts?.version ?? "unknown",
        canWrite: superuser || createRole || canCreate || writes || writableTables > 0,
      };
    },
  };
}
