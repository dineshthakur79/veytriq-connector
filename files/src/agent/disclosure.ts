import { createHash } from "node:crypto";
import { closeSync, mkdirSync, openSync, readFileSync, renameSync, rmSync, statSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import type { ConnectorPolicy } from "../connectors/door";

/**
 * What may leave this computer from the files part (spec 34.4, 34.5): the same rules as the Go connector's
 * (disclosure.go), read from the same folder and the same `disclosure.json`, so what the owner set on
 * the connector's page holds for files exactly as for databases. Veytriq's cloud cannot loosen it.
 *
 * Every result is checked against its typed contract (each output says what it is: an entry's value, a group's label,
 * a total). Entries may be kept here (only totals leave). Totals over fewer entries than the group size are withheld,
 * with more where the rest would reveal them, and a total that, beside one already sent to the same place by a
 * different read, would show fewer entries than the group size is withheld too (its record read afresh under a lock
 * shared by processes, and nothing new sent when it cannot be remembered). What a file says of itself, and
 * sizes asked for, leave by class. Inside a private install, beside its own runtime, figures are exact: only the
 * contract is checked.
 */
export interface Disclosure {
  keepEntries?: boolean;
  minGroup?: number;
  personal?: string[];
  sizes?: boolean;
  ranges?: boolean;
  codes?: boolean;
  notes?: boolean;
}

const folder = () =>
  process.env.VEYTRIQ_CONNECTOR_HOME ??
  (process.platform === "win32" ? join(process.env.APPDATA ?? homedir(), "Veytriq") : join(homedir(), ".veytriq"));

/** Read each time: the owner may change it on the page while the files part runs. */
export function currentDisclosure(): Disclosure {
  try {
    return JSON.parse(readFileSync(join(folder(), "disclosure.json"), "utf8")) as Disclosure;
  } catch {
    return {};
  }
}

/** The job is for the private install's own runtime, beside this computer, not for anything outside (34.4). */
export function insideFor(url: string, env: NodeJS.ProcessEnv = process.env): boolean {
  const cloud = env.VEYTRIQ_CLOUD_URL?.replace(/\/+$/, "");
  return Boolean(cloud) && url.replace(/\/+$/, "") !== cloud;
}

export interface PlanContract {
  text?: unknown;
  params?: unknown[];
  tables?: string[];
  outputs?: { name: string; kind?: string }[];
  aggregate?: boolean;
}

const sizeOf = (row: unknown[]): number => {
  const v = row[row.length - 1];
  const n = typeof v === "number" ? v : typeof v === "string" ? Number(v) : typeof v === "bigint" ? Number(v) : NaN;
  return Number.isFinite(n) ? n : -1; // a size that cannot be read is withheld
};

/** The contract and what may leave: the lines that may leave and how many groups were withheld, or a refusal. */
export function disclose(
  d: Disclosure,
  plan: PlanContract,
  rows: unknown[][],
): { rows: unknown[][]; withheld: number } | { refused: string } {
  const outputs = plan.outputs ?? [];
  if (!outputs.length) {
    if (d.keepEntries || (d.minGroup ?? 0) > 0)
      return { refused: "Refused here: the read does not say what it brings back, so it cannot be checked" };
    return { rows, withheld: 0 };
  }
  const misfit = { refused: "Refused here: what the read brings back does not fit its contract" };
  let values = 0;
  for (const output of outputs) {
    if (output.kind === "value") values++;
    else if (output.kind !== "dimension" && output.kind !== "aggregate") return misfit;
  }
  const aggregate = plan.aggregate === true;
  if (aggregate === values > 0) return misfit;
  const width = outputs.length + (aggregate ? 1 : 0);
  if (rows.some((row) => !Array.isArray(row) || row.length !== width)) return misfit;
  if (!aggregate)
    return d.keepEntries
      ? { refused: "Refused here: entries stay on this computer; only totals may leave" }
      : { rows, withheld: 0 };
  const min = d.minGroup ?? 0;
  if (min <= 0) return { rows, withheld: 0 };
  const withheld = new Set<number>();
  let small = 0;
  rows.forEach((row, i) => {
    const n = sizeOf(row);
    if (n < min) {
      withheld.add(i);
      small += Math.max(n, 0);
    }
  });
  // The rest must not reveal what was withheld: while the withheld together are fewer than the group size, the
  // smallest group still shown is withheld too.
  if (withheld.size) {
    const order = rows
      .map((_, i) => i)
      .filter((i) => !withheld.has(i))
      .sort((a, b) => sizeOf(rows[a]!) - sizeOf(rows[b]!));
    for (const i of order) {
      if (small >= min) break;
      withheld.add(i);
      small += sizeOf(rows[i]!);
    }
  }
  return { rows: rows.filter((_, i) => !withheld.has(i)), withheld: withheld.size };
}

interface SentTotal {
  of: string;
  read: string;
  size: number;
  at: string;
}
const SENT_MOST = 20_000;
const sentFile = () => join(folder(), "totals-sent-files.json");
const lockFile = () => join(folder(), "totals-sent-files.lock");
const LOCK_STALE_MS = 30_000;
const pause = (ms: number) => Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, ms);

/**
 * The folder's lock, shared by every process that answers from it (a second files part, or the folder mounted by two
 * containers), waited for up to ten seconds. A lock older than 30 seconds was left by a process that stopped holding
 * it, and is taken over. Undefined when it cannot be had.
 */
function lockSent(): (() => void) | undefined {
  try {
    mkdirSync(folder(), { recursive: true, mode: 0o700 });
  } catch {
    return undefined;
  }
  const until = Date.now() + 10_000;
  for (;;) {
    try {
      closeSync(openSync(lockFile(), "wx", 0o600));
      return () => rmSync(lockFile(), { force: true });
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== "EEXIST") return undefined;
      try {
        if (Date.now() - statSync(lockFile()).mtimeMs > LOCK_STALE_MS) {
          rmSync(lockFile(), { force: true });
          continue;
        }
      } catch {
        continue;
      }
      if (Date.now() > until) return undefined;
      pause(20);
    }
  }
}

/** The record, read afresh. One that cannot be read is set aside beside it, never silently dropped. */
function readSent(): Record<string, SentTotal[]> {
  let raw: string;
  try {
    raw = readFileSync(sentFile(), "utf8");
  } catch {
    return {};
  }
  try {
    return JSON.parse(raw) as Record<string, SentTotal[]>;
  } catch {
    try {
      renameSync(sentFile(), `${sentFile()}.unreadable-${new Date().toISOString().replace(/[:.]/g, "")}`);
    } catch {
      // Set aside or not, it is not read.
    }
    return {};
  }
}

/** Replaced whole: written aside, then renamed, so a stop part-way never leaves half a record. */
function writeSent(all: Record<string, SentTotal[]>): boolean {
  try {
    writeFileSync(`${sentFile()}.writing`, JSON.stringify(all), { mode: 0o600 });
    renameSync(`${sentFile()}.writing`, sentFile());
    return true;
  } catch {
    return false;
  }
}

/**
 * Withholds a group whose total, beside one already sent to the same place for the same group by a different read,
 * would show fewer entries than the group size ("all" against "all but one", RES-020). The same read asked again is
 * not held against itself. What it lets go is remembered here, never sent.
 */
export function discloseRepeated(
  d: Disclosure,
  to: string,
  plan: PlanContract,
  rows: unknown[][],
  now: Date,
): { rows: unknown[][]; withheld: number } {
  const min = d.minGroup ?? 0;
  if (min <= 0 || !plan.aggregate || !rows.length) return { rows, withheld: 0 };
  const outputs = plan.outputs ?? [];
  const dims = outputs.flatMap((output, i) => (output.kind === "dimension" ? [i] : []));
  const base = `${[...(plan.tables ?? [])].sort().join(",")}|${outputs.map((o) => `${o.kind}:${o.name}`).join(",")}`;
  const read = createHash("sha256")
    .update(`${String(plan.text)}|${JSON.stringify(plan.params ?? [])}`)
    .digest("hex")
    .slice(0, 16);
  const unlock = lockSent();
  // Without the record nothing can be checked against what went before: every group is withheld this once.
  if (!unlock) return { rows: [], withheld: rows.length };
  try {
    const all = readSent();
    const sent = all[to] ?? [];
    const kept: unknown[][] = [];
    let withheld = 0;
    for (const row of rows) {
      const of = createHash("sha256")
        .update(`${base}|${dims.map((i) => String(row[i])).join("\u001f")}`)
        .digest("hex")
        .slice(0, 24);
      const size = sizeOf(row);
      const refused = sent.some(
        (before) =>
          before.of === of &&
          before.read !== read &&
          Math.abs(before.size - size) > 0 &&
          Math.abs(before.size - size) < min,
      );
      if (refused) {
        withheld++;
        continue;
      }
      kept.push(row);
      sent.push({ of, read, size, at: now.toISOString() });
    }
    all[to] = sent.slice(-SENT_MOST);
    // What cannot be remembered is not sent: a later read could not be checked against it.
    if (!writeSent(all)) return { rows: [], withheld: rows.length };
    return { rows: kept, withheld };
  } finally {
    unlock();
  }
}

/** Rounds a size to two significant figures (C1): 1,234 is 1,200; 87 stays 87. */
export function twoFigures(n: number): number {
  if (n === 0) return 0;
  const scale = 10 ** (Math.floor(Math.log10(Math.abs(n))) - 1);
  return scale < 1 ? Math.round(n) : Math.round(n / scale) * scale;
}

/** Sizes asked for (C1): rounded if the owner lets sizes leave, else only whether there are any. */
export const discloseSizes = (d: Disclosure, counts: number[]): number[] =>
  counts.map((n) => (d.sizes ? twoFigures(n) : n > 0 ? 1 : 0));

const SELF_CLASS: Record<string, "C0" | "C1" | "C4" | "C7"> = {
  comments: "C7",
  views: "C7",
  routines: "C7",
  checks: "C4",
  defaults: "C4",
  counts: "C1",
  uniques: "C0",
  indexes: "C0",
  computed: "C0",
};
const lets = (d: Disclosure, cls: string) =>
  cls === "C0" ||
  (cls === "C1" && d.sizes === true) ||
  (cls === "C4" && d.codes === true) ||
  (cls === "C7" && d.notes === true);
const SECRET_WRITTEN =
  /((?:password|passwd|pwd|secret|api[_-]?key|access[_-]?key|token|private[_-]?key)\s*(?:=|:|=>|\bas\b|\bis\b)?\s*)('[^']*'|"[^"]*"|[^\s,;)]+)/gi;
export const withoutSecrets = (text: string) => text.replace(SECRET_WRITTEN, "$1[kept here]");
const approvedList = (policy: ConnectorPolicy | undefined, name: string) =>
  !policy ||
  Object.keys(policy.lists ?? {}).some(
    (key) => key.toLowerCase() === name.toLowerCase() || key.toLowerCase().endsWith(`.${name.toLowerCase()}`),
  );

/**
 * What a system says of itself leaves by class, as chosen on the page; secrets never; lists not approved not at all.
 * For a file, its "comments" are the sheets' and headings' own names as written ("Monthly Sales", "Région"), which
 * the working copy's plain names stand for: structure (C0), not notes.
 */
export function discloseSelf(
  d: Disclosure,
  policy: ConnectorPolicy | undefined,
  answer: Record<string, unknown>,
  commentsAreNames = false,
): Record<string, unknown> {
  const out: Record<string, unknown> = {};
  const keptHere: Record<string, number> = {};
  for (const [kind, value] of Object.entries(answer)) {
    const cls = kind === "comments" && commentsAreNames ? "C0" : SELF_CLASS[kind];
    if (!cls || !Array.isArray(value)) {
      out[kind] = value;
      continue;
    }
    const kept: Record<string, unknown>[] = [];
    for (const item of value as Record<string, unknown>[]) {
      const list = typeof item.list === "string" ? item.list : kind === "views" ? String(item.name) : undefined;
      if (!lets(d, cls) || (list !== undefined && !approvedList(policy, list))) {
        keptHere[kind] = (keptHere[kind] ?? 0) + 1;
        continue;
      }
      const copied: Record<string, unknown> = { ...item };
      for (const field of ["definition", "text", "rule", "value", "formula"])
        if (typeof copied[field] === "string") copied[field] = withoutSecrets(copied[field] as string);
      if (kind === "counts") {
        if (typeof copied.rows === "number") copied.rows = twoFigures(copied.rows);
        if (d.ranges && typeof copied.lastWritten === "string" && copied.lastWritten.length >= 4)
          copied.lastWritten = copied.lastWritten.slice(0, 4);
        else delete copied.lastWritten;
      }
      kept.push(copied);
    }
    out[kind] = kept;
  }
  if (Object.keys(keptHere).length) out.keptHere = keptHere;
  return out;
}
