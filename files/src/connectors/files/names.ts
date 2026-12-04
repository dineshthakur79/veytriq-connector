import type { KeptNames } from "./types";

/**
 * Names for what a file holds. Every list and detail of the copy gets a plain identifier made from its real name
 * (lower case, accents folded, spaces and symbols to underscores, never a digit first, clashes numbered), and the
 * real name is written beside it as its comment, so the scan and every screen use the company's own words.
 *
 * What the company confirmed about its system is kept by these identifiers. So the identifiers given to a file are
 * kept, and a newer copy of the same file is given the same ones: a list or detail of the same real name keeps its
 * identifier, and an identifier once given to one real name is never given to another.
 */
const LONGEST = 55;
/** Names PostgreSQL keeps for itself on every list. */
const TAKEN_BY_THE_DATABASE = new Set(["ctid", "oid", "xmin", "xmax", "cmin", "cmax", "tableoid"]);

export function plainName(real: string, fallback: string): string {
  const folded = real
    .normalize("NFKD")
    .replace(/[̀-ͯ]/g, "")
    .replace(/ß/g, "ss")
    .replace(/æ/gi, "ae")
    .replace(/ø/gi, "o")
    .replace(/œ/gi, "oe")
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "_")
    .replace(/^_+|_+$/g, "");
  let name = folded || fallback;
  if (/^[0-9]/.test(name)) name = `n_${name}`;
  name = name.slice(0, LONGEST).replace(/_+$/, "");
  return TAKEN_BY_THE_DATABASE.has(name) ? `${name}_` : name;
}

class Scope {
  private readonly used = new Set<string>();
  private readonly given = new Map<string, string>();
  /** Identifiers kept from an earlier copy, by real name; each is held for that name alone. */
  constructor(private readonly kept: Record<string, string> = {}) {
    for (const ident of Object.values(kept)) this.used.add(ident);
  }
  name(real: string, fallback: string): string {
    const known = this.given.get(real);
    if (known) return known;
    const before = this.kept[real];
    let ident: string;
    if (before && !this.given.has(real) && ![...this.given.values()].includes(before)) ident = before;
    else {
      const base = plainName(real, fallback);
      ident = base;
      for (let n = 2; this.used.has(ident) || [...this.given.values()].includes(ident); n++) ident = `${base}_${n}`;
    }
    this.used.add(ident);
    this.given.set(real, ident);
    return ident;
  }
  all(): Record<string, string> {
    return { ...this.kept, ...Object.fromEntries(this.given) };
  }
}

export class Namer {
  private readonly lists: Scope;
  private readonly details = new Map<string, Scope>();
  constructor(private readonly kept: KeptNames = { lists: {}, details: {} }) {
    this.lists = new Scope(kept.lists);
  }
  list(real: string): string {
    return this.lists.name(real, "list");
  }
  detail(list: string, real: string, at: number): string {
    let scope = this.details.get(list);
    if (!scope) this.details.set(list, (scope = new Scope(this.kept.details[list] ?? {})));
    return scope.name(real, `detail_${at + 1}`);
  }
  /** Everything given, with what was kept before for names this file no longer has. */
  keep(): KeptNames {
    const details: KeptNames["details"] = { ...this.kept.details };
    for (const [list, scope] of this.details) details[list] = scope.all();
    return { lists: this.lists.all(), details };
  }
}
