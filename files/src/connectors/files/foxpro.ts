import { createHash } from "node:crypto";
import { open, readdir, stat, type FileHandle } from "node:fs/promises";
import { basename, dirname, join, resolve, sep } from "node:path";
import { hold, type ReadProgress } from "./access";
import { letteringOf, type Lettering } from "./codepages";
import { keyRank } from "./gathered";
import type { Namer } from "./names";
import { isRefusal, refuse, type Budget } from "./refuse";
import { FILE_LIMITS, type DetailType, type FileDetail, type FileKey, type FileLink, type FileList, type FileNote, type RawValue } from "./types";
import { momentText } from "./values";

/**
 * FoxPro and Visual FoxPro (and the dBASE files they grew from). Each list is a file of its own (.dbf): a short
 * opening that names its details and their kinds, then every entry at a fixed length. Long text is kept in a second
 * file beside it (.fpt for FoxPro, .dbt for dBASE). Visual FoxPro can also keep a container (.dbc, itself a list of
 * the same kind) that gives the lists and details their long names and declares which list points at which.
 *
 * Read here with nothing but this file: the opening is checked before anything is believed (a file that says it
 * holds more than it does is refused), then the entries are read once, a block at a time, and kept aside for
 * loading exactly as an Access list is. Entries marked as deleted are not read. The index files (.cdx, .idx, .ndx)
 * are not used at all.
 */

export interface FoxProWork {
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

interface Field {
  /** The name the list's own file gives it: at most ten letters. */
  name: string;
  type: string;
  /** Where its value starts in an entry, and how long it is. */
  at: number;
  length: number;
  decimals: number;
  system: boolean;
  nullable: boolean;
  binary: boolean;
  numbered: boolean;
  /** Which marks, in the entry's own hidden detail, say this value is nothing, or is shorter than its room. */
  nullBit?: number;
  lengthBit?: number;
}

type MemoKind = "fpt" | "dbt3" | "dbt4";

interface Opening {
  visual: boolean;
  declared: number;
  start: number;
  entryLength: number;
  fields: Field[];
  /** The hidden detail that carries the marks above, where the list has one. */
  marks?: Field;
  lettering: Lettering;
  memo: MemoKind;
  container: boolean;
}

/** The first byte of a file this reader takes, and where each keeps its long text. */
const KINDS: Record<number, { visual: boolean; memo: MemoKind }> = {
  0x03: { visual: false, memo: "dbt3" },
  0x30: { visual: true, memo: "fpt" },
  0x31: { visual: true, memo: "fpt" },
  0x32: { visual: true, memo: "fpt" },
  0x83: { visual: false, memo: "dbt3" },
  0x8b: { visual: false, memo: "dbt4" },
  0xcb: { visual: false, memo: "dbt4" },
  0xf5: { visual: false, memo: "fpt" },
  0xfb: { visual: false, memo: "dbt3" },
};

const BLOCK_BYTES = 1024 * 1024;
/** The longest single piece of long text taken; anything that says it is longer is damage, not text. */
const LONGEST_TEXT = 32 * 1024 * 1024;
const MOST_DETAILS = 255;

const q = (name: string) => `“${name}”`;
const notOne = (file: string) =>
  refuse(`${q(file)} is not a FoxPro or dBASE file that can be read. Check it is the file with your data in it, or open it in FoxPro, copy it to a new file and point to that`);
const damaged = (file: string) =>
  refuse(`${q(file)} is damaged: what it says about itself at its start does not add up. Copy it again from where it is kept, or open it in FoxPro, copy it to a new file and point to that`);
const cutShort = (file: string, holds: number, says: number) =>
  refuse(
    `${q(file)} ends before the entries it says it holds: it says ${says.toLocaleString("en")}, and there is room for ${holds.toLocaleString("en")}. It may have been cut short while it was copied. Copy it again and try again`,
  );
const tooLarge = () =>
  refuse("These FoxPro files together are larger than 300 MB, which is more than can be read at one time. Point to the lists that are needed, in a folder of their own, and try again");

async function readAt(handle: FileHandle, at: number, length: number): Promise<Buffer> {
  const buffer = Buffer.alloc(length);
  let got = 0;
  while (got < length) {
    const { bytesRead } = await handle.read(buffer, got, length - got, at + got);
    if (!bytesRead) break;
    got += bytesRead;
  }
  return got === length ? buffer : buffer.subarray(0, got);
}

/** Text as a FoxPro file pads it: spaces and empty bytes at its end are not part of it, and an empty byte never is. */
function tidy(text: string): string {
  const clean = text.includes("\0") ? text.replaceAll("\0", "") : text;
  let end = clean.length;
  while (end > 0 && (clean.charCodeAt(end - 1) === 32 || clean.charCodeAt(end - 1) === 26)) end--;
  return end === clean.length ? clean : clean.slice(0, end);
}

/** Another file of the same folder, whatever way its name is capitalised (these files come from Windows). */
async function beside(folder: string, name: string): Promise<string | undefined> {
  const wanted = name.toLowerCase();
  const found = (await readdir(folder).catch(() => [] as string[])).find((each) => each.toLowerCase() === wanted);
  return found ? join(folder, found) : undefined;
}

/** The long text kept beside a list, read a piece at a time as the entries ask for it. */
class LongText {
  private read = 0;
  private constructor(
    private readonly handle: FileHandle,
    private readonly size: number,
    private readonly kind: MemoKind,
    private readonly block: number,
    private readonly file: string,
  ) {}

  static async open(path: string, kind: MemoKind): Promise<LongText> {
    const file = basename(path);
    const { size } = await stat(path);
    const handle = await open(path, "r");
    try {
      const head = await readAt(handle, 0, 24);
      let block = 512;
      if (kind === "fpt") {
        if (head.length < 8) throw damaged(file);
        block = head.readUInt16BE(6) || 512;
      } else if (kind === "dbt4" && head.length >= 22) block = head.readUInt16LE(20) || 512;
      return new LongText(handle, size, kind, block, file);
    } catch (error) {
      await handle.close();
      throw error;
    }
  }

  /** The piece that starts at a block, as bytes; null where the entry has none. */
  async at(block: number): Promise<Buffer | null> {
    if (!block) return null;
    const start = block * this.block;
    if (start >= this.size) throw damaged(this.file);
    let bytes: Buffer;
    if (this.kind === "dbt3") {
      // Old dBASE text has no length: it runs to the first end mark.
      const parts: Buffer[] = [];
      let length = 0;
      for (let at = start; ; at += 512) {
        const part = await readAt(this.handle, at, 512);
        const end = part.indexOf(0x1a);
        parts.push(end >= 0 ? part.subarray(0, end) : part);
        length += parts[parts.length - 1]!.length;
        if (end >= 0 || part.length < 512) break;
        if (length > LONGEST_TEXT) throw damaged(this.file);
      }
      bytes = Buffer.concat(parts);
    } else {
      const head = await readAt(this.handle, start, 8);
      if (head.length < 8) throw damaged(this.file);
      const length = this.kind === "fpt" ? head.readUInt32BE(4) : head.readUInt32LE(4) - 8;
      if (length < 0 || length > LONGEST_TEXT || start + 8 + length > this.size) throw damaged(this.file);
      bytes = await readAt(this.handle, start + 8, length);
    }
    // Each piece belongs to one entry. A file whose entries all point at the same long piece is not a real one.
    this.read += bytes.length + 8;
    if (this.read > this.size * 2 + BLOCK_BYTES) throw damaged(this.file);
    return bytes;
  }

  close(): Promise<void> {
    return this.handle.close();
  }
}

/** One list's file, opened and checked, ready to give its entries once. */
class Table {
  deleted = 0;
  private text?: LongText;
  /** The files this list is read from: its own, and the one that holds its long text when it is used. */
  readonly from: string[];
  bytes: number;

  private constructor(
    readonly path: string,
    readonly file: string,
    private readonly handle: FileHandle,
    readonly opening: Opening,
    size: number,
  ) {
    this.from = [path];
    this.bytes = size;
  }

  static async open(path: string): Promise<Table> {
    const file = basename(path);
    const { size } = await stat(path);
    const handle = await open(path, "r");
    try {
      return new Table(path, file, handle, await readOpening(handle, size, file), size);
    } catch (error) {
      await handle.close();
      throw error;
    }
  }

  /** Opens the file that holds this list's long text. Asked for only when a detail that is read keeps its text there. */
  async withLongText(container = false): Promise<void> {
    const stem = this.file.replace(/\.[^.]+$/, "");
    const ending = container ? ".dct" : this.opening.memo === "fpt" ? ".fpt" : ".dbt";
    const path = await beside(dirname(this.path), `${stem}${ending}`);
    if (!path)
      throw refuse(
        `${q(this.file)} keeps its long text in a second file, ${q(`${stem}${ending}`)}, which is not in the same folder. Put the two files side by side and try again`,
      );
    this.text = await LongText.open(path, container ? "fpt" : this.opening.memo);
    this.from.push(path);
    this.bytes += (await stat(path)).size;
  }

  /** Every entry not marked as deleted, in the file's order, read a block at a time. */
  async *entries(each?: (read: number) => void): AsyncGenerator<Buffer> {
    const { declared, start, entryLength } = this.opening;
    const perBlock = Math.max(1, Math.floor(BLOCK_BYTES / entryLength));
    for (let read = 0; read < declared; ) {
      const take = Math.min(perBlock, declared - read);
      const block = await readAt(this.handle, start + read * entryLength, take * entryLength);
      if (block.length < take * entryLength) throw cutShort(this.file, read + Math.floor(block.length / entryLength), declared);
      for (let n = 0; n < take; n++) {
        const entry = block.subarray(n * entryLength, (n + 1) * entryLength);
        if (entry[0] === 0x2a) this.deleted++;
        else yield entry;
      }
      read += take;
      each?.(read);
      // The page that shows how far the reading has gone is answered between blocks.
      await new Promise((done) => setImmediate(done));
    }
  }

  private marked(entry: Buffer, bit: number | undefined): boolean {
    const marks = this.opening.marks;
    if (bit === undefined || !marks) return false;
    const byte = entry[marks.at + (bit >> 3)];
    return byte !== undefined && (byte & (1 << (bit & 7))) !== 0;
  }

  /** The long piece an entry points at, as bytes. */
  async longBytes(entry: Buffer, field: Field): Promise<Buffer | null> {
    if (!this.text) return null;
    const raw = entry.subarray(field.at, field.at + field.length);
    const block = field.length === 4 ? raw.readUInt32LE(0) : Number(raw.toString("latin1").trim() || 0);
    if (!Number.isSafeInteger(block) || block < 0) return null;
    return this.text.at(block);
  }

  /** One value of an entry, already in its detail's kind. */
  async value(entry: Buffer, field: Field): Promise<RawValue> {
    if (this.marked(entry, field.nullBit)) return null;
    const raw = entry.subarray(field.at, field.at + field.length);
    const { lettering } = this.opening;
    switch (field.type) {
      case "C":
        return tidy(lettering.decode(raw));
      case "V": {
        // A value shorter than its room says how long it is in the room's last byte.
        const length = this.marked(entry, field.lengthBit) ? Math.min(raw[raw.length - 1] ?? 0, raw.length - 1) : raw.length;
        return lettering.decode(raw.subarray(0, length)).replaceAll("\0", "");
      }
      case "N":
      case "F": {
        const text = raw.toString("latin1").replaceAll("\0", "").trim();
        if (!/^[-+]?(\d+\.?\d*|\.\d+)([eE][-+]?\d+)?$/.test(text)) return null;
        if (detailKind(field, this.opening) === "whole") {
          const whole = Number(text);
          return Number.isSafeInteger(whole) ? whole : null;
        }
        // Kept as written, so no decimal is lost.
        return text.replace(/^\+/, "");
      }
      case "I":
        return raw.readInt32LE(0);
      case "Y": {
        // Money is kept as a whole number of ten-thousandths: written out exactly.
        const units = raw.readBigInt64LE(0);
        const size = units < 0n ? -units : units;
        return `${units < 0n ? "-" : ""}${size / 10000n}.${String(size % 10000n).padStart(4, "0")}`;
      }
      case "B": {
        const number = raw.readDoubleLE(0);
        return Number.isFinite(number) ? number : null;
      }
      case "L": {
        const letter = String.fromCharCode(raw[0] ?? 32);
        return "TtYy".includes(letter) ? true : "FfNn".includes(letter) ? false : null;
      }
      case "D": {
        const text = raw.toString("latin1");
        const found = /^(\d{4})(\d{2})(\d{2})$/.exec(text);
        if (!found) return null;
        const [y, m, d] = [Number(found[1]), Number(found[2]), Number(found[3])];
        const date = new Date(Date.UTC(2000, m - 1, d));
        date.setUTCFullYear(y);
        return y >= 1 && date.getUTCMonth() === m - 1 && date.getUTCDate() === d ? `${found[1]}-${found[2]}-${found[3]}` : null;
      }
      case "T": {
        // A day counted from long ago, and the thousandths of a second since that day began.
        const day = raw.readUInt32LE(0);
        const ms = raw.readUInt32LE(4);
        if (!day || day === 0x20202020 || ms >= 86_400_000) return null;
        const moment = new Date((day - 2_440_588) * 86_400_000 + ms);
        const year = moment.getUTCFullYear();
        return Number.isNaN(moment.getTime()) || year < 1 || year > 9999 ? null : momentText(moment);
      }
      case "M": {
        const bytes = await this.longBytes(entry, field);
        return bytes ? tidy(lettering.decode(bytes)) : null;
      }
      default:
        return null;
    }
  }

  async close(): Promise<void> {
    await this.text?.close().catch(() => undefined);
    await this.handle.close().catch(() => undefined);
  }
}

/** What a detail holds, from the kind its file declares; undefined for what is not read (pictures, raw bytes). */
function detailKind(field: Field, opening: Opening): DetailType | undefined {
  switch (field.type) {
    case "C":
    case "V":
      return "text";
    case "M":
      return field.binary ? undefined : "text";
    case "N":
    case "F":
      return field.decimals === 0 && field.length <= 15 ? "whole" : "number";
    case "I":
      return "whole";
    case "Y":
      return "number";
    case "B":
      // A number in Visual FoxPro; in dBASE the same letter is a picture kept in the second file.
      return opening.visual && field.length === 8 ? "number" : undefined;
    case "L":
      return "yesno";
    case "D":
      return "date";
    case "T":
      return "datetime";
    default:
      return undefined;
  }
}

/** The room each kind must have, where the kind fixes it: a file that says otherwise is damaged. */
const ROOM: Record<string, number[]> = { I: [4], Y: [8], T: [8], D: [8], L: [1], M: [4, 10], G: [4, 10], P: [4, 10], W: [4, 10] };

async function readOpening(handle: FileHandle, size: number, file: string): Promise<Opening> {
  const head = await readAt(handle, 0, 32);
  if (head.length < 32) throw notOne(file);
  const kind = KINDS[head[0]!];
  if (!kind) throw notOne(file);
  const declared = head.readUInt32LE(4);
  const start = head.readUInt16LE(8);
  const entryLength = head.readUInt16LE(10);
  if (start < 65 || start > size || entryLength < 2) throw damaged(file);
  const all = await readAt(handle, 0, start);
  const lettering = letteringOf(head[29]!);
  const fields: Field[] = [];
  let at = 1;
  let ended = false;
  for (let p = 32; p < start; p += 32) {
    if (all[p] === 0x0d) {
      ended = true;
      break;
    }
    if (p + 32 > start || fields.length >= MOST_DETAILS + 1) throw damaged(file);
    const type = String.fromCharCode(all[p + 11]!);
    const nameEnd = all.indexOf(0, p);
    const name = lettering.decode(all.subarray(p, Math.min(nameEnd < 0 ? p + 11 : nameEnd, p + 11))).trim();
    // Plain text may be longer than one byte can say: the byte kept for decimals then carries the rest.
    const length = type === "C" ? all[p + 16]! + all[p + 17]! * 256 : all[p + 16]!;
    const flags = kind.visual ? all[p + 18]! : 0;
    if (!name || !/^[\x21-\x7e]$/.test(type) || (ROOM[type] && !ROOM[type].includes(length)) || (type === "B" && kind.visual && length !== 8))
      throw damaged(file);
    fields.push({
      name,
      type,
      at,
      length,
      decimals: type === "C" ? 0 : all[p + 17]!,
      system: (flags & 0x01) !== 0 || type === "0",
      nullable: (flags & 0x02) !== 0,
      binary: (flags & 0x04) !== 0,
      numbered: (flags & 0x0c) === 0x0c,
    });
    at += length;
  }
  if (!ended || !fields.length || at > entryLength) throw damaged(file);
  const room = Math.floor((size - start) / entryLength);
  if (declared > room) throw cutShort(file, room, declared);
  // The hidden detail of marks: one for each value that may be shorter than its room, one for each that may be nothing.
  const marks = fields.find((field) => field.type === "0");
  if (marks) {
    let bit = 0;
    for (const field of fields) {
      if (field.type === "0") continue;
      if (field.type === "V" || field.type === "Q") field.lengthBit = bit++;
      if (field.nullable) field.nullBit = bit++;
    }
    if (bit > marks.length * 8) throw damaged(file);
  }
  return { visual: kind.visual, declared, start, entryLength, fields, ...(marks ? { marks } : {}), lettering, memo: kind.memo, container: (head[28]! & 0x04) !== 0 };
}

/** What the container says of one list: its long names, and which of its details its links go by. */
interface Said {
  /** The long name of each detail, in the list's own order; used only when there is one for every detail. */
  long?: string[];
  /** Details (by the short name in the list's own file) that the container makes the list's key, or that links point at. */
  primary?: string;
  pointedAt?: string[];
}

interface ReadTable {
  list: FileList;
  /** The identifier of each detail read, by the short name in the list's own file, in lower case. */
  byShort: Map<string, string>;
}

/**
 * Reads one list's file, ONCE: counts the entries as they are (those marked as deleted are not read), notes how
 * many values are empty and which detail tells entries apart, makes the fingerprint, and keeps the entries aside.
 */
async function readTable(table: Table, name: string, place: { at: number; of: number; before: number }, work: FoxProWork, said: Said = {}): Promise<ReadTable | null> {
  const { notes, names } = work;
  const { opening } = table;
  work.budget.list();
  const shown = opening.fields.filter((field) => !field.system);
  const long = said.long && said.long.length === shown.length ? said.long : undefined;
  const titled = shown.map((field, at) => ({ field, name: long?.[at] || field.name, type: detailKind(field, opening) }));
  const secret = (detail: string) => work.secret?.(detail) ?? false;
  const kept = titled.filter((each): each is { field: Field; name: string; type: DetailType } => each.type !== undefined && !secret(each.name));
  if (kept.some((each) => each.field.type === "M")) await table.withLongText();
  if (place.before + table.bytes > FILE_LIMITS.bytes) throw tooLarge();
  if (opening.fields.length > MOST_DETAILS + 1 || kept.length > FILE_LIMITS.details) throw damaged(table.file);
  const ident = names.list(name);

  const short = (text: string) => text.toLowerCase();
  const pointedAt = new Set((said.pointedAt ?? []).map(short));
  const candidates = kept
    .map((each, at) => ({
      at,
      rank: each.field.numbered ? -2 : pointedAt.has(short(each.field.name)) ? -1 : said.primary && short(said.primary) === short(each.field.name) ? -0.5 : keyRank(each.name, name, at),
    }))
    .filter((each): each is { at: number; rank: number } => each.rank !== null && (kept[each.at]!.type === "whole" || kept[each.at]!.type === "text"))
    .sort((a, b) => a.rank - b.rank || a.at - b.at)
    .slice(0, 4)
    .map((each) => ({ ...each, values: new Set<string>(), ok: true }));
  const empty = kept.map(() => 0);
  const hash = createHash("sha256");
  const held = hold(work.folder, `${ident}.jsonl`, hash);
  let count = 0;
  const tell = () => work.progress?.({ list: name, at: place.at, of: place.of, done: count, about: Math.max(opening.declared - table.deleted, count) });
  try {
    for await (const entry of table.entries(tell)) {
      if (!kept.length) continue;
      work.budget.entry();
      count++;
      const values: RawValue[] = [];
      for (const each of kept) values.push(await table.value(entry, each.field));
      values.forEach((value, at) => {
        if (value === null || value === "") empty[at]!++;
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
  } finally {
    await held.close();
  }
  if (table.deleted) notes.push({ list: name, kind: "left_out", what: "deleted_entries", count: table.deleted });
  if (!count) {
    notes.push({ list: name, kind: "left_out", what: kept.length || !opening.declared ? "empty_list" : "no_table" });
    work.budget.unlist();
    return null;
  }
  for (const each of titled.filter((one) => one.type === undefined)) notes.push({ list: name, detail: each.name, kind: "left_out", what: "pictures" });
  for (const each of titled.filter((one) => one.type !== undefined && secret(one.name)))
    notes.push({ list: name, detail: each.name, kind: "left_out", what: "sign_in_secret" });
  if (!opening.lettering.known) notes.push({ list: name, kind: "adjusted", what: "older_encoding" });

  const details: FileDetail[] = kept.map((each, at) => ({ name: each.name, ident: names.detail(name, each.name, at), type: each.type, empty: empty[at]! }));
  const chosen = candidates.find((each) => each.ok);
  const key: FileKey | null = chosen
    ? {
        details: [details[chosen.at]!.ident],
        how: chosen.rank === -1 ? "declared" : "inferred",
        why: chosen.rank === -2 ? "autonumber" : chosen.rank === -1 ? "linked" : "all_different",
      }
    : null;
  if (!key) notes.push({ list: name, kind: "adjusted", what: "no_key" });
  return {
    list: { name, ident, entries: count, details, key, fingerprint: hash.digest("hex"), rows: () => held.rows() },
    byShort: new Map(kept.map((each, at) => [short(each.field.name), details[at]!.ident])),
  };
}

/** A FoxPro refusal as it is, anything else as a file that could not be read through. */
const orRefuse = (file: string) => (error: unknown): never => {
  if (isRefusal(error)) throw error;
  throw refuse(`${q(file)} could not be read all the way through. Copy it again from where it is kept, or open it in FoxPro, copy it to a new file and point to that`);
};

export interface FoxProRead {
  lists: FileList[];
  links: FileLink[];
  /** Every other file the entries were read from, so a change in any of them is seen. */
  beside: string[];
}

/** One list's file on its own: the list goes by the file's name. */
export async function readDbf(path: string, name: string, work: FoxProWork): Promise<FoxProRead> {
  const table = await Table.open(path);
  try {
    const read = await readTable(table, (work.label ?? ((n: string) => n))(name), { at: 1, of: 1, before: 0 }, work);
    return { lists: read ? [read.list] : [], links: [], beside: table.from.filter((each) => each !== path) };
  } catch (error) {
    return orRefuse(table.file)(error);
  } finally {
    await table.close();
  }
}

interface Thing {
  id: number;
  parent: number;
  type: string;
  name: string;
  said: Map<number, Buffer>;
}

/** What the container keeps about one thing: numbered pieces, each with its own length before it. */
function pieces(bytes: Buffer | null): Map<number, Buffer> {
  const found = new Map<number, Buffer>();
  if (!bytes) return found;
  for (let p = 0; p + 7 <= bytes.length; ) {
    const total = bytes.readUInt32LE(p);
    const idLength = bytes.readUInt16LE(p + 4);
    if (total < 6 + idLength || idLength < 1 || p + total > bytes.length) break;
    found.set(bytes[p + 6]!, bytes.subarray(p + 6 + idLength, p + total));
    p += total;
  }
  return found;
}

/** The numbered pieces read here: where a list's file is, its key's index, and the three that make a link. */
const PIECE = { path: 1, childTag: 13, parentList: 18, parentTag: 19, primaryTag: 20 } as const;

/**
 * A Visual FoxPro container (.dbc): the lists it names are read from their own files beside it, under their long
 * names. A link it declares is declared between two INDEXES, and what an index is made of is written only in the
 * index file, which is not read; so a link is taken where the index goes by the name of a detail (the usual way),
 * and otherwise left to be found from names and values like any other.
 */
export async function readContainer(path: string, work: FoxProWork): Promise<FoxProRead> {
  const folder = dirname(resolve(path));
  const container = await Table.open(path);
  const besides: string[] = [];
  let bytes = 0;
  const things: Thing[] = [];
  try {
    const field = (name: string) => container.opening.fields.find((each) => each.name.toLowerCase() === name);
    const [id, parent, type, title, property] = [field("objectid"), field("parentid"), field("objecttype"), field("objectname"), field("property")];
    if (!id || !parent || !type || !title || !property || property.type !== "M")
      throw refuse(`${q(container.file)} is not a FoxPro container that can be read. Point to the folder that holds its lists (the .dbf files) instead`);
    await container.withLongText(true);
    const text = (bytes: Buffer | undefined) => (bytes ? tidy(container.opening.lettering.decode(bytes)) : "");
    for await (const entry of container.entries()) {
      if (things.length > 100_000) throw damaged(container.file);
      things.push({
        id: Number(await container.value(entry, id)),
        parent: Number(await container.value(entry, parent)),
        type: String((await container.value(entry, type)) ?? "").trim().toLowerCase(),
        name: String((await container.value(entry, title)) ?? "").trim(),
        said: pieces(await container.longBytes(entry, property)),
      });
    }
    besides.push(...container.from.filter((each) => each !== path));
    bytes += container.bytes;
    const label = work.label ?? ((n: string) => n);
    const tables = things.filter((thing) => thing.type === "table" && thing.name);
    const tableByName = new Map(tables.map((thing) => [thing.name.toLowerCase(), thing]));

    // Where each list's file is: beside the container, or in a folder under it; never anywhere else.
    const placed = new Map<number, string>();
    for (const thing of tables) {
      const written = text(thing.said.get(PIECE.path)).replace(/\\/g, "/") || `${thing.name}.dbf`;
      let at: string | undefined = folder;
      for (const part of written.split("/").filter((each) => each && each !== ".")) at = at && part !== ".." ? await beside(at, part) : undefined;
      // A container moved from another machine may still say where its lists used to be: they are looked for beside it.
      if (!at || at === folder) at = await beside(folder, written.split("/").pop() ?? "");
      if (at && at !== folder && resolve(at).startsWith(folder + sep) && (await stat(at).then((s) => s.isFile(), () => false))) placed.set(thing.id, at);
      else work.notes.push({ list: label(thing.name), kind: "left_out", what: "linked_list" });
    }

    // The details of each list as its own file has them, to match what the container says to them.
    const shorts = new Map<number, string[]>();
    const longs = new Map<number, string[]>();
    for (const thing of tables) {
      const file = placed.get(thing.id);
      if (!file) continue;
      const table = await Table.open(file);
      try {
        shorts.set(thing.id, table.opening.fields.filter((each) => !each.system).map((each) => each.name.toLowerCase()));
      } finally {
        await table.close();
      }
      longs.set(thing.id, things.filter((each) => each.type === "field" && each.parent === thing.id).sort((a, b) => a.id - b.id).map((each) => each.name));
    }
    /** The detail an index goes by, where the index is named as the detail is. */
    const detailOf = (table: number, tag: string): string | undefined => {
      const wanted = tag.toLowerCase();
      const short = shorts.get(table) ?? [];
      if (!wanted) return undefined;
      if (short.includes(wanted)) return wanted;
      const long = longs.get(table) ?? [];
      const at = long.length === short.length ? long.findIndex((each) => each.toLowerCase() === wanted || each.toLowerCase().slice(0, 10) === wanted) : -1;
      return at >= 0 ? short[at] : undefined;
    };
    const declared: { from: number; detail: string; to: number; toDetail: string }[] = [];
    for (const thing of things.filter((each) => each.type === "relation")) {
      const to = tableByName.get(text(thing.said.get(PIECE.parentList)).toLowerCase());
      if (!to || !placed.has(to.id) || !placed.has(thing.parent)) continue;
      const detail = detailOf(thing.parent, text(thing.said.get(PIECE.childTag)));
      const toDetail = detailOf(to.id, text(thing.said.get(PIECE.parentTag)));
      if (detail && toDetail) declared.push({ from: thing.parent, detail, to: to.id, toDetail });
    }

    const lists: FileList[] = [];
    const read = new Map<number, ReadTable>();
    const reading = tables.filter((thing) => placed.has(thing.id));
    for (const [at, thing] of reading.entries()) {
      const file = placed.get(thing.id)!;
      const table = await Table.open(file);
      try {
        const primary = detailOf(thing.id, text(thing.said.get(PIECE.primaryTag)));
        const one = await readTable(table, label(thing.name), { at: at + 1, of: reading.length, before: bytes }, work, {
          long: longs.get(thing.id) ?? [],
          ...(primary ? { primary } : {}),
          pointedAt: declared.filter((each) => each.to === thing.id).map((each) => each.toDetail),
        });
        besides.push(...table.from);
        bytes += table.bytes;
        if (one) {
          read.set(thing.id, one);
          lists.push(one.list);
        }
      } catch (error) {
        orRefuse(table.file)(error);
      } finally {
        await table.close();
      }
    }
    const links: FileLink[] = [];
    for (const each of declared) {
      const from = read.get(each.from);
      const to = read.get(each.to);
      const detail = from?.byShort.get(each.detail);
      const toDetail = to?.byShort.get(each.toDetail);
      if (from && to && detail && toDetail) links.push({ list: from.list.ident, details: [detail], toList: to.list.ident, toDetails: [toDetail], how: "declared" });
    }
    return { lists, links, beside: [...new Set(besides)] };
  } catch (error) {
    return orRefuse(container.file)(error);
  } finally {
    await container.close();
  }
}
