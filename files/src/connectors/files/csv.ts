import { createReadStream } from "node:fs";
import { open } from "node:fs/promises";
import { isHeading } from "./excel";
import { Gathering } from "./gathered";
import type { Namer } from "./names";
import { refuse, type Budget } from "./refuse";
import type { FileList, FileNote, RawValue } from "./types";
import type { NumberStyle } from "./values";

/**
 * A .csv file: one list. What separates its values (comma, semicolon, tab or bar) and whether numbers are written
 * with a decimal comma are found from the file itself, and so is its encoding (UTF-8, or the older Windows one that
 * Excel still writes in much of Europe). Read as a stream, one line at a time.
 */

const SEPARATORS = [",", ";", "\t", "|"] as const;

/** The separator that splits the first lines into the same number of values most often. */
export function findSeparator(sample: string): string {
  const lines = sample
    .replace(/"[^"]*"/g, "")
    .split(/\r?\n/)
    .filter((line) => line.trim())
    .slice(0, 20);
  let best: { sep: string; score: number } = { sep: ",", score: -1 };
  for (const sep of SEPARATORS) {
    const counts = lines.map((line) => line.split(sep).length - 1);
    const tally = new Map<number, number>();
    for (const n of counts) if (n > 0) tally.set(n, (tally.get(n) ?? 0) + 1);
    const score = Math.max(0, ...tally.values());
    if (score > best.score) best = { sep, score };
  }
  return best.sep;
}

/** Whether the file is UTF-8 throughout. Read once, as a stream; nothing is kept. */
async function isUtf8(path: string): Promise<boolean> {
  const decoder = new TextDecoder("utf-8", { fatal: true });
  try {
    for await (const chunk of createReadStream(path) as AsyncIterable<Buffer>) decoder.decode(chunk, { stream: true });
    decoder.decode();
    return true;
  } catch {
    return false;
  }
}

/** Splits text into records as it streams in: quotes, doubled quotes and line breaks inside quotes kept. */
class Splitter {
  private field = "";
  private record: string[] = [];
  private quoted = false;
  private quoteAhead = false;
  private wasQuoted = false;
  constructor(private readonly sep: string) {}
  *push(text: string): Generator<string[]> {
    for (const ch of text) {
      if (this.quoted) {
        if (this.quoteAhead) {
          this.quoteAhead = false;
          if (ch === '"') {
            this.field += '"';
            continue;
          }
          this.quoted = false;
        } else if (ch === '"') {
          this.quoteAhead = true;
          continue;
        } else {
          this.field += ch;
          continue;
        }
      }
      if (ch === '"' && !this.field.trim() && !this.wasQuoted) {
        this.quoted = true;
        this.wasQuoted = true;
        this.field = "";
      } else if (ch === this.sep) this.endField();
      else if (ch === "\n") {
        this.endField();
        yield this.record;
        this.record = [];
      } else if (ch !== "\r") this.field += ch;
    }
  }
  *end(): Generator<string[]> {
    if (this.quoteAhead) this.quoted = false;
    if (this.field || this.record.length) {
      this.endField();
      yield this.record;
    }
  }
  private endField() {
    this.record.push(this.wasQuoted ? this.field : this.field.trim());
    this.field = "";
    this.wasQuoted = false;
  }
}

export async function readCsv(
  path: string,
  listName: string,
  work: { folder: string; names: Namer; notes: FileNote[]; budget: Budget },
): Promise<{ lists: FileList[] }> {
  const head = Buffer.alloc(64 * 1024);
  const file = await open(path, "r");
  let got: number;
  try {
    got = (await file.read(head, 0, head.length, 0)).bytesRead;
  } finally {
    await file.close();
  }
  if (head.subarray(0, Math.min(got, 8192)).includes(0))
    throw refuse("This file is not a .csv file that can be read. Save it from your program as .csv and try again");
  const utf8 = await isUtf8(path);
  const encoding = utf8 ? "utf-8" : "windows-1252";
  if (!utf8) work.notes.push({ list: listName, kind: "adjusted", what: "older_encoding" });
  const sample = new TextDecoder(encoding).decode(head.subarray(0, got)).replace(/^\uFEFF/, "");
  const sep = findSeparator(sample);
  const style: NumberStyle = {
    decimalComma: sep !== "," && new RegExp(`(^|[${sep === "\t" ? "\\t" : `\\${sep}`}])"?-?\\d+,\\d+"?(?=[${sep === "\t" ? "\\t" : `\\${sep}`}\\r\\n]|$)`, "m").test(sample),
  };
  if (style.decimalComma) work.notes.push({ list: listName, kind: "adjusted", what: "decimal_comma" });

  work.budget.list();
  const decoder = new TextDecoder(encoding);
  const splitter = new Splitter(sep);
  let gathering: Gathering | undefined;
  const firstTwo: RawValue[][] = [];
  let width = 0;
  let empty = 0;
  let pendingEmpty = 0;
  let outside = 0;
  let noHeading = false;
  const value = (text: string): RawValue => (text.trim() ? text : null);

  const take = async (record: string[]) => {
    const cells = record.map(value);
    if (cells.every((cell) => cell === null)) {
      if (gathering) pendingEmpty++;
      return;
    }
    if (!gathering) {
      firstTwo.push(cells);
      if (firstTwo.length < 2) return;
      const [first, second] = firstTwo as [RawValue[], RawValue[]];
      noHeading = !isHeading(first, second);
      width = Math.max(first.length, noHeading ? second.length : 0);
      const headings = noHeading
        ? Array.from({ length: width }, (_, at) => `Detail ${at + 1}`)
        : first.map((cell, at) => (cell === null ? `Detail ${at + 1}` : String(cell)));
      const seen = new Map<string, number>();
      const unique = headings.map((heading) => {
        const times = (seen.get(heading.toLowerCase()) ?? 0) + 1;
        seen.set(heading.toLowerCase(), times);
        return times > 1 ? `${heading} (${times})` : heading;
      });
      gathering = new Gathering(work.folder, listName, unique, style, work.names);
      for (const row of noHeading ? [first, second] : [second]) {
        work.budget.entry();
        await gathering.add(row.slice(0, width));
      }
      return;
    }
    empty += pendingEmpty;
    pendingEmpty = 0;
    if (cells.slice(width).some((cell) => cell !== null)) outside++;
    work.budget.entry();
    await gathering.add(cells.slice(0, width));
  };

  for await (const chunk of createReadStream(path) as AsyncIterable<Buffer>) {
    const text = decoder.decode(chunk, { stream: true });
    for (const record of splitter.push(text)) await take(record);
  }
  for (const record of splitter.push(decoder.decode())) await take(record);
  for (const record of splitter.end()) await take(record);
  // A file of one line: a heading and nothing under it, or one entry with no heading.
  if (!gathering && firstTwo.length === 1) {
    work.notes.push({ list: listName, kind: "left_out", what: "empty_list" });
    return { lists: [] };
  }
  if (!gathering) throw refuse("This file is empty. Save it again from your program and try again");
  const list = await gathering.finish(work.notes);
  if (noHeading) work.notes.push({ list: listName, kind: "adjusted", what: "no_heading" });
  if (empty) work.notes.push({ list: listName, kind: "left_out", what: "empty_lines", count: empty });
  if (outside) work.notes.push({ list: listName, kind: "left_out", what: "outside_table", count: outside });
  return { lists: [list] };
}
