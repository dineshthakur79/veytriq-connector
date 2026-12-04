/**
 * A company's own file (Microsoft Access, Excel, a .csv) read into lists, details and entries. The connector on the
 * company's own machine reads it there and keeps a working copy there (the owner's decision of 2026-11-27: "data
 * stays with them, not with us"); nothing downstream knows it came from a file. These types are what the readers
 * hand to whoever keeps that copy.
 */

export type FileKind = "access" | "excel" | "csv" | "foxpro";

/** What a detail holds, decided from its values (or from the file's own declaration, for Access). */
export type DetailType = "whole" | "number" | "date" | "datetime" | "yesno" | "text";

export interface FileDetail {
  /** The company's own name for it, as the file says it. */
  name: string;
  /** The plain identifier it is kept under; its real name is written beside it as its comment. */
  ident: string;
  type: DetailType;
  /** Entries with nothing in this detail. */
  empty: number;
}

export interface FileKey {
  /** Identifiers of the details that make the key. */
  details: string[];
  /** Declared by the file itself, or worked out from the values. */
  how: "declared" | "inferred";
  /** Why this one: Access's own numbering, the target of a declared link, or every value present and different. */
  why: "autonumber" | "linked" | "all_different";
}

export interface FileLink {
  /** Identifiers: the list that points, its details, and the list and details it points at. */
  list: string;
  details: string[];
  toList: string;
  toDetails: string[];
  how: "declared" | "inferred";
  /** Some entries point at entries that are not there. Kept as a link all the same, and said. */
  broken?: number;
}

/**
 * Something left out of the file, or read in a way worth saying. `what` is a fixed word the screen turns into a
 * sentence; nothing here is shown as it stands.
 */
export interface FileNote {
  /** The real name of the list (sheet, table) it is about; absent when it is about the whole file. */
  list?: string;
  detail?: string;
  kind: "left_out" | "adjusted";
  what:
    | "hidden_sheet"
    | "chart_sheet"
    | "charts"
    | "merged_cells"
    | "no_table"
    | "title_lines"
    | "empty_lines"
    | "totals_line"
    | "after_table"
    | "outside_table"
    | "no_heading"
    | "same_heading"
    | "pictures"
    | "sign_in_secret"
    | "linked_list"
    | "empty_list"
    | "deleted_entries"
    | "mixed_values"
    | "dates_day_first"
    | "dates_month_first"
    | "decimal_comma"
    | "older_encoding"
    | "link_broken"
    | "link_not_unique"
    | "open_elsewhere"
    | "changed_while_read"
    | "no_key";
  /** How many: lines, cells, entries. */
  count?: number;
  /** Where in the sheet, in the sheet's own terms (line numbers, a cell range), when that helps a person find it. */
  where?: string;
}

/** A value as read, before it is turned into the detail's type: text, a number, yes/no, a moment, or nothing. */
export type RawValue = string | number | boolean | Date | null;

export interface FileList {
  name: string;
  ident: string;
  entries: number;
  details: FileDetail[];
  key: FileKey | null;
  /** The entries, each as values in the order of `details`, already in the detail's own type. */
  rows(): AsyncIterable<RawValue[]>;
  /**
   * A hash of every entry as read, where the reader made one while reading (Access): equal fingerprints, equal
   * entries, so whoever keeps a copy need not read the list a second time to know whether it changed.
   */
  fingerprint?: string;
}

export interface ReadFile {
  kind: FileKind;
  /** When the file itself says it was last changed, where it carries that. */
  fileChangedAt: Date | null;
  lists: FileList[];
  links: FileLink[];
  notes: FileNote[];
  /**
   * Other files the entries were read from (FoxPro: the lists a container names, the file that holds a list's long
   * text), so whoever keeps a copy looks at them too when asking whether anything changed.
   */
  beside?: string[];
  /** Deletes whatever was kept on disk while reading. Always called, whatever happened. */
  dispose(): Promise<void>;
}

/** The identifiers kept for a file, so a newer copy of the same file keeps the same names. */
export interface KeptNames {
  lists: Record<string, string>;
  details: Record<string, Record<string, string>>;
}

export const FILE_LIMITS = {
  // A real Access system given to us on 2026-11-27 was 87 MB with 418,000 entries, so 50 MB was too low.
  bytes: 300 * 1024 * 1024,
  lists: 200,
  entries: 1_000_000,
  details: 1_000,
} as const;
