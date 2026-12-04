import type { SourceStructure } from "../core/contracts/source";
import type { Engine, ReadPlan } from "./plan-types";
import type { SelfDescription } from "./self";

export interface LoginFindings {
  superuser: boolean;
  bypassRls: boolean;
  createRole: boolean;
  canCreate: boolean;
  writableTables: number;
  ownedTables: number;
  readableTables: number;
  /** Readable tables on which the database itself enforces no row policy. */
  tablesWithoutRowSecurity: string[];
  replica: boolean;
  serverVersion: string;
  /** True when anything above means the login could change the customer's system (GRD-002). */
  canWrite: boolean;
}

/** One part (schema) of a database, by name, with how many lists the login can read in it. */
export interface DatabasePart {
  name: string;
  lists: number;
}

export interface TenantScope {
  level: "A" | "B" | "C";
  /** Level B: the setting the system's own policies read the tenant from. */
  setting: string | null;
  scopeValue: string;
  /**
   * The reading company's own time zone (an IANA name), so "today", a day, a month and an hour are the company's
   * and not the database server's (ANS-029). Each engine applies it for the one read only: PostgreSQL and MySQL
   * by the session's zone, SQL Server by converting moments in the statement itself.
   */
  timeZone?: string;
}

/** One raw count for a leak test: rows whose column equals, or differs from, a value. No Veytriq filter is applied. */
export interface Probe {
  schema: string;
  table: string;
  column: string;
  op: "eq" | "ne";
  value: string;
}

/**
 * One open connection to a customer's system, whatever its engine. This is the
 * whole of what the read path needs from a database, so supporting a new engine
 * is one file that implements this and one line in `openDriver`.
 */
export interface Driver {
  engine: Engine;
  end(): Promise<void>;
  ping(): Promise<void>;
  /**
   * A connector on the customer's machine only: hands it the policy it enforces by itself (spec 34.5). It answers
   * whether that policy is approved there, or waits for a person to approve it on the connector's page.
   */
  proposePolicy?(policy: unknown): Promise<{ approved: boolean; waiting?: boolean; hash?: string }>;
  /**
   * The catalogue and nothing else: no row is read. With `schemas`, only those parts of the database are read, in
   * the catalogue statements themselves, so the cost follows the size of the system and not of the database.
   */
  readStructure(schemas?: readonly string[] | null): Promise<SourceStructure>;
  /**
   * The parts of the database this login can read lists in, each with how many lists: names and counts only.
   * Absent where an engine or an agent cannot say it yet.
   */
  listParts?(): Promise<DatabasePart[]>;
  /**
   * What the system says of itself, from the catalogue (self.ts): comments, views, routines, rules, defaults. No
   * entry is read and nothing is executed. Absent where an engine or an agent cannot say it yet.
   */
  readSelf?(schemas: string[]): Promise<SelfDescription>;
  /**
   * What the login is able to do, from the catalogue. It never attempts a write. Whether it could write is always
   * asked of the whole database; with `schemas`, what is said list by list is said of those parts only.
   */
  inspectLogin(schemas?: readonly string[] | null): Promise<LoginFindings>;
  /** Runs the one compiled statement, bound to one tenant, under the plan's time limit. */
  runPlan(scope: TenantScope, plan: ReadPlan): Promise<unknown[][]>;
  /** GRD-015: after a read, nothing of its tenant scope may remain on the connection. */
  scopeLeftBehind(setting: string): Promise<string | null>;
  /** Raw counts under a tenant's scope, for testing the database's own boundary. */
  probe(scope: TenantScope, timeoutMs: number, probes: Probe[]): Promise<number[]>;
}

/**
 * Why a connection could not be opened, as one of a few fixed sentences. The
 * driver's own message can contain host names, user names and whatever the
 * server chose to say, so it is only ever examined here, never shown.
 */
export function explainConnectError(error: unknown): string {
  const told = error as { code?: unknown; agent?: unknown; message?: unknown };
  const code = String(told?.agent ?? told?.code ?? "");
  const text = String(told?.message ?? "").toLowerCase();
  if (code === "EAGENTSLOW") return String(told?.message ?? "");
  if (code === "EAGENT")
    return "The agent on the customer's machine is not connected. Check that it is running and can reach the internet";
  if (code === "EAGENTJOB")
    return "The agent reached the customer's machine but could not open or read the database there";
  if (/self.signed|certificate|unable to verify|altname/.test(text) || /CERT/.test(code))
    return "The server answered, but its certificate is not trusted. For a test server, choose to trust its certificate; for a real one, install a trusted certificate";
  if (code === "ELOGIN" || code === "28P01" || code === "28000" || /login failed|password authentication/.test(text))
    return "The server refused that user name and password";
  if (code === "3D000" || /cannot open database|database .* does not exist/.test(text))
    return "The server does not have a database of that name, or this login may not open it";
  if (code === "EINSTLOOKUP" || /instance/.test(text))
    return "The named SQL Server instance could not be found on that host";
  if (code === "ENOTFOUND" || /getaddrinfo/.test(text)) return "That host name could not be found";
  if (
    ["ECONNREFUSED", "ESOCKET", "ETIMEOUT", "ETIMEDOUT", "EHOSTUNREACH", "ENETUNREACH", "ECONNRESET"].includes(code) ||
    /timeout|refused|unreachable/.test(text)
  )
    return "Nothing answered at that host and port. Check the address, the port, and that this machine is allowed through the firewall";
  if (/encrypt|tls|ssl|handshake/.test(text))
    return "The secure connection could not be agreed. Check whether the server requires, or does not support, encryption";
  return "The system could not be reached with that login";
}

/**
 * How long a first connection may take. A system on the far side of the world takes about two seconds only to
 * accept a connection, before the secure handshake and the login (several more trips each way): five seconds,
 * as this was, gave up on a server that was there (seen 2026-11-25, a server in Cape Town reached from India).
 */
export const CONNECT_TIMEOUT_MS = 20_000;

export async function openDriver(engine: Engine, connectionString: string, connectTimeoutMs = CONNECT_TIMEOUT_MS): Promise<Driver> {
  // Loaded on demand, so a deployment that only reads one engine never loads the other's client library.
  if (engine === "sqlserver") return (await import("./mssql")).openSqlServer(connectionString, connectTimeoutMs);
  if (engine === "mysql") return (await import("./mysql")).openMySql(connectionString, connectTimeoutMs);
  const postgres = await import("./postgres");
  return postgres.pgDriver(await postgres.openSource(connectionString, connectTimeoutMs));
}
