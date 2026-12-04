import { createHash } from "node:crypto";
import { access, mkdir, readdir, readFile, rm, stat, writeFile } from "node:fs/promises";
import { basename, dirname, extname, join, resolve } from "node:path";
import { PGlite } from "@electric-sql/pglite";
import {
  files,
  pgDriver,
  readCompanyFile,
  wallClock,
  type Driver,
  type FileKind,
  type FileNote,
  type KeptNames,
} from "../connectors/door";

/**
 * A company's own file read IN PLACE, on its own machine (the owner, 2026-11-27: "data stays with them, not with
 * us"). The connector reads the file (Access, Excel, .csv, FoxPro, or a folder of them) and keeps a WORKING COPY of it here,
 * in this machine's own folder, in an embedded PostgreSQL (PGlite: PostgreSQL itself compiled to run inside this
 * program, no server, nothing listening). Every job Veytriq sends is then answered from the working copy by the
 * same PostgreSQL code that answers it from a database server, so nothing new is needed on the other side.
 * Nothing of the file leaves this machine except the answers to those jobs, as for any database.
 *
 * Reading again is by list, not by entry: these files keep no record of which entries changed, so each list
 * carries a fingerprint (a hash of its details and every one of its entries, as read) and only the lists whose
 * fingerprint changed are loaded again, each replaced in one step so a question never sees half a list. A new
 * list is loaded, a gone one dropped; Veytriq notices the change through its usual look at the structure, so a
 * new list is said and is not used until someone has confirmed it.
 */

export type ReadEvery = "off" | "5m" | "1h" | "1d";
export const EVERY_MS: Record<ReadEvery, number> = { off: 0, "5m": 300_000, "1h": 3_600_000, "1d": 86_400_000 };
/** The one part of the working copy that holds the file's lists: "public", the part a system with none named is read in (readSelf reads it then). */
export const COPY_PART = "public";
const READER = "vq_reader";
const SUPPORTED = new Set([".accdb", ".mdb", ".xlsx", ".csv", ".dbf", ".dbc"]);

interface KeptList {
  name: string;
  file: string;
  fingerprint: string;
  entries: number;
}
interface Manifest {
  path: string;
  files: Record<string, { size: number; mtimeMs: number }>;
  /**
   * Files that are not read on their own but that entries were read from (a FoxPro list's long text, the lists a
   * FoxPro container names): a change in one of them is a change too.
   */
  beside?: string[];
  lists: Record<string, KeptList>;
  names: KeptNames;
  links: files.FileLink[];
  notes: FileNote[];
  readAt: string | null;
  stamp: string | null;
}

/** What one reading changed, by the lists' own names. */
export interface Reading {
  reread: string[];
  added: string[];
  removed: string[];
  unchanged: number;
  ms: number;
}

/**
 * How far a reading has gone, for the connector's own page: which list, which step, how many of its entries.
 * Names and counts only.
 */
export interface CopyProgress {
  /** Reading the file; keeping the entries in the working copy; making the links between lists. */
  step: "reading" | "keeping" | "linking";
  list: string;
  /** Which list this is of how many. */
  at: number;
  of: number;
  done: number;
  /** About how many entries the list holds (Access's own count is only a guide; see the reader). */
  about: number;
  startedAt: string;
}

/** What the connector tells Veytriq about the file with each request for work: names and times, never contents. */
export interface FileReport {
  /** FoxPro is always several files (a list each, and what goes with them), so it is said as "files". */
  kind: Exclude<FileKind, "foxpro"> | "files";
  name: string;
  changedAt: string | null;
  readAt: string | null;
  stamp: string | null;
  last?: Pick<Reading, "reread" | "added" | "removed">;
  problem?: string;
}

const q = (name: string) => `"${name.replace(/"/g, '""')}"`;
const literal = (text: string) => `'${text.replace(/'/g, "''")}'`;
const SQL_TYPE: Record<files.DetailType, string> = {
  whole: "bigint",
  number: "numeric",
  date: "date",
  datetime: "timestamp",
  yesno: "boolean",
  text: "text",
};

/** The values the database's own driver reads differently from the embedded one, read the same way here. */
const PARSERS = {
  20: (value: string) => Number(value),
  1700: (value: string) => Number(value),
  1082: (value: string) => value,
  1114: (value: string) => wallClock(value),
};

/** Runs one piece of work at a time on the working copy: it has one connection, and a reading replaces lists. */
class Turns {
  private tail: Promise<unknown> = Promise.resolve();
  run<T>(work: () => Promise<T>): Promise<T> {
    const next = this.tail.then(work);
    this.tail = next.catch(() => undefined);
    return next;
  }
}

export class WorkingCopy {
  private db?: PGlite;
  private manifest?: Manifest;
  private readonly turns = new Turns();
  private problem?: string;
  private lastReading?: Reading;
  /** How often to look for changes by itself; "off" reads again only when asked. */
  every: ReadEvery = "5m";
  /** Told of every reading that changed something, whatever started it. */
  onReading?: (reading: Reading) => void;
  /** Where the reading under way has got to; absent when nothing is being read. */
  progress?: CopyProgress;

  constructor(
    readonly path: string,
    readonly dataDir: string,
    /** For tests: a stand-in for the Access reader, as readCompanyFile takes one. */
    private readonly openAccess?: (buffer: Buffer) => files.AccessDatabase,
  ) {}

  /** The working copy's own folder: one per file or folder read, named from where it is. */
  get folder(): string {
    return join(this.dataDir, `working-copy-${createHash("sha256").update(resolve(this.path)).digest("hex").slice(0, 16)}`);
  }
  private get manifestPath() {
    return join(this.folder, "manifest.json");
  }

  async open(): Promise<void> {
    if (this.db) return;
    await mkdir(this.folder, { recursive: true });
    this.manifest = await readFile(this.manifestPath, "utf8")
      .then((text) => JSON.parse(text) as Manifest)
      .catch(() => undefined);
    if (this.manifest && this.manifest.path !== resolve(this.path)) this.manifest = undefined;
    this.db = await PGlite.create(join(this.folder, "pg"));
    await this.db.exec(`create schema if not exists ${q(COPY_PART)}`);
    // The login the jobs run as: it may read the file's lists and nothing else, so what Veytriq checks about the
    // login (that it can only read) is true of it.
    const exists = (await this.db.query("select 1 from pg_roles where rolname = $1", [READER])).rows.length;
    if (!exists) await this.db.exec(`create role ${READER} nologin`);
    await this.db.exec(`grant usage on schema ${q(COPY_PART)} to ${READER}`);
    await this.db.exec(`set role ${READER}`);
  }

  /**
   * The files read: the one named, or every Access, Excel, .csv and FoxPro file directly in the folder named. A
   * FoxPro container comes first, so the lists it names are read through it, under their long names, and not twice.
   */
  private async sources(): Promise<string[]> {
    const info = await stat(this.path);
    if (!info.isDirectory()) return [resolve(this.path)];
    const container = (name: string) => (extname(name).toLowerCase() === ".dbc" ? 0 : 1);
    return (await readdir(this.path))
      .filter((name) => SUPPORTED.has(extname(name).toLowerCase()) && !name.startsWith("~$"))
      .sort((a, b) => container(a) - container(b) || (a < b ? -1 : a > b ? 1 : 0))
      .map((name) => resolve(this.path, name));
  }

  /** Whether any file changed since it was read, by size and last-changed time only: cheap enough before every job. */
  async changed(): Promise<boolean> {
    const kept = this.manifest?.files ?? {};
    const now = [...new Set([...(await this.sources()), ...(this.manifest?.beside ?? [])])];
    if (now.length !== Object.keys(kept).length) return true;
    for (const file of now) {
      // One that is gone (a list's long text taken away) is a change.
      const info = await stat(file).catch(() => undefined);
      if (!info) return true;
      const before = kept[file];
      if (!before || before.size !== info.size || before.mtimeMs !== info.mtimeMs) return true;
    }
    return false;
  }

  /**
   * Reads again what changed. Without `asked`, only when a file's size or last-changed time moved (null when not);
   * asked ("Read it again now"), every list is read and compared, and still only the changed ones are replaced.
   */
  refresh(force = false): Promise<Reading | null> {
    return this.turns.run(() => this.refreshNow(force));
  }

  /** Whether the interval for looking by itself has come round. */
  due(now = Date.now()): boolean {
    const every = EVERY_MS[this.every];
    if (!every || !this.manifest?.readAt) return false;
    return now - Date.parse(this.manifest.readAt) >= every;
  }

  private async refreshNow(force: boolean): Promise<Reading | null> {
    await this.open();
    if (this.manifest && !force && !(await this.changed())) return null;
    const began = Date.now();
    const db = this.db!;
    const sources = await this.sources();
    if (!sources.length) throw new Error("There is no Access, Excel, .csv or FoxPro file in that folder");
    const several = sources.length > 1 || (await stat(this.path)).isDirectory();
    let kept: KeptNames = this.manifest?.names ?? { lists: {}, details: {} };
    const before = this.manifest?.lists ?? {};
    const lists: Record<string, KeptList> = {};
    const notes: FileNote[] = [];
    const links: files.FileLink[] = [];
    const reading: Reading = { reread: [], added: [], removed: [], unchanged: 0, ms: 0 };
    const sizes: Manifest["files"] = {};
    const structure: unknown[] = [];
    /** Every list's details and key (never its entries), for finding links between lists of different files. */
    const shapes: files.FileList[] = [];
    /** Files entries were read from through another (a FoxPro container's lists): not read a second time on their own. */
    const beside = new Set<string>();

    const startedAt = new Date(began).toISOString();
    const tell = (step: CopyProgress["step"], list: string, at: number, of: number, done: number, about: number) => {
      this.progress = { step, list, at, of, done, about, startedAt };
    };
    tell("reading", "", 0, 0, 0, 0);
    await db.exec("reset role");
    await db.exec("begin");
    try {
      for (const source of sources) {
        const info = await stat(source);
        sizes[source] = { size: info.size, mtimeMs: info.mtimeMs };
        if (beside.has(source)) continue;
        const base = files.baseName(basename(source));
        // Access and Excel leave a small lock file beside a file they have open: it is read all the same, as it stands.
        if (await openElsewhere(source)) notes.push({ list: basename(source), kind: "adjusted", what: "open_elsewhere" });
        const file = await readCompanyFile(source, basename(source), {
          kept,
          ...(several ? { label: (name: string) => (name === base ? name : `${base}: ${name}`) } : {}),
          progress: (p) => tell("reading", p.list, p.at, p.of, p.done, p.about),
          ...(this.openAccess ? { openAccess: this.openAccess } : {}),
        });
        try {
          // Changed while it was being read: what was read is kept, and the next look reads it again, because the
          // size and time kept are the ones from before the reading.
          const after = await stat(source).catch(() => info);
          if (after.size !== info.size || after.mtimeMs !== info.mtimeMs)
            notes.push({ list: basename(source), kind: "adjusted", what: "changed_while_read" });
          for (const other of file.beside ?? []) {
            const at = await stat(other).catch(() => undefined);
            if (at) sizes[resolve(other)] = { size: at.size, mtimeMs: at.mtimeMs };
            beside.add(resolve(other));
          }
          kept = file.names;
          notes.push(...file.notes);
          for (const [at, list] of file.lists.entries()) {
            const fingerprint = await fingerprintOf(list);
            const was = before[list.ident];
            lists[list.ident] = { name: list.name, file: basename(source), fingerprint, entries: list.entries };
            structure.push({ list: list.ident, details: list.details.map((d) => [d.ident, d.type]), key: list.key?.details ?? [] });
            if (was && was.fingerprint === fingerprint) {
              reading.unchanged++;
              continue;
            }
            tell("keeping", list.name, at + 1, file.lists.length, 0, list.entries);
            await replaceList(db, list, (done) => tell("keeping", list.name, at + 1, file.lists.length, done, list.entries));
            (was ? reading.reread : reading.added).push(list.name);
          }
          for (const link of file.links) links.push({ ...link });
          shapes.push(...file.lists);
        } finally {
          await file.dispose();
        }
      }
      if (!Object.keys(lists).length) throw files.refuse("Nothing with entries in it was found there. Check it is the place with your data in it");
      for (const [ident, was] of Object.entries(before))
        if (!lists[ident]) {
          await db.exec(`drop table if exists ${q(COPY_PART)}.${q(ident)} cascade`);
          reading.removed.push(was.name);
        }
      // Lists in different files of a folder are linked by their names, as lists of one workbook are.
      if (sources.length > 1)
        for (const link of files.namedLinks(shapes))
          if (!links.some((l) => l.list === link.list && l.toList === link.toList && l.details.join() === link.details.join())) links.push(link);
      const changedLists = reading.reread.length + reading.added.length + reading.removed.length > 0;
      const replaced = new Set(
        Object.entries(lists)
          .filter(([ident, list]) => !this.manifest || [...reading.reread, ...reading.added].includes(list.name) || !before[ident])
          .map(([ident]) => ident),
      );
      tell("linking", "", 0, 0, 0, 0);
      const stood = changedLists || !this.manifest ? await relink(db, links, lists, notes, replaced, this.manifest?.links ?? []) : (this.manifest.links ?? []);
      // What was said about a link between two lists that were not read again still holds: it is said again.
      const nameOf = new Map(Object.entries(lists).map(([ident, list]) => [list.name, ident]));
      for (const note of this.manifest?.notes ?? [])
        if (
          (note.what === "link_broken" || note.what === "link_not_unique") &&
          !replaced.has(nameOf.get(note.list ?? "") ?? "") &&
          !replaced.has(nameOf.get(note.detail ?? "") ?? "") &&
          nameOf.has(note.list ?? "") &&
          nameOf.has(note.detail ?? "") &&
          !notes.some((n) => n.what === note.what && n.list === note.list && n.detail === note.detail)
        )
          notes.push(note);
      await db.exec(`grant select on all tables in schema ${q(COPY_PART)} to ${READER}`);
      await db.exec("commit");
      const stamp = createHash("sha256").update(JSON.stringify({ structure, links: stood.map((l) => [l.list, l.details, l.toList, l.toDetails]) })).digest("hex");
      this.manifest = {
        path: resolve(this.path),
        files: sizes,
        ...(beside.size ? { beside: [...beside] } : {}),
        lists,
        names: kept,
        links: stood,
        notes,
        readAt: new Date().toISOString(),
        stamp,
      };
      await writeFile(this.manifestPath, JSON.stringify(this.manifest));
      this.problem = undefined;
    } catch (error) {
      await db.exec("rollback").catch(() => undefined);
      this.problem = error instanceof Error ? error.message : "The file could not be read";
      throw error;
    } finally {
      this.progress = undefined;
      await db.exec(`set role ${READER}`).catch(() => undefined);
    }
    reading.ms = Date.now() - began;
    this.lastReading = reading;
    if (reading.reread.length + reading.added.length + reading.removed.length) this.onReading?.(reading);
    return reading;
  }

  /** What is said to Veytriq with each request for work. */
  async report(): Promise<FileReport> {
    const sources = await this.sources().catch(() => [] as string[]);
    const changed = await Promise.all(sources.map((file) => stat(file).then((s) => s.mtimeMs).catch(() => 0)));
    const isFolder = await stat(this.path).then((s) => s.isDirectory()).catch(() => false);
    const one = isFolder ? "files" : files.kindOf(basename(this.path));
    const kind: FileReport["kind"] = one === "foxpro" ? "files" : one;
    return {
      kind,
      name: basename(this.path).slice(0, 260),
      changedAt: changed.length ? new Date(Math.max(...changed)).toISOString() : null,
      readAt: this.manifest?.readAt ?? null,
      stamp: this.manifest?.stamp ?? null,
      ...(this.lastReading ? { last: { reread: this.lastReading.reread, added: this.lastReading.added, removed: this.lastReading.removed } } : {}),
      ...(this.problem ? { problem: this.problem.slice(0, 300) } : {}),
    };
  }

  /** The lists held, each with how many entries, and what was left out: for the connector's own page. */
  summary(): { lists: { name: string; entries: number; file: string }[]; notes: FileNote[]; readAt: string | null } {
    return {
      lists: Object.values(this.manifest?.lists ?? {}).map((l) => ({ name: l.name, entries: l.entries, file: l.file })),
      notes: this.manifest?.notes ?? [],
      readAt: this.manifest?.readAt ?? null,
    };
  }

  /**
   * The working copy as a database the jobs can be answered from: the same PostgreSQL code as for a server, over
   * the embedded engine, one job at a time, each after a look at whether the file changed.
   */
  driver(): Driver {
    const db = () => this.db!;
    const client = {
      async query(text: string | { text: string; values?: unknown[]; rowMode?: string }, values?: unknown[]) {
        const statement = typeof text === "string" ? text : text.text;
        const params = (typeof text === "string" ? values : text.values) ?? [];
        const rowMode = typeof text !== "string" && text.rowMode === "array" ? "array" : "object";
        const result = await db().query(statement, params as unknown[], { rowMode, parsers: PARSERS });
        return { rows: result.rows, rowCount: result.affectedRows ?? result.rows.length };
      },
      end: async () => undefined,
    };
    const inner = pgDriver(client as never);
    const turn =
      <A extends unknown[], R>(work: (...args: A) => Promise<R>) =>
      (...args: A) =>
        this.turns.run(async () => {
          await this.open();
          // A look at the file's size and changed time before each job (well under a millisecond for one file).
          if (this.every !== "off" && this.manifest && (await this.changed())) await this.refreshNow(false).catch(() => undefined);
          if (!this.manifest) await this.refreshNow(false);
          return work(...args);
        });
    return {
      engine: "postgresql",
      end: async () => undefined,
      ping: turn(() => inner.ping()),
      readStructure: turn((schemas: readonly string[] | null | undefined) => inner.readStructure(schemas ?? [COPY_PART])),
      listParts: turn(() => inner.listParts!()),
      readSelf: turn((schemas: string[]) => inner.readSelf!(schemas.length ? schemas : [COPY_PART])),
      inspectLogin: turn((schemas: readonly string[] | null | undefined) => inner.inspectLogin(schemas ?? [COPY_PART])),
      runPlan: turn((scope: Parameters<Driver["runPlan"]>[0], plan: Parameters<Driver["runPlan"]>[1]) => inner.runPlan(scope, plan)),
      scopeLeftBehind: turn((setting: string) => inner.scopeLeftBehind(setting)),
      probe: turn((scope: Parameters<Driver["probe"]>[0], ms: number, probes: Parameters<Driver["probe"]>[2]) => inner.probe(scope, ms, probes)),
    } as Driver;
  }

  async close(): Promise<void> {
    await this.turns.run(async () => {
      await this.db?.close().catch(() => undefined);
      this.db = undefined;
    });
  }

  /** Told to forget the file: the working copy is deleted from this machine. */
  async forget(): Promise<void> {
    await this.close();
    await rm(this.folder, { recursive: true, force: true });
    this.manifest = undefined;
  }
}

/**
 * A hash of a list's details and every entry as read: equal fingerprints, equal lists. Where the reader already
 * made one while reading (Access), it is used, and the list is not read a second time for it.
 */
async function fingerprintOf(list: files.FileList): Promise<string> {
  const hash = createHash("sha256");
  hash.update(JSON.stringify(list.details.map((d) => [d.ident, d.name, d.type])));
  hash.update(JSON.stringify(list.key));
  if (list.fingerprint) hash.update(`entries:${list.fingerprint}`);
  else for await (const row of list.rows()) hash.update(`${JSON.stringify(row)}\n`);
  return hash.digest("hex");
}

/** Whether Access or Excel has the file open: each leaves its own small lock file beside it while it does. */
export async function openElsewhere(source: string): Promise<boolean> {
  const name = basename(source);
  const stem = name.replace(/\.[^.]+$/, "");
  const ext = extname(name).toLowerCase();
  const locks = ext === ".mdb" ? [`${stem}.ldb`] : ext === ".accdb" ? [`${stem}.laccdb`] : ext === ".xlsx" ? [`~$${name}`] : [];
  for (const lock of locks)
    if (await access(join(dirname(source), lock)).then(() => true, () => false)) return true;
  return false;
}

/** Replaces one list in the working copy (inside the reading's one transaction): its details, entries, key and names. */
async function replaceList(db: PGlite, list: files.FileList, kept?: (done: number) => void): Promise<void> {
  const table = `${q(COPY_PART)}.${q(list.ident)}`;
  await db.exec(`drop table if exists ${table} cascade`);
  await db.exec(`create table ${table} (${list.details.map((d) => `${q(d.ident)} ${SQL_TYPE[d.type]}`).join(", ")})`);
  // The real names, as the company wrote them: the scan reads these as the system's own words.
  await db.exec(`comment on table ${table} is ${literal(list.name)}`);
  for (const detail of list.details) await db.exec(`comment on column ${table}.${q(detail.ident)} is ${literal(detail.name)}`);
  // Entries go in by PostgreSQL's own bulk load, a block at a time: much faster than statements here.
  const columns = list.details.map((d) => q(d.ident)).join(", ");
  const cell = (value: unknown) =>
    value === null || value === undefined
      ? ""
      : typeof value === "string"
        ? `"${value.replace(/"/g, '""')}"`
        : typeof value === "boolean"
          ? value
            ? "t"
            : "f"
          : String(value);
  let block: string[] = [];
  let size = 0;
  let done = 0;
  const flush = async () => {
    if (!block.length) return;
    await db.query(`copy ${table} (${columns}) from '/dev/blob' with (format csv)`, [], { blob: new Blob(block) });
    done += block.length;
    kept?.(done);
    block = [];
    size = 0;
  };
  for await (const row of list.rows()) {
    const line = `${row.map(cell).join(",")}\n`;
    block.push(line);
    size += line.length;
    if (size >= 4 * 1024 * 1024) await flush();
  }
  await flush();
  if (list.key) {
    await db.exec("savepoint vq_key");
    try {
      await db.exec(`alter table ${table} add primary key (${list.key.details.map(q).join(", ")})`);
      await db.exec("release savepoint vq_key");
    } catch {
      await db.exec("rollback to savepoint vq_key");
    }
  }
  await db.exec(`analyze ${table}`);
}

/**
 * The links between lists, made again after a reading, for the lists it replaced or added (a list replaced takes the
 * links to and from it with it; links between lists that did not change stay as they were). Each link is made
 * without the database checking every entry, and the entries that point at nothing are then counted with one
 * look-up by the target's key: a declared link stays even where some entries point at nothing, and that is said;
 * one only guessed from names is kept only where every entry bears it out.
 */
async function relink(
  db: PGlite,
  links: files.FileLink[],
  lists: Record<string, KeptList>,
  notes: FileNote[],
  changed: Set<string>,
  before: files.FileLink[],
): Promise<files.FileLink[]> {
  const same = (a: files.FileLink, b: files.FileLink) =>
    a.list === b.list && a.toList === b.toList && a.details.join() === b.details.join() && a.toDetails.join() === b.toDetails.join();
  const stood: files.FileLink[] = [];
  const attempt = async (sql: string) => {
    await db.exec("savepoint vq_link");
    try {
      await db.exec(sql);
      await db.exec("release savepoint vq_link");
      return true;
    } catch {
      await db.exec("rollback to savepoint vq_link");
      return false;
    }
  };
  for (const link of links) {
    if (!lists[link.list] || !lists[link.toList]) continue;
    if (!changed.has(link.list) && !changed.has(link.toList)) {
      const kept = before.find((each) => same(each, link));
      if (kept) stood.push(kept);
      continue;
    }
    const from = `${q(COPY_PART)}.${q(link.list)}`;
    const target = `${q(COPY_PART)}.${q(link.toList)}`;
    const hasKey = (
      await db.query(
        `select 1 from pg_constraint con join pg_class c on c.oid = con.conrelid join pg_namespace n on n.oid = c.relnamespace
         where n.nspname = $1 and c.relname = $2 and con.contype in ('p', 'u')
           and (select array_agg(a.attname::text order by a.attname) from unnest(con.conkey) k join pg_attribute a on a.attrelid = con.conrelid and a.attnum = k) = $3::text[]`,
        [COPY_PART, link.toList, [...link.toDetails].sort()],
      )
    ).rows.length;
    if (!hasKey && !(await attempt(`alter table ${target} add unique (${link.toDetails.map(q).join(", ")})`))) {
      // The file declares the link, but the entries it points at do not each have a value of their own there
      // (Access allows that when it is told not to enforce a link). A database cannot hold that as a link, so it
      // is not made, and it is said with how many entries share their value.
      if (link.how === "declared") {
        const cols = link.toDetails.map(q).join(", ");
        const shared = (
          await db.query<{ n: number }>(
            `select coalesce(sum(n), 0)::int as n from (select count(*) as n from ${target} where ${link.toDetails.map((d) => `${q(d)} is not null`).join(" and ")} group by ${cols} having count(*) > 1) s`,
          )
        ).rows[0]!.n;
        notes.push({ list: lists[link.list]!.name, detail: lists[link.toList]!.name, kind: "adjusted", what: "link_not_unique", count: shared });
      }
      continue;
    }
    // What points at another list is looked up by it when lists are joined: it is given an index, as a database would.
    const index = `link_${createHash("sha256").update(`${link.list}(${link.details.join()})`).digest("hex").slice(0, 16)}`;
    await attempt(`create index if not exists ${q(index)} on ${from} (${link.details.map(q).join(", ")})`);
    const name = `link_${createHash("sha256").update(JSON.stringify(link)).digest("hex").slice(0, 16)}`;
    if (!(await attempt(`alter table ${from} add constraint ${q(name)} foreign key (${link.details.map(q).join(", ")}) references ${target} (${link.toDetails.map(q).join(", ")}) not valid`)))
      continue;
    const broken = (
      await db.query<{ n: number }>(
        `select count(*)::int as n from ${from} f where ${link.details.map((d) => `f.${q(d)} is not null`).join(" and ")}
           and not exists (select 1 from ${target} t where ${link.details.map((d, i) => `t.${q(link.toDetails[i]!)} = f.${q(d)}`).join(" and ")})`,
      )
    ).rows[0]!.n;
    if (!broken) {
      stood.push({ ...link });
      continue;
    }
    if (link.how !== "declared") {
      await db.exec(`alter table ${from} drop constraint ${q(name)}`);
      continue;
    }
    stood.push({ ...link, broken });
    notes.push({ list: lists[link.list]!.name, detail: lists[link.toList]!.name, kind: "adjusted", what: "link_broken", count: broken });
  }
  return stood;
}
