import { createHash, type Hash } from "node:crypto";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import MDBReader from "mdb-reader";
import { keyRank } from "./gathered";
import type { Namer } from "./names";
import { isRefusal, refuse, type Budget } from "./refuse";
import type { DetailType, FileDetail, FileKey, FileLink, FileList, FileNote, RawValue } from "./types";
import { Spool } from "./spool";
import { dateText, momentText } from "./values";

/**
 * A Microsoft Access database (.mdb, .accdb). Its own tables are its lists, with the types Access declares for
 * them. The links it declares (its own relationships list) are read as declared; its keys are not exposed by the
 * reader, so a key is the table's own numbering (AutoNumber), else the target of a declared link, else a detail
 * whose values are all present and all different, preferring names like ID, OrderID, No, Code. System and linked
 * tables are left out, and so are pictures and attachments, each said.
 *
 * The reader needs the whole file in memory (at most 300 MB); entries are read from it a block at a time, once.
 */

/** The narrow part of the Access reader used here, so a stand-in can be given in tests. */
export interface AccessColumn {
  name: string;
  type: string;
  autoLong?: boolean;
  precision?: number;
  scale?: number;
}
export interface AccessTable {
  name: string;
  rowCount: number;
  getColumns(): AccessColumn[];
  getData(options?: { columns?: readonly string[]; rowOffset?: number; rowLimit?: number }): Record<string, unknown>[];
}
export interface AccessDatabase {
  getPassword(): string | null;
  getTableNames(options?: { normalTables?: boolean; systemTables?: boolean; linkedTables?: boolean }): string[];
  getTable(name: string): AccessTable;
}

const BLOCK = 5000;
const LEFT_OUT_TYPES = new Set(["binary", "ole", "complex"]);

const typeOf = (column: AccessColumn): DetailType => {
  switch (column.type) {
    case "boolean":
      return "yesno";
    case "byte":
    case "integer":
    case "long":
    case "bigint":
      return "whole";
    case "currency":
    case "float":
    case "double":
    case "numeric":
      return "number";
    case "datetime":
      return "datetime";
    default:
      return "text";
  }
};

const valueOf = (value: unknown, type: DetailType): RawValue => {
  if (value === null || value === undefined) return null;
  switch (type) {
    case "yesno":
      return Boolean(value);
    case "whole":
      return typeof value === "bigint" ? Number(value) : Number(value);
    case "number":
      // Currency and decimal come as exact text; kept as it is, so no cent is lost.
      return typeof value === "string" ? value : Number(value);
    case "date":
      return value instanceof Date ? dateText(value) : String(value);
    case "datetime":
      return value instanceof Date ? momentText(value) : String(value);
    default:
      return typeof value === "string" ? value : String(value);
  }
};

const midnight = (date: Date) => date.getUTCHours() === 0 && date.getUTCMinutes() === 0 && date.getUTCSeconds() === 0 && date.getUTCMilliseconds() === 0;

interface Relationship {
  name: string;
  from: string;
  to: string;
  pairs: { at: number; from: string; to: string }[];
}

/** The file's own relationships list, where the reader can read it. */
function relationships(db: AccessDatabase): Relationship[] {
  try {
    if (!db.getTableNames({ normalTables: false, systemTables: true }).includes("MSysRelationships")) return [];
    const rows = db.getTable("MSysRelationships").getData();
    const byName = new Map<string, Relationship>();
    for (const row of rows) {
      const name = String(row.szRelationship ?? "");
      const from = String(row.szObject ?? "");
      const to = String(row.szReferencedObject ?? "");
      if (!name || !from || !to) continue;
      const each = byName.get(name) ?? { name, from, to, pairs: [] };
      each.pairs.push({ at: Number(row.icolumn ?? 0), from: String(row.szColumn ?? ""), to: String(row.szReferencedColumn ?? "") });
      byName.set(name, each);
    }
    return [...byName.values()].map((each) => ({ ...each, pairs: each.pairs.sort((a, b) => a.at - b.at) }));
  } catch {
    return [];
  }
}

export function openAccess(buffer: Buffer): AccessDatabase {
  let db: MDBReader;
  try {
    db = new MDBReader(buffer);
  } catch (error) {
    if (error instanceof Error && /password|encrypt|decrypt|verif|codec/i.test(error.message))
      throw refuse("This Access file is protected with a password. Open it in Access, remove the password (File, Info, Decrypt Database), save it and try again");
    throw refuse("This file is not an Access database that can be read. Open it in Access, use Compact and Repair, and try again");
  }
  return db as unknown as AccessDatabase;
}

/** How far a reading has gone, for whoever is watching: the list being read and how many of its entries so far. */
export interface ReadProgress {
  list: string;
  /** Which list this is, and how many there are to read (lists with nothing in them included). */
  at: number;
  of: number;
  done: number;
  /** What the file itself says the list holds. Access does not always keep this up to date, so it is only a guide. */
  about: number;
}

export interface AccessWork {
  names: Namer;
  notes: FileNote[];
  budget: Budget;
  label?: (name: string) => string;
  /** Where the entries wait between reading and loading; held in memory when not given (small files, tests). */
  folder?: string;
  /** A detail never to be read, by its name (a sign-in secret): left out of the reading itself. */
  secret?: (detail: string) => boolean;
  progress?: (progress: ReadProgress) => void;
}

export async function readAccess(path: string, work: AccessWork, open: (buffer: Buffer) => AccessDatabase = openAccess): Promise<{ lists: FileList[]; links: FileLink[] }> {
  const db = open(await readFile(path));
  try {
    return await readDatabase(db, work);
  } catch (error) {
    if (isRefusal(error)) throw error;
    if (error instanceof Error && /password|encrypt|decrypt|verif/i.test(error.message))
      throw refuse("This Access file is protected with a password. Open it in Access, remove the password (File, Info, Decrypt Database), save it and try again");
    throw refuse("This Access file could not be read all the way through. Open it in Access, use Compact and Repair, and try again");
  }
}

/** Entries waiting between the one reading of a list and its loading: on disk where a folder is given. */
export interface Held {
  write(row: RawValue[]): Promise<void>;
  close(): Promise<void>;
  rows(): AsyncIterable<RawValue[]>;
}
export function hold(folder: string | undefined, file: string, hash: Hash): Held {
  if (folder) return new Spool(join(folder, file), hash);
  const kept: RawValue[][] = [];
  return {
    write: async (row) => {
      hash.update(`${JSON.stringify(row.map((v) => (v instanceof Date ? { $d: v.toISOString() } : v)))}\n`);
      kept.push(row);
    },
    close: async () => undefined,
    async *rows() {
      yield* kept;
    },
  };
}

/** A value as the reader gives it, as it is held until its detail's type is settled. */
const heldValue = (value: unknown): RawValue =>
  value === undefined || value === null
    ? null
    : typeof value === "bigint"
      ? Number(value)
      : value instanceof Date || typeof value === "string" || typeof value === "number" || typeof value === "boolean"
        ? value
        : String(value);

/**
 * Reads the database's lists, each ONCE: the one pass settles what the declaration does not say (which moments are
 * plain dates, how many are empty, which detail tells entries apart), counts the entries as they really are, makes
 * the list's fingerprint, and keeps the entries aside (on disk, in the reading's own folder) for loading.
 *
 * The number of entries a table declares is not trusted: Access does not always keep it up to date (in the first
 * real system six lists held more entries than they declared, up to 1,308 more), so a list is read until it ends.
 */
export async function readDatabase(db: AccessDatabase, work: AccessWork): Promise<{ lists: FileList[]; links: FileLink[] }> {
  const { notes, names } = work;
  if (db.getPassword())
    throw refuse("This Access file is protected with a password. Open it in Access, remove the password (File, Info, Decrypt Database), save it and try again");
  const label = work.label ?? ((name: string) => name);
  const own = db.getTableNames({ normalTables: true });
  for (const linked of db.getTableNames({ normalTables: false, linkedTables: true }).filter((name) => !own.includes(name)))
    notes.push({ list: label(linked), kind: "left_out", what: "linked_list" });
  const declared = relationships(db).filter((r) => own.includes(r.from) && own.includes(r.to));
  const lists: FileList[] = [];

  const listOf = new Map<string, FileList>();
  for (const [place, source] of own.entries()) {
    const table = db.getTable(source);
    const name = label(source);
    work.budget.list();
    const columns = table.getColumns();
    const secret = (column: AccessColumn) => work.secret?.(column.name) ?? false;
    const kept = columns.filter((column) => !LEFT_OUT_TYPES.has(column.type) && !secret(column));
    const ident = names.list(name);
    const types = kept.map(typeOf);
    const wanted = kept.map((c) => c.name);

    const linkedTo = declared.filter((r) => r.to === source && r.pairs.length === 1).map((r) => r.pairs[0]!.to);
    const candidates = kept
      .map((column, at) => ({
        at,
        rank: column.autoLong ? -2 : linkedTo.includes(column.name) ? -1 : keyRank(column.name, name, at),
      }))
      .filter((each): each is { at: number; rank: number } => each.rank !== null && (types[each.at] === "whole" || types[each.at] === "text"))
      .sort((a, b) => a.rank - b.rank || a.at - b.at)
      .slice(0, 4)
      .map((each) => ({ ...each, values: new Set<string>(), ok: true }));
    const empty = kept.map(() => 0);
    const allMidnight = kept.map((_, at) => types[at] === "datetime");
    const hash = createHash("sha256");
    const held = hold(work.folder, `${ident}.jsonl`, hash);
    let count = 0;
    try {
      if (kept.length)
        for (let offset = 0; ; offset += BLOCK) {
          const block = table.getData({ columns: wanted, rowOffset: offset, rowLimit: BLOCK });
          for (const row of block) {
            work.budget.entry();
            count++;
            const values = kept.map((column) => heldValue(row[column.name]));
            values.forEach((value, at) => {
              if (value === null || value === "") empty[at]!++;
              else if (allMidnight[at] && !(value instanceof Date && midnight(value))) allMidnight[at] = false;
            });
            for (const each of candidates) {
              if (!each.ok) continue;
              const value = values[each.at];
              const text = value === null || value === undefined ? "" : String(value);
              if (!text || each.values.has(text)) {
                each.ok = false;
                each.values.clear();
              } else each.values.add(text);
            }
            await held.write(values);
          }
          work.progress?.({ list: name, at: place + 1, of: own.length, done: count, about: Math.max(table.rowCount, count) });
          // The page that shows how far the reading has gone is answered between blocks.
          await new Promise((resolve) => setImmediate(resolve));
          if (block.length < BLOCK) break;
        }
    } finally {
      await held.close();
    }
    if (!count) {
      notes.push({ list: name, kind: "left_out", what: "empty_list" });
      work.budget.unlist();
      continue;
    }
    for (const column of columns.filter((each) => LEFT_OUT_TYPES.has(each.type)))
      notes.push({ list: name, detail: column.name, kind: "left_out", what: "pictures" });
    for (const column of columns.filter((each) => !LEFT_OUT_TYPES.has(each.type) && secret(each)))
      notes.push({ list: name, detail: column.name, kind: "left_out", what: "sign_in_secret" });
    if (!kept.length) {
      notes.push({ list: name, kind: "left_out", what: "no_table" });
      work.budget.unlist();
      continue;
    }
    allMidnight.forEach((plain, at) => {
      if (plain) types[at] = "date";
    });
    const details: FileDetail[] = kept.map((column, at) => ({
      name: column.name,
      ident: names.detail(name, column.name, at),
      type: types[at]!,
      empty: empty[at]!,
    }));
    const chosen = candidates.find((each) => each.ok);
    const key: FileKey | null = chosen
      ? {
          details: [details[chosen.at]!.ident],
          how: chosen.rank === -1 ? "declared" : "inferred",
          why: chosen.rank === -2 ? "autonumber" : chosen.rank === -1 ? "linked" : "all_different",
        }
      : null;
    if (!key) notes.push({ list: name, kind: "adjusted", what: "no_key" });
    const finalTypes = details.map((d) => d.type);
    listOf.set(source, {
      name,
      ident,
      entries: count,
      details,
      key,
      fingerprint: hash.digest("hex"),
      async *rows() {
        for await (const row of held.rows()) yield row.map((value, at) => valueOf(value, finalTypes[at]!));
      },
    });
    lists.push(listOf.get(source)!);
  }

  const identOf = (list: string, detail: string) => listOf.get(list)?.details.find((each) => each.name === detail)?.ident;
  const links: FileLink[] = [];
  for (const r of declared) {
    const from = listOf.get(r.from);
    const to = listOf.get(r.to);
    if (!from || !to) continue;
    const details = r.pairs.map((pair) => identOf(r.from, pair.from));
    const toDetails = r.pairs.map((pair) => identOf(r.to, pair.to));
    if (details.some((d) => !d) || toDetails.some((d) => !d)) continue;
    links.push({ list: from.ident, details: details as string[], toList: to.ident, toDetails: toDetails as string[], how: "declared" });
  }
  return { lists, links };
}
