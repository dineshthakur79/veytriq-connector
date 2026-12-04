import { Gathering } from "./gathered";
import type { Namer } from "./names";
import { isRefusal, refuse, type Budget } from "./refuse";
import type { FileList, FileNote, RawValue } from "./types";
import { openZip, scan, type Zip } from "./zip";

/**
 * An Excel workbook (.xlsx). Each sheet that holds a table becomes a list. The table is found the way a person
 * finds it: the heading line is the first where most cells are short words and the line below holds values; title
 * lines above it, empty lines inside it, a totals line at its foot and anything written below it are left out, and
 * each is said. Hidden sheets, chart sheets, charts and merged cells are said too. The cells are read as a stream,
 * one line at a time, straight from the workbook's own parts, so a large workbook is never held whole. (The
 * cell reader of the Excel package was tried first: it stops on workbooks whose list of sheets comes after the
 * sheets, which its own writer produces, and loses dates there.)
 */

const xmlText = (text: string) =>
  text
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">")
    .replace(/&quot;/g, '"')
    .replace(/&apos;/g, "'")
    .replace(/&#(\d+);/g, (_, n: string) => String.fromCodePoint(Number(n)))
    .replace(/&amp;/g, "&");

const attributes = (tag: string) =>
  Object.fromEntries([...tag.matchAll(/([\w:]+)="([^"]*)"/g)].map((m) => [m[1]!, xmlText(m[2]!)]));

const relations = (xml: string | undefined) =>
  [...(xml ?? "").matchAll(/<Relationship\b[^>]*>/g)].map((m) => attributes(m[0]));

/** `../drawings/drawing1.xml` from `xl/worksheets/_rels/`, as the path inside the zip. */
const resolve = (from: string, target: string) => {
  if (target.startsWith("/")) return target.slice(1);
  const parts = from.split("/").slice(0, -1);
  for (const step of target.split("/")) {
    if (step === "..") parts.pop();
    else if (step !== ".") parts.push(step);
  }
  return parts.join("/");
};

export const columnLetter = (at: number) => {
  let n = at + 1;
  let s = "";
  while (n > 0) {
    s = String.fromCharCode(65 + ((n - 1) % 26)) + s;
    n = Math.floor((n - 1) / 26);
  }
  return s;
};

interface SheetInfo {
  name: string;
  state: "visible" | "hidden" | "veryHidden";
  chartSheet: boolean;
  merged: string[];
  charts: number;
  /** The part the sheet is kept in, such as xl/worksheets/sheet2.xml. */
  file: string;
}

/** What the cell reader does not say, read from the workbook's own parts. */
async function lookInside(zip: Zip): Promise<{ sheets: SheetInfo[]; changedAt: Date | null; date1904: boolean }> {
  const workbook = (await zip.text("xl/workbook.xml")) ?? "";
  const date1904 = /<workbookPr\b[^>]*\bdate1904="(1|true)"/.test(workbook);
  const rels = relations(await zip.text("xl/_rels/workbook.xml.rels"));
  const sheets: SheetInfo[] = [];
  for (const tag of workbook.match(/<sheet\b[^>]*>/g) ?? []) {
    const a = attributes(tag);
    const rel = rels.find((r) => r.Id === a["r:id"]);
    const target = rel?.Target ? resolve("xl/workbook.xml", rel.Target) : "";
    const info: SheetInfo = {
      name: a.name ?? "",
      state: a.state === "hidden" || a.state === "veryHidden" ? a.state : "visible",
      chartSheet: /chartsheet/i.test(rel?.Type ?? "") || target.includes("chartsheets/"),
      merged: [],
      charts: 0,
      file: target,
    };
    if (target && !info.chartSheet && info.state === "visible") {
      const part = await zip.stream(target);
      if (part) await scan(part, /<mergeCell\s+ref="([A-Z]+\d+(?::[A-Z]+\d+)?)"/, (m) => void info.merged.push(m[1]!));
      const sheetRels = target.replace(/([^/]+)$/, "_rels/$1.rels");
      for (const drawing of relations(await zip.text(sheetRels)).filter((r) => /\/drawing$/.test(r.Type ?? ""))) {
        const path = resolve(sheetRels.replace("_rels/", "").replace(/\.rels$/, ""), drawing.Target ?? "");
        const drawingRels = path.replace(/([^/]+)$/, "_rels/$1.rels");
        info.charts += relations(await zip.text(drawingRels)).filter((r) => /\/chart$/.test(r.Type ?? "")).length;
      }
    }
    sheets.push(info);
  }
  const core = await zip.text("docProps/core.xml", 256 * 1024);
  const modified = /<dcterms:modified[^>]*>([^<]+)<\/dcterms:modified>/.exec(core ?? "")?.[1];
  const changedAt = modified && !Number.isNaN(Date.parse(modified)) ? new Date(modified) : null;
  return { sheets, changedAt, date1904 };
}

/** A cell's value as a plain value: what a formula worked out, the words of formatted text, nothing for an error. */
export function cellValue(value: unknown): RawValue {
  if (value === null || value === undefined) return null;
  if (typeof value === "string") return value.trim() ? value.trim() : null;
  if (typeof value === "number") return Number.isFinite(value) ? value : null;
  if (typeof value === "boolean" || value instanceof Date) return value;
  if (typeof value === "object") {
    const v = value as Record<string, unknown>;
    if ("error" in v) return null;
    if ("result" in v) return cellValue(v.result);
    if (Array.isArray(v.richText)) return cellValue((v.richText as { text?: string }[]).map((part) => part.text ?? "").join(""));
    if ("text" in v) return cellValue(v.text);
    if ("formula" in v || "sharedFormula" in v) return null;
  }
  return null;
}

const filled = (cells: RawValue[]) => cells.flatMap((value, at) => (value === null ? [] : [at]));
const wordy = (value: RawValue) =>
  typeof value === "string" && value.length <= 80 && !/^[-+]?[\d.,\s]+%?$/.test(value);

/** The heading line: at least two cells, nearly all short words, all different, and values on the line below. */
export function isHeading(cells: RawValue[], next: RawValue[] | undefined): boolean {
  const at = filled(cells);
  if (at.length < 2 || !next) return false;
  const words = at.filter((i) => wordy(cells[i]!));
  if (words.length < Math.ceil(at.length * 0.7)) return false;
  if (new Set(words.map((i) => String(cells[i]).toLowerCase())).size !== words.length) return false;
  const below = filled(next).filter((i) => i >= at[0]! && i <= at.at(-1)!);
  return below.length >= Math.max(1, Math.ceil(at.length / 3));
}

const TOTALS = /^(grand\s*total|totals?|sum|sub-?\s*totals?|summe|gesamt|total\s+g[ée]n[ée]ral|totale|合計|総計|小計|الإجمالي|المجموع)(\s|:|$)/i;
/** A totals line, clearly marked: its first words say total, and it holds a figure. */
export function totalsLine(cells: RawValue[]): "total" | "subtotal" | null {
  const first = cells.find((value) => value !== null);
  if (typeof first !== "string" || !TOTALS.test(first.trim())) return null;
  if (!cells.some((value) => typeof value === "number")) return null;
  return /^sub|小計/i.test(first.trim()) ? "subtotal" : "total";
}

/** One sheet, line by line: finds its table and gathers it. */
class SheetReader {
  private buffered: { line: number; cells: RawValue[] }[] = [];
  private gathering?: Gathering;
  private columns: number[] = [];
  private gap = 0;
  private pendingEmpty = 0;
  private emptyInside = 0;
  private ended = false;
  private afterLines = 0;
  private afterFrom = 0;
  private titleLines = 0;
  private totals: number[] = [];
  private outside = 0;
  private last = 0;

  constructor(
    private readonly name: string,
    private readonly folder: string,
    private readonly names: Namer,
    private readonly budget: Budget,
  ) {}

  async line(line: number, cells: RawValue[]) {
    // Lines with nothing at all are not in the stream; the jump in line numbers says how many there were.
    const skipped = this.last ? line - this.last - 1 : 0;
    this.last = line;
    const empty = cells.every((value) => value === null);
    if (!this.gathering) {
      if (empty) return;
      this.buffered.push({ line, cells });
      if (this.buffered.length >= 2) {
        const [first, second] = this.buffered.slice(-2) as [{ line: number; cells: RawValue[] }, { line: number; cells: RawValue[] }];
        if (isHeading(first.cells, second.cells)) {
          this.titleLines = this.buffered.length - 2;
          this.begin(first.cells);
          this.last = first.line;
          await this.line(second.line, second.cells);
          return;
        }
      }
      if (this.buffered.length > 30) this.buffered.shift();
      return;
    }
    if (this.ended) {
      if (!empty) {
        this.afterLines++;
        this.afterFrom ||= line;
      }
      return;
    }
    this.gap += skipped;
    if (empty) {
      this.gap++;
      return;
    }
    const inside = this.columns.map((at) => cells[at] ?? null);
    const outsideAny = cells.some((value, at) => value !== null && !this.columns.includes(at));
    const filledInside = inside.filter((value) => value !== null);
    // Below two empty lines, or below one with a single note, the table has ended.
    if (this.gap >= 2 || (this.gap === 1 && filledInside.length <= 1 && typeof filledInside[0] === "string" && this.columns.length > 1)) {
      this.ended = true;
      this.afterLines = 1;
      this.afterFrom = line;
      return;
    }
    if (filledInside.length === 0) {
      if (outsideAny) this.outside++;
      this.gap++;
      return;
    }
    this.pendingEmpty += this.gap;
    this.gap = 0;
    const totals = totalsLine(inside);
    if (totals) {
      this.totals.push(line);
      if (totals === "total") this.ended = true;
      return;
    }
    this.emptyInside += this.pendingEmpty;
    this.pendingEmpty = 0;
    if (outsideAny) this.outside++;
    this.budget.entry();
    await this.gathering.add(inside);
  }

  private begin(heading: RawValue[]) {
    const at = filled(heading);
    this.columns = [];
    const headings: string[] = [];
    const seen = new Map<string, number>();
    this.unnamed = [];
    this.renamed = [];
    for (let i = at[0]!; i <= at.at(-1)!; i++) {
      this.columns.push(i);
      let text = heading[i] === null || heading[i] === undefined ? "" : String(heading[i] instanceof Date ? (heading[i] as Date).toISOString().slice(0, 10) : heading[i]).trim();
      if (!text) {
        text = `Unnamed ${columnLetter(i)}`;
        this.unnamed.push(headings.length);
      }
      const times = (seen.get(text.toLowerCase()) ?? 0) + 1;
      seen.set(text.toLowerCase(), times);
      if (times > 1) {
        this.renamed.push(text);
        text = `${text} (${times})`;
      }
      headings.push(text);
    }
    this.gathering = new Gathering(this.folder, this.name, headings, null, this.names);
  }
  private unnamed: number[] = [];
  private renamed: string[] = [];

  async finish(notes: FileNote[]): Promise<FileList | null> {
    if (!this.gathering) {
      notes.push({ list: this.name, kind: "left_out", what: "no_table" });
      return null;
    }
    const list = await this.gathering.finish(notes);
    if (!list.entries) {
      notes.push({ list: this.name, kind: "left_out", what: "empty_list" });
      return null;
    }
    // A column with no heading and nothing in it is only a gap between columns: it is not kept.
    const gaps = new Set(this.unnamed.filter((at) => list.details[at]!.empty === list.entries));
    for (const at of this.unnamed)
      if (!gaps.has(at)) notes.push({ list: this.name, detail: list.details[at]!.name, kind: "adjusted", what: "no_heading" });
    for (const name of this.renamed) notes.push({ list: this.name, detail: name, kind: "adjusted", what: "same_heading" });
    if (this.titleLines) notes.push({ list: this.name, kind: "left_out", what: "title_lines", count: this.titleLines });
    if (this.emptyInside) notes.push({ list: this.name, kind: "left_out", what: "empty_lines", count: this.emptyInside });
    if (this.totals.length)
      notes.push({ list: this.name, kind: "left_out", what: "totals_line", count: this.totals.length, where: this.totals.join(", ") });
    if (this.afterLines)
      notes.push({ list: this.name, kind: "left_out", what: "after_table", count: this.afterLines, where: String(this.afterFrom) });
    if (this.outside) notes.push({ list: this.name, kind: "left_out", what: "outside_table", count: this.outside });
    if (!gaps.size) return list;
    const keep = list.details.map((_, at) => !gaps.has(at));
    const rows = list.rows.bind(list);
    return {
      ...list,
      details: list.details.filter((_, at) => keep[at]),
      async *rows() {
        for await (const row of rows()) yield row.filter((_, at) => keep[at]);
      },
    };
  }
}

/** Shared words of the workbook, in order: each cell that holds words names one by its place. */
async function sharedWords(zip: Zip): Promise<string[]> {
  const words: string[] = [];
  const part = await zip.stream("xl/sharedStrings.xml");
  if (!part) return words;
  await scan(part, /<si>([\s\S]*?)<\/si>/, (m) => {
    // Phonetic guides (Japanese) are not part of the words.
    const body = m[1]!.replace(/<rPh\b[\s\S]*?<\/rPh>/g, "");
    words.push(xmlText([...body.matchAll(/<t\b[^>]*>([\s\S]*?)<\/t>/g)].map((t) => t[1]).join("")));
  });
  return words;
}

const DATE_FORMATS = new Set([14, 15, 16, 17, 18, 19, 20, 21, 22, 27, 28, 29, 30, 31, 32, 33, 34, 35, 36, 45, 46, 47, 50, 51, 52, 53, 54, 55, 56, 57, 58]);
/** For each cell style, whether it shows a number as a date or time. */
async function dateStyles(zip: Zip): Promise<boolean[]> {
  const xml = (await zip.text("xl/styles.xml")) ?? "";
  const custom = new Map<number, boolean>();
  for (const m of xml.matchAll(/<numFmt\b[^>]*>/g)) {
    const a = attributes(m[0]);
    const code = (a.formatCode ?? "").replace(/"[^"]*"/g, "").replace(/\[[^\]]*\]/g, "").replace(/\\./g, "");
    custom.set(Number(a.numFmtId), /[dmyhs]/i.test(code) && !/^general$/i.test(code.trim()));
  }
  const xfs = /<cellXfs\b[^>]*>([\s\S]*?)<\/cellXfs>/.exec(xml)?.[1] ?? "";
  return [...xfs.matchAll(/<xf\b[^>]*>/g)].map((m) => {
    const id = Number(attributes(m[0]).numFmtId ?? 0);
    return custom.get(id) ?? DATE_FORMATS.has(id);
  });
}

const columnAt = (ref: string) => {
  let n = 0;
  for (const ch of /^[A-Z]+/.exec(ref)?.[0] ?? "A") n = n * 26 + (ch.charCodeAt(0) - 64);
  return n - 1;
};

/** The lines of one sheet as they stream: line number and the cell values, left to right. */
async function eachLine(
  zip: Zip,
  part: string,
  look: { words: string[]; dates: boolean[]; date1904: boolean },
  take: (line: number, cells: RawValue[]) => Promise<void>,
): Promise<void> {
  const stream = await zip.stream(part);
  if (!stream) return;
  let carry = "";
  let next = 1;
  const row = /<row\b([^>]*?)(?:\/>|>([\s\S]*?)<\/row>)/g;
  for await (const chunk of stream as AsyncIterable<Buffer>) {
    carry += chunk.toString("utf8");
    row.lastIndex = 0;
    let used = 0;
    for (let m = row.exec(carry); m; m = row.exec(carry)) {
      used = row.lastIndex;
      const at = Number(attributes(`<row ${m[1]}>`).r ?? next);
      next = at + 1;
      const cells: RawValue[] = [];
      let position = 0;
      for (const c of (m[2] ?? "").matchAll(/<c\b([^>]*?)(?:\/>|>([\s\S]*?)<\/c>)/g)) {
        const a = attributes(`<c ${c[1]}>`);
        const col = a.r ? columnAt(a.r) : position;
        position = col + 1;
        const inner = c[2] ?? "";
        const v = /<v>([\s\S]*?)<\/v>/.exec(inner)?.[1];
        let value: RawValue = null;
        switch (a.t) {
          case "s":
            value = v === undefined ? null : (look.words[Number(v)] ?? null);
            break;
          case "inlineStr":
            value = xmlText([...inner.matchAll(/<t\b[^>]*>([\s\S]*?)<\/t>/g)].map((t) => t[1]).join(""));
            break;
          case "str":
            value = v === undefined ? null : xmlText(v);
            break;
          case "b":
            value = v === undefined ? null : v.trim() !== "0";
            break;
          case "e":
            value = null;
            break;
          case "d":
            value = v && !Number.isNaN(Date.parse(v)) ? new Date(`${v.replace(/Z?$/, "")}Z`) : null;
            break;
          default: {
            if (v === undefined) break;
            const n = Number(v);
            if (!Number.isFinite(n)) break;
            if (look.dates[Number(a.s ?? 0)]) {
              const serial = look.date1904 ? n + 1462 : n;
              value = new Date(Math.round((serial - 25569) * 86_400_000));
            } else value = n;
          }
        }
        cells[col] = cellValue(value);
      }
      for (let i = 0; i < cells.length; i++) if (cells[i] === undefined) cells[i] = null;
      await take(at, cells);
    }
    carry = carry.slice(used);
  }
}

export async function readExcel(
  path: string,
  work: { folder: string; names: Namer; notes: FileNote[]; budget: Budget; label?: (sheet: string) => string },
): Promise<{ lists: FileList[]; changedAt: Date | null }> {
  const zip = await openZip(path);
  if (!zip) throw refuse("This file is not an Excel workbook that can be read. Open it in Excel and save it as .xlsx");
  if (zip.entries.has("xl/vbaProject.bin"))
    throw refuse("This workbook holds macros, which are not read. Save a copy of it as an .xlsx workbook without macros and point to that");
  if (!zip.entries.has("xl/workbook.xml"))
    throw refuse("This file is not an Excel workbook that can be read. Open it in Excel and save it as .xlsx");
  const label = work.label ?? ((sheet: string) => sheet);
  const { sheets, changedAt, date1904 } = await lookInside(zip);
  const { notes } = work;
  for (const sheet of sheets) {
    const list = label(sheet.name);
    if (sheet.chartSheet) notes.push({ list, kind: "left_out", what: "chart_sheet" });
    else if (sheet.state !== "visible") notes.push({ list, kind: "left_out", what: "hidden_sheet" });
    else {
      if (sheet.charts) notes.push({ list, kind: "left_out", what: "charts", count: sheet.charts });
      if (sheet.merged.length)
        notes.push({ list, kind: "adjusted", what: "merged_cells", count: sheet.merged.length, where: sheet.merged.slice(0, 5).join(", ") });
    }
  }
  const lists: FileList[] = [];
  try {
    const look = { words: await sharedWords(zip), dates: await dateStyles(zip), date1904 };
    for (const info of sheets) {
      if (info.chartSheet || info.state !== "visible" || !info.file) continue;
      work.budget.list();
      const sheet = new SheetReader(label(info.name), work.folder, work.names, work.budget);
      await eachLine(zip, info.file, look, (line, cells) => sheet.line(line, cells));
      const list = await sheet.finish(notes);
      if (list) lists.push(list);
      else work.budget.unlist();
    }
  } catch (error) {
    if (isRefusal(error)) throw error;
    throw refuse("This workbook could not be read. Open it in Excel, save it again as .xlsx and try again");
  }
  return { lists, changedAt };
}
