import { createReadStream } from "node:fs";
import { open } from "node:fs/promises";
import type { Readable } from "node:stream";
import { createInflateRaw } from "node:zlib";

/**
 * Just enough of the zip format to look inside an .xlsx without unpacking it: the list of what it holds, and any one
 * part read as a stream. Used for what the cell reader does not say (which sheets are hidden, merged cells, charts,
 * macros, when the workbook was last changed). Nothing is unpacked to disk and no part is held whole unless asked.
 */
export interface ZipEntry {
  name: string;
  method: number;
  compressed: number;
  size: number;
  offset: number;
}

export interface Zip {
  entries: Map<string, ZipEntry>;
  stream(name: string): Promise<Readable | undefined>;
  /** A small part as text (at most `most` bytes unpacked), or undefined when it is not there. */
  text(name: string, most?: number): Promise<string | undefined>;
}

const EOCD = 0x06054b50;
const CENTRAL = 0x02014b50;
const LOCAL = 0x04034b50;

export async function openZip(path: string): Promise<Zip | undefined> {
  const file = await open(path, "r");
  try {
    const { size } = await file.stat();
    const tailSize = Math.min(size, 65_557);
    const tail = Buffer.alloc(tailSize);
    await file.read(tail, 0, tailSize, size - tailSize);
    let at = -1;
    for (let i = tailSize - 22; i >= 0; i--)
      if (tail.readUInt32LE(i) === EOCD) {
        at = i;
        break;
      }
    if (at < 0) return undefined;
    const count = tail.readUInt16LE(at + 10);
    const dirSize = tail.readUInt32LE(at + 12);
    const dirOffset = tail.readUInt32LE(at + 16);
    if (dirOffset + dirSize > size) return undefined;
    const dir = Buffer.alloc(dirSize);
    await file.read(dir, 0, dirSize, dirOffset);
    const entries = new Map<string, ZipEntry>();
    let p = 0;
    for (let n = 0; n < count && p + 46 <= dir.length; n++) {
      if (dir.readUInt32LE(p) !== CENTRAL) break;
      const nameLength = dir.readUInt16LE(p + 28);
      const extra = dir.readUInt16LE(p + 30);
      const comment = dir.readUInt16LE(p + 32);
      const name = dir.toString("utf8", p + 46, p + 46 + nameLength);
      entries.set(name, {
        name,
        method: dir.readUInt16LE(p + 10),
        compressed: dir.readUInt32LE(p + 20),
        size: dir.readUInt32LE(p + 24),
        offset: dir.readUInt32LE(p + 42),
      });
      p += 46 + nameLength + extra + comment;
    }

    const stream = async (name: string): Promise<Readable | undefined> => {
      const entry = entries.get(name);
      if (!entry || (entry.method !== 0 && entry.method !== 8)) return undefined;
      const local = await open(path, "r");
      const header = Buffer.alloc(30);
      try {
        await local.read(header, 0, 30, entry.offset);
      } finally {
        await local.close();
      }
      if (header.readUInt32LE(0) !== LOCAL) return undefined;
      const start = entry.offset + 30 + header.readUInt16LE(26) + header.readUInt16LE(28);
      if (!entry.compressed) return undefined;
      const raw = createReadStream(path, { start, end: start + entry.compressed - 1 });
      return entry.method === 8 ? raw.pipe(createInflateRaw()) : raw;
    };
    const text = async (name: string, most = 8 * 1024 * 1024) => {
      const part = await stream(name);
      if (!part) return undefined;
      const chunks: Buffer[] = [];
      let length = 0;
      for await (const chunk of part as AsyncIterable<Buffer>) {
        chunks.push(chunk);
        length += chunk.length;
        if (length > most) {
          part.destroy();
          break;
        }
      }
      return Buffer.concat(chunks).toString("utf8");
    };
    return { entries, stream, text };
  } finally {
    await file.close();
  }
}

/** Every match of a pattern in a part read as a stream, without holding the part whole. */
export async function scan(part: Readable, pattern: RegExp, each: (match: RegExpExecArray) => void): Promise<void> {
  let carry = "";
  for await (const chunk of part as AsyncIterable<Buffer>) {
    const text = carry + chunk.toString("utf8");
    const flags = pattern.flags.includes("g") ? pattern.flags : `${pattern.flags}g`;
    const re = new RegExp(pattern.source, flags);
    let last = 0;
    for (let m = re.exec(text); m; m = re.exec(text)) {
      each(m);
      last = re.lastIndex;
    }
    // Keep the end of this piece, in case a match is cut in two; never what was already matched.
    carry = text.slice(Math.max(last, text.length - 512));
  }
}
