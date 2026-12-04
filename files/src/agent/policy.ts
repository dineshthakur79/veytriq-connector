import { mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { policyHash, type ConnectorPolicy } from "../connectors/door";

/**
 * The agent's own enforcement (spec 34.5, RES-022), the same as the Go connector's (policy.go): the
 * policy approved on this machine says which companies, lists and details may be read, which details never leave, and
 * the most lines one read may bring back. Every read is checked against it, whatever Veytriq's cloud sends. A wider
 * policy waits for a person to approve it on this machine's page; a narrower one takes effect at once. Kept in the
 * same folder and the same files as the Go connector's, so either page approves for both.
 */
export interface HeldPolicy extends ConnectorPolicy {
  approvedBy?: string;
  approvedAt?: string;
}

export const DEFAULT_ROW_CAP = 10_000;

const folder = () =>
  process.env.VEYTRIQ_CONNECTOR_HOME ??
  (process.platform === "win32" ? join(process.env.APPDATA ?? homedir(), "Veytriq") : join(homedir(), ".veytriq"));
const policyFile = () => join(folder(), "policy.json");
const proposalFile = () => join(folder(), "policy-proposed.json");

const readPolicy = (path: string): HeldPolicy | undefined => {
  try {
    return JSON.parse(readFileSync(path, "utf8")) as HeldPolicy;
  } catch {
    return undefined;
  }
};
const writePolicy = (path: string, policy: HeldPolicy) => {
  mkdirSync(folder(), { recursive: true, mode: 0o700 });
  writeFileSync(path, JSON.stringify(policy, null, 2), { mode: 0o600 });
};

/** The policy in force, read from this machine each time (the Go connector's page may have approved one). */
export const approvedPolicy = (): HeldPolicy | undefined => readPolicy(policyFile());
export const waitingPolicy = (): HeldPolicy | undefined => readPolicy(proposalFile());

const bare = (p: HeldPolicy): ConnectorPolicy => {
  const rest = { ...p };
  delete rest.approvedBy;
  delete rest.approvedAt;
  return rest;
};
export const heldHash = (p: HeldPolicy | undefined) => (p ? policyHash(bare(p)) : "");
const capOf = (p: ConnectorPolicy) => (p.rowCap && p.rowCap > 0 ? p.rowCap : DEFAULT_ROW_CAP);

/** Whether a proposal reads nothing the approved policy does not. */
export function within(next: ConnectorPolicy, now: ConnectorPolicy | undefined): boolean {
  if (!now) return false;
  const have = new Set(now.scopes.map((s) => s.scopeValue));
  if (next.scopes.some((s) => !have.has(s.scopeValue))) return false;
  for (const [key, list] of Object.entries(next.lists)) {
    const old = now.lists[key.toLowerCase()] ?? now.lists[key];
    if (!old || (list.shared && !old.shared)) return false;
    const allowed = new Set(old.details.map((d) => d.toLowerCase()));
    if (list.details.some((d) => !allowed.has(d.toLowerCase()))) return false;
  }
  const still = new Set((next.withheld ?? []).map((w) => w.toLowerCase()));
  if ((now.withheld ?? []).some((w) => !still.has(w.toLowerCase()))) return false;
  // A destination not approved here before is wider: it waits for a person (34.5).
  const out = new Set((now.destinations ?? []).map((d) => `${d.host.toLowerCase()}:${d.port}`));
  if ((next.destinations ?? []).some((d) => !out.has(`${d.host.toLowerCase()}:${d.port}`))) return false;
  return capOf(next) <= capOf(now);
}

export function propose(next: ConnectorPolicy, now: Date = new Date()): { approved: boolean; waiting?: boolean; hash: string } {
  const current = approvedPolicy();
  const hash = policyHash(next);
  if (current && hash === heldHash(current)) {
    rmSync(proposalFile(), { force: true });
    return { approved: true, hash };
  }
  if (within(next, current)) {
    writePolicy(policyFile(), { ...next, approvedBy: `narrower than ${current!.approvedBy ?? "the last"}`, approvedAt: now.toISOString() });
    rmSync(proposalFile(), { force: true });
    return { approved: true, hash };
  }
  writePolicy(proposalFile(), next);
  return { approved: false, waiting: true, hash };
}

export function approveProposal(by: string, now: Date = new Date()): HeldPolicy | undefined {
  const waiting = waitingPolicy();
  if (!waiting) return undefined;
  const approved = { ...bare(waiting), approvedBy: by, approvedAt: now.toISOString() };
  writePolicy(policyFile(), approved);
  rmSync(proposalFile(), { force: true });
  return approved;
}

// ── Checking a read: the same rules as the Go connector ───────────────────────

const LITERAL = /'(?:[^']|'')*'/g;
const QUOTED = /"(?:[^"]|"")*"|`(?:[^`]|``)*`|\[[^\]]*\]/g;
const unquote = (id: string) =>
  id.startsWith('"') ? id.slice(1, -1).replace(/""/g, '"') : id.startsWith("`") ? id.slice(1, -1).replace(/``/g, "`") : id.slice(1, -1);

export function namesIn(raw: string): { tables: string[]; columns: string[]; loose: string[] } | undefined {
  const text = raw.replace(LITERAL, (s) => `'${" ".repeat(s.length - 2)}'`);
  const ids = [...text.matchAll(QUOTED)].map((m) => [m.index, m.index + m[0].length] as const);
  const found = { tables: [] as string[], columns: [] as string[], loose: [] as string[] };
  const aliases = new Map<string, string>();
  const defined = new Set<string>();
  const used = ids.map(() => false);
  for (let i = 0; i + 1 < ids.length; i++) {
    const [a, b] = [ids[i]!, ids[i + 1]!];
    if (text.slice(a[1], b[0]) !== ".") continue;
    if (i > 0 && ids[i - 1]![1] === a[0] - 1 && text[a[0] - 1] === ".") return undefined;
    const table = `${unquote(text.slice(a[0], a[1]))}.${unquote(text.slice(b[0], b[1]))}`.toLowerCase();
    found.tables.push(table);
    used[i] = used[i + 1] = true;
    const alias = /^\s+as\s+([A-Za-z_][A-Za-z0-9_]*)/i.exec(text.slice(b[1]));
    if (alias) aliases.set(alias[1]!.toLowerCase(), table);
    i++;
  }
  ids.forEach(([start, end], i) => {
    if (used[i]) return;
    const name = unquote(text.slice(start, end)).toLowerCase();
    const before = text.slice(0, start);
    const through = /([A-Za-z_][A-Za-z0-9_]*)\.$/.exec(before);
    if (through) {
      const table = aliases.get(through[1]!.toLowerCase());
      if (table) found.columns.push(`${table}.${name}`);
      return;
    }
    if (/\bas\s*$/i.test(before)) return void defined.add(name);
    if (!defined.has(name)) found.loose.push(name);
  });
  return found;
}

interface Scope {
  level?: string;
  setting?: string | null;
  scopeValue?: string;
}
interface PlanLike {
  text?: unknown;
  scopeParam?: number | null;
  tables?: string[];
  columns?: string[];
  outputs?: { name: string }[];
}

/** Whether a read may run under the approved policy, and with which company and cap; the refusal in words if not. */
export function checkRead(policy: HeldPolicy | undefined, scope: Scope, plan: PlanLike): { scope: Scope; cap?: number; refused?: string } {
  if (!policy) return { scope };
  const lists = new Map(Object.entries(policy.lists).map(([k, v]) => [k.toLowerCase(), v]));
  const details = new Set([...lists].flatMap(([k, v]) => v.details.map((d) => `${k}.${d.toLowerCase()}`)));
  const withheld = new Set((policy.withheld ?? []).map((w) => w.toLowerCase()));
  const names = namesIn(String(plan.text ?? ""));
  if (!names) return { scope, refused: "Refused here: the read names a list in a way this connector does not accept" };
  const tables = [...names.tables, ...(plan.tables ?? []).map((t) => t.toLowerCase())];
  const columns = [...names.columns, ...(plan.columns ?? []).map((c) => c.toLowerCase())];
  let shared = true;
  for (const table of tables) {
    const list = lists.get(table);
    if (!list) return { scope, refused: "Refused here: the read reaches a list that was not approved on this machine" };
    shared &&= Boolean(list.shared);
  }
  for (const column of columns) {
    if (withheld.has(column)) return { scope, refused: "Refused here: the read reaches a detail whose values do not leave this machine" };
    if (!details.has(column)) return { scope, refused: "Refused here: the read reaches a detail that was not approved on this machine" };
  }
  const outputs = new Set((plan.outputs ?? []).map((o) => o.name.toLowerCase()));
  if (names.loose.some((name) => !outputs.has(name))) return { scope, refused: "Refused here: the read names something that is not an approved detail" };
  let held: Scope = scope;
  if (!plan.scopeParam || plan.scopeParam < 1) {
    if (!shared || !tables.length) return { scope, refused: "Refused here: only shared reference lists may be read without a company" };
  } else {
    const found = policy.scopes.length === 1 ? policy.scopes[0] : policy.scopes.find((s) => s.scopeValue === scope.scopeValue);
    if (!found) return { scope, refused: "Refused here: the read is for a company this connector does not read for" };
    held = { ...scope, level: found.level, setting: found.setting, scopeValue: found.scopeValue };
  }
  return { scope: held, cap: capOf(policy) };
}

export function checkProbe(policy: HeldPolicy | undefined, scope: Scope, probes: { schema: string; table: string; column: string }[]) {
  return checkRead(policy, scope, {
    text: "select 1",
    scopeParam: 1,
    tables: probes.map((p) => `${p.schema}.${p.table}`),
    columns: probes.map((p) => `${p.schema}.${p.table}.${p.column}`),
  });
}
