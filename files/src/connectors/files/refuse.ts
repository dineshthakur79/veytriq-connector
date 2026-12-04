import { VeytriqError } from "../../core/errors";
import { FILE_LIMITS } from "./types";

/** A file that cannot be taken, in a sentence the person can act on. */
export const refuse = (sentence: string) => new VeytriqError("validation_failed", sentence);

export const isRefusal = (error: unknown): error is VeytriqError => error instanceof VeytriqError;

/** Counts lists and entries as they are read, and stops the moment a file holds more than is taken. */
export class Budget {
  lists = 0;
  entries = 0;
  list() {
    if (++this.lists > FILE_LIMITS.lists)
      throw refuse(`This file holds more than ${FILE_LIMITS.lists} lists, which is more than can be taken from one file. Split it into smaller files and point to them one at a time`);
  }
  unlist() {
    this.lists--;
  }
  entry() {
    if (++this.entries > FILE_LIMITS.entries)
      throw refuse(`This file holds more than ${FILE_LIMITS.entries.toLocaleString("en")} entries, which is more than can be taken from one file. Leave out what is not needed, or split it, and try again`);
  }
}
