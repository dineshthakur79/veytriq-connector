import { execFile } from "node:child_process";
import { randomBytes } from "node:crypto";
import { appendFileSync, chmodSync, existsSync, mkdirSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import { homedir } from "node:os";
import { basename, dirname, extname, join } from "node:path";
import { openDriver, type Engine } from "../connectors/door";
import { addressAllowed, AGENT_VERSION, runAgent, writableSaid, type ReadEntry } from "./agent";
import { approvedPolicy, approveProposal, heldHash, waitingPolicy } from "./policy";
import { WorkingCopy } from "./working-copy";

/**
 * The connector's own set-up page. Whoever looks after the customer's system starts the connector and a page
 * opens on that machine: they paste the connection code Veytriq showed, say where the database is and give a
 * login that can only read, check it, and connect. Nothing is typed as settings and nothing is edited in a
 * file. The same page then shows what the connector is doing and what it has read.
 *
 * The page is served to this machine only (127.0.0.1): it cannot be opened from anywhere else, and a request
 * that does not carry the page's own token, or that names another host, is refused. The connector still only
 * ever calls out to Veytriq. The database login stays on this machine, in a file only this user can read.
 *
 * In place of a database server it can read a file on this machine (Access, Excel, .csv, FoxPro, or a folder of them): it
 * keeps a working copy of it here, in its own folder, and reads it again when the file changes. The file and the
 * copy never leave this machine.
 */
export interface Saved {
  url: string;
  key: string;
  label: string;
  /** A database server, or a file on this machine. Absent in settings saved before files could be read: a server. */
  place?: "database" | "file";
  /** For a file: where it is on this machine (a file, or a folder of them). */
  path?: string;
  engine: Engine;
  server: string;
  port?: number;
  database: string;
  user: string;
  password: string;
  trust: boolean;
}

const folder =
  process.env.VEYTRIQ_CONNECTOR_HOME ??
  (process.platform === "win32" ? join(process.env.APPDATA ?? homedir(), "Veytriq") : join(homedir(), ".veytriq"));
const settingsFile = join(folder, "connector.json");
const logFile = join(folder, "what-was-read.jsonl");

/** The connection code Veytriq shows once: where Veytriq is, this connector's key and what it was named. */
export function readCode(code: string): { url: string; key: string; label: string } | undefined {
  try {
    const parsed = JSON.parse(Buffer.from(code.trim().replace(/^vqc_/, ""), "base64url").toString("utf8")) as {
      u?: unknown;
      k?: unknown;
      n?: unknown;
    };
    if (typeof parsed.u !== "string" || typeof parsed.k !== "string" || !addressAllowed(parsed.u))
      return undefined;
    return { url: parsed.u, key: parsed.k, label: typeof parsed.n === "string" ? parsed.n : "" };
  } catch {
    return undefined;
  }
}

/** The database's own connection string, built from what was typed into the page. */
export function connectionString(
  s: Pick<Saved, "engine" | "server" | "port" | "database" | "user" | "password" | "trust">,
) {
  if (s.engine === "sqlserver")
    return [
      `Server=${s.server}${s.port ? `,${s.port}` : ""}`,
      `Database=${s.database}`,
      `User Id=${s.user}`,
      `Password=${s.password}`,
      `TrustServerCertificate=${s.trust ? "true" : "false"}`,
    ].join(";");
  return `postgres://${encodeURIComponent(s.user)}:${encodeURIComponent(s.password)}@${s.server}:${s.port ?? 5432}/${encodeURIComponent(s.database)}`;
}

/**
 * When the connector's own program (the one a person downloads) runs this as its file-reading part, the settings are
 * held in memory only: that program keeps them, sealed, and hands them over each time it starts this part.
 */
let held: Saved | undefined;
let asWorker = false;

const load = (): Saved | undefined => {
  if (asWorker) return held;
  try {
    return existsSync(settingsFile) ? (JSON.parse(readFileSync(settingsFile, "utf8")) as Saved) : undefined;
  } catch {
    return undefined;
  }
};
const save = (settings: Saved) => {
  if (asWorker) {
    held = settings;
    return;
  }
  mkdirSync(folder, { recursive: true });
  writeFileSync(settingsFile, JSON.stringify(settings), { mode: 0o600 });
  // On Windows the folder is the user's own and nobody else's; elsewhere the file is closed to others outright.
  if (process.platform !== "win32") chmodSync(settingsFile, 0o600);
};

/** What the page shows about the connector as it runs. Names and counts, never a value from any entry. */
const state = {
  running: false,
  contact: "never" as "never" | "connected" | "unreachable" | "refused",
  lastContact: undefined as string | undefined,
  said: "" as string,
  done: 0,
};
let stop: AbortController | undefined;
/** The working copy of the file being read, when a file is what this connector reads. */
let copy: WorkingCopy | undefined;
/** A file being read for a check, before it is connected: its progress is shown as the connected one's is. */
let trying: WorkingCopy | undefined;
const copyOf = (path: string) => new WorkingCopy(path, folder);

const READABLE = new Set([".accdb", ".mdb", ".xlsx", ".csv", ".dbf", ".dbc"]);

/**
 * The place as typed, tidied the way people copy it: quotes from Windows' "Copy as path", a file:// address from a
 * browser, a leading ~ for the home folder.
 */
export function tidyPath(typed: string): string {
  let path = typed.trim().replace(/^"(.*)"$/, "$1").replace(/^'(.*)'$/, "$1").trim();
  if (/^file:\/\//i.test(path)) {
    try {
      path = decodeURIComponent(new URL(path).pathname);
      if (/^\/[A-Za-z]:\//.test(path)) path = path.slice(1).replace(/\//g, "\\");
    } catch {
      // Left as typed; the check says what is wrong with it.
    }
  }
  if (path === "~" || path.startsWith("~/")) path = join(homedir(), path.slice(1));
  return path;
}

/**
 * Why nothing could be read at a place, in words a person can act on: the folder is not there; the folder is there
 * but the file is not (naming the files there that can be read); or it is a kind of file that is not read.
 */
export function wrongPlace(path: string, example: string): string {
  const parent = dirname(path);
  let parentIsFolder: boolean;
  try {
    parentIsFolder = statSync(parent).isDirectory();
  } catch {
    parentIsFolder = false;
  }
  if (!parentIsFolder || parent === path)
    return `There is no folder at that place on this machine. Check the beginning of it: it should look like ${example}`;
  let near: string[];
  try {
    near = readdirSync(parent).filter((name) => READABLE.has(extname(name).toLowerCase()) && !name.startsWith("~$"));
  } catch {
    near = [];
  }
  const name = basename(path);
  const alike = near.find((each) => each.toLowerCase() === name.toLowerCase() || each.replace(/\.[^.]+$/, "").toLowerCase() === name.replace(/\.[^.]+$/, "").toLowerCase());
  if (alike) return `The folder is right, but the file there is called “${alike}”. Use that name, with its ending.`;
  return near.length
    ? `The folder is right, but there is no file called “${name}” in it. Files there that can be read: ${near.slice(0, 5).map((each) => `“${each}”`).join(", ")}${near.length > 5 ? ` and ${near.length - 5} more` : ""}.`
    : `The folder is right, but there is no file called “${name}” in it, and no Access, Excel, .csv or FoxPro file either. Check the file's name and its ending (.accdb, .mdb, .xlsx, .csv, .dbf or .dbc).`;
}

/** An example of a place, in this machine's own way of writing it. */
export const examplePlace = (platform = process.platform) =>
  platform === "win32" ? "C:\\Users\\you\\Documents\\Orders.accdb" : platform === "darwin" ? "/Users/you/Documents/Orders.accdb" : "/home/you/Orders.accdb";

/**
 * The machine's own window for choosing a file, opened by the connector (which runs on this machine) for the page.
 * A page cannot learn where a chosen file is, so the connector asks the machine itself. Undefined when this kind of
 * machine has no such window the connector knows how to open; null when the person closed it without choosing.
 */
export function chooseFile(platform = process.platform): Promise<string | null | undefined> {
  const run = (command: string, args: string[]) =>
    new Promise<string | null | undefined>((resolve) => {
      execFile(command, args, { timeout: 10 * 60_000, windowsHide: false }, (error, out) => {
        const chosen = String(out ?? "").trim();
        if (chosen) return resolve(chosen);
        // Closed without choosing (on a Mac the window says so with error -128), or the window could not be opened.
        resolve(error && (error as { code?: unknown }).code === "ENOENT" ? undefined : null);
      });
    });
  if (platform === "darwin")
    return run("osascript", [
      "-e",
      'tell application "System Events" to activate',
      "-e",
      'POSIX path of (choose file with prompt "Choose the Access, Excel, .csv or FoxPro file for Veytriq to read" of type {"mdb", "accdb", "xlsx", "csv", "dbf", "dbc", "com.microsoft.access.mdb", "org.openxmlformats.spreadsheetml.sheet", "public.comma-separated-values-text"})',
    ]);
  if (platform === "win32")
    return run("powershell.exe", [
      "-NoProfile",
      "-STA",
      "-Command",
      [
        "Add-Type -AssemblyName System.Windows.Forms;",
        "$owner = New-Object System.Windows.Forms.Form -Property @{ TopMost = $true; ShowInTaskbar = $false };",
        "$d = New-Object System.Windows.Forms.OpenFileDialog;",
        "$d.Title = 'Choose the Access, Excel, .csv or FoxPro file for Veytriq to read';",
        "$d.Filter = 'Access, Excel, .csv or FoxPro (*.accdb;*.mdb;*.xlsx;*.csv;*.dbf;*.dbc)|*.accdb;*.mdb;*.xlsx;*.csv;*.dbf;*.dbc';",
        "if ($d.ShowDialog($owner) -eq [System.Windows.Forms.DialogResult]::OK) { [Console]::Out.Write($d.FileName) }",
      ].join(" "),
    ]);
  return Promise.resolve(undefined);
}

function start(settings: Saved) {
  stop?.abort();
  stop = new AbortController();
  state.running = true;
  state.contact = "never";
  state.said = "";
  const file = settings.place === "file" && settings.path ? (copy = copyOf(settings.path)) : undefined;
  void runAgent({
    url: settings.url,
    key: settings.key,
    engine: file ? "postgresql" : settings.engine,
    connectionString: file ? "" : connectionString(settings),
    ...(file ? { file } : {}),
    signal: stop.signal,
    log: (line) => {
      state.said = line;
      if (/does not accept this agent's key/.test(line)) state.contact = "refused";
      else if (/Could not reach Veytriq/.test(line)) state.contact = "unreachable";
    },
    onContact: () => {
      state.contact = "connected";
      state.lastContact = new Date().toISOString();
    },
    record: (entry) => {
      state.done += 1;
      mkdirSync(folder, { recursive: true });
      appendFileSync(logFile, `${JSON.stringify(entry)}\n`);
    },
  }).finally(() => {
    state.running = false;
  });
}

const inWords = (entry: ReadEntry) =>
  entry.did === "runPlan"
    ? `Read${entry.rows === undefined ? "" : ` ${entry.rows.toLocaleString("en")} ${entry.rows === 1 ? "line" : "lines"}`}`
    : entry.did === "readStructure"
      ? "Looked at the names of lists and details"
      : entry.did === "ping"
        ? "Checked that the database answers"
        : entry.did === "probe"
          ? "Checked that only one company's entries come back"
          : entry.did === "inspectLogin"
            ? "Checked what its own login is allowed to do"
            : entry.did;

const recent = (): { at: string; what: string; outcome: string; statement?: string }[] => {
  if (!existsSync(logFile)) return [];
  return readFileSync(logFile, "utf8")
    .split("\n")
    .filter(Boolean)
    .slice(-30)
    .reverse()
    .map((line) => {
      const entry = JSON.parse(line) as ReadEntry;
      return {
        at: entry.at,
        what: inWords(entry),
        outcome: entry.outcome,
        ...(entry.statement ? { statement: entry.statement } : {}),
      };
    });
};

/** A file's lists and what was left out, read into the working copy: the check that it can be opened. */
async function checkFile(path: string, force = true): Promise<{ ok: boolean; said: string; found?: ReturnType<WorkingCopy["summary"]> }> {
  const trial = copy?.path === path ? copy : copyOf(path);
  if (!existsSync(path)) return { ok: false, said: wrongPlace(path, examplePlace()) };
  if (statSync(path).isFile() && !READABLE.has(extname(path).toLowerCase()) && !/\.(xls|xlsm|xlsb|ods|numbers|fpt|dbt|dct|cdx|idx|ndx|txt|tsv)$/i.test(path))
    return { ok: false, said: "That is not an Access, Excel, .csv or FoxPro file. Point to a file ending in .accdb, .mdb, .xlsx, .csv, .dbf or .dbc, or to a folder that holds them." };
  trying = trial;
  try {
    await trial.refresh(force);
    const found = trial.summary();
    const entries = found.lists.reduce((sum, list) => sum + list.entries, 0);
    return {
      ok: true,
      found,
      said: `The file can be read: ${found.lists.length} ${found.lists.length === 1 ? "list" : "lists"}, ${entries.toLocaleString("en")} entries. A working copy is kept on this machine only.`,
    };
  } catch (error) {
    const code = (error as { code?: string }).code;
    const reason = error instanceof Error ? error.message : "";
    return {
      ok: false,
      said:
        code === "ENOENT"
          ? wrongPlace(path, examplePlace())
          : code === "EBUSY" || code === "EPERM" || code === "EACCES"
            ? "The file is open in another program that does not let it be read at the same time, or this user may not read it. Close it there, or point to a copy of it, and check again."
            : reason && (error as { name?: string }).name === "VeytriqError"
              ? reason
              : "The file could not be read.",
    };
  } finally {
    if (trying === trial) trying = undefined;
    if (trial !== copy) await trial.close().catch(() => undefined);
  }
}

/** Tries the database with what was typed: does it answer, and can this login change anything? */
async function check(settings: Saved, force = true): Promise<{ ok: boolean; said: string; canWrite?: boolean }> {
  if (settings.place === "file") return checkFile(settings.path ?? "", force);
  let driver;
  try {
    driver = await openDriver(settings.engine, connectionString(settings), 8000);
    await driver.ping();
    const login = (await driver.inspectLogin()) as { canWrite?: boolean };
    // Refused, not warned about (spec 34, D5, RES-007).
    return login.canWrite
      ? { ok: false, canWrite: true, said: writableSaid }
      : {
          ok: true,
          canWrite: false,
          said: "The database answers, and this login can only read. That is what is wanted.",
        };
  } catch (error) {
    const reason = error instanceof Error ? error.message : "";
    return {
      ok: false,
      said: /login|password|authentic/i.test(reason)
        ? "The database refused this login. Check the login name and the password."
        : /timeout|ENOTFOUND|ECONNREFUSED|ESOCKET|getaddrinfo|connect/i.test(reason)
          ? "The database could not be reached at that address. Check the server name, and that it accepts connections (for SQL Server: TCP/IP switched on, and the SQL Server Browser running if you named an instance)."
          : "The database could not be opened with these details.",
    };
  } finally {
    await driver?.end().catch(() => undefined);
  }
}

const body = (request: IncomingMessage) =>
  new Promise<Record<string, unknown>>((resolve) => {
    let text = "";
    request.on("data", (chunk: Buffer) => {
      text += chunk.toString("utf8");
      if (text.length > 100_000) request.destroy();
    });
    request.on("end", () => {
      try {
        resolve(JSON.parse(text || "{}") as Record<string, unknown>);
      } catch {
        resolve({});
      }
    });
  });

/** What was typed into the page, checked and tidied. The password is kept from before when it is left blank. */
function typed(input: Record<string, unknown>, before: Saved | undefined): Saved | string {
  const text = (name: string) => (typeof input[name] === "string" ? (input[name] as string).trim() : "");
  const code = text("code");
  // The connector's own program has already read the code: it passes on where Veytriq is and the key.
  const handed =
    asWorker && typeof input.url === "string" && typeof input.key === "string" && addressAllowed(input.url)
      ? { url: input.url, key: input.key, label: text("label") }
      : undefined;
  const from = handed ?? (code ? readCode(code) : before ? { url: before.url, key: before.key, label: before.label } : undefined);
  if (!from) return "That is not a connection code from Veytriq. Copy it again from the screen where it was shown.";
  if (input.place === "file") {
    const path = tidyPath(text("path"));
    if (!path) return `Say where the file is on this machine, for example ${examplePlace()}, or press Browse to choose it.`;
    return { ...from, place: "file", path, engine: "postgresql", server: "", database: "", user: "", password: "", trust: false };
  }
  const engine = text("engine") === "postgresql" ? "postgresql" : "sqlserver";
  const password = typeof input.password === "string" && input.password ? input.password : (before?.password ?? "");
  const port = Number(text("port"));
  if (!text("server") || !text("database") || !text("user") || !password)
    return "Give the server, the database's name, a login and its password.";
  return {
    ...from,
    engine,
    server: text("server"),
    ...(port ? { port } : {}),
    database: text("database"),
    user: text("user"),
    password,
    trust: input.trust !== false,
  };
}

export async function runSetup(
  options: { port?: number; open?: boolean; worker?: { token: string } } = {},
): Promise<{ address: string; close(): void }> {
  asWorker = Boolean(options.worker);
  const token = options.worker?.token ?? randomBytes(24).toString("base64url");
  const saved = load();
  if (saved) start(saved);

  const server = createServer((request, response) => {
    void handle(request, response).catch(() => {
      response.writeHead(500).end();
    });
  });
  const handle = async (request: IncomingMessage, response: ServerResponse) => {
    // Only this machine, by its own name: a page elsewhere that points a name at this machine is refused.
    const host = (request.headers.host ?? "").replace(/:\d+$/, "");
    if (host !== "127.0.0.1" && host !== "localhost") return void response.writeHead(403).end();
    const json = (status: number, value: unknown) => {
      response.writeHead(status, { "content-type": "application/json", "cache-control": "no-store" });
      response.end(JSON.stringify(value));
    };
    if (request.method === "GET" && request.url === "/" && !asWorker) {
      response.writeHead(200, {
        "content-type": "text/html; charset=utf-8",
        "cache-control": "no-store",
        "content-security-policy":
          "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'",
      });
      return void response.end(page(token, examplePlace()));
    }
    if (request.headers["x-connector-token"] !== token)
      return json(403, { said: "Open this page again from the connector." });
    const now = load();
    if (request.method === "GET" && request.url === "/state")
      return json(200, {
        version: AGENT_VERSION,
        set: now
          ? {
              label: now.label,
              veytriq: now.url,
              place: now.place ?? "database",
              path: now.path ?? null,
              engine: now.engine,
              server: now.server,
              port: now.port ?? null,
              database: now.database,
              user: now.user,
              trust: now.trust,
            }
          : null,
        ...state,
        ...(copy ? { file: copy.summary() } : {}),
        // How far a reading has got, while one is under way: the connected file's, or one being checked.
        ...((copy?.progress ?? trying?.progress) ? { reading: copy?.progress ?? trying?.progress } : {}),
        recent: recent(),
        keptIn: folder,
      });
    // What this machine lets Veytriq read, as approved here, and anything wider that waits (spec 34.5).
    if (request.method === "GET" && request.url === "/policy") {
      const approved = approvedPolicy();
      return json(200, { approved: approved ?? null, waiting: waitingPolicy() ?? null, ...(approved ? { hash: heldHash(approved) } : {}) });
    }
    if (request.method === "POST" && request.url === "/policy/approve") {
      const by = String(((await body(request)) as { by?: unknown }).by ?? "").trim();
      if (!by || by.length > 120) return json(400, { ok: false, said: "Type your name, so the record says who approved it." });
      return approveProposal(by)
        ? json(200, { ok: true, said: "Approved. The connector reads only what this allows." })
        : json(400, { ok: false, said: "Nothing is waiting for approval." });
    }
    if (request.method === "POST" && request.url === "/check") {
      const settings = typed(await body(request), now);
      return typeof settings === "string" ? json(400, { ok: false, said: settings }) : json(200, await check(settings));
    }
    if (request.method === "POST" && request.url === "/connect") {
      const settings = typed(await body(request), now);
      if (typeof settings === "string") return json(400, { ok: false, said: settings });
      // A file just checked is not read a second time: only when it changed since.
      const checked = await check(settings, false);
      if (!checked.ok) return json(400, checked);
      // A file no longer read leaves no working copy behind.
      if (copy && copy.path !== settings.path) {
        stop?.abort();
        await copy.forget().catch(() => undefined);
        copy = undefined;
      }
      save(settings);
      start(settings);
      return json(200, { ok: true, said: checked.said, ...("canWrite" in checked ? { canWrite: checked.canWrite } : {}), ...("found" in checked ? { found: checked.found } : {}) });
    }
    if (request.method === "POST" && request.url === "/browse") {
      const chosen = await chooseFile();
      return chosen === undefined
        ? json(200, { ok: false, said: `This machine has no window for choosing a file that the connector can open. Type where the file is, for example ${examplePlace()}.` })
        : json(200, chosen ? { ok: true, path: chosen } : { ok: false, said: "" });
    }
    if (request.method === "POST" && request.url === "/disconnect") {
      stop?.abort();
      // Forgetting the file deletes its working copy from this machine.
      await copy?.forget().catch(() => undefined);
      copy = undefined;
      state.running = false;
      state.contact = "never";
      held = undefined;
      if (!asWorker) rmSync(settingsFile, { force: true });
      return json(200, { ok: true });
    }
    response.writeHead(404).end();
  };
  const port = await new Promise<number>((resolve, reject) => {
    server.once("error", reject);
    server.listen(options.port ?? 47600, "127.0.0.1", () => resolve((server.address() as { port: number }).port));
  }).catch(
    () =>
      new Promise<number>((resolve) =>
        server.listen(0, "127.0.0.1", () => resolve((server.address() as { port: number }).port)),
      ),
  );
  const address = `http://127.0.0.1:${port}/`;
  if (options.open !== false) {
    const [command, args] =
      process.platform === "win32"
        ? ["cmd", ["/c", "start", "", address]]
        : process.platform === "darwin"
          ? ["open", [address]]
          : ["xdg-open", [address]];
    execFile(command as string, args as string[], () => undefined);
  }
  return {
    address,
    close: () => {
      stop?.abort();
      server.close();
    },
  };
}

/** The page itself: one file, nothing fetched from anywhere, plain words. */
const page = (token: string, example: string) => `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Veytriq connector</title>
<style>
  :root { color-scheme: light dark; --ink:#16161a; --muted:#6b6b76; --line:#e3e3ea; --bg:#f6f6f9; --card:#fff; --accent:#5b5bd6; --ok:#12805c; --bad:#b42318; }
  @media (prefers-color-scheme: dark) { :root { --ink:#f1f1f4; --muted:#a0a0ad; --line:#2c2c35; --bg:#101012; --card:#18181c; --accent:#8f8ff0; --ok:#4ad0a0; --bad:#ff8a7a; } }
  * { box-sizing: border-box; }
  body { margin:0; background:var(--bg); color:var(--ink); font:15px/1.55 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,Helvetica,Arial,sans-serif; }
  main { max-width:680px; margin:0 auto; padding:32px 16px 64px; }
  h1 { font-size:24px; letter-spacing:-0.02em; margin:0 0 4px; }
  h2 { font-size:16px; margin:0 0 4px; }
  p { margin:0 0 10px; } .muted { color:var(--muted); } .small { font-size:13px; }
  section { background:var(--card); border:1px solid var(--line); border-radius:12px; padding:20px; margin-top:16px; }
  label { display:block; font-size:13px; font-weight:600; margin:12px 0 4px; }
  input[type=text], input[type=password], input[type=number], select, textarea { width:100%; padding:9px 11px; font:inherit; color:inherit; background:transparent; border:1px solid var(--line); border-radius:8px; }
  textarea { min-height:74px; font-family:ui-monospace,Menlo,Consolas,monospace; font-size:12px; }
  .row { display:flex; gap:12px; flex-wrap:wrap; } .row > div { flex:1 1 180px; }
  button { font:inherit; font-weight:600; padding:9px 16px; border-radius:8px; border:1px solid var(--line); background:transparent; color:inherit; cursor:pointer; }
  button.primary { background:var(--accent); border-color:var(--accent); color:#fff; }
  button:disabled { opacity:.5; cursor:default; }
  .tools { display:flex; gap:10px; flex-wrap:wrap; margin-top:16px; }
  .said { margin-top:12px; font-weight:600; } .ok { color:var(--ok); } .bad { color:var(--bad); }
  .dot { display:inline-block; width:9px; height:9px; border-radius:50%; background:var(--muted); margin-right:8px; }
  .dot.ok { background:var(--ok); } .dot.bad { background:var(--bad); }
  ul { list-style:none; margin:8px 0 0; padding:0; } li { padding:8px 0; border-top:1px solid var(--line); font-size:13px; }
  li code { display:block; color:var(--muted); font-size:11px; white-space:pre-wrap; word-break:break-word; margin-top:2px; }
  .check { display:flex; gap:8px; align-items:center; font-weight:400; }
  .segment { display:inline-flex; border:1px solid var(--line); border-radius:8px; overflow:hidden; margin:4px 0 8px; }
  .segment button { border:0; border-radius:0; font-weight:500; }
  .segment button[aria-pressed=true] { background:var(--accent); color:#fff; }
  li .n { float:right; font-variant-numeric:tabular-nums; color:var(--muted); }
  .pick { display:flex; gap:8px; } .pick input { flex:1 1 auto; }
  .progress { margin-top:12px; } .progress p { margin:0 0 6px; font-size:13px; font-variant-numeric:tabular-nums; }
  .bar { height:6px; border-radius:3px; background:var(--line); overflow:hidden; }
  .bar span { display:block; height:100%; width:0; background:var(--accent); transition:width .4s; }
</style>
</head>
<body>
<main>
  <h1>Veytriq connector</h1>
  <p class="muted">This small program lets Veytriq read a database, or an Access, Excel or FoxPro file, on this machine. It only ever calls out to Veytriq: nothing is opened in your firewall. It can only read. The login you give stays on this machine.</p>

  <section id="status" hidden>
    <h2><span class="dot" id="dot"></span><span id="headline"></span></h2>
    <p class="muted small" id="detail"></p>
    <p class="small" id="where"></p>
    <div class="progress" id="progress-status" hidden><p></p><div class="bar"><span></span></div></div>
    <div class="tools">
      <button id="change">Change what is read</button>
      <button id="disconnect">Disconnect and forget everything</button>
    </div>
  </section>

  <section id="form">
    <h2>1. The connection code</h2>
    <p class="muted small">Veytriq showed it once when this connector was created. Paste it here.</p>
    <textarea id="code" placeholder="vqc_..." spellcheck="false" autocomplete="off"></textarea>

    <h2 style="margin-top:20px">2. What to read</h2>
    <div class="segment" role="group" aria-label="What to read">
      <button type="button" id="pick-database" aria-pressed="true">A database server</button>
      <button type="button" id="pick-file" aria-pressed="false">A file (Access, Excel or FoxPro)</button>
    </div>
    <div id="as-file" hidden>
      <p class="muted small">A Microsoft Access database (.accdb, .mdb), an Excel workbook (.xlsx), a .csv file, or FoxPro files (a .dbf list, a .dbc container, or the folder that holds them) on this machine or a shared drive, or a folder that holds several. A working copy is kept on this machine, in the connector's own folder, and read again when the file changes. Nothing is changed in the file. If it is open in Access or Excel at the time, it is read as it stands then.</p>
      <label for="path">Where the file is</label>
      <div class="pick"><input type="text" id="path" placeholder="${example}" autocomplete="off" spellcheck="false"><button type="button" id="browse">Browse…</button></div>
      <p class="muted small" style="margin-top:6px">Press Browse to choose it, or type where it is, for example <b>${example}</b>. A folder of several files can be typed too.</p>
      <div id="found" hidden>
        <h2 style="margin-top:16px">What was found</h2>
        <ul id="found-lists"></ul>
        <h2 style="margin-top:16px">Left out, or read with care</h2>
        <ul id="found-notes" class="muted"></ul>
      </div>
    </div>
    <div id="as-database">
    <p class="muted small">Give a login that can only read. Veytriq never changes anything, and this checks that it could not.</p>
    <div class="row">
      <div><label for="engine">Kind of database</label>
        <select id="engine"><option value="sqlserver">SQL Server</option><option value="postgresql">PostgreSQL</option></select></div>
      <div><label for="database">The database's name</label><input type="text" id="database" autocomplete="off"></div>
    </div>
    <div class="row">
      <div><label for="server">Server</label><input type="text" id="server" value="localhost" autocomplete="off"></div>
      <div><label for="port">Port (leave empty for the usual one)</label><input type="number" id="port" min="1" max="65535"></div>
    </div>
    <p class="muted small" style="margin-top:6px">For SQL Server Express on this machine the server is usually <b>localhost\\SQLEXPRESS</b>.</p>
    <div class="row">
      <div><label for="user">Login</label><input type="text" id="user" autocomplete="off"></div>
      <div><label for="password">Password</label><input type="password" id="password" autocomplete="new-password"></div>
    </div>
    <label class="check"><input type="checkbox" id="trust" checked> Trust this server's own certificate (usual for a server in your own office)</label>
    </div>
    <div class="tools">
      <button id="check">Check it can be read</button>
      <button class="primary" id="connect">Connect to Veytriq</button>
    </div>
    <div class="progress" id="progress-form" hidden><p></p><div class="bar"><span></span></div></div>
    <p class="said" id="said" role="status"></p>
  </section>

  <section id="policy" hidden>
    <h2>What Veytriq may read</h2>
    <p class="muted small">This connector checks every read against what was approved on this computer, whatever Veytriq asks: the companies it reads for, the lists and details, the details whose values never leave, and the most lines one read may bring back.</p>
    <p class="small" id="policy-now"></p>
    <div id="policy-wait" hidden>
      <p class="said bad" id="policy-wait-said"></p>
      <ul id="policy-more"></ul>
      <label for="policy-by">Your name</label><input type="text" id="policy-by" autocomplete="name">
      <div class="tools"><button class="primary" id="policy-approve">Approve what Veytriq asks to read</button></div>
      <p class="said" id="policy-said" role="status"></p>
    </div>
  </section>

  <section id="reads" hidden>
    <h2>What has been read</h2>
    <p class="muted small">Kept on this machine, in <span id="kept"></span>. It holds what was asked and how many lines came back, never a value.</p>
    <ul id="list"></ul>
  </section>
</main>
<script>
const token = ${JSON.stringify(token)};
const $ = (id) => document.getElementById(id);
const call = async (method, path, body) => {
  const response = await fetch(path, { method, headers: { "content-type": "application/json", "x-connector-token": token }, body: body ? JSON.stringify(body) : undefined });
  return { status: response.status, body: await response.json().catch(() => ({})) };
};
let place = "database";
const choose = (p) => { place = p; $("pick-database").setAttribute("aria-pressed", String(p === "database")); $("pick-file").setAttribute("aria-pressed", String(p === "file")); $("as-file").hidden = p !== "file"; $("as-database").hidden = p !== "database"; };
$("pick-database").onclick = () => choose("database");
$("pick-file").onclick = () => choose("file");
const q = (t) => "“" + t + "”";
const many = (n, one, more) => n + " " + (n === 1 ? one : more);
const NOTE = {
  hidden_sheet: (n) => "Sheet " + q(n.list) + " is hidden, so it was left out.",
  chart_sheet: (n) => q(n.list) + " is a chart, not a list, so it was left out.",
  charts: (n) => many(n.count, "chart", "charts") + " on " + q(n.list) + (n.count === 1 ? " was" : " were") + " left out.",
  merged_cells: (n) => q(n.list) + " has merged cells; each was read as one value.",
  no_table: (n) => q(n.list) + " holds no list with a line of headings, so it was left out.",
  title_lines: (n) => many(n.count, "line", "lines") + " above the headings in " + q(n.list) + (n.count === 1 ? " was" : " were") + " left out.",
  empty_lines: (n) => many(n.count, "empty line", "empty lines") + " in " + q(n.list) + (n.count === 1 ? " was" : " were") + " skipped.",
  totals_line: (n) => "The totals line in " + q(n.list) + " was left out.",
  after_table: (n) => many(n.count, "line", "lines") + " below the list in " + q(n.list) + (n.count === 1 ? " was" : " were") + " left out.",
  outside_table: (n) => many(n.count, "line", "lines") + " in " + q(n.list) + (n.count === 1 ? " has" : " have") + " values beside the list; those values were left out.",
  no_heading: (n) => "A detail in " + q(n.list) + " had no heading; it is called " + q(n.detail) + ".",
  same_heading: (n) => "Two details in " + q(n.list) + " are headed " + q(n.detail) + "; the second is numbered.",
  pictures: (n) => "Pictures and attachments in " + q(n.list) + " (" + n.detail + ") were left out.",
  sign_in_secret: (n) => "A sign-in secret in " + q(n.list) + " (" + n.detail + ") was left out. It is never read.",
  linked_list: (n) => q(n.list) + " is linked from another file, so it was left out.",
  empty_list: (n) => q(n.list) + " has no entries, so it was left out.",
  deleted_entries: (n) => many(n.count, "entry", "entries") + " marked as deleted in " + q(n.list) + (n.count === 1 ? " was" : " were") + " left out.",
  mixed_values: (n) => q(n.detail) + " in " + q(n.list) + " holds mostly figures or dates but some words, so it is kept as words.",
  dates_day_first: (n) => "Dates in " + q(n.detail) + " of " + q(n.list) + " could be read either way round; they were read day first.",
  dates_month_first: (n) => "Dates in " + q(n.detail) + " of " + q(n.list) + " could be read either way round; they were read month first.",
  decimal_comma: (n) => "Numbers in " + q(n.list) + " are written with a decimal comma.",
  older_encoding: (n) => q(n.list) + " is saved in the older Windows lettering, and was read as such.",
  link_broken: (n) => many(n.count, "entry", "entries") + " in " + q(n.list) + " point at entries of " + q(n.detail) + " that are not there.",
  link_not_unique: (n) => "The file links " + q(n.list) + " to " + q(n.detail) + ", but " + many(n.count, "entry", "entries") + " of " + q(n.detail) + " share the value it links by, so that link is not used.",
  open_elsewhere: (n) => q(n.list) + " was open in another program while it was read. It was read as it stood at that moment.",
  changed_while_read: (n) => q(n.list) + " changed while it was being read. It will be read again by itself.",
  no_key: (n) => "Nothing in " + q(n.list) + " tells its entries apart on its own.",
};
const showFound = (found) => {
  $("found").hidden = !found;
  if (!found) return;
  $("found-lists").innerHTML = ""; $("found-notes").innerHTML = "";
  for (const list of found.lists) { const li = document.createElement("li"); li.textContent = list.name; const n = document.createElement("span"); n.className = "n"; n.textContent = list.entries === 1 ? "1 entry" : list.entries.toLocaleString() + " entries"; li.appendChild(n); $("found-lists").appendChild(li); }
  for (const note of found.notes) { const li = document.createElement("li"); li.textContent = (NOTE[note.what] || (() => ""))(note); if (li.textContent) $("found-notes").appendChild(li); }
};
const typed = () => ({ place, path: $("path").value, code: $("code").value, engine: $("engine").value, server: $("server").value, port: $("port").value, database: $("database").value, user: $("user").value, password: $("password").value, trust: $("trust").checked });
const say = (text, good) => { $("said").textContent = text; $("said").className = "said " + (good ? "ok" : "bad"); };
let editing = false;
const showProgress = (id, r) => {
  const box = $(id); box.hidden = !r; if (!r) return;
  const n = (x) => x.toLocaleString();
  const secs = Math.max(0, Math.round((Date.now() - new Date(r.startedAt).getTime()) / 1000));
  const whole = r.about ? Math.min(1, r.done / r.about) : 0;
  const text = r.step === "linking" ? "Linking the lists to one another" :
    !r.list ? "Opening the file" :
    (r.step === "reading" ? "Reading " : "Keeping ") + q(r.list) + ": " + n(r.done) + " of " + (r.step === "reading" ? "about " : "") + n(r.about) + " entries" + (r.of ? " · list " + r.at + " of " + r.of : "") + (r.step === "keeping" ? ", on this machine" : "");
  box.querySelector("p").textContent = text + " · " + secs + "s so far";
  const part = r.of ? ((r.at - 1 + whole) / r.of) : 0;
  box.querySelector(".bar span").style.width = Math.round((r.step === "reading" ? part * 0.7 : r.step === "keeping" ? 0.7 + part * 0.28 : 0.99) * 100) + "%";
};
let timer;
const poll = (ms) => { clearTimeout(timer); timer = setTimeout(refresh, ms); };
const listsOf = (p) => Object.entries((p && p.lists) || {});
async function showPolicy() {
  const { body: p } = await call("GET", "/policy").catch(() => ({ body: {} }));
  $("policy").hidden = false;
  const now = p.approved;
  $("policy-now").textContent = now
    ? "Approved by " + (now.approvedBy || "someone here") + (now.approvedAt ? " on " + new Date(now.approvedAt).toLocaleString() : "") + ": " + many(listsOf(now).length, "list", "lists") + ", " + many((now.scopes || []).length, "company", "companies") + ", at most " + (now.rowCap || 10000).toLocaleString() + " lines a read" + ((now.withheld || []).length ? ", " + many(now.withheld.length, "detail", "details") + " never leave" : "") + "."
    : "Nothing has been approved here yet. Until it is, this is a trial connection: use it only with test data.";
  const wait = p.waiting;
  $("policy-wait").hidden = !wait;
  if (!wait) return;
  $("policy-wait-said").textContent = now ? "Veytriq asks to read more than was approved here. Nothing more is read until you approve it." : "Veytriq asks to read these lists. Approve them to start reading real data.";
  $("policy-more").innerHTML = "";
  const had = Object.fromEntries(listsOf(now));
  for (const [name, list] of listsOf(wait)) {
    const before = new Set((had[name] && had[name].details) || []);
    const added = list.details.filter((d) => !before.has(d));
    if (now && had[name] && !added.length) continue;
    const li = document.createElement("li");
    li.textContent = name + ": " + (added.length ? added.join(", ") : "counted only");
    $("policy-more").appendChild(li);
  }
  if (now && (wait.rowCap || 0) > (now.rowCap || 0)) { const li = document.createElement("li"); li.textContent = "Up to " + wait.rowCap.toLocaleString() + " lines a read"; $("policy-more").appendChild(li); }
  const known = new Set((now && now.scopes || []).map((s) => s.scopeValue));
  const companies = (wait.scopes || []).filter((s) => !known.has(s.scopeValue)).length;
  if (companies) { const li = document.createElement("li"); li.textContent = many(companies, "further company", "further companies"); $("policy-more").appendChild(li); }
}
$("policy-approve").onclick = async () => {
  const { body } = await call("POST", "/policy/approve", { by: $("policy-by").value });
  $("policy-said").textContent = body.said || "";
  $("policy-said").className = "said " + (body.ok ? "ok" : "bad");
  showPolicy();
};
async function refresh() {
  const { body: s } = await call("GET", "/state").catch(() => ({ body: {} }));
  poll(s.reading ? 700 : 4000);
  const set = s.set;
  if (set) showPolicy(); else $("policy").hidden = true;
  showProgress("progress-form", $("form").hidden ? null : s.reading);
  showProgress("progress-status", $("form").hidden ? s.reading : null);
  $("status").hidden = !set;
  $("form").hidden = Boolean(set) && !editing;
  $("reads").hidden = !set;
  if (!set) return;
  const good = s.contact === "connected";
  $("dot").className = "dot " + (good ? "ok" : s.contact === "never" ? "" : "bad");
  $("headline").textContent = good ? "Connected to Veytriq" : s.contact === "refused" ? "Veytriq no longer accepts this connector" : s.contact === "unreachable" ? "Veytriq cannot be reached right now. Trying again by itself" : "Connecting to Veytriq…";
  $("detail").textContent = (set.label ? "“" + set.label + "”. " : "") + (set.place === "file" ? "Reading the file " + q(set.path) + " on this machine" + (s.file && s.file.readAt ? ", last read at " + new Date(s.file.readAt).toLocaleString() : "") + "." : "Reading the " + (set.engine === "sqlserver" ? "SQL Server" : "PostgreSQL") + " database “" + set.database + "” on " + set.server + " as " + set.user + ".") + (s.lastContact ? " Last heard from Veytriq at " + new Date(s.lastContact).toLocaleTimeString() + "." : "");
  $("where").textContent = "Veytriq is at " + set.veytriq + ". Connector version " + s.version + ".";
  $("kept").textContent = s.keptIn;
  $("list").innerHTML = "";
  for (const entry of s.recent) {
    const li = document.createElement("li");
    li.textContent = new Date(entry.at).toLocaleString() + " · " + entry.what + (entry.outcome === "done" ? "" : " (" + entry.outcome + ")");
    if (entry.statement) { const code = document.createElement("code"); code.textContent = entry.statement; li.appendChild(code); }
    $("list").appendChild(li);
  }
  if (!s.recent.length) { const li = document.createElement("li"); li.textContent = "Nothing has been read yet."; li.className = "muted"; $("list").appendChild(li); }
  if (editing && set.place === "file" && !$("path").value) { choose("file"); $("path").value = set.path || ""; }
  if (editing && set.place !== "file" && !$("database").value) { $("engine").value = set.engine; $("server").value = set.server; $("port").value = set.port ?? ""; $("database").value = set.database; $("user").value = set.user; $("trust").checked = set.trust; }
}
const busy = (on) => { for (const id of ["check", "connect", "browse"]) $(id).disabled = on; };
$("check").onclick = async () => { say(place === "file" ? "" : "Checking…", true); busy(true); poll(300); const { body } = await call("POST", "/check", typed()); busy(false); refresh(); say(body.said || "Something went wrong.", body.ok && !body.canWrite); showFound(body.found); };
$("browse").onclick = async () => {
  say("A window for choosing the file has opened on this machine. It may be behind this one.", true); busy(true);
  const { body } = await call("POST", "/browse"); busy(false);
  if (body.path) { $("path").value = body.path; say("", true); } else say(body.said || "", false);
};
$("connect").onclick = async () => {
  say(place === "file" ? "" : "Checking the database, then connecting…", true); busy(true); poll(300);
  const { body } = await call("POST", "/connect", typed()); busy(false);
  showFound(body.found);
  if (!body.ok) return say(body.said || "Something went wrong.", false);
  editing = false; $("password").value = ""; $("code").value = ""; say("", true); refresh();
};
$("change").onclick = () => { editing = true; refresh(); };
$("disconnect").onclick = async () => { if (!confirm("Disconnect? The login, and any working copy of a file, kept on this machine are deleted, and Veytriq can read nothing until you connect again.")) return; await call("POST", "/disconnect"); editing = false; refresh(); };
refresh();
</script>
</body>
</html>`;
