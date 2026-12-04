import { AGENT_METHODS, openDriver, type AgentJob, type Driver, type Engine } from "../connectors/door";
import { currentDisclosure, disclose, discloseRepeated, discloseSelf, discloseSizes, insideFor, type PlanContract } from "./disclosure";
import { approvedPolicy, checkProbe, checkRead, propose } from "./policy";
import type { ReadEvery, WorkingCopy } from "./working-copy";

export { WorkingCopy, COPY_PART, EVERY_MS, type FileReport, type ReadEvery, type Reading } from "./working-copy";
export { approvedPolicy, approveProposal, checkProbe, checkRead, namesIn, propose, waitingPolicy, within, type HeldPolicy } from "./policy";
export { disclose, discloseRepeated, discloseSelf, discloseSizes, insideFor, twoFigures, withoutSecrets, type Disclosure } from "./disclosure";

/**
 * The Veytriq local agent. It runs on the customer's own machine, next to a
 * database that cannot be reached from outside: SQL Server Express or
 * PostgreSQL behind desktop software or on an office server.
 *
 * - It only ever calls out to Veytriq. Nothing listens; no firewall port is opened.
 * - The database login stays on this machine. It is never sent anywhere.
 * - It does only the few things on its list, and it reads: anything that is not
 *   a single SELECT is refused here, whatever asked for it.
 */
export const AGENT_VERSION = "0.1.0";

export interface AgentOptions {
  /** Where Veytriq is, such as https://api.veytriq.example. */
  url: string;
  /** This agent's key, as issued by Veytriq. */
  key: string;
  engine: Engine;
  /** The local database's own connection string, with a read-only login. */
  connectionString: string;
  fetch?: typeof fetch;
  /** Stops the agent: the current wait ends and no more work is collected. */
  signal?: AbortSignal;
  /** How long one request for work is held open, in milliseconds. */
  waitMs?: number;
  log?(line: string): void;
  /** Told each time Veytriq answers the agent's request for work, so whoever is watching knows it is in touch. */
  onContact?(): void;
  /**
   * Told of everything this agent was asked to do, as it happens: the customer's own record, kept on their
   * machine, of what was read. It holds the statement that was run and how many rows came back, and never
   * a value from any row.
   */
  record?(entry: ReadEntry): void;
  /**
   * How many reads may run at the same moment, each on its own connection (1 to 4, default 2). More gets
   * through large work sooner; fewer leaves more of the database for the software that lives on it.
   */
  lanes?: number;
  /** Opens the local database. Replaceable for tests. */
  open?(engine: Engine, connectionString: string): Promise<Driver>;
  /**
   * In place of a database: a file on this machine (Access, Excel, .csv, or a folder of them), read into a working
   * copy kept here. `engine` is then postgresql and `connectionString` is not used.
   */
  file?: WorkingCopy;
  /** Told each time the file was read again and something changed, so whoever is watching here can say so. */
  onReading?(reading: { reread: string[]; added: string[]; removed: string[] }): void;
}

/** One line of the customer's own record of what this agent did. */
export interface ReadEntry {
  at: string;
  job: string;
  /** What was asked: a read, a look at the structure, a check that the database answers. */
  did: string;
  /** For a read: the statement exactly as it was run. Its values are sent separately and are not kept. */
  statement?: string;
  outcome: "done" | "refused" | "failed";
  /** For a read that was done: how many rows went back. */
  rows?: number;
  ms: number;
}

/** One statement, and a reading one: this is checked here as well as by whoever wrote it. */
export function readOnlyStatement(text: unknown): boolean {
  if (typeof text !== "string") return false;
  const sql = text.trim().replace(/;\s*$/, "");
  return (
    /^(select|with)\b/i.test(sql) &&
    !sql.includes(";") &&
    !/\b(insert|update|delete|merge|drop|alter|create|truncate|grant|revoke|exec|execute|call|copy|into)\b/i.test(sql)
  );
}

/** Whether Veytriq may be reached at this address (spec 34, RES-008): always encrypted, except a Veytriq on this
 * machine or on the private network of a home or office (a trial or a demonstration), or a name of one word ("api", as
 * a private install's own server is called on its network), which is resolved only on the local network. */
export function addressAllowed(address: string): boolean {
  let parsed: URL;
  try {
    parsed = new URL(address);
  } catch {
    return false;
  }
  if (!parsed.host || parsed.username || parsed.password) return false;
  if (parsed.protocol === "https:") return true;
  if (parsed.protocol !== "http:") return false;
  const host = parsed.hostname.toLowerCase().replace(/^\[|\]$/g, "");
  if (host === "localhost" || host.endsWith(".localhost") || host.endsWith(".local") || host === "::1") return true;
  if (/^[a-z][a-z0-9-]*$/.test(host)) return true;
  const four = host.match(/^(\d+)\.(\d+)\.(\d+)\.(\d+)$/)?.slice(1).map(Number);
  if (!four) return false;
  const [a, b] = four as [number, number];
  return a === 127 || a === 10 || (a === 172 && b >= 16 && b <= 31) || (a === 192 && b === 168);
}

/** What is said, here and to Veytriq, when the login can change data (spec 34, D5, RES-007). */
export const writableSaid =
  "This login is allowed to change things in the database, so the connector will not read with it. Give Veytriq a login that can only read.";

type Args = Record<string, unknown> | null;
/** The parts of the database asked for, as names; nothing (the whole database) where none were. */
export function areas(args: NonNullable<Args>): string[] | null {
  const said = Array.isArray(args.schemas) ? args.schemas.filter((each): each is string => typeof each === "string" && each.trim() !== "") : [];
  return said.length ? said : null;
}
/** Looks at the login again before entries are read, at most every ten minutes; a working copy of a file is never a login. */
export function loginGuard(isFile: boolean, now: () => number = Date.now) {
  let at = Number.NEGATIVE_INFINITY;
  let writable = false;
  return async (driver: Driver) => {
    if (isFile) return;
    if (now() - at >= 600_000) {
      writable = ((await driver.inspectLogin(null)) as { canWrite?: boolean }).canWrite === true;
      at = now();
    }
    if (writable) throw new Error(writableSaid);
  };
}

/**
 * Where the answer goes: `inside` is the private install's own runtime beside this computer, where figures are exact
 * (34.4); anything else is outside, and what leaves is held to the classes (disclosure.ts). Outside unless said.
 */
export interface Destination {
  inside: boolean;
  to: string;
  /** A file is read: what it says of itself as comments are its sheets' and headings' own names (disclosure.ts). */
  file?: boolean;
}

export async function carryOut(
  driver: Driver,
  job: AgentJob,
  guard: (driver: Driver) => Promise<void> = async () => undefined,
  where: Destination = { inside: false, to: "" },
): Promise<unknown> {
  const args = (job.args ?? {}) as NonNullable<Args>;
  switch (job.method) {
    case "ping":
      await driver.ping();
      return null;
    // Only the parts of the database the company chose, where it chose some (relay.ts sends them as `schemas`).
    case "readStructure":
      return driver.readStructure(areas(args));
    case "inspectLogin":
      return driver.inspectLogin(areas(args));
    case "listParts":
      if (!driver.listParts) throw new Error("Refused: this kind of database is not divided into parts");
      return driver.listParts();
    case "readSelf": {
      if (!driver.readSelf) throw new Error("Refused: this kind of database does not describe itself");
      const self = await driver.readSelf(areas(args) ?? []);
      // What a system says of itself leaves by class, as chosen on the connector's page (disclosure.ts).
      return where.inside || !self || typeof self !== "object" ? self : discloseSelf(currentDisclosure(), approvedPolicy(), self as unknown as Record<string, unknown>, where.file === true);
    }
    case "runPlan": {
      const plan = args.plan as { text?: unknown } | undefined;
      if (!readOnlyStatement(plan?.text)) throw new Error("Refused: not a single reading statement");
      await guard(driver);
      // The policy approved on this machine (spec 34.5): its company, its lists and details, its cap.
      const checked = checkRead(approvedPolicy(), (args.scope ?? {}) as never, (plan ?? {}) as never);
      if (checked.refused) throw new Error(checked.refused);
      const read = await driver.runPlan(checked.scope as never, args.plan as never);
      const rows = (checked.cap && read.length > checked.cap ? read.slice(0, checked.cap) : read) as unknown[][];
      // Checked against its contract and what may leave this computer, before it is sent (disclosure.ts). Inside, the
      // contract only: figures are exact there.
      const d = where.inside ? {} : currentDisclosure();
      const out = disclose(d, plan as PlanContract, rows);
      if ("refused" in out) throw new Error(out.refused);
      let withheld = out.withheld;
      let kept = out.rows;
      if (!where.inside) {
        const again = discloseRepeated(d, where.to, plan as PlanContract, kept, new Date());
        kept = again.rows;
        withheld += again.withheld;
      }
      return withheld > 0 ? { rows: kept, withheldHere: withheld } : kept;
    }
    case "scopeLeftBehind":
      return driver.scopeLeftBehind(String(args.setting ?? ""));
    case "probe": {
      await guard(driver);
      const checked = checkProbe(approvedPolicy(), (args.scope ?? {}) as never, (Array.isArray(args.probes) ? args.probes : []) as never);
      if (checked.refused) throw new Error(checked.refused);
      const counts = await driver.probe(checked.scope as never, Number(args.timeoutMs ?? 5000), args.probes as never);
      // Sizes are class C1: rounded if the owner lets sizes leave, else only whether there are any (34.4).
      return where.inside ? counts : discloseSizes(currentDisclosure(), counts as number[]);
    }
    case "proposePolicy":
      return propose(args as never);
    default:
      throw new Error("Refused: this agent does not do that");
  }
}

/** Runs until the signal stops it. Returns how many jobs it carried out, for tests and for the log. */
export async function runAgent(options: AgentOptions): Promise<number> {
  const send = options.fetch ?? fetch;
  const log = options.log ?? (() => undefined);
  const base = options.url.replace(/\/+$/, "");
  const headers = { authorization: `Bearer ${options.key}`, "content-type": "application/json" };
  const lanes = Math.min(4, Math.max(1, Math.floor(options.lanes ?? 2)));
  // One connection for each lane, opened when first needed.
  const drivers: (Driver | undefined)[] = Array.from({ length: lanes }, () => undefined);
  let done = 0;
  let pause = 0;
  let greeted = false;
  const stopped = () => options.signal?.aborted === true;
  const copy = options.file;
  const guard = loginGuard(Boolean(copy));
  /** When someone last asked, in Veytriq, for the file to be read again now: each asking is acted on once. */
  let askedAt: string | null | undefined;
  const readFile = async (asked: boolean) => {
    if (!copy) return;
    try {
      await copy.refresh(asked);
    } catch (error) {
      log(`The file could not be read: ${error instanceof Error ? error.message : "unknown"}`);
    }
  };
  if (copy) {
    // Every reading that changed something is said, whether it came before a job, on the interval or when asked.
    copy.onReading = (reading) => {
      log(`Read the file again: ${reading.reread.length} lists changed, ${reading.added.length} new, ${reading.removed.length} gone.`);
      options.onReading?.(reading);
    };
    // Read (or brought up to date) at once, without holding up the first word with Veytriq: jobs wait their turn
    // behind it on the working copy.
    void readFile(false);
  }

  while (!stopped()) {
    // Reading by itself, on the interval Veytriq passed on (off, every 5 minutes, hourly, daily).
    if (copy?.due()) await readFile(false);
    let jobs: AgentJob[];
    try {
      const response = await send(`${base}/v1/agent/jobs:claim`, {
        method: "POST",
        headers,
        // The first call does not wait for work: it is how Veytriq, and whoever is watching here, learn at
        // once that the connector is in touch.
        body: JSON.stringify({
          waitMs: greeted ? (options.waitMs ?? 20_000) : 0,
          engine: options.engine,
          version: AGENT_VERSION,
          // For a file: its kind, name (never its path) and times, and what the last reading changed. Never its contents.
          ...(copy ? { file: await copy.report() } : {}),
        }),
        ...(options.signal ? { signal: options.signal } : {}),
      });
      if (response.status === 401) {
        log("Veytriq does not accept this agent's key. It may have been revoked. Stopping.");
        // A connector taken away (the system was disconnected) leaves nothing of the file behind on this machine.
        if (copy) {
          await copy.forget().catch(() => undefined);
          log("The working copy of the file kept on this machine has been deleted.");
        }
        break;
      }
      if (!response.ok) throw new Error(`Veytriq answered ${response.status}`);
      const answer = (await response.json()) as { jobs: AgentJob[]; file?: { every?: ReadEvery; readAgainAt?: string | null } };
      jobs = answer.jobs;
      if (copy && answer.file) {
        if (answer.file.every) copy.every = answer.file.every;
        const asked = answer.file.readAgainAt ?? null;
        // The first answer only says where things stand; an asking that comes after it is acted on.
        if (askedAt !== undefined && asked && asked !== askedAt) await readFile(true);
        askedAt = asked;
      }
      pause = 0;
      greeted = true;
      options.onContact?.();
    } catch (error) {
      if (stopped()) break;
      // Veytriq cannot be reached: wait longer each time, up to a minute, and try again.
      pause = Math.min(pause ? pause * 2 : 1000, 60_000);
      log(
        `Could not reach Veytriq (${error instanceof Error ? error.message : "unknown"}). Trying again in ${Math.round(pause / 1000)}s.`,
      );
      await new Promise((resolve) => setTimeout(resolve, pause));
      continue;
    }
    // Each lane takes the next piece of work as soon as it has finished the last, so one slow read never
    // holds up the others.
    const handle = async (job: AgentJob, lane: number) => {
      let answer: { ok: true; result: unknown } | { ok: false; error: string };
      const began = Date.now();
      let outcome: ReadEntry["outcome"] = "done";
      try {
        if (!(AGENT_METHODS as readonly string[]).includes(job.method))
          throw new Error("Refused: this agent does not do that");
        drivers[lane] ??= copy ? copy.driver() : await (options.open ?? openDriver)(options.engine, options.connectionString);
        answer = { ok: true, result: (await carryOut(drivers[lane]!, job, guard, { inside: insideFor(options.url), to: base, file: Boolean(copy) })) ?? null };
      } catch (error) {
        // The database's own message can name hosts, users and tables. Only a short, fixed kind of reason leaves this machine.
        const refused = error instanceof Error && error.message.startsWith("Refused:");
        outcome = refused ? "refused" : "failed";
        answer = {
          ok: false,
          error: refused ? (error as Error).message : "The local database could not be opened or read",
        };
        log(`A request failed here: ${error instanceof Error ? error.message : "unknown"}`);
        // A connection that failed is not reused.
        await drivers[lane]?.end().catch(() => undefined);
        drivers[lane] = undefined;
      }
      const statement = (job.args as { plan?: { text?: unknown } } | null)?.plan?.text;
      options.record?.({
        at: new Date().toISOString(),
        job: job.id,
        did: job.method,
        ...(job.method === "runPlan" && typeof statement === "string" ? { statement } : {}),
        outcome,
        ...(job.method === "runPlan" && answer.ok && Array.isArray(answer.result)
          ? { rows: answer.result.length }
          : {}),
        ms: Date.now() - began,
      });
      await send(`${base}/v1/agent/jobs/${job.id}/result`, {
        method: "POST",
        headers,
        body: JSON.stringify(answer),
      }).catch(() => log("The answer could not be sent back; Veytriq will ask again."));
      done += 1;
    };
    let next = 0;
    await Promise.all(
      drivers.map(async (_, lane) => {
        while (next < jobs.length) await handle(jobs[next++]!, lane);
      }),
    );
  }
  await Promise.all(drivers.map((driver) => driver?.end().catch(() => undefined)));
  return done;
}
