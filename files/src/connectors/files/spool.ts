import type { Hash } from "node:crypto";
import { createReadStream, createWriteStream, type WriteStream } from "node:fs";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { once } from "node:events";
import { createInterface } from "node:readline";
import type { RawValue } from "./types";

/**
 * Entries read from a sheet or a .csv wait on disk, one line each, until every value of a detail has been seen and
 * its type is known. Only the entries being written are ever in memory, so a large file is never held several
 * times over. The folder is the reader's own and is deleted whatever happens.
 */
export async function workFolder(): Promise<{ path: string; remove(): Promise<void> }> {
  const path = await mkdtemp(join(tmpdir(), "vq-file-"));
  return { path, remove: () => rm(path, { recursive: true, force: true }) };
}

const pack = (value: RawValue) => (value instanceof Date ? { $d: value.toISOString() } : value);
const unpack = (value: unknown): RawValue =>
  value && typeof value === "object" && "$d" in value ? new Date(String((value as { $d: string }).$d)) : (value as RawValue);

export class Spool {
  private out: WriteStream;
  count = 0;
  /** `hash`, where given, takes every line as it is written: a fingerprint of the entries at no extra reading. */
  constructor(
    readonly path: string,
    private readonly hash?: Hash,
  ) {
    this.out = createWriteStream(path, { encoding: "utf8" });
  }
  async write(row: RawValue[]): Promise<void> {
    this.count++;
    const line = `${JSON.stringify(row.map(pack))}\n`;
    this.hash?.update(line);
    if (!this.out.write(line)) await once(this.out, "drain");
  }
  async close(): Promise<void> {
    if (this.out.closed) return;
    this.out.end();
    await once(this.out, "close");
  }
  async *rows(): AsyncIterable<RawValue[]> {
    const lines = createInterface({ input: createReadStream(this.path, { encoding: "utf8" }), crlfDelay: Infinity });
    for await (const line of lines) if (line) yield (JSON.parse(line) as unknown[]).map(unpack);
  }
}
