import { appendFileSync, existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { runAgent, WorkingCopy, type ReadEntry } from "./agent";
import { runSetup } from "./setup";

/**
 * Starts the agent from its settings:
 *
 *   VEYTRIQ_URL          where Veytriq is
 *   VEYTRIQ_AGENT_KEY    this agent's key
 *   LOCAL_ENGINE         sqlserver or postgresql
 *   LOCAL_DATABASE_URL   the local database's connection string, with a read-only login
 *   LOCAL_FILE           in place of the two above: an Access (.accdb, .mdb), Excel (.xlsx), .csv or FoxPro (.dbf, .dbc) file on this
 *                        machine, or a folder of them. A working copy is kept in VEYTRIQ_CONNECTOR_HOME (default
 *                        ~/.veytriq, or %APPDATA%\Veytriq on Windows) and read again when the file changes
 *   LOCAL_LANES          optional: how many reads may run at once, 1 to 4 (default 2). Use 1 on a machine
 *                        that is busy with the software the database belongs to
 *   VEYTRIQ_AGENT_LOG    optional: where this machine's own record of what was read is kept
 *                        (default: veytriq-agent-read-log.jsonl beside where the agent is started)
 *
 * `... start -- log` prints that record in plain words and exits. `... start -- log 50` prints the last 50.
 *
 * For SQL Server Express on the same machine the connection string looks like
 *   Server=localhost\SQLEXPRESS;Database=MyApp;User Id=veytriq_reader;Password=...;TrustServerCertificate=true
 */
const logFile = process.env.VEYTRIQ_AGENT_LOG ?? "veytriq-agent-read-log.jsonl";
const asked = process.argv.slice(2).filter((word) => word !== "--");
if (asked[0] === "log") {
  if (!existsSync(logFile)) {
    console.log(`Nothing has been read yet. The record will be kept in ${logFile}.`);
    process.exit(0);
  }
  const lines = readFileSync(logFile, "utf8").split("\n").filter(Boolean);
  for (const line of lines.slice(-Number(asked[1] ?? 200))) {
    const entry = JSON.parse(line) as ReadEntry;
    const what =
      entry.did === "runPlan"
        ? `read${entry.rows === undefined ? "" : ` ${entry.rows} rows`}: ${entry.statement ?? ""}`
        : entry.did === "readStructure"
          ? "looked at the names of tables and columns"
          : entry.did === "ping"
            ? "checked that the database answers"
            : entry.did === "probe"
              ? "checked that only one organisation's rows come back"
              : entry.did === "inspectLogin"
                ? "checked what its own login is allowed to do"
                : entry.did;
    console.log(`${entry.at}  ${entry.outcome.padEnd(7)}  ${what}`);
  }
  console.log(`${lines.length} entries in ${logFile}. No value from any row is kept here.`);
  process.exit(0);
}

// The file-reading part of the connector program a person downloads: started by that program, never by a person. It
// serves its small set of answers to that program only (this machine, with the token it was given), keeps nothing
// of the settings on disk, and stops when the program that started it goes.
if (asked[0] === "worker") {
  const token = process.env.VEYTRIQ_WORKER_TOKEN;
  if (!token || token.length < 16) {
    console.error("The file-reading part is started by the connector program, not by hand.");
    process.exit(1);
  }
  delete process.env.VEYTRIQ_WORKER_TOKEN;
  const worker = await runSetup({ port: 0, open: false, worker: { token } });
  console.log(`VEYTRIQ_WORKER ${new URL(worker.address).port}`);
  const leave = () => {
    worker.close();
    process.exit(0);
  };
  process.stdin.on("end", leave);
  process.stdin.on("close", leave);
  process.stdin.resume();
  for (const signal of ["SIGINT", "SIGTERM"] as const) process.on(signal, leave);
  await new Promise(() => undefined);
}

// Started with no settings at all, which is how it is meant to be started: its own page opens on this machine,
// and everything is entered there. The settings below remain for a machine with no screen to open a page on.
if (!process.env.VEYTRIQ_AGENT_KEY && !process.env.LOCAL_DATABASE_URL && !process.env.LOCAL_FILE) {
  const setup = await runSetup({ open: !asked.includes("no-open") });
  console.log(`Veytriq connector. Its page is open on this machine at ${setup.address}`);
  console.log("Leave this window open. Close it to stop the connector.");
  for (const signal of ["SIGINT", "SIGTERM"] as const)
    process.on(signal, () => {
      setup.close();
      process.exit(0);
    });
  await new Promise(() => undefined);
}

const need = (name: string): string => {
  const value = process.env[name];
  if (!value) {
    console.error(`${name} is not set. See the top of this file for the settings the agent needs.`);
    process.exit(1);
  }
  return value;
};
const localFile = process.env.LOCAL_FILE;
const engine = localFile ? "postgresql" : need("LOCAL_ENGINE");
if (engine !== "sqlserver" && engine !== "postgresql") {
  console.error("LOCAL_ENGINE must be sqlserver or postgresql.");
  process.exit(1);
}
const stop = new AbortController();
for (const signal of ["SIGINT", "SIGTERM"] as const) process.on(signal, () => stop.abort());
const home =
  process.env.VEYTRIQ_CONNECTOR_HOME ??
  (process.platform === "win32" ? join(process.env.APPDATA ?? homedir(), "Veytriq") : join(homedir(), ".veytriq"));
const file = localFile ? new WorkingCopy(localFile, home) : undefined;
console.log(
  file
    ? `Veytriq agent started for the file ${localFile}. Its working copy is kept on this machine in ${file.folder}. It only calls out; nothing listens on this machine.`
    : `Veytriq agent started for a ${engine} database. It only calls out; nothing listens on this machine.`,
);
console.log(`What it reads is recorded here, on this machine, in ${logFile}.`);
await runAgent({
  url: need("VEYTRIQ_URL"),
  key: need("VEYTRIQ_AGENT_KEY"),
  engine,
  connectionString: file ? "" : need("LOCAL_DATABASE_URL"),
  ...(file ? { file } : {}),
  signal: stop.signal,
  ...(process.env.LOCAL_LANES ? { lanes: Number(process.env.LOCAL_LANES) } : {}),
  log: (line) => console.log(`${new Date().toISOString()} ${line}`),
  // Written before the answer leaves the machine, one line each, and only ever added to.
  record: (entry) => appendFileSync(logFile, `${JSON.stringify(entry)}\n`),
});
console.log("Veytriq agent stopped.");
