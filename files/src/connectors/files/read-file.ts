import { open, stat } from "node:fs/promises";
import { holdsSignInSecret, SIGN_IN_SECRET } from "../../core/sign-in-secret";
import { readAccess, type AccessDatabase, type ReadProgress } from "./access";
import { readCsv } from "./csv";
import { readExcel } from "./excel";
import { readContainer, readDbf } from "./foxpro";
import { namedLinks } from "./gathered";
import { Namer } from "./names";
import { Budget, refuse } from "./refuse";
import { workFolder } from "./spool";
import { FILE_LIMITS, type FileKind, type FileNote, type KeptNames, type ReadFile } from "./types";

/**
 * Reads a company's file into lists, whichever kind it is. The kind is taken from its name and checked against
 * what the file really is; anything that cannot be taken is refused with a sentence the person can act on.
 */

const OLE = Buffer.from([0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1]);

export function kindOf(fileName: string): FileKind {
  const ext = /\.([A-Za-z0-9]+)$/.exec(fileName.trim())?.[1]?.toLowerCase();
  if (ext === "mdb" || ext === "accdb") return "access";
  if (ext === "xlsx") return "excel";
  if (ext === "csv" || ext === "txt" || ext === "tsv") return "csv";
  if (ext === "xls") throw refuse("Files in the older Excel format (.xls) are not read yet. Open it in Excel, save it as .xlsx and try again");
  if (ext === "xlsm" || ext === "xlsb")
    throw refuse("This workbook holds macros or is saved in a binary form, which is not read. Open it in Excel, save it as .xlsx and try again");
  if (ext === "ods" || ext === "numbers") throw refuse("This kind of spreadsheet is not read yet. Save it as .xlsx and try again");
  if (ext === "dbf" || ext === "dbc") return "foxpro";
  if (ext === "fpt" || ext === "dbt" || ext === "dct" || ext === "cdx" || ext === "idx" || ext === "ndx")
    throw refuse("This file only goes with a FoxPro list. Point to the list itself (the file ending in .dbf), to the container (.dbc), or to the folder that holds them");
  throw refuse("This kind of file is not read yet. Upload a Microsoft Access database (.accdb or .mdb), an Excel workbook (.xlsx), a .csv file or FoxPro files (.dbf, .dbc)");
}

/** The name the file goes by in the list, without its ending. */
export const baseName = (fileName: string) => fileName.trim().replace(/\.[A-Za-z0-9]+$/, "") || "File";

export async function readCompanyFile(
  path: string,
  fileName: string,
  options: {
    kept?: KeptNames;
    openAccess?: (buffer: Buffer) => AccessDatabase;
    /** The name each list goes by, from its own name in the file: for several files read together. */
    label?: (name: string) => string;
    /** Told how far the reading has gone, list by list (Access, where reading takes long enough to say). */
    progress?: (progress: ReadProgress) => void;
  } = {},
): Promise<ReadFile & { names: KeptNames }> {
  const kind = kindOf(fileName);
  const { size } = await stat(path);
  if (!size) throw refuse("This file is empty. Save it again from your program and try again");
  if (size > FILE_LIMITS.bytes)
    throw refuse("This file is larger than 300 MB, which is more than can be read from one file. Leave out what is not needed, or split it, and try again");
  const head = Buffer.alloc(8);
  const file = await open(path, "r");
  try {
    await file.read(head, 0, 8, 0);
  } finally {
    await file.close();
  }
  const ole = head.equals(OLE);
  if (kind === "excel" && ole)
    throw refuse("This workbook is protected with a password, so it cannot be read. Open it in Excel, remove the password (File, Info, Protect Workbook), save it as .xlsx and try again");
  if (kind === "excel" && head.readUInt32LE(0) !== 0x04034b50)
    throw refuse("This file is not an Excel workbook that can be read. Open it in Excel, save it as .xlsx and try again");
  if (kind === "access" && !/Standard (Jet|ACE) DB/.test(Buffer.from(await firstBytes(path, 32)).toString("latin1")))
    throw refuse("This file is not an Access database that can be read. Open it in Access, use Compact and Repair, and try again");

  const folder = await workFolder();
  const names = new Namer(options.kept);
  const notes: FileNote[] = [];
  const budget = new Budget();
  const work = { folder: folder.path, names, notes, budget, ...(options.label ? { label: options.label } : {}) };
  const secret = (detail: string) => SIGN_IN_SECRET.test(detail);
  try {
    if (kind === "foxpro") {
      // A sign-in secret is not read from a FoxPro list either: it is left out of the reading itself.
      const reading = { ...work, secret, ...(options.progress ? { progress: options.progress } : {}) };
      const { lists, links, beside } = /\.dbc$/i.test(fileName.trim()) ? await readContainer(path, reading) : await readDbf(path, baseName(fileName), reading);
      // One list of a folder with nothing in it is left out and said; on its own, there is nothing to read.
      if (!lists.length && !options.label)
        throw refuse("These FoxPro files hold no entries. Check it is the folder with your data in it");
      return withoutSecrets({ kind, fileChangedAt: null, lists, links: links.length ? links : namedLinks(lists), notes, beside, names: names.keep(), dispose: folder.remove });
    }
    if (kind === "access") {
      // A sign-in secret is not even read from an Access file: it is left out of the reading itself.
      const { lists, links } = await readAccess(path, { ...work, secret, ...(options.progress ? { progress: options.progress } : {}) }, options.openAccess);
      if (!lists.length) throw refuse("This Access file holds no lists with entries in them. Check it is the file with your data in it");
      return withoutSecrets({ kind, fileChangedAt: null, lists, links: links.length ? links : namedLinks(lists), notes, names: names.keep(), dispose: folder.remove });
    }
    const { lists, changedAt } =
      kind === "excel" ? await readExcel(path, work) : { ...(await readCsv(path, (options.label ?? ((n: string) => n))(baseName(fileName)), work)), changedAt: null };
    if (!lists.length)
      throw refuse(
        kind === "excel"
          ? "No sheet in this workbook holds a table I can read: a line of headings with entries under it. Check it is the file with your data in it"
          : "This file holds no entries under its headings. Check it is the file with your data in it",
      );
    return withoutSecrets({ kind, fileChangedAt: changedAt, lists, links: namedLinks(lists), notes, names: names.keep(), dispose: folder.remove });
  } catch (error) {
    await folder.remove();
    throw error;
  }
}

/**
 * A detail that holds a sign-in secret, by its name: a password, a PIN, a salt, a token, a key. Such a detail is
 * never read, whatever anyone allows later (spec 33.24, PRM-012): it is left out here, before a working copy
 * exists, so its values are never on disk a second time and never reach an answer. The pattern is the one every
 * path shares (sign-in-secret.ts): a connection refuses by the very same names.
 */
export { SIGN_IN_SECRET };

/** The same file with every sign-in secret taken out of its lists, its keys and its links, and said. */
export function withoutSecrets<T extends ReadFile>(read: T): T {
  const gone = new Map<string, Set<string>>();
  const lists = read.lists.map((list) => {
    const drop = list.details.map((detail) => holdsSignInSecret(detail.name));
    if (!drop.some(Boolean)) return list;
    const idents = new Set(list.details.filter((_, i) => drop[i]).map((detail) => detail.ident));
    gone.set(list.ident, idents);
    for (const [i, detail] of list.details.entries())
      if (drop[i]) read.notes.push({ list: list.name, detail: detail.name, kind: "left_out", what: "sign_in_secret" });
    return {
      ...list,
      details: list.details.filter((_, i) => !drop[i]),
      key: list.key && list.key.details.some((ident) => idents.has(ident)) ? null : list.key,
      async *rows() {
        for await (const row of list.rows()) yield row.filter((_, i) => !drop[i]);
      },
    };
  });
  const links = read.links.filter(
    (link) =>
      !link.details.some((ident) => gone.get(link.list)?.has(ident)) &&
      !link.toDetails.some((ident) => gone.get(link.toList)?.has(ident)),
  );
  return { ...read, lists, links };
}

async function firstBytes(path: string, n: number): Promise<Buffer> {
  const buffer = Buffer.alloc(n);
  const file = await open(path, "r");
  try {
    await file.read(buffer, 0, n, 0);
  } finally {
    await file.close();
  }
  return buffer;
}
