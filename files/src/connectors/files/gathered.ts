import { join } from "node:path";
import type { Namer } from "./names";
import { Spool } from "./spool";
import type { FileDetail, FileKey, FileLink, FileList, FileNote, RawValue } from "./types";
import { convert, Typer, type NumberStyle } from "./values";

/**
 * One list being gathered from a sheet or a .csv: its entries go to disk as they are read, while each detail's
 * values are watched to decide its type and whether it can be the list's key. Shared by both readers, so a sheet
 * and a .csv are judged the same way.
 */

const singular = (word: string) => word.replace(/ies$/, "y").replace(/(ss|x|ch|sh)es$/, "$1").replace(/s$/, "");
const squash = (text: string) => text.toLowerCase().replace(/[^a-z0-9]/g, "");

/** How likely a detail is to be what tells entries apart, by its name: lower is likelier; null is not at all. */
export function keyRank(detail: string, list: string, at: number): number | null {
  const d = squash(detail);
  const l = squash(list);
  if (d === "id") return 0;
  if (d === `${l}id` || d === `${squash(singular(list))}id` || d === `${l}no` || d === `${squash(singular(list))}no`) return 1;
  if (/(id|no|nr|num|number|code|key|ref)$/.test(d) && d.length <= 24) return at === 0 ? 2 : 3;
  if (at === 0) return 4;
  return null;
}

class KeyWatch {
  private readonly values = new Set<string>();
  ok = true;
  constructor(readonly at: number, readonly rank: number) {}
  add(value: RawValue) {
    if (!this.ok) return;
    if (value === null || (typeof value === "string" && !value.trim())) return void (this.ok = false);
    const key = value instanceof Date ? value.toISOString() : String(value).trim();
    if (this.values.has(key)) {
      this.ok = false;
      this.values.clear();
      return;
    }
    this.values.add(key);
  }
}

export class Gathering {
  readonly typers: Typer[];
  private readonly watches: KeyWatch[];
  private readonly spool: Spool;
  readonly ident: string;
  readonly idents: string[];
  constructor(
    folder: string,
    readonly name: string,
    readonly headings: string[],
    private readonly style: NumberStyle | null,
    names: Namer,
  ) {
    this.ident = names.list(name);
    this.idents = headings.map((heading, at) => names.detail(name, heading, at));
    this.typers = headings.map(() => new Typer(style));
    // At most four candidates are watched, the likeliest first, so a long list never keeps every value of every detail.
    this.watches = headings
      .map((heading, at) => ({ at, rank: keyRank(heading, name, at) }))
      .filter((each): each is { at: number; rank: number } => each.rank !== null)
      .sort((a, b) => a.rank - b.rank || a.at - b.at)
      .slice(0, 4)
      .map((each) => new KeyWatch(each.at, each.rank));
    this.spool = new Spool(join(folder, `${this.ident}.jsonl`));
  }

  get entries() {
    return this.spool.count;
  }

  async add(row: RawValue[]): Promise<void> {
    const values = this.headings.map((_, at) => row[at] ?? null);
    values.forEach((value, at) => this.typers[at]!.add(value));
    for (const watch of this.watches) watch.add(values[watch.at] ?? null);
    await this.spool.write(values);
  }

  /** The list as it stands: types decided, the key chosen, and what is worth saying about its details. */
  async finish(notes: FileNote[]): Promise<FileList> {
    await this.spool.close();
    const decided = this.typers.map((typer) => typer.decide());
    const details: FileDetail[] = this.headings.map((heading, at) => ({
      name: heading,
      ident: this.idents[at]!,
      type: decided[at]!.type,
      empty: this.typers[at]!.empty,
    }));
    decided.forEach((each, at) => {
      if (each.mixed) notes.push({ list: this.name, detail: this.headings[at], kind: "adjusted", what: "mixed_values" });
      const typer = this.typers[at]!;
      if ((each.type === "date" || each.type === "datetime") && typer.usedSlashes && typer.ambiguousOrder)
        notes.push({ list: this.name, detail: this.headings[at], kind: "adjusted", what: each.dayFirst ? "dates_day_first" : "dates_month_first" });
    });
    const usable = this.watches.find(
      (watch) => watch.ok && this.entries > 0 && (details[watch.at]!.type === "whole" || details[watch.at]!.type === "text"),
    );
    const key: FileKey | null = usable ? { details: [details[usable.at]!.ident], how: "inferred", why: "all_different" } : null;
    if (!key && this.entries > 0) notes.push({ list: this.name, kind: "adjusted", what: "no_key" });
    const spool = this.spool;
    const style = this.style;
    return {
      name: this.name,
      ident: this.ident,
      entries: this.entries,
      details,
      key,
      async *rows() {
        for await (const row of spool.rows())
          yield row.map((value, at) => convert(value, details[at]!.type, style, decided[at]!.dayFirst));
      },
    };
  }
}

/**
 * Links a file does not declare, found from names alone: a detail called like another list's key ("CustomerID" in
 * Orders, where Customers is keyed by "CustomerID", or "Customer ID" where it is keyed by "ID"). Each is tried
 * against the entries when the copy is made, and one the entries do not bear out is dropped, never kept.
 */
export function namedLinks(lists: FileList[]): FileLink[] {
  const links: FileLink[] = [];
  for (const list of lists)
    for (const detail of list.details) {
      if (list.key?.details.includes(detail.ident)) continue;
      const d = squash(detail.name);
      for (const target of lists) {
        if (target === list || target.key?.details.length !== 1) continue;
        const key = target.details.find((each) => each.ident === target.key!.details[0]);
        if (!key || key.type !== detail.type) continue;
        const k = squash(key.name);
        const t = squash(singular(target.name));
        const same = k !== "id" ? d === k : d === `${t}id` || d === `${squash(target.name)}id`;
        if (same) links.push({ list: list.ident, details: [detail.ident], toList: target.ident, toDetails: [key.ident], how: "inferred" });
      }
    }
  return links;
}
